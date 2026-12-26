//go:build integration

package relocate_test

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Rishikesh01/homeserver/hsctl/internal/itest"
	"github.com/Rishikesh01/homeserver/hsctl/internal/layout"
	"github.com/Rishikesh01/homeserver/hsctl/internal/paths"
)

// TestNextcloudDumpFallback: when the dump can't be imported on the server, the move carries on
// with the database volume as the snapshot has it, as a restore at home does, and says so.
func TestNextcloudDumpFallback(t *testing.T) {
	w := newWorld(t)
	w.failOn(serverHost + "/-: exec -i nextcloud-db")
	w.mustMove(move("nextcloud", "nas"))
	m := w.machines[serverHost]
	if !strings.Contains(w.out.String(), "using the raw volume copy instead") {
		t.Errorf("the fallback wasn't said:\n%s", w.out.String())
	}
	if got := itest.ReadFile(volume(m.state, "nextcloud_db-data-v18", "18", "docker", "PG_VERSION")); got != "18" || !running(m.state, "nextcloud-app") {
		t.Errorf("the database volume on the server: %q", got)
	}
}

// TestMoveHomeFailures: a move back that fails leaves the app running on the server. The copy
// kept at home stays the undo it was until its volumes are written to; after that it's gone, and
// the record says so.
// TestMoveHomeMarksTheCopy: a move home that breaks off once the volumes on this box are being
// filled leaves them marked incomplete, so that a backup doesn't save them as the app's last good
// data while the app still counts as running on its server. The move that goes through clears it.
// TestSourceGone: an app whose server is gone for good comes home from a snapshot without that
// server's help, and no old copy is recorded on a machine nobody can reach.
// TestInterruptedMove: hsctl's folder on a server with nothing on record about it (a move by an
// older hsctl that was cut off, a record that was lost) isn't taken for someone else's — and isn't
// cleared unasked either: it is replaced once the operator typed the app's name.
// TestPublish: an app's VPN name follows it. Whether it can is asked before anything is touched;
// the name is pointed at the new place once the app answers there, and what served it at a server
// the app left is cleared once the move is recorded. (This box's own Caddy follows in Publish, so
// nothing is cleared for "homeserver".)
func TestPublish(t *testing.T) {
	w := newWorld(t)
	w.svc.Publish = publisher{w}

	w.readyErr = errors.New("store the servers' token first: hsctl infra token cloudflare-servers")
	w.clearLog()
	wantErr(t, w.svc.Move(move("stirling", "nas")), "hsctl infra token cloudflare-servers")
	for _, l := range w.log() {
		for _, verb := range []string{"compose up", "compose down", "volume create", " run ", "restic", "publish"} {
			if strings.Contains(l, verb) {
				t.Errorf("a name that can't follow was found out after something was done: %s", l)
			}
		}
	}
	if !running(w.home, "stirling-pdf") {
		t.Fatal("the app was stopped for a move that was refused")
	}
	w.readyErr = nil

	w.mustMove(move("stirling", "nas"))
	if got := strings.Join(w.pub, ", "); !strings.Contains(got, "publish stirling nas") || strings.Contains(got, "homeserver") {
		t.Errorf("calls: %s", got)
	}
	up, pub := w.index(serverHost+"/stirling: compose up"), w.index("publish stirling nas")
	if up < 0 || pub < up {
		t.Errorf("out of order (up %d, publish %d):\n%s", up, pub, strings.Join(w.log(), "\n"))
	}
	if !strings.Contains(w.out.String(), "https://<app>."+appDomain) {
		t.Errorf("the move should say where the app is reached now:\n%s", w.out.String())
	}

	// Home again: the name comes back once the app answers here, then the server is cleared.
	w.pub = nil
	w.clearLog()
	w.mustMove(move("stirling", "homeserver"))
	if got := strings.Join(w.pub, ", "); !strings.Contains(got, "publish stirling homeserver") || !strings.Contains(got, "unpublish stirling nas") ||
		strings.Index(got, "unpublish stirling nas") < strings.Index(got, "publish imagetools homeserver") {
		t.Errorf("calls on the way home: %s", got)
	}
	up, pub = w.index("home/stirling: compose up"), w.index("publish stirling homeserver")
	if up < 0 || pub < up {
		t.Errorf("out of order on the way home (up %d, publish %d):\n%s", up, pub, strings.Join(w.log(), "\n"))
	}
}

