//go:build integration

package relocate_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Rishikesh01/homeserver/hsctl/internal/backup"
	"github.com/Rishikesh01/homeserver/hsctl/internal/infra"
	"github.com/Rishikesh01/homeserver/hsctl/internal/interrupt"
	"github.com/Rishikesh01/homeserver/hsctl/internal/itest"
	"github.com/Rishikesh01/homeserver/hsctl/internal/layout"
	"github.com/Rishikesh01/homeserver/hsctl/internal/paths"
	"github.com/Rishikesh01/homeserver/hsctl/internal/relocate"
)

// group are the apps of the tests' world that move: all of them but Pi-hole.
var group = []string{"vaultwarden", "nextcloud", "stirling", "it-tools", "imagetools"}

// allOn fails the test unless every app of the group runs on the machine with Docker state on
// and on no other of the two, and is recorded at place.
func (w *world) allOn(place, on, off string) {
	w.t.Helper()
	st := w.state()
	for _, app := range group {
		at := st.Apps[app].On
		if at == "" {
			at = relocate.Home
		}
		if at != place {
			w.t.Errorf("%s is on record at %s, want %s", app, at, place)
		}
		for _, c := range layout.AppContainers(app) {
			if !running(on, c) {
				w.t.Errorf("%s doesn't run where the apps should be", c)
			}
			if running(off, c) {
				w.t.Errorf("%s still runs where the apps left", c)
			}
		}
	}
}

// asks fails the test unless err asks for want to be typed, and returns what it would give up.
func asks(t *testing.T, err error, want string) string {
	t.Helper()
	var ce *infra.ConfirmError
	if !errors.As(err, &ce) || ce.Want != want {
		t.Fatalf("error = %v, want it to ask for %q", err, want)
	}
	return strings.Join(ce.Losses, "\n")
}

// writeState puts a record of where the apps run in place.
func (w *world) writeState(st map[string]any) {
	w.t.Helper()
	b, err := json.Marshal(st)
	if err != nil {
		w.t.Fatal(err)
	}
	itest.WriteFile(w.t, w.repo.Root, paths.AppsState, string(b))
}

