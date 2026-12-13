//go:build integration

package relocate_test

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Rishikesh01/homeserver/hsctl/internal/backup"
	"github.com/Rishikesh01/homeserver/hsctl/internal/infra"
	"github.com/Rishikesh01/homeserver/hsctl/internal/itest"
	"github.com/Rishikesh01/homeserver/hsctl/internal/layout"
	"github.com/Rishikesh01/homeserver/hsctl/internal/relocate"
)

// What a move that never got recorded, or a copy nobody has on record, must not cost: the data
// that was written to the app meanwhile.

// holders lists every file in the world (this box's Docker and repo, the servers, every snapshot)
// that contains text.
func (w *world) holders(text string) []string {
	var found []string
	for _, root := range []string{w.dir, w.repo.Root} {
		_ = filepath.Walk(root, func(path string, fi os.FileInfo, err error) error {
			if err != nil || !fi.Mode().IsRegular() || filepath.Base(path) == "log" {
				return nil
			}
			if b, err := os.ReadFile(path); err == nil && strings.Contains(string(b), text) {
				found = append(found, path)
			}
			return nil
		})
	}
	return found
}

// cutOff is the tests' publisher that ends the process (a panic, recovered by killed) once the
// app's name was pointed at a place: the power going, or a kill, at the worst moment of a move.
type cutOff struct {
	publisher
	at string // "publish <app> <place>"
}

func (p cutOff) Publish(app, place string) error {
	err := p.publisher.Publish(app, place)
	if "publish "+app+" "+place == p.at {
		panic("the process is gone")
	}
	return err
}

// killed runs a move that is cut off by cutOff.
func (w *world) killed(t *testing.T, at string, o relocate.MoveOptions) {
	t.Helper()
	w.svc.Publish = cutOff{publisher{w}, at}
	defer func() {
		w.svc.Publish = publisher{w}
		if recover() == nil {
			t.Fatal("the move wasn't cut off")
		}
	}()
	_ = w.svc.Move(o)
}

// asksFirst checks that a move is refused until the app's name is typed, with a loss that says text.
func asksFirst(t *testing.T, err error, app, text string) {
	t.Helper()
	var ce *infra.ConfirmError
	if !errors.As(err, &ce) || ce.Want != app {
		t.Fatalf("the move didn't ask for %q first: %v", app, err)
	}
	if !strings.Contains(strings.Join(ce.Losses, "\n"), text) {
		t.Errorf("it asks without saying %q: %q", text, ce.Losses)
	}
}

// TestUnrecordedCopyIsNotCleared: a copy hsctl put on a server and has no record of is not what an
// interrupted move left. It is only replaced once the operator typed the app's name.
func TestUnrecordedCopyIsNotCleared(t *testing.T) {
	const written = "vault db WRITTEN-ON-NAS"
	cases := []struct {
		name  string
		leave func(t *testing.T, w *world, nas *machine)
	}{
		{"the app was brought back without its server (--source-gone), which then came back", func(t *testing.T, w *world, nas *machine) {
			nas.off = true
			w.mustMove(relocate.MoveOptions{App: "vaultwarden", To: "homeserver", Latest: true, SourceGone: true})
			nas.off = false
		}},
		{"its unsaved old copy was forgotten (remove-old --unreachable), and the server came back", func(t *testing.T, w *world, nas *machine) {
			w.mustMove(relocate.MoveOptions{App: "vaultwarden", To: "homeserver", Latest: true})
			nas.off = true
			if err := w.svc.RemoveOld("vaultwarden", "vaultwarden", true); err != nil {
				t.Fatal(err)
			}
			nas.off = false
		}},
		{"this server was rebuilt without its record of where the apps run", func(t *testing.T, w *world, nas *machine) {
			if err := os.Remove(relocate.StatePath(w.repo)); err != nil {
				t.Fatal(err)
			}
			if err := w.svc.AddServer("nas", "ops@"+serverHost, 22); err != nil {
				t.Fatal(err)
			}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := newWorld(t)
			nas := w.machines[serverHost]
			w.mustMove(move("vaultwarden", "nas"))
			if err := w.backup.Run(); err != nil {
				t.Fatal(err)
			}
			itest.WriteFile(t, volume(nas.state, layout.VaultwardenVolume), "db.sqlite3", written)
			tc.leave(t, w, nas)
			if got := w.holders("WRITTEN-ON-NAS"); len(got) != 1 {
				t.Fatalf("setup: what was written on nas should be on nas alone: %v", got)
			}
			w.out.Reset()
			asksFirst(t, w.svc.Move(move("vaultwarden", "nas")), "vaultwarden", "hsctl has no record of that copy")
			if strings.Contains(w.out.String(), "clearing what an interrupted move left") || len(w.holders("WRITTEN-ON-NAS")) != 1 {
				t.Fatalf("the copy on nas was touched before the operator said so:\n%s", w.out.String())
			}
			// Asked for by name, it goes through.
			w.mustMove(relocate.MoveOptions{App: "vaultwarden", To: "nas", Confirm: "vaultwarden"})
			if w.state().Apps["vaultwarden"].On != "nas" {
				t.Errorf("recorded %+v", w.state().Apps)
			}
		})
	}
}

