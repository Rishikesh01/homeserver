package backup

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type copiedAnyway struct{}

func (copiedAnyway) Error() string { return "the control plane is NOT RUNNING" }
func (copiedAnyway) CopiedAnyway() {}

// The copy of a control plane on a VPS replaces last night's only when it came whole; a failed
// fetch keeps last night's and is a problem of the run; with the control plane back on this box
// the copy goes.
func TestFetchControlPlane(t *testing.T) {
	staging := t.TempDir()
	dest, stamp := filepath.Join(staging, ControlPlaneStaging), filepath.Join(staging, ControlPlaneStamp)
	var out, errb bytes.Buffer
	s := &Service{Out: &out, Err: &errb}
	db := func() string {
		b, _ := os.ReadFile(filepath.Join(dest, "netbird", "store.db"))
		return string(b)
	}
	fetch := func(content string, err error) func(string) (string, error) {
		return func(dir string) (string, error) {
			if content != "" {
				_ = os.MkdirAll(filepath.Join(dir, "netbird"), 0700)
				_ = os.WriteFile(filepath.Join(dir, "netbird", "store.db"), []byte(content), 0600)
			}
			return "the VPS at 203.0.113.7", err
		}
	}
	var problems []string

	// No hook: nothing happens.
	s.fetchControlPlane(staging, &problems)

	s.FetchControlPlane = fetch("monday", nil)
	s.fetchControlPlane(staging, &problems)
	if db() != "monday" || len(problems) != 0 {
		t.Fatalf("db = %q, problems = %v", db(), problems)
	}
	if b, _ := os.ReadFile(stamp); len(b) == 0 {
		t.Error("no stamp was written")
	}

	// A fetch that fails — even one that left half a copy — keeps monday's, and says so.
	s.FetchControlPlane = fetch("half of tues", errors.New("i/o timeout\nThis line's public address changed"))
	s.fetchControlPlane(staging, &problems)
	if db() != "monday" {
		t.Errorf("a failed fetch replaced the copy: %q", db())
	}
	if len(problems) != 1 || !strings.Contains(problems[0], "NOT freshly backed up") || !strings.Contains(problems[0], "as of the last backup that reached it") ||
		!strings.Contains(problems[0], "public address changed") {
		t.Errorf("problems = %v", problems)
	}
	if _, err := os.Stat(dest + ".incoming"); !os.IsNotExist(err) {
		t.Error("the half copy was left behind")
	}

	// Copied whole, but not running: the copy is taken, and the run still has a problem.
	problems = nil
	s.FetchControlPlane = fetch("tuesday", copiedAnyway{})
	s.fetchControlPlane(staging, &problems)
	if db() != "tuesday" || len(problems) != 1 || !strings.Contains(problems[0], "NOT RUNNING") {
		t.Errorf("db = %q, problems = %v", db(), problems)
	}

	// With no copy at all, a failed fetch says the snapshot holds none.
	_ = os.RemoveAll(dest)
	_ = os.Remove(stamp)
	problems = nil
	s.FetchControlPlane = fetch("", errors.New("no route to host"))
	s.fetchControlPlane(staging, &problems)
	if len(problems) != 1 || !strings.Contains(problems[0], "holds NO copy") {
		t.Errorf("problems = %v", problems)
	}

	// Back on this box: a copy from its time on the VPS would pass for its data, and goes.
	s.FetchControlPlane = fetch("wednesday", nil)
	s.fetchControlPlane(staging, &problems)
	s.FetchControlPlane = func(string) (string, error) { return "", nil }
	s.fetchControlPlane(staging, &problems)
	if _, err := os.Stat(dest); !os.IsNotExist(err) {
		t.Error("the copy stayed after the control plane came back to this box")
	}
	if _, err := os.Stat(stamp); !os.IsNotExist(err) {
		t.Error("the stamp stayed")
	}
}
