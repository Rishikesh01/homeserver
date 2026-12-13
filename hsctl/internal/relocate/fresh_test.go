//go:build integration

package relocate_test

import (
	"archive/tar"
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Rishikesh01/homeserver/hsctl/internal/backup"
	"github.com/Rishikesh01/homeserver/hsctl/internal/infra"
	"github.com/Rishikesh01/homeserver/hsctl/internal/itest"
	"github.com/Rishikesh01/homeserver/hsctl/internal/layout"
	"github.com/Rishikesh01/homeserver/hsctl/internal/paths"
	"github.com/Rishikesh01/homeserver/hsctl/internal/relocate"
)

// An app's data while it lives on another server: no window in which writes are lost on the way
// there, backups that keep holding it, and the way home with what it has today.

// inOrder checks that the log has a line starting with each prefix, one after the other.
func (w *world) inOrder(prefixes ...string) error {
	log := w.log()
	at := 0
	for _, p := range prefixes {
		i := slices.IndexFunc(log[at:], func(l string) bool { return strings.HasPrefix(l, p) })
		if i < 0 {
			return fmt.Errorf("%q is missing or out of order in:\n%s", p, strings.Join(log, "\n"))
		}
		at += i + 1
	}
	return nil
}

// snapFile is a file of this box's volumes as the newest snapshot holds it.
func (w *world) snapFile(vol string, elem ...string) string {
	snap := w.restic.snaps[len(w.restic.snaps)-1]
	return itest.ReadFile(filepath.Join(append([]string{snap.dir, "var/lib/docker/volumes", vol, "_data"}, elem...)...))
}

// staged is a file of the backup's staging folder as the newest snapshot holds it.
func (w *world) staged(name string) string {
	snap := w.restic.snaps[len(w.restic.snaps)-1]
	return itest.ReadFile(filepath.Join(snap.dir, w.repo.Path(paths.Staging, name)))
}

const fetchFrom = serverHost + "/-: run --rm --network none -v "

// TestQuiesceThenBackup: a move that takes its own snapshot stops the app where it runs before
// the backup, so nothing is written to it that the snapshot misses. Nextcloud's database stays up
// just long enough to be dumped, with everything that writes to it stopped.
func TestQuiesceThenBackup(t *testing.T) {
	w := newWorld(t)
	w.mustMove(move("vaultwarden", "nas"))
	if err := w.inOrder("home/vaultwarden: compose down", "restic backup", "restic restore", serverHost+"/vaultwarden: compose up"); err != nil {
		t.Error(err)
	}
	// Stopped, its database is in the volume: no staged copy that could be older.
	if strings.Contains(w.out.String(), "staged the SQLite fileset") || w.staged("vaultwarden/db.sqlite3") != "" {
		t.Error("Vaultwarden's database was staged though the app was stopped for the backup")
	}

	w.clearLog()
	w.mustMove(move("nextcloud", "nas"))
	if err := w.inOrder("home/-: stop nextcloud-app", "home/-: stop nextcloud-redis", "home/-: exec nextcloud-db pg_dump", "restic backup",
		serverHost+"/nextcloud: compose up", "home/nextcloud: compose down"); err != nil {
		t.Error(err)
	}
	if i := w.index("home/-: stop nextcloud-db"); i >= 0 {
		t.Error("the database was stopped before it could be dumped")
	}
	for _, c := range layout.AppContainers("nextcloud") {
		if running(w.home, c) {
			t.Errorf("%s still runs at home after the move", c)
		}
	}
}

