package backup

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// Sums are the checksums of what a folder holds: for every file under it ("./name") its SHA-256,
// and for every symlink "link:" and where it points. Folders, and the sockets and device files a
// copy leaves out, aren't in them.
type Sums map[string]string

// Summer is a place that can say what a volume holds now, so that what was put back is compared
// with the snapshot's data instead of taken on the copy's word.
type Summer interface {
	Sums(volume string) (Sums, error)
}

// SumsScript prints the checksums of everything under the folder it runs in, in the form
// ParseSums reads. It needs find, sha256sum, readlink, od and tr (busybox has them).
//
// A file is one of sha256sum's lines, "<sum>  <name>" — unless its path holds a newline, a
// carriage return or a backslash, which such a line can't carry (or which GNU's sha256sum escapes
// and busybox's doesn't): that one is "odd:<sum> <name in hex>". A symlink is
// "link:<target in hex> <name in hex>": where it points may hold anything.
var SumsScript = func() string {
	hex := `od -An -tx1 | tr -d "[:space:]"`
	odd := []string{"*\n*", "*\r*", `*\\*`}
	plain, special := "", ""
	for i, pat := range odd {
		plain += " ! -path '" + pat + "'"
		if i > 0 {
			special += " -o"
		}
		special += " -path '" + pat + "'"
	}
	return `find . -type f` + plain + ` -exec sha256sum {} + && ` +
		`find . -type f \(` + special + ` \) -exec sh -c 'for f; do s=$(sha256sum < "$f") || exit 1; ` +
		`printf "odd:%s %s\n" "${s%% *}" "$(printf %s "$f" | ` + hex + `)"; done' sh {} + && ` +
		`find . -type l -exec sh -c 'for f; do ` +
		`printf "link:%s %s\n" "$(readlink "$f" | ` + hex + `)" "$(printf %s "$f" | ` + hex + `)"; done' sh {} +`
}()

// SumsOf works out the checksums of the folder root on this box.
func SumsOf(root string) (Sums, error) {
	sums := Sums{}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, path)
		name := "./" + filepath.ToSlash(rel)
		switch {
		case d.Type()&fs.ModeSymlink != 0:
			target, err := os.Readlink(path)
			if err != nil {
				return err
			}
			sums[name] = "link:" + target
		case d.Type().IsRegular():
			f, err := os.Open(path)
			if err != nil {
				return err
			}
			h := sha256.New()
			_, err = io.Copy(h, f)
			_ = f.Close()
			if err != nil {
				return err
			}
			sums[name] = hex.EncodeToString(h.Sum(nil))
		}
		return nil
	})
	return sums, err
}

// ParseSums reads what SumsScript printed.
func ParseSums(out string) (Sums, error) {
	sums := Sums{}
	unhex := func(h string) (string, bool) {
		b, err := hex.DecodeString(h)
		return string(b), err == nil
	}
	sc := bufio.NewScanner(strings.NewReader(out))
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for sc.Scan() {
		line := sc.Text()
		if line == "" {
			continue
		}
		bad := fmt.Errorf("a line that is no checksum: %q", line)
		if rest, ok := strings.CutPrefix(line, "odd:"); ok {
			sum, h, _ := strings.Cut(rest, " ")
			name, ok := unhex(h)
			if !ok || len(sum) != sha256.Size*2 || !strings.HasPrefix(name, "./") {
				return nil, bad
			}
			sums[name] = sum
			continue
		}
		if rest, ok := strings.CutPrefix(line, "link:"); ok {
			th, nh, _ := strings.Cut(rest, " ")
			target, ok1 := unhex(th)
			name, ok2 := unhex(nh)
			if !ok1 || !ok2 || !strings.HasPrefix(name, "./") {
				return nil, bad
			}
			// (readlink prints the target and a newline.)
			sums[name] = "link:" + strings.TrimSuffix(target, "\n")
			continue
		}
		sum, name, ok := strings.Cut(line, "  ")
		if !ok || len(sum) != sha256.Size*2 || !strings.HasPrefix(name, "./") {
			return nil, bad
		}
		sums[name] = sum
	}
	return sums, sc.Err()
}

// Differ says how got differs from want, "" when it doesn't: how many names, and the first few.
func (want Sums) Differ(got Sums) string {
	var diff []string
	for name, sum := range want {
		switch g, ok := got[name]; {
		case !ok:
			diff = append(diff, name+" is missing")
		case g != sum:
			diff = append(diff, name+" differs")
		}
	}
	for name := range got {
		if _, ok := want[name]; !ok {
			diff = append(diff, name+" isn't in the snapshot")
		}
	}
	if len(diff) == 0 {
		return ""
	}
	sort.Strings(diff)
	n := len(diff)
	if n > 5 {
		diff = append(diff[:5], "…")
	}
	return fmt.Sprintf("%d of %d files (%s)", n, max(len(want), len(got)), strings.Join(diff, "; "))
}

// verify compares what the volume holds at the place with want. A place that can't say what it
// holds isn't checked.
func verify(to Place, volume string, want Sums) error {
	sm, ok := to.(Summer)
	if !ok {
		return nil
	}
	got, err := sm.Sums(volume)
	if err != nil {
		return fmt.Errorf("the data put into %s couldn't be read back to compare it with the snapshot's: %w", volume, err)
	}
	if d := want.Differ(got); d != "" {
		return fmt.Errorf("the data put into %s is NOT the snapshot's: %s. The copy went wrong (a failing disk, a full one, a broken "+
			"connection?), and it isn't used", volume, d)
	}
	return nil
}
