package remote

import (
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// box is a server: a home folder with an authorized_keys, which a login must hold a key of.
type box struct {
	home string
	off  bool
}

func (b *box) Output(script string) (string, error) {
	c := exec.Command("sh", "-c", script)
	c.Env = append(os.Environ(), "HOME="+b.home)
	out, err := c.CombinedOutput()
	return string(out), err
}

func (b *box) keys() string {
	out, _ := os.ReadFile(filepath.Join(b.home, ".ssh", "authorized_keys"))
	return string(out)
}

func world(t *testing.T, names ...string) (Keys, map[string]*box, []Target, Rotation) {
	t.Helper()
	k := Keys{Dir: filepath.Join(t.TempDir(), "ssh")}
	pub, err := k.Public()
	if err != nil {
		t.Fatal(err)
	}
	boxes := map[string]*box{}
	var targets []Target
	for _, n := range names {
		b := &box{home: t.TempDir()}
		// As the operator (or the provider) put it there: with another comment, beside a key of their own.
		_ = os.MkdirAll(filepath.Join(b.home, ".ssh"), 0700)
		_ = os.WriteFile(filepath.Join(b.home, ".ssh", "authorized_keys"),
			[]byte("ssh-ed25519 AAAAoperatorsOwnKey me@laptop\n"+strings.TrimSuffix(pub, " hsctl")+" from-the-provider\n"), 0600)
		boxes[n] = b
		targets = append(targets, Target{Name: n, Addr: n + ":22", User: "ops"})
	}
	r := Rotation{Keys: k, Out: io.Discard, Dial: func(tg Target, with Keys) (Shell, func(), error) {
		b := boxes[tg.Name]
		if b.off {
			return nil, nil, errors.New("no route to host")
		}
		offered, err := with.Offered()
		if err != nil {
			return nil, nil, err
		}
		for _, o := range offered {
			if strings.Contains(b.keys(), blob(o)) {
				return b, func() {}, nil
			}
		}
		return nil, nil, errors.New("permission denied (publickey)")
	}}
	return k, boxes, targets, r
}

// A rotation brings every server to the new key and takes the old one off it; the operator's own
// key there is never touched.
func TestRotate(t *testing.T) {
	k, boxes, targets, r := world(t, "vps", "mybox")
	oldPub, _ := k.Offered()
	left, err := r.Run(targets)
	if err != nil || len(left) != 0 {
		t.Fatalf("Run = %v, %v", left, err)
	}
	newPub, _ := k.Offered()
	if len(newPub) != 1 || newPub[0] == oldPub[0] || k.Rotating() {
		t.Fatalf("after the rotation hsctl offers %v (was %v), rotating %v", newPub, oldPub, k.Rotating())
	}
	for n, b := range boxes {
		got := b.keys()
		if !strings.Contains(got, blob(newPub[0])) || strings.Contains(got, blob(oldPub[0])) || !strings.Contains(got, "AAAAoperatorsOwnKey") {
			t.Errorf("%s's authorized_keys:\n%s", n, got)
		}
	}
}

// A server that is off keeps the old key, which hsctl keeps too and goes on offering: it is still
// reached when it comes back, and the next run finishes the rotation without making a third key.
func TestRotateWithAServerOff(t *testing.T) {
	k, boxes, targets, r := world(t, "vps", "mybox")
	oldPub, _ := k.Offered()
	boxes["mybox"].off = true
	left, err := r.Run(targets)
	if err != nil || len(left) != 1 || left[0] != "mybox" || !k.Rotating() {
		t.Fatalf("Run = %v, %v; rotating %v", left, err, k.Rotating())
	}
	if strings.Contains(boxes["vps"].keys(), blob(oldPub[0])) {
		t.Error("the old key is still on the server that was reached")
	}
	boxes["mybox"].off = false
	// Still reachable, with what hsctl offers now.
	if _, _, err := r.Dial(targets[1], k); err != nil {
		t.Fatalf("the server that was off can't be reached any more: %v", err)
	}
	mid, _ := k.Offered()
	left, err = r.Run(targets)
	if err != nil || len(left) != 0 || k.Rotating() {
		t.Fatalf("the second run = %v, %v; rotating %v", left, err, k.Rotating())
	}
	after, _ := k.Offered()
	if len(after) != 1 || after[0] != mid[0] {
		t.Errorf("the second run made another key: %v, was %v", after, mid)
	}
	if got := boxes["mybox"].keys(); !strings.Contains(got, blob(after[0])) || strings.Contains(got, blob(oldPub[0])) {
		t.Errorf("mybox's authorized_keys:\n%s", got)
	}
}

// A server where the new key doesn't log in (its authorized_keys can't be written) keeps the old one.
func TestRotateKeepsTheOldKeyWhereTheNewOneFails(t *testing.T) {
	k, boxes, targets, r := world(t, "vps")
	oldPub, _ := k.Offered()
	f := filepath.Join(boxes["vps"].home, ".ssh", "authorized_keys")
	if err := os.Chmod(f, 0400); err != nil {
		t.Fatal(err)
	}
	if os.Geteuid() == 0 {
		t.Skip("root writes a read-only file")
	}
	left, err := r.Run(targets)
	if err != nil || len(left) != 1 {
		t.Fatalf("Run = %v, %v", left, err)
	}
	if !strings.Contains(boxes["vps"].keys(), blob(oldPub[0])) {
		t.Error("the old key was removed from a server the new one doesn't log in to")
	}
	if _, _, err := r.Dial(targets[0], k); err != nil {
		t.Errorf("hsctl can't reach the server any more: %v", err)
	}
}

// A saved key is put back, and shown as it is kept.
func TestInstallAndShow(t *testing.T) {
	a := Keys{Dir: filepath.Join(t.TempDir(), "ssh")}
	if _, err := a.Public(); err != nil {
		t.Fatal(err)
	}
	key, print, err := a.Private()
	if err != nil || !strings.HasPrefix(key, "-----BEGIN OPENSSH PRIVATE KEY-----") || !strings.HasPrefix(print, "SHA256:") {
		t.Fatalf("Private = %q, %q, %v", key, print, err)
	}
	// On a rebuilt box, which has made a key of its own since.
	b := Keys{Dir: filepath.Join(t.TempDir(), "ssh")}
	if _, err := b.Public(); err != nil {
		t.Fatal(err)
	}
	got, err := b.Install([]byte(strings.TrimSpace(key)))
	if err != nil || got != print {
		t.Fatalf("Install = %q, %v", got, err)
	}
	pa, _ := a.Public()
	pb, _ := b.Public()
	if pa != pb {
		t.Errorf("the key put back isn't the one that was saved")
	}
	if _, err := b.Install([]byte("not a key")); err == nil {
		t.Error("something that is no key was installed")
	}
}

// A key put back from a saved copy is not a rotation: rotating after it makes a new key, and the
// one that was put back stops logging in.
func TestRotateAfterAKeyWasPutBack(t *testing.T) {
	k, boxes, targets, r := world(t, "vps")
	saved, _, err := k.Private()
	if err != nil {
		t.Fatal(err)
	}
	savedPub, _ := k.Public()
	// The box was rebuilt and made a key of its own; then the saved one was put back.
	if err := os.Remove(filepath.Join(k.Dir, keyFile)); err != nil {
		t.Fatal(err)
	}
	if _, err := k.Public(); err != nil {
		t.Fatal(err)
	}
	if _, err := k.Install([]byte(saved)); err != nil {
		t.Fatal(err)
	}
	left, err := r.Run(targets)
	if err != nil || len(left) != 0 {
		t.Fatalf("Run = %v, %v", left, err)
	}
	now, _ := k.Public()
	if now == savedPub {
		t.Error("no new key was made: the key that was to be rotated away is still hsctl's")
	}
	if strings.Contains(boxes["vps"].keys(), blob(savedPub)) {
		t.Error("the key that was to be rotated away still logs in to the server")
	}
	if k.Rotating() {
		t.Error("the rotation is left unfinished")
	}
}

// A rotation cut off right after the old key was kept, before the new one took its place, left
// the current key under both names. There is nothing to finish: the next run starts over, and
// goes through.
func TestRotateAfterItWasCutOffBeforeTheNewKey(t *testing.T) {
	k, boxes, targets, r := world(t, "vps", "mybox")
	oldPub, _ := k.Offered()
	cur, err := os.ReadFile(filepath.Join(k.Dir, keyFile))
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{oldKeyFile, newKeyFile} {
		if err := os.WriteFile(filepath.Join(k.Dir, f), cur, 0600); err != nil {
			t.Fatal(err)
		}
	}
	left, err := r.Run(targets)
	if err != nil || len(left) != 0 {
		t.Fatalf("Run = %v, %v", left, err)
	}
	newPub, _ := k.Offered()
	if len(newPub) != 1 || newPub[0] == oldPub[0] || k.Rotating() {
		t.Fatalf("after the rotation hsctl offers %v (was %v), rotating %v", newPub, oldPub, k.Rotating())
	}
	for n, b := range boxes {
		if got := b.keys(); !strings.Contains(got, blob(newPub[0])) || strings.Contains(got, blob(oldPub[0])) {
			t.Errorf("%s's authorized_keys:\n%s", n, got)
		}
	}
}

// An authorized_keys that doesn't end in a newline: the new key goes on a line of its own, not
// onto the end of the last one — where it would be part of that key's comment, log nobody in,
// and never be added again.
func TestRotateWithNoNewlineAtTheEnd(t *testing.T) {
	k, boxes, targets, r := world(t, "mybox")
	b := boxes["mybox"]
	file := filepath.Join(b.home, ".ssh", "authorized_keys")
	if err := os.WriteFile(file, []byte(strings.TrimSuffix(b.keys(), "\n")), 0600); err != nil {
		t.Fatal(err)
	}
	oldPub, _ := k.Offered()
	left, err := r.Run(targets)
	if err != nil || len(left) != 0 {
		t.Fatalf("Run = %v, %v", left, err)
	}
	newPub, _ := k.Offered()
	var own bool
	for _, line := range strings.Split(b.keys(), "\n") {
		if f := strings.Fields(line); len(f) >= 2 && f[1] == blob(newPub[0]) {
			own = true
		}
	}
	if !own || strings.Contains(b.keys(), blob(oldPub[0])) || !strings.Contains(b.keys(), "AAAAoperatorsOwnKey") {
		t.Errorf("authorized_keys:\n%s", b.keys())
	}
	// A key that an earlier run glued onto another key's line is no key there: it is added properly.
	glued := "ssh-ed25519 AAAAoperatorsOwnKey me@laptop" + newPub[0] + " hsctl\n"
	if err := os.WriteFile(file, []byte(glued), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Output(addScript(newPub[0])); err != nil {
		t.Fatal(err)
	}
	if lines := strings.Split(strings.TrimSpace(b.keys()), "\n"); len(lines) != 2 || !strings.HasPrefix(lines[1], newPub[0]) {
		t.Errorf("authorized_keys after the glued key was found:\n%s", b.keys())
	}
}