// TestBackupFetchesFromTheServer: the nightly backup brings an away app's data home into the
// volumes it has here, with the care it takes at home — Vaultwarden stopped there for the moment
// its database is copied, Nextcloud's database dumped there — so the snapshot looks as if the app
// ran here. A server that can't be reached doesn't fail the rest: the app is reported as NOT
// freshly backed up, its last good data stays in the snapshot, and nothing is pruned. And what the
// last good backup holds is what the app comes home with when its server is gone.
func TestBackupFetchesFromTheServer(t *testing.T) {
	w := newWorld(t)
	nas := w.machines[serverHost]
	w.mustMove(move("vaultwarden", "nas"))
	w.mustMove(move("nextcloud", "nas"))

	// Life goes on over there.
	vw := volume(nas.state, layout.VaultwardenVolume)
	itest.WriteFile(t, vw, "db.sqlite3", "vault db v2 on nas")
	itest.WriteFile(t, vw, "db.sqlite3-wal", "wal v2")
	itest.WriteFile(t, vw, "attachments/b.txt", "attachment added on nas")
	if err := os.Chmod(filepath.Join(vw, "attachments", "b.txt"), 0640); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("b.txt", filepath.Join(vw, "attachments", "link")); err != nil {
		t.Fatal(err)
	}
	itest.WriteFile(t, volume(nas.state, "nextcloud_nc-data"), "admin/files/note.txt", "note v2 on nas")
	itest.WriteFile(t, nas.state, "pgdump", "CREATE TABLE notes_v2_on_nas();"+pgFooter)
	// What the copy at home has that the app no longer does must not survive the fetch.
	itest.WriteFile(t, volume(w.home, layout.VaultwardenVolume), "attachments/deleted-on-nas.txt", "gone")
	w.clearLog()
	w.out.Reset()

	if err := w.backup.Run(); err != nil {
		t.Fatalf("backup: %v\n%s", err, w.out.String())
	}
	home := func(elem ...string) string { return itest.ReadFile(volume(w.home, layout.VaultwardenVolume, elem...)) }
	for name, got := range map[string]string{
		"the database in the snapshot":       w.snapFile(layout.VaultwardenVolume, "db.sqlite3"),
		"the database in the volume at home": home("db.sqlite3"),
	} {
		if got != "vault db v2 on nas" {
			t.Errorf("%s: %q", name, got)
		}
	}
	if w.snapFile(layout.VaultwardenVolume, "db.sqlite3-wal") != "wal v2" || w.snapFile(layout.VaultwardenVolume, "attachments", "b.txt") != "attachment added on nas" ||
		w.snapFile("nextcloud_nc-data", "admin", "files", "note.txt") != "note v2 on nas" {
		t.Error("the snapshot doesn't hold the apps' files as they are on the server")
	}
	if home("attachments", "deleted-on-nas.txt") != "" {
		t.Error("a file the app no longer has stayed in the copy at home")
	}
	if fi, err := os.Stat(volume(w.home, layout.VaultwardenVolume, "attachments", "b.txt")); err != nil || fi.Mode().Perm() != 0640 {
		t.Errorf("a file's mode didn't come along: %v %v", fi, err)
	}
	if target, err := os.Readlink(volume(w.home, layout.VaultwardenVolume, "attachments", "link")); err != nil || target != "b.txt" {
		t.Errorf("a symlink didn't come along: %q %v", target, err)
	}
	// The same layout as a backup of an app at home: Nextcloud's dump staged, Vaultwarden's
	// database not (it was at rest when it was copied, inside the volume).
	if got := w.staged(backup.NextcloudDumpFile); !strings.Contains(got, "notes_v2_on_nas") {
		t.Errorf("the staged dump in the snapshot isn't the server's: %q", got)
	}
	if w.staged("vaultwarden/db.sqlite3") != "" {
		t.Error("a staged copy of Vaultwarden's database is in the snapshot beside the fetched one")
	}
	// Each app's database first, then its files, as at home: a file written while they're copied
	// is then at worst one the database doesn't list yet, never one it lists and the snapshot lacks.
	if err := w.inOrder(serverHost+"/-: stop vaultwarden", fetchFrom+layout.VaultwardenVolume+":/data:ro", serverHost+"/-: start vaultwarden",
		fetchFrom+layout.VaultwardenVolume+":/data:ro", serverHost+"/-: exec nextcloud-db pg_dump", fetchFrom+"nextcloud_",
		"restic backup", "restic forget"); err != nil {
		t.Error(err)
	}
	// The copy at home is data only: nothing of an app that is away is started here, Nextcloud's
	// Postgres included (the next fetch empties its volume).
	for _, c := range []string{"vaultwarden", "nextcloud-app", "nextcloud-db"} {
		if running(w.home, c) {
			t.Errorf("the backup left %s running at home, where the app no longer runs", c)
		}
	}
	for _, c := range []string{"vaultwarden", "nextcloud-app", "nextcloud-db"} {
		if !running(nas.state, c) {
			t.Errorf("%s isn't running on the server after the backup", c)
		}
	}
	if slices.ContainsFunc(w.log(), func(l string) bool {
		return strings.HasPrefix(l, serverHost) && (strings.Contains(l, "stop nextcloud") || strings.Contains(l, "compose down"))
	}) {
		t.Error("the backup stopped more on the server than Vaultwarden for its database")
	}
	// The record of where the apps run is in the snapshot: a box rebuilt from it must not take
	// them for apps that run here.
	if got := itest.ReadFile(filepath.Join(w.restic.snaps[len(w.restic.snaps)-1].dir, relocate.StatePath(w.repo))); !strings.Contains(got, `"nas"`) {
		t.Errorf("the snapshot's record of where the apps run: %q", got)
	}
	if _, err := os.Stat(w.repo.Path("backups", "pull")); err == nil {
		t.Error("the fetched copy of the apps' data was left beside the backups")
	}

	// The server drops off the network. The other apps are still backed up; these two are named.
	nas.off = true
	itest.WriteFile(t, volume(w.home, "stirling_stirling-config"), "settings.yml", "settings v3")
	snaps := len(w.restic.snaps)
	w.clearLog()
	err := w.backup.Run()
	var partial *backup.ProblemsError
	if !errors.As(err, &partial) || !slices.Equal(partial.Stale, []string{"vaultwarden", "nextcloud"}) {
		t.Fatalf("backup with the server off = %v, want it to name both apps as stale", err)
	}
	for _, want := range []string{"vaultwarden (on nas) is NOT freshly backed up", "nextcloud (on nas) is NOT freshly backed up",
		"can't log in to nas", "old snapshots were NOT pruned", "--source-gone --latest"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the backup's error lacks %q:\n%v", want, err)
		}
	}
	if len(w.restic.snaps) != snaps+1 || w.snapFile("stirling_stirling-config", "settings.yml") != "settings v3" {
		t.Error("the rest of the stack wasn't backed up")
	}
	if w.snapFile(layout.VaultwardenVolume, "db.sqlite3") != "vault db v2 on nas" || !strings.Contains(w.staged(backup.NextcloudDumpFile), "notes_v2_on_nas") {
		t.Error("the snapshot lost the apps' last good data")
	}
	if w.index("restic forget") >= 0 {
		t.Error("old snapshots were pruned though an app couldn't be backed up")
	}

	// The server never comes back: the app returns as the last backup that reached it has it.
	w.mustMove(relocate.MoveOptions{App: "vaultwarden", To: "homeserver", SourceGone: true, Latest: true})
	if home("db.sqlite3") != "vault db v2 on nas" || !running(w.home, "vaultwarden") {
		t.Errorf("at home after the server was lost: %q", home("db.sqlite3"))
	}
	if _, away := w.state().Apps["vaultwarden"]; away {
		t.Errorf("recorded %+v", w.state().Apps["vaultwarden"])
	}
	// From then on it's backed up here again, and the snapshots are pruned unless the other app is stale.
	err = w.backup.Run()
	if !errors.As(err, &partial) || !slices.Equal(partial.Stale, []string{"nextcloud"}) {
		t.Errorf("the next backup = %v, want only nextcloud stale", err)
	}
}

