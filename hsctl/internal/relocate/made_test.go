//go:build integration

package relocate_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/Rishikesh01/homeserver/hsctl/internal/relocate"
)

// made records the server "media" as one hsctl made at aws, on otherHost.
func (w *world) made() {
	w.t.Helper()
	if _, err := w.svc.CanMake("media", "aws"); err != nil {
		w.t.Fatal(err)
	}
	if err := w.svc.RecordMade("media", relocate.Server{Host: otherHost, User: "admin",
		Made: &relocate.Made{Provider: "aws", Region: "eu-central-1", Name: "homeserver-apps-media", SSHFrom: "198.51.100.4"}}); err != nil {
		w.t.Fatal(err)
	}
}

// TestMadeServers: a server hsctl made at a provider is a place apps move to like any machine, but
// its name stays with its provider, and it is never just forgotten: that would leave it running.
func TestMadeServers(t *testing.T) {
	w := newWorld(t)
	s := w.svc
	if _, err := s.CanMake("nas", "aws"); err == nil || !strings.Contains(err.Error(), "a machine you registered") {
		t.Fatalf("making a server under a registered machine's name: %v", err)
	}
	if _, err := s.CanMake("homeserver", "aws"); err == nil {
		t.Fatal("a server can't be called homeserver")
	}
	w.made()
	if _, err := s.CanMake("media", "digitalocean"); err == nil || !strings.Contains(err.Error(), "made media at aws") {
		t.Fatalf("the same name at another provider: %v", err)
	}
	if prev, err := s.CanMake("media", ""); err != nil || prev == nil || prev.Provider != "aws" || prev.Region != "eu-central-1" {
		t.Fatalf("made again, it is known: %+v, %v", prev, err)
	}
	if got := s.MadeAt("aws"); !slices.Equal(got, []string{"media"}) {
		t.Errorf("MadeAt(aws) = %v", got)
	}
	if got := s.MadeAt("digitalocean"); len(got) != 0 {
		t.Errorf("MadeAt(digitalocean) = %v", got)
	}
	if err := s.RemoveServer("media"); err == nil || !strings.Contains(err.Error(), "hsctl server destroy media") {
		t.Fatalf("a made server was only forgotten: %v", err)
	}
	if err := s.RecordMade("nas", relocate.Server{Host: otherHost, User: "admin", Made: &relocate.Made{Provider: "aws"}}); err == nil {
		t.Fatal("a registered machine's record was taken over by a made server")
	}

	w.mustMove(move("vaultwarden", "media"))
	if err := s.ForgetMade("media"); err == nil || !strings.Contains(err.Error(), "vaultwarden runs there") {
		t.Fatalf("forgotten with an app on it: %v", err)
	}
	if _, err := s.CheckServer("media"); err != nil {
		t.Fatalf("a made server can't be checked: %v", err)
	}
	// Unreachable, it says how to bring its firewall up to date.
	w.machines[otherHost].off = true
	if _, err := s.CheckServer("media"); err == nil || !strings.Contains(err.Error(), "hsctl server create media") {
		t.Errorf("unreachable: %v", err)
	}
	w.machines[otherHost].off = false

	// It is cleared the way any machine is: the apps come home with their data as it is there,
	// and nothing of them is kept on it. Then the server is forgotten.
	if how := s.HowToClear("media"); len(how) != 1 || !strings.Contains(how[0], "sudo hsctl apps move --to homeserver") {
		t.Fatalf("how to clear it: %v", how)
	}
	w.mustMove(move("", "homeserver"))
	if len(w.state().Apps) != 0 || len(s.Uses("media")) != 0 || len(s.HowToClear("media")) != 0 {
		t.Fatalf("after it was cleared: apps %+v, uses %v", w.state().Apps, s.Uses("media"))
	}
	if err := s.ForgetMade("media"); err != nil {
		t.Fatal(err)
	}
	if _, ok := w.state().Servers["media"]; ok {
		t.Error("still on record after ForgetMade")
	}
	if _, ok := s.MadeServer("media"); ok {
		t.Error("MadeServer still finds it")
	}
}