// TestFailedMoveLeavesNothingToAskAbout: what a move that failed could not remove from the server
// is on record as its own, unnamed, and the next move clears it without a question.
func TestFailedMoveLeavesNothingToAskAbout(t *testing.T) {
	w := newWorld(t)
	nas := w.machines[serverHost]
	w.failOn(serverHost + "/vaultwarden: compose up")
	if err := w.svc.Move(move("vaultwarden", "nas")); err == nil {
		t.Fatal("the move went through")
	}
	if p := w.state().Apps["vaultwarden"].Pending; p != nil {
		t.Errorf("a move that undid itself is still pending: %+v", p)
	}
	// One that is cut off before the app's name went anywhere: its half-made copy stays, on record.
	w.failOn("nothing at all")
	w.onDocker = func(host, _ string, args []string) {
		if host == serverHost && strings.HasPrefix(strings.Join(args, " "), "compose up") {
			panic("the process is gone")
		}
	}
	func() {
		defer func() { _ = recover() }()
		_ = w.svc.Move(move("vaultwarden", "nas"))
	}()
	w.onDocker = nil
	p := w.state().Apps["vaultwarden"].Pending
	if p == nil || p.To != "nas" || p.Named {
		t.Fatalf("the cut-off move isn't on record as started and unnamed: %+v", p)
	}
	if len(nas.has("vaultwarden")) == 0 {
		t.Fatal("setup: nothing was left on nas")
	}
	w.out.Reset()
	w.mustMove(move("vaultwarden", "nas"))
	if !strings.Contains(w.out.String(), "clearing what an interrupted move left there") {
		t.Errorf("output:\n%s", w.out.String())
	}
	if a := w.state().Apps["vaultwarden"]; a.On != "nas" || a.Pending != nil {
		t.Errorf("recorded %+v", a)
	}
}

// TestCutOffMoveIsFinished: a move cut off after the app's name was pointed at its new place is
// finished by running it again. What was written to the app there meanwhile is kept, nothing is
// restored over it, and until then no backup takes either copy for the app or replaces one.
func TestCutOffMoveIsFinished(t *testing.T) {
	w := newWorld(t)
	nas := w.machines[serverHost]
	w.killed(t, "publish vaultwarden nas", move("vaultwarden", "nas"))
	a := w.state().Apps["vaultwarden"]
	if a.Pending == nil || !a.Pending.Named || a.Pending.To != "nas" || a.On == "nas" {
		t.Fatalf("recorded %+v (pending %+v)", a, a.Pending)
	}
	if !running(nas.state, "vaultwarden") {
		t.Fatal("setup: the app should run on nas")
	}
	// Its name leads to nas: that is where it is used from now on.
	itest.WriteFile(t, volume(nas.state, layout.VaultwardenVolume), "db.sqlite3", "vault db SAVED-ON-NAS")
	// The copy here isn't started beside it…
	if relocate.Away(w.repo)["vaultwarden"] != "nas" {
		t.Errorf("the stack would start the copy at home: away = %v", relocate.Away(w.repo))
	}
	// …and the nightly backup says that the app isn't covered, and prunes nothing.
	err := w.backup.Run()
	wantErr(t, err, "was broken off")
	if got := w.holders("SAVED-ON-NAS"); len(got) != 1 {
		t.Fatalf("after the backup the data written on nas is at %v", got)
	}
	// Another place needs the operator's word that the copy on nas is given up.
	asksFirst(t, w.svc.Move(move("vaultwarden", "elsewhere")), "vaultwarden", "finish that move instead")

	w.out.Reset()
	w.clearLog()
	w.mustMove(move("vaultwarden", "nas"))
	if strings.Contains(w.out.String(), "clearing what an interrupted move left") || w.index(serverHost+"/vaultwarden: compose down -v") >= 0 {
		t.Errorf("the copy on nas was cleared:\n%s", w.out.String())
	}
	if got := itest.ReadFile(volume(nas.state, layout.VaultwardenVolume, "db.sqlite3")); got != "vault db SAVED-ON-NAS" {
		t.Errorf("nas holds %q after the move was finished", got)
	}
	a = w.state().Apps["vaultwarden"]
	if a.On != "nas" || a.Previous != "homeserver" || a.Pending != nil {
		t.Errorf("recorded %+v", a)
	}
	if running(w.home, "vaultwarden") {
		t.Error("vaultwarden still runs at home")
	}
	if err := w.backup.Run(); err != nil {
		t.Fatalf("the backup after the move was finished: %v", err)
	}
	if w.snapFile(layout.VaultwardenVolume, "db.sqlite3") != "vault db SAVED-ON-NAS" {
		t.Errorf("the snapshot holds %q", w.snapFile(layout.VaultwardenVolume, "db.sqlite3"))
	}
}