// TestBackupWithABrokenCopy: when an away app's data arrived but replacing its volumes here broke
// off, they are part old, part new. That is no "last good copy": the app is left out of the
// snapshot — also on a later night when its server can't be reached — while every other app is
// backed up and can be moved, and nothing is pruned. The next fetch that goes through heals it.
func TestBackupWithABrokenCopy(t *testing.T) {
	w := newWorld(t)
	w.mustMove(move("nextcloud", "nas"))
	nas := w.machines[serverHost]
	itest.WriteFile(t, nas.state, "pgdump", "CREATE TABLE notes();"+pgFooter)
	stale := func(err error) {
		t.Helper()
		var partial *backup.ProblemsError
		if !errors.As(err, &partial) || !slices.Equal(partial.Stale, []string{"nextcloud"}) {
			t.Fatalf("backup = %v, want a snapshot with nextcloud named as not freshly in it", err)
		}
		wantErr(t, err, "nextcloud (on nas) is NOT in this snapshot")
		if w.snapFile("nextcloud_nc-data", "admin", "files", "note.txt") != "" {
			t.Error("the incomplete copy of nextcloud's files is in the snapshot")
		}
		if w.snapFile("stirling_stirling-config", "settings.yml") == "" {
			t.Error("the other apps aren't in the snapshot")
		}
		if w.index("restic forget") >= 0 {
			t.Error("old snapshots were pruned though an app isn't in the new one")
		}
	}
	snaps := len(w.restic.snaps)
	w.clearLog()
	w.failOn("home/-: volume create nextcloud_nc-data")
	stale(w.backup.Run())
	if len(w.restic.snaps) != snaps+1 {
		t.Fatalf("%d snapshots, want one more", len(w.restic.snaps))
	}
	// The next night the server is off: the copy here is still the broken one, and still left out.
	w.failOn("nothing at all")
	nas.off = true
	w.clearLog()
	stale(w.backup.Run())
	// Coming home out of the newest snapshot would be coming home with nothing: refused, and the
	// copy stays marked incomplete.
	err := w.svc.Move(relocate.MoveOptions{App: "nextcloud", To: "homeserver", SourceGone: true, Latest: true})
	wantErr(t, err, "doesn't hold nextcloud's volume")
	wantErr(t, err, "pick an older one with --snapshot")
	if _, serr := os.Stat(backup.IncompleteMark(w.repo, "nextcloud")); serr != nil {
		t.Errorf("the copy is no longer marked incomplete: %v", serr)
	}
	// Another app's move isn't held up by it.
	nas.off = false
	w.failOn("home/-: volume create nextcloud_nc-data")
	w.mustMove(move("stirling", "nas"))
	// With nothing in the way the copy is filled again, and the snapshot is whole.
	w.failOn("nothing at all")
	if err := w.backup.Run(); err != nil {
		t.Fatalf("the backup after that: %v", err)
	}
	if w.snapFile("nextcloud_nc-data", "admin", "files", "note.txt") == "" {
		t.Error("nextcloud's files aren't in the snapshot after a fetch that went through")
	}
}