// TestMoveThereAndBack: the apps go to a server together, from one backup taken of them stopped,
// and come back the same way with what was written to them there. Nothing of them is kept on the
// server they leave; on this box their data stays, stopped.
func TestMoveThereAndBack(t *testing.T) {
	w := newWorld(t)
	w.svc.Publish = publisher{w}
	nas := w.machines[serverHost]
	onNas := func(vol string, elem ...string) string { return itest.ReadFile(volume(nas.state, vol, elem...)) }
	atHome := func(vol string, elem ...string) string { return itest.ReadFile(volume(w.home, vol, elem...)) }

	w.mustMove(relocate.MoveOptions{To: "nas"})
	w.allOn("nas", nas.state, w.home)
	if got := onNas(layout.VaultwardenVolume, "db.sqlite3") + "|" + onNas("stirling_stirling-config", "settings.yml") + "|" +
		onNas("nextcloud_nc-data", "admin", "files", "note.txt"); got != "vault db v1|settings v1|note v1" {
		t.Errorf("data on the server: %s", got)
	}
	if atHome(layout.VaultwardenVolume, "db.sqlite3") != "vault db v1" {
		t.Error("the data kept on this server for the backups is gone")
	}
	if n := len(w.restic.snaps); n != 1 {
		t.Errorf("%d backups were taken for one move, want 1", n)
	}
	for _, app := range group {
		a := w.state().Apps[app]
		if a.Snapshot != w.restic.snaps[0].ID || a.MovedAt == "" {
			t.Errorf("%s recorded as %+v", app, a)
		}
		if !slices.Contains(w.pub, "publish "+app+" nas") {
			t.Errorf("%s's name didn't follow it: %v", app, w.pub)
		}
	}
	// The order that loses nothing: every app stopped, one backup, data, start — and only then the names.
	last := -1
	for _, step := range []string{"home/vaultwarden: compose down", "home/stirling: compose down", "restic backup", "restic restore",
		serverHost + "/vaultwarden: compose up", serverHost + "/imagetools: compose up", "publish vaultwarden nas"} {
		i := w.index(step)
		if i <= last {
			t.Fatalf("%q out of order in:\n%s", step, strings.Join(w.log(), "\n"))
		}
		last = i
	}
	if _, err := os.Stat(w.repo.Path("backups", "move")); err == nil {
		t.Error("the extracted copy of the apps' data was left behind")
	}
	if place, together := w.svc.Place(); place != "nas" || !together {
		t.Errorf("Place() = %s, %v", place, together)
	}
	if uses := w.svc.Uses("nas"); len(uses) != len(group) {
		t.Errorf("what is on nas: %v", uses)
	}

	// Asked for again, nothing moves: it only makes sure things are as recorded.
	w.clearLog()
	w.mustMove(relocate.MoveOptions{To: "nas"})
	if w.index("restic backup") >= 0 || w.index("restic restore") >= 0 {
		t.Errorf("a move to where the apps are took a backup or restored something:\n%s", strings.Join(w.log(), "\n"))
	}
	w.allOn("nas", nas.state, w.home)

	// Between two servers they go by way of this one.
	if err := w.svc.AddServer("box2", "ops@"+otherHost, 22); err != nil {
		t.Fatal(err)
	}
	wantErr(t, w.svc.Move(relocate.MoveOptions{To: "box2"}), "bring them home first")

	// Back, with what was written on the server.
	itest.WriteFile(t, volume(nas.state, layout.VaultwardenVolume), "db.sqlite3", "vault db written on nas")
	w.pub = nil
	w.mustMove(relocate.MoveOptions{To: "homeserver"})
	w.allOn("homeserver", w.home, nas.state)
	if got := atHome(layout.VaultwardenVolume, "db.sqlite3"); got != "vault db written on nas" {
		t.Errorf("at home again: %q", got)
	}
	if len(w.state().Apps) != 0 {
		t.Errorf("the record should be that of a box no app ever left: %+v", w.state().Apps)
	}
	for _, app := range group {
		if left := nas.has(app); len(left) > 0 {
			t.Errorf("left on the server after the apps came home: %v", left)
		}
		if !slices.Contains(w.pub, "publish "+app+" homeserver") || !slices.Contains(w.pub, "unpublish "+app+" nas") {
			t.Errorf("%s's name: %v", app, w.pub)
		}
	}
	if err := w.svc.RemoveServer("nas"); err != nil {
		t.Errorf("a server the apps left can't be removed: %v", err)
	}
}

// TestMoveRefusals: what a move refuses before it touches anything.
func TestMoveRefusals(t *testing.T) {
	w := newWorld(t)
	for _, c := range []struct {
		name string
		o    relocate.MoveOptions
		prep func()
		want string
	}{
		{"nowhere", relocate.MoveOptions{}, nil, "say where to"},
		{"an unknown server", relocate.MoveOptions{To: "nosuch"}, nil, "no server called nosuch"},
		{"a server that is off", relocate.MoveOptions{To: "nas"}, func() { w.machines[serverHost].off = true }, "nas"},
		{"source-gone to a server", relocate.MoveOptions{To: "nas", SourceGone: true}, nil, "goes with --to homeserver"},
		{"source-gone with the apps here", relocate.MoveOptions{To: "homeserver", SourceGone: true}, nil, "they run here"},
		{"without remote access", relocate.MoveOptions{To: "nas"}, func() {
			c := w.store.Loaded()
			c.VPN = false
			if err := w.store.Save(c); err != nil {
				t.Fatal(err)
			}
		}, "remote access isn't set up"},
	} {
		t.Run(c.name, func(t *testing.T) {
			w.machines[serverHost].off = false
			if c.prep != nil {
				c.prep()
			}
			w.clearLog()
			wantErr(t, w.svc.Move(c.o), c.want)
			if w.index("restic") >= 0 || slices.ContainsFunc(w.log(), func(l string) bool { return strings.Contains(l, "compose") }) {
				t.Errorf("a refused move touched something:\n%s", strings.Join(w.log(), "\n"))
			}
		})
	}
}

