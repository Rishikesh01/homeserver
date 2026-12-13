//go:build integration

package relocate_test

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Rishikesh01/homeserver/hsctl/internal/itest"
	"github.com/Rishikesh01/homeserver/hsctl/internal/layout"
	"github.com/Rishikesh01/homeserver/hsctl/internal/relocate"
)

// What a move that was cut off after the app's name went to its new place must still allow, and
// must still refuse.

// TestRemoveOldLeavesACopyInUse: a move back to the kept old copy was cut off once the app ran
// there under its name. That place is still on record as the old copy, and is the one in use: it
// isn't deleted.
func TestRemoveOldLeavesACopyInUse(t *testing.T) {
	w := newWorld(t)
	w.mustMove(move("vaultwarden", "nas"))
	w.killed(t, "publish vaultwarden homeserver", move("vaultwarden", "homeserver"))
	itest.WriteFile(t, volume(w.home, layout.VaultwardenVolume), "db.sqlite3", "vault db SAVED-AT-HOME")
	if want, _ := w.svc.OldCopy("vaultwarden"); want != "" {
		t.Errorf("the dashboard would offer to delete the copy in use (type %q)", want)
	}
	wantErr(t, w.svc.RemoveOld("vaultwarden", "vaultwarden", false), "may be the one in use")
	if got := itest.ReadFile(volume(w.home, layout.VaultwardenVolume, "db.sqlite3")); got != "vault db SAVED-AT-HOME" {
		t.Fatalf("remove-old deleted the copy in use: %q", got)
	}
	if !running(w.home, "vaultwarden") {
		t.Error("remove-old stopped the app in use")
	}
	// Finished, the old copy is the one on nas, and that one can go.
	w.mustMove(move("vaultwarden", "homeserver"))
	if err := w.svc.RemoveOld("vaultwarden", "vaultwarden", false); err != nil {
		t.Fatal(err)
	}
	if got := itest.ReadFile(volume(w.home, layout.VaultwardenVolume, "db.sqlite3")); got != "vault db SAVED-AT-HOME" {
		t.Errorf("after the move was finished, remove-old took the data at home: %q", got)
	}
}