// TestBackupSaysVaultwardenStayedDown: the backup stops Vaultwarden on its server for a moment. If
// it can't be started there again, the data is still saved — and the backup ends with a problem,
// so that the password manager isn't down unnoticed.
func TestBackupSaysVaultwardenStayedDown(t *testing.T) {
	w := newWorld(t)
	w.mustMove(move("vaultwarden", "nas"))
	itest.WriteFile(t, volume(w.machines[serverHost].state, layout.VaultwardenVolume), "db.sqlite3", "vault db v2 on nas")
	w.failOn(serverHost + "/-: start vaultwarden")
	err := w.backup.Run()
	var partial *backup.ProblemsError
	if !errors.As(err, &partial) || len(partial.Stale) != 0 {
		t.Fatalf("backup = %v, want a saved snapshot with a problem and no stale app", err)
	}
	wantErr(t, err, "vaultwarden is DOWN on nas")
	if w.snapFile(layout.VaultwardenVolume, "db.sqlite3") != "vault db v2 on nas" {
		t.Error("the snapshot doesn't hold the data that was fetched")
	}
	// Also when the fetch itself then fails: the app is stale, and still said to be down.
	w = newWorld(t)
	w.mustMove(move("vaultwarden", "nas"))
	w.failOn(serverHost+"/-: start vaultwarden", "home/-: volume create "+layout.VaultwardenVolume)
	err = w.backup.Run()
	if !errors.As(err, &partial) || !slices.Equal(partial.Stale, []string{"vaultwarden"}) {
		t.Fatalf("backup = %v, want vaultwarden stale", err)
	}
	wantErr(t, err, "vaultwarden is DOWN on nas")
	wantErr(t, err, "vaultwarden (on nas) is NOT in this snapshot")
}

// TestMoveNeedsNextcloudsDump: Nextcloud's database runs while the move's backup copies it, to be
// dumped. With no dump, what's left is a copy of a running database's files: that isn't moved.
func TestMoveNeedsNextcloudsDump(t *testing.T) {
	w := newWorld(t)
	w.failOn("home/-: exec nextcloud-db pg_dump")
	err := w.svc.Move(move("nextcloud", "nas"))
	wantErr(t, err, "the backup before the move failed")
	wantErr(t, err, "nextcloud db dump failed")
	wantErr(t, err, "nextcloud is running on this server again")
	if _, away := w.state().Apps["nextcloud"]; away {
		t.Error("nextcloud was recorded as moved")
	}
}

// TestBackupWhenTheVolumesAreGoneThere: an away app whose volumes are no longer on its server
// isn't "an app that keeps no data" while this box has data of it: the copy here is not the app as
// it is today, and the backup says the app is stale.
func TestBackupWhenTheVolumesAreGoneThere(t *testing.T) {
	w := newWorld(t)
	w.mustMove(move("vaultwarden", "nas"))
	if err := os.RemoveAll(filepath.Dir(volume(w.machines[serverHost].state, layout.VaultwardenVolume))); err != nil {
		t.Fatal(err)
	}
	err := w.backup.Run()
	var partial *backup.ProblemsError
	if !errors.As(err, &partial) || !slices.Equal(partial.Stale, []string{"vaultwarden"}) {
		t.Fatalf("backup = %v, want vaultwarden stale", err)
	}
	wantErr(t, err, "no data volumes on nas any more")
}

// TestSnapshotMoveLeavesNoStagedDatabase: a move with an older snapshot backs the app up while it
// runs, which stages its database. Once the app has left, that staged copy is older than the
// database in the copy kept here, and a restore would lay it over it: it goes with the move.
func TestSnapshotMoveLeavesNoStagedDatabase(t *testing.T) {
	w := newWorld(t)
	if err := w.backup.Run(); err != nil {
		t.Fatal(err)
	}
	old := w.restic.snaps[0].ID
	w.mustMove(relocate.MoveOptions{App: "vaultwarden", To: "nas", Snapshot: old[:8]})
	if _, err := os.Stat(w.repo.Path(paths.Staging, "vaultwarden")); err == nil {
		t.Error("the database staged while vaultwarden still ran here was left in staging")
	}
	wantErr(t, w.svc.Move(relocate.MoveOptions{App: "stirling", To: "nas", Latest: true}), "--latest brings an app back")
}