// TestFailedMoveIsUndone: whatever fails before the move is written down — here the third app's
// start on the server — leaves every app running where it was, the record as it was, and nothing
// on the server.
func TestFailedMoveIsUndone(t *testing.T) {
	w := newWorld(t)
	w.svc.Publish = publisher{w}
	nas := w.machines[serverHost]
	w.failOn(serverHost + "/stirling: compose up")
	err := w.svc.Move(relocate.MoveOptions{To: "nas"})
	wantErr(t, err, "Nothing was moved")
	w.allOn("homeserver", w.home, nas.state)
	for _, app := range group {
		if left := nas.has(app); len(left) > 0 {
			t.Errorf("left on the server by a move that failed: %v", left)
		}
	}
	if len(w.state().Apps) != 0 || len(w.pub) != 0 {
		t.Errorf("a failed move changed the record or a name: %+v %v", w.state().Apps, w.pub)
	}
	// The same command again goes through once what stopped it is fixed.
	w.failOn("nothing at all")
	w.mustMove(relocate.MoveOptions{To: "nas"})
	w.allOn("nas", nas.state, w.home)
}

// TestInterruptedMoveIsUndone: Ctrl-C while the apps are made at the new place finishes the step
// under way, then undoes the move like a failure.
func TestInterruptedMoveIsUndone(t *testing.T) {
	w := newWorld(t)
	nas := w.machines[serverHost]
	grace := interrupt.Grace
	interrupt.Grace = 0
	t.Cleanup(func() { interrupt.Grace = grace })
	var handler func(os.Signal)
	w.svc.OnInterrupt(func(h func(os.Signal)) func() { handler = h; return func() {} })
	fired := false
	w.onDocker = func(host, dir string, args []string) {
		if !fired && host == serverHost && strings.HasSuffix(dir, "nextcloud") && slices.Contains(args, "up") {
			fired = true
			go handler(os.Interrupt)
			time.Sleep(100 * time.Millisecond)
		}
	}
	err := w.svc.Move(relocate.MoveOptions{To: "nas"})
	if !errors.Is(err, interrupt.ErrStopped) {
		t.Fatalf("error = %v, want the move to say it was interrupted", err)
	}
	w.allOn("homeserver", w.home, nas.state)
	for _, app := range group {
		if left := nas.has(app); len(left) > 0 {
			t.Errorf("left on the server by a move that was interrupted: %v", left)
		}
	}
}

// TestCutOffBeforeTheRecord: the power goes while the apps are being made on the server. They
// are on record at home, stopped there, and half of them stand on the server. Asking for either
// place puts it right: home starts them here and removes what was made, the server starts over.
func TestCutOffBeforeTheRecord(t *testing.T) {
	for _, to := range []string{"homeserver", "nas"} {
		t.Run(to, func(t *testing.T) {
			w := newWorld(t)
			w.svc.Publish = publisher{w}
			nas := w.machines[serverHost]
			// What a move cut off before its record leaves: made by a move that is then forgotten.
			w.mustMove(relocate.MoveOptions{To: "nas"})
			itest.WriteFile(t, volume(nas.state, layout.VaultwardenVolume), "db.sqlite3", "half a copy")
			w.writeState(map[string]any{"id": w.state().ID, "servers": w.state().Servers})
			w.setData("v2")
			w.clearLog()

			w.mustMove(relocate.MoveOptions{To: to})
			if to == "homeserver" {
				w.allOn("homeserver", w.home, nas.state)
				for _, app := range group {
					if left := nas.has(app); len(left) > 0 {
						t.Errorf("left on the server: %v", left)
					}
				}
				if w.index("restic backup") >= 0 || w.index("restic restore") >= 0 {
					t.Error("making things match the record took a backup or restored something")
				}
				return
			}
			w.allOn("nas", nas.state, w.home)
			if got := itest.ReadFile(volume(nas.state, layout.VaultwardenVolume, "db.sqlite3")); got != "vault db v2" {
				t.Errorf("on the server after the move started over: %q", got)
			}
		})
	}
}