// wipe takes everything of an app off a server, as its owner would by hand.
func (m *machine) wipe(t *testing.T, app string) {
	t.Helper()
	vols, _ := filepath.Glob(filepath.Join(m.state, "var", "lib", "docker", "volumes", app+"_*"))
	for _, p := range append(vols, filepath.Join(m.root, relocate.Base, app)) {
		if err := os.RemoveAll(p); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range layout.AppContainers(app) {
		_ = os.Remove(filepath.Join(m.state, "containers", c))
	}
	if left := m.has(app); len(left) > 0 {
		t.Fatalf("setup: still on the server: %v", left)
	}
}

// TestCutOffMoveStartsOverWhenItsCopyIsGone: the copy a cut-off move made is no longer on the
// server (it was reinstalled). The same move again starts from the app as it is where it was.
func TestCutOffMoveStartsOverWhenItsCopyIsGone(t *testing.T) {
	w := newWorld(t)
	nas := w.machines[serverHost]
	w.killed(t, "publish vaultwarden nas", move("vaultwarden", "nas"))
	nas.wipe(t, "vaultwarden")
	w.mustMove(move("vaultwarden", "nas"))
	a := w.state().Apps["vaultwarden"]
	if a.On != "nas" || a.Previous != "homeserver" || a.Pending != nil {
		t.Errorf("recorded %+v (pending %+v)", a, a.Pending)
	}
	if got := itest.ReadFile(volume(nas.state, layout.VaultwardenVolume, "db.sqlite3")); got != "vault db v1" {
		t.Errorf("nas holds %q", got)
	}
	if !running(nas.state, "vaultwarden") || running(w.home, "vaultwarden") {
		t.Error("vaultwarden should run on nas and nowhere else")
	}
}

// TestCutOffMoveCanBeGivenUp: the server a cut-off move went to is gone for good. Moving the app
// "to" the place it still is on record gives that move up, once the operator typed the app's
// name: the app runs there again, under its name, and is backed up again.
func TestCutOffMoveCanBeGivenUp(t *testing.T) {
	for _, reachable := range []bool{false, true} {
		w := newWorld(t)
		nas := w.machines[serverHost]
		w.killed(t, "publish vaultwarden nas", move("vaultwarden", "nas"))
		nas.off = !reachable
		asksFirst(t, w.svc.Move(move("vaultwarden", "homeserver")), "vaultwarden", "Give up the move")
		w.pub = nil
		w.mustMove(relocate.MoveOptions{App: "vaultwarden", To: "homeserver", Confirm: "vaultwarden"})
		if len(w.state().Apps) != 0 {
			t.Errorf("recorded %+v", w.state().Apps)
		}
		if !running(w.home, "vaultwarden") {
			t.Error("vaultwarden doesn't run at home")
		}
		if len(w.pub) == 0 || w.pub[0] != "publish vaultwarden homeserver" {
			t.Errorf("its name wasn't pointed home: %v", w.pub)
		}
		if got := itest.ReadFile(volume(w.home, layout.VaultwardenVolume, "db.sqlite3")); got != "vault db v1" {
			t.Errorf("home holds %q", got)
		}
		if reachable && running(nas.state, "vaultwarden") {
			t.Error("the copy given up still runs on nas")
		}
		if len(relocate.Away(w.repo)) != 0 {
			t.Errorf("away = %v", relocate.Away(w.repo))
		}
		if err := w.backup.Run(); err != nil {
			t.Errorf("the backup after the move was given up: %v", err)
		}
	}
}

// TestDownStopsAnAppACutOffMoveLeftRunning: moved as an older snapshot has it, the app keeps
// running here until it answers at the new place. Cut off right then, it still runs here, and
// `hsctl down` stops it with the rest.
func TestDownStopsAnAppACutOffMoveLeftRunning(t *testing.T) {
	w := newWorld(t)
	if err := w.backup.Run(); err != nil {
		t.Fatal(err)
	}
	old := w.restic.snaps[0].ID
	w.killed(t, "publish vaultwarden nas", relocate.MoveOptions{App: "vaultwarden", To: "nas", Snapshot: old[:8]})
	if !running(w.home, "vaultwarden") {
		t.Fatal("setup: vaultwarden should still run at home")
	}
	if err := w.stack().Down(false, false); err != nil {
		t.Fatal(err)
	}
	if running(w.home, "vaultwarden") {
		t.Errorf("`hsctl down` left vaultwarden running on this server:\n%s", w.out.String())
	}
	if got := itest.ReadFile(volume(w.home, layout.VaultwardenVolume, "db.sqlite3")); got != "vault db v1" {
		t.Errorf("home holds %q", got)
	}
}

// TestGivenUpForAThirdPlace: a move to nas was cut off once the app ran there under its name, and
// the operator moves the app somewhere else instead. Typed by name, the copy on nas is given up
// first — stopped, its front door cleared — and the move goes through, with one copy running.
func TestGivenUpForAThirdPlace(t *testing.T) {
	w := newWorld(t)
	nas := w.machines[serverHost]
	if err := w.svc.AddServer("box2", "ops@"+otherHost, 22); err != nil {
		t.Fatal(err)
	}
	w.killed(t, "publish vaultwarden nas", move("vaultwarden", "nas"))
	asksFirst(t, w.svc.Move(move("vaultwarden", "box2")), "vaultwarden", "Give up the move")
	w.pub = nil
	w.mustMove(relocate.MoveOptions{App: "vaultwarden", To: "box2", Confirm: "vaultwarden"})
	a := w.state().Apps["vaultwarden"]
	if a.On != "box2" || a.Previous != "homeserver" || a.Pending != nil {
		t.Errorf("recorded %+v (pending %+v)", a, a.Pending)
	}
	if running(nas.state, "vaultwarden") || running(w.home, "vaultwarden") || !running(w.machines[otherHost].state, "vaultwarden") {
		t.Error("vaultwarden should run on box2 and nowhere else")
	}
	if !slices.Contains(w.pub, "unpublish vaultwarden nas") {
		t.Errorf("the front door on nas wasn't cleared: %v", w.pub)
	}
	if got := itest.ReadFile(volume(w.machines[otherHost].state, layout.VaultwardenVolume, "db.sqlite3")); got != "vault db v1" {
		t.Errorf("box2 holds %q", got)
	}
}

// TestGivenUpCopyAtHomeIsBackedUp: a move home from nas was cut off once the app ran here under
// its name, and was used here. Giving the move up puts the app back on nas — whose data the next
// backup fetches over the copy here. What was written here is in a snapshot before that.
func TestGivenUpCopyAtHomeIsBackedUp(t *testing.T) {
	w := newWorld(t)
	w.mustMove(move("vaultwarden", "nas"))
	w.killed(t, "publish vaultwarden homeserver", move("vaultwarden", "homeserver"))
	itest.WriteFile(t, volume(w.home, layout.VaultwardenVolume), "db.sqlite3", "vault db SAVED-AT-HOME")
	w.out.Reset()
	w.mustMove(relocate.MoveOptions{App: "vaultwarden", To: "nas", Confirm: "vaultwarden"})
	if !strings.Contains(w.out.String(), "The next backup REPLACES it") {
		t.Errorf("it isn't said that the copy here is replaced:\n%s", w.out.String())
	}
	if running(w.home, "vaultwarden") || !running(w.machines[serverHost].state, "vaultwarden") {
		t.Error("vaultwarden should run on nas only")
	}
	if got := w.snapFile(layout.VaultwardenVolume, "db.sqlite3"); got != "vault db SAVED-AT-HOME" {
		t.Errorf("the snapshot taken as the move was given up holds %q", got)
	}
	if err := w.backup.Run(); err != nil {
		t.Fatalf("the backup after the move was given up: %v", err)
	}
	if got := itest.ReadFile(volume(w.home, layout.VaultwardenVolume, "db.sqlite3")); got == "vault db SAVED-AT-HOME" {
		t.Fatal("setup: the backup should have fetched nas's data over the copy here")
	}
	if len(w.holders("SAVED-AT-HOME")) == 0 {
		t.Error("what was written to the copy at home is gone")
	}
}

// TestCutOffMoveHoldsTheVPS: a move onto the control plane's VPS was cut off once the app ran
// there. The server holds what may be the app, and can't be deleted from under it.
func TestCutOffMoveHoldsTheVPS(t *testing.T) {
	w := newWorld(t)
	w.vps = vpsHost
	w.killed(t, "publish vaultwarden vps", move("vaultwarden", "vps"))
	if srv := w.state().Servers["vps"]; srv.Host != vpsHost {
		t.Fatalf("vps recorded as %+v", srv)
	}
	wantErr(t, w.svc.Busy(vpsHost), "a move of vaultwarden there was started")
	// Given up, nothing of the app holds the server any more.
	w.mustMove(relocate.MoveOptions{App: "vaultwarden", To: "homeserver", Confirm: "vaultwarden"})
	if err := w.svc.Busy(vpsHost); err != nil {
		t.Errorf("after the move was given up: %v", err)
	}
}