// TestComeHomeFresh: an app comes home with the data it has on its server today — stopped there,
// fetched, backed up, restored from that snapshot — unless the operator names an older snapshot,
// and the server's copy is kept as the way back. With --source-gone a snapshot has to be chosen.
func TestComeHomeFresh(t *testing.T) {
	away := func(t *testing.T) (*world, *machine) {
		w := newWorld(t)
		w.svc.Publish = publisher{w}
		w.mustMove(move("vaultwarden", "nas"))
		nas := w.machines[serverHost]
		itest.WriteFile(t, volume(nas.state, layout.VaultwardenVolume), "db.sqlite3", "vault db changed on the server")
		w.clearLog()
		w.out.Reset()
		w.pub = nil
		return w, nas
	}
	atHome := func(w *world) string { return itest.ReadFile(volume(w.home, layout.VaultwardenVolume, "db.sqlite3")) }

	t.Run("as it is on the server", func(t *testing.T) {
		w, nas := away(t)
		w.mustMove(move("vaultwarden", "homeserver"))
		if atHome(w) != "vault db changed on the server" || !running(w.home, "vaultwarden") || running(nas.state, "vaultwarden") {
			t.Errorf("at home: %q", atHome(w))
		}
		if err := w.inOrder(serverHost+"/vaultwarden: compose down", fetchFrom+layout.VaultwardenVolume, "restic backup", "restic restore",
			"home/vaultwarden: compose up", "publish vaultwarden homeserver", "unpublish vaultwarden nas"); err != nil {
			t.Error(err)
		}
		if strings.Contains(w.out.String(), "NOT part of this move") || !strings.Contains(w.out.String(), "stopping vaultwarden on nas") {
			t.Errorf("output:\n%s", w.out.String())
		}
		a := w.state().Apps["vaultwarden"]
		if a.On != "homeserver" || a.Previous != "nas" || a.Snapshot != w.restic.snaps[len(w.restic.snaps)-1].ID {
			t.Errorf("recorded %+v", a)
		}
		if itest.ReadFile(volume(nas.state, layout.VaultwardenVolume, "db.sqlite3")) != "vault db changed on the server" {
			t.Error("the copy kept on the server lost its data")
		}
	})

	t.Run("as an older snapshot has it", func(t *testing.T) {
		w, nas := away(t)
		w.mustMove(relocate.MoveOptions{App: "vaultwarden", To: "homeserver", Snapshot: w.restic.snaps[0].ID[:8]})
		if atHome(w) != "vault db v1" {
			t.Errorf("at home: %q", atHome(w))
		}
		if w.index(fetchFrom) >= 0 || w.index("restic backup") >= 0 {
			t.Error("data was fetched or backed up for a move that restores an older snapshot")
		}
		// The app wasn't stopped for a snapshot: it ran on the server until it answered at home.
		if err := w.inOrder("home/vaultwarden: compose up", serverHost+"/vaultwarden: compose down"); err != nil {
			t.Error(err)
		}
		if !strings.Contains(w.out.String(), "anything that changed on nas since then is NOT part of this move") {
			t.Errorf("the warning is missing:\n%s", w.out.String())
		}
		if itest.ReadFile(volume(nas.state, layout.VaultwardenVolume, "db.sqlite3")) != "vault db changed on the server" {
			t.Error("what changed on the server isn't kept in the copy there")
		}
	})

	t.Run("source-gone needs a snapshot named", func(t *testing.T) {
		w, nas := away(t)
		before := itest.ReadFile(relocate.StatePath(w.repo))
		err := w.svc.Move(relocate.MoveOptions{App: "vaultwarden", To: "homeserver", SourceGone: true})
		wantErr(t, err, "with --source-gone nothing can be fetched from nas")
		wantErr(t, err, "--snapshot <id> (hsctl backup list), or --latest")
		if len(w.log()) > 1 || itest.ReadFile(relocate.StatePath(w.repo)) != before || !running(nas.state, "vaultwarden") {
			t.Errorf("the refusal did something:\n%s", strings.Join(w.log(), "\n"))
		}
	})

	for _, tc := range []struct {
		name    string
		fail    func(w *world)
		wantErr string
		// mirror is what the volume at home holds afterwards.
		mirror string
	}{
		{"its data can't be fetched", func(w *world) { w.failOn(fetchFrom) }, "vaultwarden (on nas) is NOT freshly backed up", "vault db v1"},
		{"the backup fails", func(w *world) { w.restic.failBackup = errors.New("disk full") }, "the backup before the move failed", "vault db changed on the server"},
		{"it doesn't start at home", func(w *world) { w.failOn("home/vaultwarden: compose up") }, "the daemon refused", ""},
		{"its name can't be pointed home", func(w *world) {
			w.pubFail = map[string]error{"publish vaultwarden homeserver": errors.New("NetBird's API is down")}
		}, "NetBird's API is down", ""},
	} {
		t.Run("failing: "+tc.name, func(t *testing.T) {
			w, nas := away(t)
			tc.fail(w)
			err := w.svc.Move(move("vaultwarden", "homeserver"))
			wantErr(t, err, tc.wantErr)
			wantErr(t, err, "vaultwarden is running on nas again, as before")
			if !running(nas.state, "vaultwarden") || itest.ReadFile(volume(nas.state, layout.VaultwardenVolume, "db.sqlite3")) != "vault db changed on the server" {
				t.Error("the app isn't running on the server with its data")
			}
			if running(w.home, "vaultwarden") {
				t.Error("a second copy runs at home")
			}
			if a := w.state().Apps["vaultwarden"]; a.On != "nas" {
				t.Errorf("recorded %+v", a)
			}
			if atHome(w) != tc.mirror {
				t.Errorf("the copy at home: %q, want %q", atHome(w), tc.mirror)
			}
			if tc.name == "its name can't be pointed home" {
				if got := strings.Join(w.pub, ", "); got != "publish vaultwarden homeserver, publish vaultwarden nas, unpublish vaultwarden homeserver" {
					t.Errorf("the name wasn't pointed back at the server: %s", got)
				}
			}
		})
	}
}