// TestCutOffAfterTheRecord: once the move is written down, whatever stops it — here the names —
// leaves the record as it is, and the same command again finishes it without moving anything.
func TestCutOffAfterTheRecord(t *testing.T) {
	w := newWorld(t)
	w.svc.Publish = publisher{w}
	nas := w.machines[serverHost]
	w.pubFail = map[string]error{"publish nextcloud nas": errors.New("the control plane didn't answer")}
	err := w.svc.Move(relocate.MoveOptions{To: "nas"})
	wantErr(t, err, "the record stays as it is")
	wantErr(t, err, "sudo hsctl apps move --to nas")
	w.allOn("nas", nas.state, w.home)

	w.pubFail = nil
	w.pub = nil
	w.clearLog()
	w.mustMove(relocate.MoveOptions{To: "nas"})
	if w.index("restic backup") >= 0 || w.index("restic restore") >= 0 {
		t.Errorf("finishing a move took a backup or restored something:\n%s", strings.Join(w.log(), "\n"))
	}
	if !slices.Contains(w.pub, "publish nextcloud nas") {
		t.Errorf("the name that was missing still is: %v", w.pub)
	}
	w.allOn("nas", nas.state, w.home)
}

// TestSourceGone: with their server lost, the apps come home as the newest snapshot has them —
// asked for by the server's name, since what was written there after that snapshot is given up.
// Should the machine ever answer again, the same command removes what is left on it.
func TestSourceGone(t *testing.T) {
	w := newWorld(t)
	w.svc.Publish = publisher{w}
	nas := w.machines[serverHost]
	w.mustMove(relocate.MoveOptions{To: "nas"})
	itest.WriteFile(t, volume(nas.state, layout.VaultwardenVolume), "db.sqlite3", "written on nas, in no backup")
	nas.off = true

	wantErr(t, w.svc.Move(relocate.MoveOptions{To: "homeserver"}), "--source-gone")
	lost := asks(t, w.svc.Move(relocate.MoveOptions{To: "homeserver", SourceGone: true}), "nas")
	if !strings.Contains(lost, "after that snapshot") {
		t.Errorf("what it gives up: %s", lost)
	}
	snaps := len(w.restic.snaps)
	w.pub = nil
	w.mustMove(relocate.MoveOptions{To: "homeserver", SourceGone: true, Confirm: "nas"})
	if w.index("restic backup on") >= 0 || len(w.restic.snaps) != snaps+1 {
		t.Error("a backup was taken on a server that couldn't be asked, or none of this server afterwards")
	}
	if got := itest.ReadFile(volume(w.home, layout.VaultwardenVolume, "db.sqlite3")); got != "vault db v1" {
		t.Errorf("at home: %q", got)
	}
	if len(w.state().Apps) != 0 {
		t.Errorf("recorded: %+v", w.state().Apps)
	}
	for _, app := range group {
		for _, c := range layout.AppContainers(app) {
			if !running(w.home, c) {
				t.Errorf("%s doesn't run at home", c)
			}
		}
		if !slices.Contains(w.pub, "unpublish "+app+" nas") {
			t.Errorf("the lost server kept its place for %s: %v", app, w.pub)
		}
	}
	if len(w.svc.Uses("nas")) != 0 {
		t.Errorf("the lost server still counts as in use: %v", w.svc.Uses("nas"))
	}

	// The machine comes back, the apps still running on it.
	nas.off = false
	w.mustMove(relocate.MoveOptions{To: "homeserver"})
	for _, app := range group {
		if left := nas.has(app); len(left) > 0 {
			t.Errorf("left on the server that came back: %v", left)
		}
	}
}