// TestCutOffMoveHomeIsFinished: the same on the way home. The app runs here, recorded as on its
// server: the backup must not fetch the stopped copy from there over the one in use.
func TestCutOffMoveHomeIsFinished(t *testing.T) {
	w := newWorld(t)
	w.mustMove(move("vaultwarden", "nas"))
	w.killed(t, "publish vaultwarden homeserver", move("vaultwarden", "homeserver"))
	if a := w.state().Apps["vaultwarden"]; a.On != "nas" || !running(w.home, "vaultwarden") {
		t.Fatalf("setup: recorded %+v", a)
	}
	itest.WriteFile(t, volume(w.home, layout.VaultwardenVolume), "db.sqlite3", "vault db SAVED-AT-HOME")
	wantErr(t, w.backup.Run(), "was broken off")
	if got := itest.ReadFile(volume(w.home, layout.VaultwardenVolume, "db.sqlite3")); got != "vault db SAVED-AT-HOME" {
		t.Fatalf("the backup replaced the running app's data at home: %q", got)
	}
	// The copy in use at home is backed up as an app at home is: its database copied while it was
	// stopped for a moment, and not left out for the mark of the move that filled it.
	if got := w.staged("vaultwarden/db.sqlite3"); got != "vault db SAVED-AT-HOME" {
		t.Errorf("the snapshot's copy of the database at home is %q", got)
	}
	if !running(w.home, "vaultwarden") {
		t.Error("the backup left vaultwarden stopped at home")
	}
	w.mustMove(move("vaultwarden", "homeserver"))
	if got := itest.ReadFile(volume(w.home, layout.VaultwardenVolume, "db.sqlite3")); got != "vault db SAVED-AT-HOME" {
		t.Errorf("finishing the move replaced the data at home: %q", got)
	}
	if a := w.state().Apps["vaultwarden"]; a.On != "homeserver" || a.Previous != "nas" || a.Pending != nil {
		t.Errorf("recorded %+v", a)
	}
	if _, err := os.Stat(backup.IncompleteMark(w.repo, "vaultwarden")); err == nil {
		t.Error("the copy at home is still marked incomplete")
	}
}

// TestSourceGoneWithoutItsNameIsFinished: brought back without its server, the app runs here while
// its name couldn't follow. The server was only out of reach: when it answers again the backup
// doesn't fetch from it over the app in use, and the same move again finishes without restoring.
func TestSourceGoneWithoutItsNameIsFinished(t *testing.T) {
	w := newWorld(t)
	w.svc.Publish = publisher{w}
	nas := w.machines[serverHost]
	w.mustMove(move("vaultwarden", "nas"))
	if err := w.backup.Run(); err != nil {
		t.Fatal(err)
	}
	nas.off = true
	w.pubFail = map[string]error{"publish vaultwarden homeserver": errors.New("the DNS zone refused")}
	gone := relocate.MoveOptions{App: "vaultwarden", To: "homeserver", SourceGone: true, Latest: true}
	wantErr(t, w.svc.Move(gone), "restores nothing over what")
	itest.WriteFile(t, volume(w.home, layout.VaultwardenVolume), "db.sqlite3", "vault db SAVED-AT-HOME")
	nas.off = false
	wantErr(t, w.backup.Run(), "was broken off")
	if got := itest.ReadFile(volume(w.home, layout.VaultwardenVolume, "db.sqlite3")); got != "vault db SAVED-AT-HOME" {
		t.Fatalf("the backup replaced the running app's data at home: %q", got)
	}
	w.pubFail = nil
	nas.off = true
	w.mustMove(gone)
	if got := itest.ReadFile(volume(w.home, layout.VaultwardenVolume, "db.sqlite3")); got != "vault db SAVED-AT-HOME" {
		t.Errorf("the second run restored over the data at home: %q", got)
	}
	if len(w.state().Apps) != 0 {
		t.Errorf("recorded %+v", w.state().Apps)
	}
}

