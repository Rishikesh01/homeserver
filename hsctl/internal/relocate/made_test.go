//go:build integration

package relocate_test

import (
	"errors"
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

	// Cleared for deletion while it answers: the app comes home with its data as it is there, and
	// the copy it leaves is deleted.
	w.setData("v2")
	if err := s.Evacuate("media"); err != nil {
		t.Fatalf("%v\n%s", err, w.out.String())
	}
	if len(w.state().Apps) != 0 || len(s.Uses("media")) != 0 {
		t.Fatalf("after the evacuation: apps %+v, uses %v", w.state().Apps, s.Uses("media"))
	}
	if !running(w.home, "vaultwarden") {
		t.Error("vaultwarden isn't running at home")
	}
	if got := w.machines[otherHost].has("vaultwarden"); len(got) != 0 {
		t.Errorf("the old copy is still on the server: %v", got)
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

// TestEvacuateAServerThatIsGone: a server that no longer answers is cleared all the same: its app
// comes home from the newest snapshot, and an old copy there is forgotten.
func TestEvacuateAServerThatIsGone(t *testing.T) {
	w := newWorld(t)
	w.made()
	w.mustMove(move("stirling", "media"))
	w.mustMove(relocate.MoveOptions{App: "stirling", To: "homeserver"}) // leaves its old copy on media
	w.mustMove(move("vaultwarden", "media"))
	w.machines[otherHost].off = true
	if err := w.svc.Evacuate("media"); err != nil {
		t.Fatalf("%v\n%s", err, w.out.String())
	}
	if len(w.state().Apps) != 0 {
		t.Fatalf("still recorded: %+v", w.state().Apps)
	}
	for _, container := range []string{"vaultwarden", "stirling-pdf"} {
		if !running(w.home, container) {
			t.Errorf("%s isn't running at home\n%s", container, w.out.String())
		}
	}
	if out := w.out.String(); !strings.Contains(out, "newest snapshot") {
		t.Errorf("the output doesn't say the app came from its newest snapshot:\n%s", out)
	}
	if err := w.svc.ForgetMade("media"); err != nil {
		t.Fatal(err)
	}
}

// TestEvacuateKeepsWhatAServerThatAnswersHolds: an app that can't be brought home from a server
// that answers isn't brought home from an older snapshot instead, since the server would then be
// deleted with what was written there since: the evacuation stops, and the app runs where it ran.
func TestEvacuateKeepsWhatAServerThatAnswersHolds(t *testing.T) {
	w := newWorld(t)
	w.made()
	w.mustMove(move("vaultwarden", "media"))
	w.restic.failBackup = errors.New("disk full")
	err := w.svc.Evacuate("media")
	if err == nil || !strings.Contains(err.Error(), "disk full") || !strings.Contains(err.Error(), "--source-gone --latest") {
		t.Fatalf("Evacuate = %v\n%s", err, w.out.String())
	}
	if strings.Contains(w.out.String(), "newest snapshot instead") {
		t.Errorf("brought home from a snapshot while the server answers:\n%s", w.out.String())
	}
	if uses := w.svc.Uses("media"); !slices.Contains(uses, "vaultwarden runs there") {
		t.Errorf("after the refused evacuation, media holds %v", uses)
	}
	if !running(w.machines[otherHost].state, "vaultwarden") {
		t.Error("vaultwarden isn't running on media again")
	}
}

// TestEvacuateRefusesWhatIsNotMade: only a server's name is cleared, never this box or the VPS.
func TestEvacuateRefusesWhatIsNotMade(t *testing.T) {
	w := newWorld(t)
	for _, name := range []string{relocate.Home, relocate.VPS} {
		if err := w.svc.Evacuate(name); err == nil {
			t.Errorf("Evacuate(%s) went ahead", name)
		}
	}
}