// TestMoveLeavesOtherPeoplesThingsAlone: what stands on a server under an app's name without
// hsctl's marker is never written over or removed.
func TestMoveLeavesOtherPeoplesThingsAlone(t *testing.T) {
	w := newWorld(t)
	nas := w.machines[serverHost]
	itest.WriteFile(t, volume(nas.state, "stirling_stirling-config"), "mine.yml", "someone else's")
	w.clearLog()
	wantErr(t, w.svc.Move(relocate.MoveOptions{To: "nas"}), "hsctl didn't put there")
	if slices.ContainsFunc(w.log(), func(l string) bool { return strings.Contains(l, "compose down") }) {
		t.Errorf("the apps were touched before the server was looked at:\n%s", strings.Join(w.log(), "\n"))
	}
	// And making things match the record doesn't remove it either.
	w.mustMove(relocate.MoveOptions{To: "homeserver"})
	if itest.ReadFile(volume(nas.state, "stirling_stirling-config", "mine.yml")) != "someone else's" {
		t.Error("a volume hsctl didn't make was removed")
	}
}

// TestSameMachineUnderTwoNames: a server registered a second time under another name holds the
// apps, not leftovers of them: nothing is removed there.
func TestSameMachineUnderTwoNames(t *testing.T) {
	w := newWorld(t)
	nas := w.machines[serverHost]
	w.mustMove(relocate.MoveOptions{To: "nas"})
	if err := w.svc.AddServer("nas2", "ops@"+serverHost, 22); err != nil {
		t.Fatal(err)
	}
	w.mustMove(relocate.MoveOptions{To: "nas"})
	w.allOn("nas", nas.state, w.home)
}

// TestAnAppSwitchedOffStaysBehind: an app that is switched off isn't moved, and can't be
// switched on here while the others are away.
func TestAnAppSwitchedOffStaysBehind(t *testing.T) {
	w := newWorld(t)
	nas := w.machines[serverHost]
	c := w.store.Loaded()
	c.SetDisabled("stirling", true)
	if err := w.store.Save(c); err != nil {
		t.Fatal(err)
	}
	w.homeDocker("stirling", "compose", "down")
	w.mustMove(relocate.MoveOptions{To: "nas"})
	if left := nas.has("stirling"); len(left) > 0 {
		t.Errorf("an app that is switched off was moved: %v", left)
	}
	if got := fmt.Sprint(w.svc.Group()); strings.Contains(got, "stirling") || strings.Contains(got, "pihole") {
		t.Errorf("the apps that move: %s", got)
	}
	err := w.stack().SetEnabled("stirling", true, &w.out)
	wantErr(t, err, "apart from them")
}

// jobEnv is the settings file of the backup job on a machine, "" when it has none.
func jobEnv(m *machine) string {
	b, _ := os.ReadFile(filepath.Join(m.root, relocate.Base, relocate.JobFolder, ".env"))
	return string(b)
}

