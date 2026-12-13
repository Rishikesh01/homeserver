package backup

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// What this box works out in Go and what a server's container prints (SumsScript) agree on the
// same folder, and a changed, missing or extra file is named.
func TestSums(t *testing.T) {
	dir := t.TempDir()
	// Among them names a line of text can't carry as they are: a newline, a backslash.
	for name, content := range map[string]string{"a.txt": "one", "sub/b with  spaces.bin": "two", "sub/deep/c": "",
		"sub/two\nlines": "three", "back\\slash/d": "four"} {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("a.txt", filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("to  a\nplace with spaces", filepath.Join(dir, "odd link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "empty"), 0700); err != nil {
		t.Fatal(err)
	}
	want, err := SumsOf(dir)
	if err != nil || len(want) != 7 || want["./link"] != "link:a.txt" {
		t.Fatalf("SumsOf = %v, %v", want, err)
	}
	script := func() Sums {
		c := exec.Command("sh", "-c", SumsScript)
		c.Dir = dir
		out, err := c.Output()
		if err != nil {
			t.Fatalf("the script: %v", err)
		}
		got, err := ParseSums(string(out))
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	if d := want.Differ(script()); d != "" {
		t.Fatalf("the two disagree on the same folder: %s", d)
	}
	_ = os.WriteFile(filepath.Join(dir, "a.txt"), []byte("0ne"), 0600)
	_ = os.Remove(filepath.Join(dir, "sub", "deep", "c"))
	_ = os.WriteFile(filepath.Join(dir, "new"), nil, 0600)
	d := want.Differ(script())
	for _, w := range []string{"3 of 7 files", "./a.txt differs", "./sub/deep/c is missing", "./new isn't in the snapshot"} {
		if !strings.Contains(d, w) {
			t.Errorf("Differ = %q, lacks %q", d, w)
		}
	}
	if _, err := ParseSums("not a checksum line\n"); err == nil {
		t.Error("a line that is no checksum was accepted")
	}
}