// TestMovePastAnotherAppsServer: the backup a move starts with may have problems that aren't this
// move's — another app's server is off. The move goes on with the snapshot, which has this app.
func TestMovePastAnotherAppsServer(t *testing.T) {
	w := newWorld(t)
	if err := w.svc.AddServer("box2", "ops@"+otherHost, 22); err != nil {
		t.Fatal(err)
	}
	w.mustMove(move("stirling", "box2"))
	w.machines[otherHost].off = true
	w.mustMove(move("vaultwarden", "nas"))
	if !running(w.machines[serverHost].state, "vaultwarden") {
		t.Error("vaultwarden didn't move")
	}
	if !strings.Contains(w.out.String(), "stirling (on box2) is NOT freshly backed up") || !strings.Contains(w.out.String(), "are not this move's") {
		t.Errorf("the other app's problem wasn't said:\n%s", w.out.String())
	}
}

// TestRemoveOldUnreachable: an old copy on a server that is gone can be dropped from the records
// — after the app's name is typed, only when the server really can't be reached, and without
// pretending anything was deleted there.
func TestRemoveOldUnreachable(t *testing.T) {
	w := newWorld(t)
	s := w.svc
	nas := w.machines[serverHost]
	w.mustMove(move("vaultwarden", "nas"))

	// The copy at home, with the app away: --unreachable isn't for it, and deleting it is said to
	// be undone by the next backup's fetch.
	wantErr(t, s.RemoveOld("vaultwarden", "vaultwarden", true), "this one is on this server")
	var ce *infra.ConfirmError
	if err := s.RemoveOld("vaultwarden", "", false); !errors.As(err, &ce) || !slices.ContainsFunc(ce.Losses, func(l string) bool {
		return strings.Contains(l, "The next backup fetches vaultwarden's data from nas")
	}) {
		t.Errorf("deleting the copy at home doesn't say the backup brings it back: %v", err)
	}

	w.mustMove(move("vaultwarden", "homeserver"))
	nas.off = true
	err := s.RemoveOld("vaultwarden", "vaultwarden", false)
	wantErr(t, err, "can't log in to nas")
	wantErr(t, err, "hsctl apps remove-old vaultwarden --unreachable")
	if w.state().Apps["vaultwarden"].Previous != "nas" {
		t.Fatal("the record was dropped without --unreachable")
	}
	if err := s.RemoveOld("vaultwarden", "", true); !errors.As(err, &ce) || ce.Want != "vaultwarden" || !slices.ContainsFunc(ce.Losses, func(l string) bool {
		return strings.Contains(l, "nothing is deleted on that machine")
	}) {
		t.Fatalf("forgetting a copy must ask for the app's name and say what it means: %v", err)
	}
	wantErr(t, s.Busy(serverHost), "the old copy of vaultwarden is kept there")

	w.out.Reset()
	if err := s.RemoveOld("vaultwarden", "vaultwarden", true); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(w.out.String(), "forgotten, not deleted") || strings.Contains(w.out.String(), "Deleted.") {
		t.Errorf("output:\n%s", w.out.String())
	}
	if len(w.state().Apps) != 0 || s.Busy(serverHost) != nil {
		t.Errorf("recorded %+v", w.state().Apps)
	}
	if itest.ReadFile(volume(nas.state, layout.VaultwardenVolume, "db.sqlite3")) == "" {
		t.Error("something was deleted on a machine nobody reached")
	}
	if err := s.RemoveServer("nas"); err != nil {
		t.Errorf("the dead server can't be forgotten: %v", err)
	}

	// A server that does answer has its copy deleted, flag or no flag.
	w = newWorld(t)
	nas = w.machines[serverHost]
	w.mustMove(move("stirling", "nas"))
	w.mustMove(move("stirling", "homeserver"))
	if err := w.svc.RemoveOld("stirling", "stirling", true); err != nil {
		t.Fatal(err)
	}
	if found := nas.has("stirling"); len(found) > 0 || !strings.Contains(w.out.String(), "Deleted.") {
		t.Errorf("left on a server that was reachable: %v", found)
	}
}