// TestServerBacksItselfUp: while the apps run on a server, that server backs them up itself, with
// a key of its own for the repository this box uses. Coming home, the backup is the server's, and
// the job and the key go.
func TestServerBacksItselfUp(t *testing.T) {
	w := newWorld(t)
	nas := w.machines[serverHost]
	w.mustMove(relocate.MoveOptions{To: "nas"})

	env := jobEnv(nas)
	for _, want := range []string{"RESTIC_REPOSITORY='" + s3Repo + "'", "AWS_SECRET_ACCESS_KEY='secret'", "BACKUP_HOST='nas'",
		"BACKUP_APPS='vaultwarden nextcloud stirling it-tools imagetools'", "RESTIC_PASSWORD='", "--keep-daily 7", "--group-by tags"} {
		if !strings.Contains(env, want) {
			t.Errorf("the job's settings lack %q:\n%s", want, env)
		}
	}
	if strings.Contains(env, "pw-123456789") {
		t.Error("the server was given this server's own password for the repository")
	}
	if strings.Contains(env, "pihole") {
		t.Errorf("Pi-hole, which stays home, is in the server's backup:\n%s", env)
	}
	if !running(nas.state, relocate.JobContainer) {
		t.Error("the backup job doesn't run on the server")
	}
	if got := w.restic.keyHosts(); !slices.Equal(got, []string{"nas"}) {
		t.Errorf("keys for the repository: %v", got)
	}
	// It was put there, and shown to reach the repository, before anything was stopped.
	if i, j := w.index(serverHost+"/-: exec homeserver-backup sh /job/backup.sh check"), w.index("home/vaultwarden: compose down"); i < 0 || i > j {
		t.Errorf("the server's access to the backups wasn't tried first:\n%s", strings.Join(w.log(), "\n"))
	}

	// This box's own backup leaves the apps out, and has nothing to say on the day of the move.
	w.clearLog()
	if err := w.backup.Run(); err != nil {
		t.Fatalf("this server's backup: %v\n%s", err, w.out.String())
	}
	if _, err := os.Stat(filepath.Join(w.restic.snaps[len(w.restic.snaps)-1].dir, "var", "lib", "docker", "volumes", layout.VaultwardenVolume)); err == nil {
		t.Error("the copy an away app left here went into this server's snapshot")
	}
	// Later, with the server's backups not arriving, it says so.
	w.backup.AwaySince = func() time.Time { return time.Now().Add(-72 * time.Hour) }
	var partial *backup.ProblemsError
	if err := w.backup.Run(); !errors.As(err, &partial) || !strings.Contains(err.Error(), "no backup that server took") {
		t.Errorf("a backup with none of the server's in the repository = %v", err)
	}

	// Home again: the server takes the backup, of the data as it is there.
	itest.WriteFile(t, volume(nas.state, layout.VaultwardenVolume), "db.sqlite3", "written on nas")
	itest.WriteFile(t, volume(nas.state, "nextcloud_nc-data", "admin", "files"), "note.txt", "note from nas")
	w.clearLog()
	before := w.restic.backups
	w.mustMove(relocate.MoveOptions{To: "homeserver"})
	if w.index("restic backup on "+serverHost) < 0 || w.index("restic backup") != w.index("restic backup on "+serverHost) || w.restic.backups != before+2 {
		t.Errorf("the backup before the move home wasn't the server's own, with one of this server after it:\n%s", strings.Join(w.log(), "\n"))
	}
	// Afterwards this server's latest snapshot holds the apps again.
	if own := w.restic.snaps[len(w.restic.snaps)-1]; slices.Contains(own.Tags, backup.AppsTag) ||
		itest.ReadFile(filepath.Join(own.dir, "var", "lib", "docker", "volumes", "nextcloud_nc-data", "_data", "admin", "files", "note.txt")) != "note from nas" {
		t.Errorf("this server's snapshot after the move home: %+v", own)
	}
	last := w.restic.snaps[len(w.restic.snaps)-2]
	if !slices.Contains(last.Tags, backup.AppsTag) || last.Host != "nas" || w.state().Apps["vaultwarden"].Snapshot != "" {
		t.Errorf("the snapshot the apps came home with: %+v, recorded %+v", last, w.state().Apps)
	}
	if got := itest.ReadFile(volume(w.home, layout.VaultwardenVolume, "db.sqlite3")) + "|" +
		itest.ReadFile(volume(w.home, "nextcloud_nc-data", "admin", "files", "note.txt")); got != "written on nas|note from nas" {
		t.Errorf("at home: %s", got)
	}
	if !strings.Contains(itest.ReadFile(filepath.Join(w.home, "imported")), "notes_on_server") {
		t.Error("Nextcloud's database didn't come home as the server dumped it")
	}
	w.allOn("homeserver", w.home, nas.state)
	if jobEnv(nas) != "" || running(nas.state, relocate.JobContainer) {
		t.Error("the backup job, with its key, was left on the server the apps left")
	}
	if got := w.restic.keyHosts(); len(got) != 0 {
		t.Errorf("the server kept a key for the repository: %v", got)
	}
}

