//go:build integration

package relocate_test

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Rishikesh01/homeserver/hsctl/internal/itest"
	"github.com/Rishikesh01/homeserver/hsctl/internal/layout"
	"github.com/Rishikesh01/homeserver/hsctl/internal/paths"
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

// TestQuiesceThenBackup: a move that takes its own snapshot stops the app where it runs before
// the backup, so nothing is written to it that the snapshot misses. Nextcloud's database stays up
// just long enough to be dumped, with everything that writes to it stopped.
func TestQuiesceThenBackup(t *testing.T) {
	w := newWorld(t)
	w.mustMove(move("", "nas"))
	if err := w.inOrder("home/vaultwarden: compose down", "home/-: stop nextcloud-app", "home/-: stop nextcloud-redis",
		"home/-: exec nextcloud-db pg_dump", "restic backup", "restic restore", serverHost+"/vaultwarden: compose up",
		serverHost+"/nextcloud: compose up", "home/nextcloud: compose down"); err != nil {
		t.Error(err)
	}
	// Stopped, its database is in the volume: no staged copy that could be older.
	if strings.Contains(w.out.String(), "staged the SQLite fileset") || w.staged("vaultwarden/db.sqlite3") != "" {
		t.Error("Vaultwarden's database was staged though the app was stopped for the backup")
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

// TestMoveNeedsNextcloudsDump: Nextcloud's database runs while the move's backup copies it, to be
// dumped. With no dump, what's left is a copy of a running database's files: that isn't moved.
func TestMoveNeedsNextcloudsDump(t *testing.T) {
	w := newWorld(t)
	w.failOn("home/-: exec nextcloud-db pg_dump")
	err := w.svc.Move(move("nextcloud", "nas"))
	wantErr(t, err, "the backup before the move failed")
	wantErr(t, err, "nextcloud db dump failed")
	wantErr(t, err, "Nothing was moved: the apps run where they did before")
	if _, away := w.state().Apps["nextcloud"]; away {
		t.Error("nextcloud was recorded as moved")
	}
}