// TestVPS: the control plane's VPS takes apps under the name "vps" while the control plane runs
// on one. The name then stays with that server for as long as something of an app is on it —
// which is also what keeps the server from being deleted — and follows the control plane after.
// TestAway: with an app on another server, the stack on this box neither starts nor stops it (nor
// deletes the copy it left with --volumes, and says so), its switch is refused, and a backup
// doesn't stop or dump anything of it on this box: it fetches the app's data from its server.
func TestAway(t *testing.T) {
	w := newWorld(t)
	w.mustMove(move("", "nas"))
	itest.WriteFile(t, w.machines[serverHost].state, "pgdump", "CREATE TABLE notes_on_nas();"+pgFooter)
	st := w.stack()
	touched := func(what string) error {
		for _, l := range w.log() {
			for _, app := range []string{"vaultwarden", "nextcloud"} {
				if strings.HasPrefix(l, "home/"+app+": compose") || (strings.HasPrefix(l, "home/") && (strings.Contains(l, "stop "+app) || strings.Contains(l, "pg_dump"))) {
					return fmt.Errorf("%s touched an app that isn't here: %s", what, l)
				}
			}
		}
		return nil
	}
	steps := []struct {
		name    string
		run     func() error
		wantErr string
		wantOut []string
		check   func() error
	}{
		{"up", st.Up, "", []string{"(vaultwarden runs on nas, not here", "(nextcloud runs on nas, not here"}, func() error {
			if running(w.home, "vaultwarden") || running(w.home, "nextcloud-app") || running(w.home, "stirling-pdf") || !running(w.home, layout.AppContainers("pihole")[0]) || !running(w.home, "caddy") {
				return errors.New("up should start what's here, and only that")
			}
			return touched("up")
		}},
		{"status", st.Status, "", []string{"(vaultwarden runs on nas, not here"}, nil},
		{"the apps as the dashboard lists them", nil, "", nil, func() error {
			for _, a := range st.Apps(false) {
				if want := map[string]string{"vaultwarden": "nas", "nextcloud": "nas", "stirling": "nas", "it-tools": "nas", "imagetools": "nas"}[a.Dir]; a.Away != want {
					return fmt.Errorf("%s away on %q, want %q", a.Dir, a.Away, want)
				}
			}
			return nil
		}},
		{"switching it on here", func() error { return st.SetEnabled("vaultwarden", true, &w.out) }, "vaultwarden runs on nas", nil, nil},
		{"switching it off here", func() error { return st.SetEnabled("vaultwarden", false, &w.out) }, "bring the apps home first", nil, func() error {
			if w.store.Loaded().IsDisabled("vaultwarden") {
				return errors.New("the switch was saved all the same")
			}
			return nil
		}},
		{"a backup", w.backup.Run, "", []string{"vaultwarden runs on nas, which backs it up itself", "nextcloud runs on nas, which backs it up itself"}, func() error {
			snap := w.restic.snaps[len(w.restic.snaps)-1]
			if _, err := os.Stat(filepath.Join(snap.dir, "var/lib/docker/volumes", layout.VaultwardenVolume)); err == nil {
				return errors.New("the copy Vaultwarden left here went into the snapshot as its data")
			}
			if _, err := os.Stat(filepath.Join(snap.dir, "var/lib/docker/volumes", "caddy_caddy-data")); err != nil {
				return errors.New("what runs here isn't in the snapshot")
			}
			for _, staged := range []string{"vaultwarden", "nextcloud-db.sql"} {
				if _, err := os.Stat(w.repo.Path(paths.Staging, staged)); err == nil {
					return fmt.Errorf("a database from before the move is staged: %s", staged)
				}
			}
			return touched("the backup")
		}},
		{"down, volumes and all", func() error { return st.Down(true, false) }, "",
			[]string{"(nextcloud runs on nas, not here", "NOT deleted: the data vaultwarden left on this server"}, func() error {
				if itest.ReadFile(volume(w.home, layout.VaultwardenVolume, "db.sqlite3")) != "vault db v1" {
					return errors.New("--volumes deleted the copy the app left here")
				}
				return touched("down")
			}},
	}
	for _, s := range steps {
		w.out.Reset()
		w.clearLog()
		var err error
		if s.run != nil {
			err = s.run()
		}
		if (s.wantErr == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), s.wantErr)) {
			t.Fatalf("%s: error = %v, want %q\n%s", s.name, err, s.wantErr, w.out.String())
		}
		for _, want := range s.wantOut {
			if !strings.Contains(w.out.String(), want) {
				t.Fatalf("%s: output lacks %q:\n%s", s.name, want, w.out.String())
			}
		}
		if s.check != nil {
			if err := s.check(); err != nil {
				t.Fatalf("%s: %v\n%s", s.name, err, w.out.String())
			}
		}
	}
}