// TestMoveNeedsSharedBackups: the apps don't go to a server while the backups are somewhere only
// this box reaches, or somewhere the server can't open. Nothing is touched for it.
func TestMoveNeedsSharedBackups(t *testing.T) {
	w := newWorld(t)
	nas := w.machines[serverHost]
	untouched := func(why string) {
		t.Helper()
		for _, l := range w.log() {
			if strings.HasPrefix(l, "home/") && (strings.Contains(l, "compose down") || strings.Contains(l, "compose stop")) || strings.Contains(l, "restic backup") {
				t.Errorf("%s, and yet: %s", why, l)
			}
		}
		w.allOn("homeserver", w.home, nas.state)
		if jobEnv(nas) != "" || len(w.restic.keyHosts()) != 0 {
			t.Errorf("%s, and the server kept a backup job or a key: %v", why, w.restic.keyHosts())
		}
	}

	itest.WriteFile(t, w.repo.Root, paths.BackupConf, "RESTIC_REPO=/mnt/backup/restic\n")
	w.clearLog()
	wantErr(t, w.svc.Move(relocate.MoveOptions{To: "nas"}), "S3 storage")
	untouched("backups on a disk of this server")

	itest.WriteFile(t, w.repo.Root, paths.BackupConf, "RESTIC_REPO="+s3Repo+"\n")
	nas.noRepo = true
	w.clearLog()
	wantErr(t, w.svc.Move(relocate.MoveOptions{To: "nas"}), "nas can't open the backup repository")
	untouched("storage the server can't reach")

	nas.noRepo = false
	w.mustMove(relocate.MoveOptions{To: "nas"})
	w.allOn("nas", nas.state, w.home)
}

// TestSourceGoneTakesTheServersBackup: apps whose server is lost come back as that server's last
// backup has them, not as this box's snapshot of a later night, which leaves them out — and the
// lost server's key for the repository is taken away.
func TestSourceGoneTakesTheServersBackup(t *testing.T) {
	w := newWorld(t)
	nas := w.machines[serverHost]
	w.mustMove(relocate.MoveOptions{To: "nas"})
	itest.WriteFile(t, volume(nas.state, layout.VaultwardenVolume), "db.sqlite3", "in the server's backup")
	if err := nas.Docker("", nil, io.Discard, io.Discard, "exec", relocate.JobContainer, "sh", "/job/backup.sh", "once"); err != nil {
		t.Fatal(err)
	}
	itest.WriteFile(t, volume(nas.state, layout.VaultwardenVolume), "db.sqlite3", "written after it")
	if err := w.backup.Run(); err != nil {
		t.Fatalf("this server's backup: %v\n%s", err, w.out.String())
	}
	nas.off = true

	w.mustMove(relocate.MoveOptions{To: "homeserver", SourceGone: true, Confirm: "nas"})
	if got := itest.ReadFile(volume(w.home, layout.VaultwardenVolume, "db.sqlite3")); got != "in the server's backup" {
		t.Errorf("at home: %q", got)
	}
	if got := w.restic.keyHosts(); len(got) != 0 {
		t.Errorf("the lost server kept its key for the repository: %v", got)
	}
}

// TestAnotherHomeserversAppsAreLeftAlone: what the hsctl of another homeserver put on a machine
// both know is never taken for a leftover of this one's and deleted.
func TestAnotherHomeserversAppsAreLeftAlone(t *testing.T) {
	w := newWorld(t)
	nas := w.machines[serverHost]
	w.mustMove(relocate.MoveOptions{To: "nas"})
	w.mustMove(relocate.MoveOptions{To: "homeserver"})
	theirs := filepath.Join(nas.root, relocate.Base, "vaultwarden")
	itest.WriteFile(t, theirs, relocate.Marker, "hsctl put this folder here\nowner: someone-else\n")
	itest.WriteFile(t, theirs, "docker-compose.yml", "services: {}\n")

	w.mustMove(relocate.MoveOptions{To: "homeserver"})
	if _, err := os.Stat(filepath.Join(theirs, "docker-compose.yml")); err != nil {
		t.Errorf("another homeserver's vaultwarden on nas was removed: %v", err)
	}
	wantErr(t, w.svc.Move(relocate.MoveOptions{To: "nas"}), "another homeserver")
}

// TestPreviewRecordIsRefused: a record the preview's per-app moves wrote, with an old copy kept
// somewhere, is not moved on: this version would take that copy for a leftover.
func TestPreviewRecordIsRefused(t *testing.T) {
	w := newWorld(t)
	w.writeState(map[string]any{"apps": map[string]any{"nextcloud": map[string]any{"on": "homeserver", "previous": "nas", "unsaved": true}}})
	wantErr(t, w.svc.Move(relocate.MoveOptions{To: "homeserver"}), "preview")
}