// TestElsewhere: what an uninstall is told of the apps on other servers — what stays there, and
// what of theirs on this box goes with the app data.
func TestElsewhere(t *testing.T) {
	w := newWorld(t)
	if there, here := w.svc.Elsewhere(); len(there)+len(here) != 0 {
		t.Fatalf("nothing was moved, yet: %v %v", there, here)
	}
	w.mustMove(move("vaultwarden", "nas"))
	there, here := w.svc.Elsewhere()
	if len(there) != 1 || there[0] != "vaultwarden runs on nas" || len(here) != 1 || !strings.Contains(here[0], "the copy of vaultwarden's data kept on this server") {
		t.Errorf("away: there %v, here %v", there, here)
	}
	w.mustMove(move("vaultwarden", "homeserver"))
	there, here = w.svc.Elsewhere()
	if len(there) != 1 || there[0] != "the old copy of vaultwarden is kept on nas" || len(here) != 0 {
		t.Errorf("home again: there %v, here %v", there, here)
	}
	// An app that left as an older snapshot has it: its old copy here holds what no backup does,
	// and an uninstall that deletes the data is told so by name.
	w = newWorld(t)
	itest.WriteFile(t, w.repo.Root, paths.AppsState,
		`{"servers":{"nas":{"host":"nas.example","user":"ops"}},"apps":{"nextcloud":{"on":"nas","previous":"homeserver","unsaved":true}}}`+"\n")
	there, here = w.svc.Elsewhere()
	if len(there) != 1 || there[0] != "nextcloud runs on nas" || len(here) != 1 ||
		!strings.Contains(here[0], "the old copy of nextcloud kept on this server, which holds data NO backup has") {
		t.Errorf("away, the copy here unsaved: there %v, here %v", there, here)
	}
}

