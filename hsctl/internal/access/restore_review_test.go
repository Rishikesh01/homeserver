//go:build integration

package access_test

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Rishikesh01/homeserver/hsctl/internal/access"
	"github.com/Rishikesh01/homeserver/hsctl/internal/infra"
	"github.com/Rishikesh01/homeserver/hsctl/internal/remote"
)

// A restore whose copy doesn't arrive whole leaves the control plane as it found it: running.
func TestFailedRestoreStartsTheControlPlaneAgain(t *testing.T) {
	s, w := onVPS(t, "works")
	savedCopy(t, s, "the devices")
	w.cutCopy = true
	err := s.Restore(access.RestoreOptions{Confirm: access.RestoreWord})
	if err == nil || w.dataAt["vps"] != "works" {
		t.Fatalf("a copy that broke off: %v, data %q", err, w.dataAt["vps"])
	}
	if !w.running["vps/controlplane"] {
		t.Errorf("the control plane was left stopped: %v", err)
	}
}

// A server that Terraform makes anew gets a new SSH host key at the address the old one had: the
// key pinned for the old server is not held against it.
func TestRestoreOntoAServerMadeAnewForgetsItsHostKey(t *testing.T) {
	s, w := onVPS(t, "the devices")
	savedCopy(t, s, "the devices")
	keys := access.Keys(s.Repo)
	other, err := remote.Keys{Dir: t.TempDir()}.Public()
	if err != nil {
		t.Fatal(err)
	}
	pin := filepath.Join(keys.Dir, "host-"+vpsIP+".pub")
	if err := os.WriteFile(pin, []byte(other+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if fp, _ := keys.Pinned(vpsIP); fp == "" {
		t.Fatal("setup: no host key is pinned")
	}
	// The server was deleted at the provider: Terraform makes it again.
	w.dataAt["vps"], w.volume["vps"], w.running["vps/controlplane"] = "", false, false
	w.losses["aws"] = []infra.Change{{Address: "aws_lightsail_instance.control_plane", Type: "aws_lightsail_instance", Action: infra.Create}}
	if err := s.Restore(access.RestoreOptions{}); err != nil {
		t.Fatal(err)
	}
	if fp, _ := keys.Pinned(vpsIP); fp != "" {
		t.Errorf("the old server's host key is still pinned for %s: the new server would be refused", vpsIP)
	}
}

// With the VPS off the record (torn down after it broke), the backup is told there is something
// it couldn't fetch — not that there is nothing to fetch, which makes it delete the copy it keeps.
func TestFetchWithNoServerOnRecordKeepsTheCopy(t *testing.T) {
	s, w := onVPS(t, "the devices")
	delete(w.applied, "aws")
	if err := s.ForgetDestroyed("aws"); err != nil {
		t.Fatal(err)
	}
	where, err := s.FetchControlPlane(filepath.Join(t.TempDir(), "copy"))
	if where == "" || err == nil {
		t.Errorf("FetchControlPlane = %q, %v: the backup would delete the copy it keeps", where, err)
	}
}

// A restore that can't get its copy out of the backup leaves no plaintext of it behind.
func TestRestoreClearsUpAfterAFailedExtraction(t *testing.T) {
	s, _ := onVPS(t, "the devices")
	cleared := false
	s.Saved = func(string) (string, string, func(), error) {
		return "", "", func() { cleared = true }, errors.New("restic: repository locked")
	}
	if err := s.Restore(access.RestoreOptions{}); err == nil || !strings.Contains(err.Error(), "locked") {
		t.Fatalf("Restore = %v", err)
	}
	if !cleared {
		t.Error("what was extracted so far was left behind")
	}
}
