//go:build integration

package relocate_test

import (
	"bytes"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Rishikesh01/homeserver/hsctl/internal/itest"
	"github.com/Rishikesh01/homeserver/hsctl/internal/relocate"
)

// dockerHere is a "server" whose Docker is the real one on this machine.
type dockerHere struct{}

func (dockerHere) Name() string                          { return "the test's Docker" }
func (dockerHere) Write(string, map[string]string) error { return errors.New("not a real server") }
func (dockerHere) Dial(string) (net.Conn, error)         { return nil, errors.New("not a real server") }
func (dockerHere) VPNAddr() (string, error)              { return "", nil }
func (dockerHere) Run(string, io.Reader, io.Writer, io.Writer) error {
	return errors.New("not a real server")
}
func (dockerHere) Docker(_ string, stdin io.Reader, stdout, stderr io.Writer, args ...string) error {
	c := exec.Command("docker", args...)
	c.Stdin, c.Stdout, c.Stderr = stdin, stdout, stderr
	return c.Run()
}

// TestUnpackIntoARealVolume: the archive hsctl streams to a server is unpacked by the real
// throwaway container (the stack's Caddy image and its busybox tar) into a real Docker volume —
// owners by number, modes, links and long names as they were, the volume emptied first, and the
// staged files laid over it owned like the volume.
func TestUnpackIntoARealVolume(t *testing.T) {
	itest.NeedDocker(t)
	itest.NeedRoot(t)
	image := itest.Image(t, "caddy", "caddy")
	itest.Pull(t, image)
	vol := itest.Name("unpack")
	t.Cleanup(func() { _ = exec.Command("docker", "volume", "rm", "-f", vol).Run() })
	place := relocate.ServerPlace(dockerHere{}, image, io.Discard)

	src := t.TempDir()
	long := strings.Repeat("d", 60) + "/" + strings.Repeat("e", 60) + "/" + strings.Repeat("f", 60) + ".txt"
	for rel, body := range map[string]string{"config/config.php": "<?php", "data/a.txt": "a", long: "long", "stale.txt": "old"} {
		itest.WriteFile(t, src, rel, body)
	}
	if err := os.Symlink("a.txt", filepath.Join(src, "data", "link")); err != nil {
		t.Fatal(err)
	}
	// 33 is www-data in the app's Debian image and nobody at all in the Alpine one that unpacks.
	for path, mode := range map[string]os.FileMode{src: 0750, filepath.Join(src, "config"): 0770, filepath.Join(src, "config", "config.php"): 0640} {
		if err := os.Chmod(path, mode); err != nil {
			t.Fatal(err)
		}
		if err := os.Chown(path, 33, 33); err != nil {
			t.Fatal(err)
		}
	}
	staged := itest.WriteFile(t, t.TempDir(), "db.sqlite3", "the database")

	// stat prints "owner:group mode name" for paths inside the volume.
	stat := func(paths ...string) string {
		var out bytes.Buffer
		args := append([]string{"run", "--rm", "--network", "none", "-v", vol + ":/data", "-w", "/data", "--entrypoint", "stat", image, "-c", "%u:%g %a %n"}, paths...)
		c := exec.Command("docker", args...)
		c.Stdout, c.Stderr = &out, &out
		_ = c.Run()
		return strings.TrimSpace(out.String())
	}
	cat := func(path string) string {
		out, _ := exec.Command("docker", "run", "--rm", "--network", "none", "-v", vol+":/data", "--entrypoint", "cat", image, "/data/"+path).CombinedOutput()
		return string(out)
	}
	steps := []struct {
		name  string
		run   func() error
		check func() string // "" when it's as it should be
	}{
		{"the first copy", func() error { return place.PutVolume(vol, src) }, func() string {
			want := "33:33 750 .\n33:33 770 config\n33:33 640 config/config.php\n0:0 600 data/a.txt"
			if got := stat(".", "config", "config/config.php", "data/a.txt"); got != want {
				return "owners and modes:\n" + got + "\nwant:\n" + want
			}
			if cat("data/link") != "a" || cat(long) != "long" {
				return "the link or the long name didn't arrive: " + cat("data/link") + cat(long)
			}
			return ""
		}},
		{"a later copy replaces it", func() error {
			if err := os.Remove(filepath.Join(src, "stale.txt")); err != nil {
				return err
			}
			return place.PutVolume(vol, src)
		}, func() string {
			if got := stat("stale.txt"); !strings.Contains(got, "No such file") {
				return "a file deleted since came back: " + got
			}
			return ""
		}},
		{"the staged database over it", func() error { return place.Overlay(vol, []string{staged}) }, func() string {
			if got := stat("db.sqlite3"); !strings.HasPrefix(got, "33:33 ") || cat("db.sqlite3") != "the database" {
				return "the overlaid file: " + got
			}
			return ""
		}},
	}
	for _, st := range steps {
		if err := st.run(); err != nil {
			t.Fatalf("%s: %v", st.name, err)
		}
		if problem := st.check(); problem != "" {
			t.Fatalf("%s: %s", st.name, problem)
		}
	}
}