// TestUntar: a volume that came from a server is unpacked inside its folder and nowhere else.
func TestUntar(t *testing.T) {
	archive := func(entries ...tar.Header) *bytes.Buffer {
		var b bytes.Buffer
		tw := tar.NewWriter(&b)
		for _, h := range entries {
			h := h
			if h.Typeflag == tar.TypeReg {
				h.Size = 4
			}
			if err := tw.WriteHeader(&h); err != nil {
				t.Fatal(err)
			}
			if h.Typeflag == tar.TypeReg {
				_, _ = tw.Write([]byte("data"))
			}
		}
		_ = tw.Close()
		return &b
	}
	me := os.Getuid()
	for _, tc := range []struct {
		name    string
		entries []tar.Header
		wantErr string
	}{
		{"a file above the volume", []tar.Header{{Name: "../evil", Typeflag: tar.TypeReg, Mode: 0644, Uid: me, Gid: os.Getgid()}}, "outside the volume"},
		{"a hard link to a file outside it", []tar.Header{{Name: "link", Typeflag: tar.TypeLink, Linkname: "../../etc/passwd"}}, "outside the volume"},
		// A symlink the archive brought is never walked through: as root this would write anywhere.
		{"a file through a symlink that leaves the volume", []tar.Header{
			{Name: "./a", Typeflag: tar.TypeSymlink, Linkname: ".."},
			{Name: "./a/evil", Typeflag: tar.TypeReg, Mode: 0644, Uid: me, Gid: os.Getgid()},
		}, "outside the volume"},
		{"a folder through a symlink that leaves the volume", []tar.Header{
			{Name: "./a", Typeflag: tar.TypeSymlink, Linkname: "../"},
			{Name: "./a/evil/", Typeflag: tar.TypeDir, Mode: 0755, Uid: me, Gid: os.Getgid()},
		}, "outside the volume"},
		{"a hard link through a symlink that leaves the volume", []tar.Header{
			{Name: "./a", Typeflag: tar.TypeSymlink, Linkname: ".."},
			{Name: "./f", Typeflag: tar.TypeReg, Mode: 0644, Uid: me, Gid: os.Getgid()},
			{Name: "./a/evil", Typeflag: tar.TypeLink, Linkname: "./f"},
		}, "outside the volume"},
		// A file with a symlink's name replaces the symlink; it isn't written to where that points.
		{"a file over a symlink", []tar.Header{
			{Name: "./", Typeflag: tar.TypeDir, Mode: 0750, Uid: me, Gid: os.Getgid()},
			{Name: "./sub/", Typeflag: tar.TypeDir, Mode: 0700, Uid: me, Gid: os.Getgid()},
			{Name: "./sub/file", Typeflag: tar.TypeSymlink, Linkname: "../../evil"},
			{Name: "./sub/file", Typeflag: tar.TypeReg, Mode: 0640, Uid: me, Gid: os.Getgid()},
			{Name: "./sub/hard", Typeflag: tar.TypeLink, Linkname: "./sub/file"},
			{Name: "./sym", Typeflag: tar.TypeSymlink, Linkname: "sub/file"},
		}, ""},
		// Not an escape, and not called one: a name that was a folder with files and is a file now.
		{"a file where a folder with files was", []tar.Header{
			{Name: "./", Typeflag: tar.TypeDir, Mode: 0750, Uid: me, Gid: os.Getgid()},
			{Name: "./sub/", Typeflag: tar.TypeDir, Mode: 0700, Uid: me, Gid: os.Getgid()},
			{Name: "./sub/file/", Typeflag: tar.TypeDir, Mode: 0700, Uid: me, Gid: os.Getgid()},
			{Name: "./sub/file/inner", Typeflag: tar.TypeReg, Mode: 0600, Uid: me, Gid: os.Getgid()},
			{Name: "./sub/file", Typeflag: tar.TypeReg, Mode: 0640, Uid: me, Gid: os.Getgid()},
			{Name: "./sub/hard", Typeflag: tar.TypeLink, Linkname: "./sub/file"},
			{Name: "./sym", Typeflag: tar.TypeSymlink, Linkname: "sub/file"},
			{Name: "./tmp/", Typeflag: tar.TypeDir, Mode: 01777, Uid: me, Gid: os.Getgid()},
		}, ""},
		{"files, folders and links", []tar.Header{
			{Name: "./", Typeflag: tar.TypeDir, Mode: 0750, Uid: me, Gid: os.Getgid()},
			{Name: "./sub/", Typeflag: tar.TypeDir, Mode: 0700, Uid: me, Gid: os.Getgid()},
			{Name: "./sub/file", Typeflag: tar.TypeReg, Mode: 0640, Uid: me, Gid: os.Getgid()},
			{Name: "./sub/hard", Typeflag: tar.TypeLink, Linkname: "./sub/file"},
			{Name: "./sym", Typeflag: tar.TypeSymlink, Linkname: "sub/file"},
		}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parent := t.TempDir()
			dir := filepath.Join(parent, "vol")
			if err := os.Mkdir(dir, 0700); err != nil {
				t.Fatal(err)
			}
			err := relocate.Untar(archive(tc.entries...), dir)
			wantErr(t, err, tc.wantErr)
			if left, _ := os.ReadDir(parent); len(left) != 1 {
				t.Errorf("something was written outside the volume: %v", left)
			}
			if tc.wantErr != "" {
				return
			}
			if fi, _ := os.Stat(dir); fi.Mode().Perm() != 0750 {
				t.Errorf("the volume's own mode: %v", fi.Mode())
			}
			if fi, err := os.Stat(filepath.Join(dir, "sub", "file")); err != nil || fi.Mode().Perm() != 0640 || itest.ReadFile(filepath.Join(dir, "sub", "hard")) != "data" {
				t.Errorf("the file or its hard link: %v %v", fi, err)
			}
			// The sticky bit of a folder like /tmp comes along (a tar header keeps it as Unix's 01000).
			if fi, err := os.Stat(filepath.Join(dir, "tmp")); err == nil && (fi.Mode()&os.ModeSticky == 0 || fi.Mode().Perm() != 0777) {
				t.Errorf("a 1777 folder arrived as %v", fi.Mode())
			}
			if target, _ := os.Readlink(filepath.Join(dir, "sym")); target != "sub/file" {
				t.Errorf("the symlink leads to %q", target)
			}
		})
	}
}