// TestSnapshotMoveKeepsWhatWasWrittenDuringIt: moved away as an older snapshot has it, the app
// keeps running here until it answers at the new place. What is written to it in that time is
// backed up from the copy it leaves, before the next backup replaces that copy.
func TestSnapshotMoveKeepsWhatWasWrittenDuringIt(t *testing.T) {
	w := newWorld(t)
	if err := w.backup.Run(); err != nil { // holds v1
		t.Fatal(err)
	}
	old := w.restic.snaps[0].ID
	w.setData("v2")
	wrote := false
	w.onDocker = func(host, _ string, args []string) {
		// The app is being started on the server: at home it still runs and takes writes.
		if host == serverHost && !wrote && strings.HasPrefix(strings.Join(args, " "), "compose up") {
			wrote = true
			itest.WriteFile(t, volume(w.home, layout.VaultwardenVolume), "db.sqlite3", "vault db WRITTEN-DURING-MOVE")
		}
	}
	w.mustMove(relocate.MoveOptions{App: "vaultwarden", To: "nas", Snapshot: old[:8]})
	w.onDocker = nil
	if !wrote {
		t.Fatal("setup: nothing was written during the move")
	}
	if err := w.backup.Run(); err != nil { // the nightly backup: replaces the copy at home
		t.Fatal(err)
	}
	held := w.holders("WRITTEN-DURING-MOVE")
	if len(held) == 0 || !strings.Contains(strings.Join(held, "\n"), "/restic/") {
		t.Errorf("what was written during the move is in no snapshot: %v", held)
	}
}

// TestFetchLeavesAnAppThatRunsHere: an app recorded on a server that also runs on this box
// (started by hand) doesn't have its data replaced under it by the backup's fetch.
func TestFetchLeavesAnAppThatRunsHere(t *testing.T) {
	w := newWorld(t)
	w.mustMove(move("vaultwarden", "nas"))
	itest.WriteFile(t, filepath.Join(w.home, "containers"), "vaultwarden", "running")
	itest.WriteFile(t, volume(w.home, layout.VaultwardenVolume), "db.sqlite3", "vault db IN-USE-AT-HOME")
	wantErr(t, w.backup.Run(), "runs on this server too")
	if got := itest.ReadFile(volume(w.home, layout.VaultwardenVolume, "db.sqlite3")); got != "vault db IN-USE-AT-HOME" {
		t.Errorf("the fetch replaced the data of the app running here: %q", got)
	}
	if got := w.staged("vaultwarden/db.sqlite3"); got != "vault db IN-USE-AT-HOME" {
		t.Errorf("the snapshot's copy of the database that runs here is %q", got)
	}
}

// TestFetchThatCannotSeeTheApp: when the server can't say whether the app runs, it isn't taken for
// stopped — its database copied as it is written to, with no dump — and the backup doesn't pass.
func TestFetchThatCannotSeeTheApp(t *testing.T) {
	w := newWorld(t)
	w.mustMove(move("vaultwarden", "nas"))
	w.mustMove(move("nextcloud", "nas"))
	itest.WriteFile(t, w.machines[serverHost].state, "pgdump", "CREATE TABLE notes_on_nas();"+pgFooter)
	if err := w.backup.Run(); err != nil {
		t.Fatal(err)
	}
	w.failOn(serverHost + "/-: inspect")
	err := w.backup.Run()
	wantErr(t, err, "vaultwarden (on nas) is NOT freshly backed up")
	wantErr(t, err, "nextcloud (on nas) is NOT freshly backed up")
}

// TestFetchSaysAnAppIsDownOnItsServer: every night it is, not just the night the backup's own
// brief stop couldn't be undone.
func TestFetchSaysAnAppIsDownOnItsServer(t *testing.T) {
	w := newWorld(t)
	nas := w.machines[serverHost]
	w.mustMove(move("vaultwarden", "nas"))
	w.failOn(serverHost + "/-: start vaultwarden")
	wantErr(t, w.backup.Run(), "vaultwarden is DOWN on nas")
	w.failOn("nothing at all")
	if running(nas.state, "vaultwarden") {
		t.Fatal("setup: vaultwarden should be down on nas")
	}
	wantErr(t, w.backup.Run(), "vaultwarden is NOT RUNNING on nas")
}

// TestFetchMissesAVolume: one of the app's volumes gone on its server, the copy of it here must
// not go into the snapshot beside today's data of the others.
func TestFetchMissesAVolume(t *testing.T) {
	w := newWorld(t)
	nas := w.machines[serverHost]
	w.mustMove(move("nextcloud", "nas"))
	if err := os.RemoveAll(filepath.Join(nas.state, "var", "lib", "docker", "volumes", "nextcloud_nc-data")); err != nil {
		t.Fatal(err)
	}
	wantErr(t, w.backup.Run(), "has no volume nextcloud_nc-data on nas any more")
}
