//go:build integration

package relocate_test

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Rishikesh01/homeserver/hsctl/internal/backup"
	"github.com/Rishikesh01/homeserver/hsctl/internal/itest"
	"github.com/Rishikesh01/homeserver/hsctl/internal/layout"
	"github.com/Rishikesh01/homeserver/hsctl/internal/paths"
	"github.com/Rishikesh01/homeserver/hsctl/internal/relocate"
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
func TestMoveHomeFailures(t *testing.T) {
	cases := []struct {
		name     string
		prep     func(w *world)
		opts     relocate.MoveOptions
		wantErr  string
		wantSay  string
		wantPrev string // where an old copy is still recorded
	}{
		{"extracting the app", func(w *world) { w.restic.failRestore = errors.New("pack file damaged") },
			relocate.MoveOptions{Latest: true}, "pack file damaged", "nothing was changed on this server", "homeserver"},
		{"stopping what's left at home", func(w *world) { w.failOn("home/vaultwarden: compose down") },
			relocate.MoveOptions{Latest: true}, "the daemon refused", "its data on this server wasn't touched", "homeserver"},
		{"starting it at home", func(w *world) { w.failOn("home/vaultwarden: compose up") },
			relocate.MoveOptions{Latest: true}, "the daemon refused", "The old copy that was kept there went with it", ""},
		{"stopping it on the server", func(w *world) { w.failOn(serverHost + "/vaultwarden: compose down") },
			relocate.MoveOptions{Latest: true}, "the daemon refused", "vaultwarden is running on nas again, as before", ""},
		{"the server is off", func(w *world) { w.machines[serverHost].off = true },
			relocate.MoveOptions{Latest: true}, "add --source-gone", "can't log in to nas", "homeserver"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := newWorld(t)
			w.mustMove(move("vaultwarden", "nas"))
			tc.prep(w)
			tc.opts.App, tc.opts.To = "vaultwarden", "homeserver"
			err := w.svc.Move(tc.opts)
			wantErr(t, err, tc.wantErr)
			wantErr(t, err, tc.wantSay)
			m := w.machines[serverHost]
			if !running(m.state, "vaultwarden") || itest.ReadFile(volume(m.state, layout.VaultwardenVolume, "db.sqlite3")) != "vault db v1" {
				t.Error("the app isn't running on the server with its data any more")
			}
			if running(w.home, "vaultwarden") {
				t.Error("a second copy runs at home")
			}
			if a := w.state().Apps["vaultwarden"]; a.On != "nas" || a.Previous != tc.wantPrev {
				t.Errorf("recorded %+v, want it on nas with its old copy on %q", a, tc.wantPrev)
			}
			kept := itest.ReadFile(volume(w.home, layout.VaultwardenVolume, "db.sqlite3")) != ""
			if kept != (tc.wantPrev != "") {
				t.Errorf("the copy at home: kept=%v, recorded as kept on %q", kept, tc.wantPrev)
			}
		})
	}
}

// TestMoveHomeMarksTheCopy: a move home that breaks off once the volumes on this box are being
// filled leaves them marked incomplete, so that a backup doesn't save them as the app's last good
// data while the app still counts as running on its server. The move that goes through clears it.
func TestMoveHomeMarksTheCopy(t *testing.T) {
	w := newWorld(t)
	w.mustMove(move("vaultwarden", "nas"))
	mark := backup.IncompleteMark(w.repo, "vaultwarden")
	if _, err := os.Stat(mark); err == nil {
		t.Fatal("marked incomplete before anything was touched")
	}
	home := relocate.MoveOptions{App: "vaultwarden", To: "homeserver", Latest: true}
	// Refused before the volumes are touched: no mark.
	w.failOn("home/vaultwarden: compose down")
	if err := w.svc.Move(home); err == nil {
		t.Fatal("the move went through")
	}
	if _, err := os.Stat(mark); err == nil {
		t.Error("marked incomplete, though the copy at home wasn't touched")
	}
	w.failOn("home/vaultwarden: compose up")
	if err := w.svc.Move(home); err == nil {
		t.Fatal("the move went through")
	}
	if _, err := os.Stat(mark); err != nil {
		t.Errorf("the copy at home was being replaced, and isn't marked incomplete: %v", err)
	}
	w.failOn("nothing at all")
	w.mustMove(home)
	if _, err := os.Stat(mark); err == nil {
		t.Error("still marked incomplete after the move home went through")
	}
}

// TestSourceGone: an app whose server is gone for good comes home from a snapshot without that
// server's help, and no old copy is recorded on a machine nobody can reach.
func TestSourceGone(t *testing.T) {
	w := newWorld(t)
	w.mustMove(move("vaultwarden", "nas"))
	w.machines[serverHost].off = true
	w.mustMove(relocate.MoveOptions{App: "vaultwarden", To: "homeserver", Latest: true, SourceGone: true})
	if !running(w.home, "vaultwarden") || len(w.state().Apps) != 0 {
		t.Errorf("recorded %+v", w.state().Apps)
	}
	if err := w.svc.RemoveServer("nas"); err != nil {
		t.Errorf("the dead server can't be forgotten: %v", err)
	}
}

// TestInterruptedMove: hsctl's folder on a server with nothing on record about it (a move by an
// older hsctl that was cut off, a record that was lost) isn't taken for someone else's — and isn't
// cleared unasked either: it is replaced once the operator typed the app's name.
func TestInterruptedMove(t *testing.T) {
	w := newWorld(t)
	m := w.machines[serverHost]
	itest.WriteFile(t, m.root, filepath.Join(relocate.Base, "vaultwarden", "docker-compose.yml"), itest.ReadFile(w.repo.Path("vaultwarden", "docker-compose.yml")))
	itest.WriteFile(t, m.root, filepath.Join(relocate.Base, "vaultwarden", relocate.Marker), "")
	itest.WriteFile(t, volume(m.state, layout.VaultwardenVolume), "half.txt", "half a copy")
	asksFirst(t, w.svc.Move(move("vaultwarden", "nas")), "vaultwarden", "hsctl has no record of that copy")
	if itest.ReadFile(volume(m.state, layout.VaultwardenVolume, "half.txt")) != "half a copy" {
		t.Fatal("what was on the server was cleared before the operator said so")
	}
	w.mustMove(relocate.MoveOptions{App: "vaultwarden", To: "nas", Confirm: "vaultwarden"})
	if !strings.Contains(w.out.String(), "clearing what an interrupted move left there") {
		t.Errorf("output:\n%s", w.out.String())
	}
	if itest.ReadFile(volume(m.state, layout.VaultwardenVolume, "half.txt")) != "" || itest.ReadFile(volume(m.state, layout.VaultwardenVolume, "db.sqlite3")) != "vault db v1" {
		t.Error("the leftover wasn't replaced by the app's data")
	}
}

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
	if got := strings.Join(w.pub, ", "); got != "publish stirling nas" {
		t.Errorf("calls: %s", got)
	}
	up, pub := w.index(serverHost+"/stirling: compose up"), w.index("publish stirling nas")
	if up < 0 || pub < up {
		t.Errorf("out of order (up %d, publish %d):\n%s", up, pub, strings.Join(w.log(), "\n"))
	}
	if strings.Contains(w.out.String(), "doesn't lead there yet") || !strings.Contains(w.out.String(), "https://pdf."+appDomain) {
		t.Errorf("the move should say where the app is reached now:\n%s", w.out.String())
	}

	// Home again: the name comes back once the app answers here, then the server is cleared.
	w.pub = nil
	w.clearLog()
	w.mustMove(move("stirling", "homeserver"))
	if got := strings.Join(w.pub, ", "); got != "publish stirling homeserver, unpublish stirling nas" {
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
func TestVPS(t *testing.T) {
	w := newWorld(t)
	s := w.svc
	steps := []struct {
		name    string
		run     func() error
		wantErr string
		check   func() error
	}{
		{"moved onto it", func() error {
			w.vps = vpsHost
			return s.Move(move("stirling", "vps"))
		}, "", func() error {
			if srv := w.state().Servers["vps"]; srv.Host != vpsHost || srv.User != "admin" || !running(w.machines[vpsHost].state, "stirling-pdf") {
				return fmt.Errorf("vps recorded as %+v", srv)
			}
			return nil
		}},
		{"the server can't be deleted", func() error { return s.Busy(vpsHost) }, "stirling runs there", nil},
		{"another server can", func() error { return s.Busy(otherHost) }, "", nil},
		{"the control plane moves on: nothing new goes to the server it left", func() error {
			w.vps = otherHost
			return s.Move(move("it-tools", "vps"))
		}, "which the control plane has left", nil},
		{"nor once it runs on no VPS at all", func() error {
			w.vps = ""
			return s.Move(move("it-tools", "vps"))
		}, "only while the control plane", nil},
		{"the app comes home from the server it's on", func() error {
			return s.Move(relocate.MoveOptions{App: "stirling", To: "homeserver", Latest: true})
		}, "", func() error {
			if running(w.machines[vpsHost].state, "stirling-pdf") || !running(w.home, "stirling-pdf") {
				return errors.New("it should run at home only")
			}
			return nil
		}},
		{"its old copy still holds the server", func() error { return s.Busy(vpsHost) }, "the old copy of stirling is kept there", nil},
		{"until that's deleted", func() error {
			if err := s.RemoveOld("stirling", "stirling", false); err != nil {
				return err
			}
			return s.Busy(vpsHost)
		}, "", func() error {
			if _, ok := w.state().Servers["vps"]; ok {
				return errors.New("vps still names the old server")
			}
			return nil
		}},
		{"vps follows the control plane", func() error {
			w.vps = otherHost
			return s.Move(move("it-tools", "vps"))
		}, "", func() error {
			if w.state().Servers["vps"].Host != otherHost || !running(w.machines[otherHost].state, "it-tools") {
				return fmt.Errorf("recorded %+v", w.state().Servers)
			}
			return nil
		}},
	}
	for _, st := range steps {
		err := st.run()
		if (st.wantErr == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), st.wantErr)) {
			t.Fatalf("%s: error = %v, want %q\n%s", st.name, err, st.wantErr, w.out.String())
		}
		if st.check != nil {
			if err := st.check(); err != nil {
				t.Fatalf("%s: %v", st.name, err)
			}
		}
	}
}

// TestAway: with an app on another server, the stack on this box neither starts nor stops it (nor
// deletes the copy it left with --volumes, and says so), its switch is refused, and a backup
// doesn't stop or dump anything of it on this box: it fetches the app's data from its server.
func TestAway(t *testing.T) {
	w := newWorld(t)
	w.mustMove(move("vaultwarden", "nas"))
	w.mustMove(move("nextcloud", "nas"))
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
			if running(w.home, "vaultwarden") || running(w.home, "nextcloud-app") || !running(w.home, "stirling-pdf") || !running(w.home, "caddy") {
				return errors.New("up should start what's here, and only that")
			}
			return touched("up")
		}},
		{"status", st.Status, "", []string{"(vaultwarden runs on nas, not here"}, nil},
		{"the apps as the dashboard lists them", nil, "", nil, func() error {
			for _, a := range st.Apps(false) {
				if want := map[string]string{"vaultwarden": "nas", "nextcloud": "nas"}[a.Dir]; a.Away != want {
					return fmt.Errorf("%s away on %q, want %q", a.Dir, a.Away, want)
				}
			}
			return nil
		}},
		{"switching it on here", func() error { return st.SetEnabled("vaultwarden", true, &w.out) }, "vaultwarden runs on nas", nil, nil},
		{"switching it off here", func() error { return st.SetEnabled("vaultwarden", false, &w.out) }, "bring it home first", nil, func() error {
			if w.store.Loaded().IsDisabled("vaultwarden") {
				return errors.New("the switch was saved all the same")
			}
			return nil
		}},
		{"a backup", w.backup.Run, "", []string{"vaultwarden runs on nas: fetching its data", "nextcloud runs on nas: fetching its data"}, func() error {
			snap := w.restic.snaps[len(w.restic.snaps)-1]
			if got := itest.ReadFile(filepath.Join(snap.dir, "var/lib/docker/volumes", layout.VaultwardenVolume, "_data", "db.sqlite3")); got != "vault db v1" {
				return fmt.Errorf("vaultwarden's data in the snapshot: %q", got)
			}
			// Vaultwarden's database came inside its volume; Nextcloud's dump is its server's.
			if _, err := os.Stat(w.repo.Path(paths.Staging, "vaultwarden")); err == nil {
				return errors.New("a stale copy of Vaultwarden's database from before the move is staged")
			}
			if got := itest.ReadFile(w.repo.Path(paths.Staging, "nextcloud-db.sql")); !strings.Contains(got, "notes_on_nas") {
				return fmt.Errorf("the staged dump isn't the one from Nextcloud's server: %q", got)
			}
			return touched("the backup")
		}},
		{"down, volumes and all", func() error { return st.Down(true, false) }, "",
			[]string{"(nextcloud runs on nas, not here", "NOT deleted: the copy of vaultwarden's data kept on this server", "hsctl apps remove-old nextcloud"}, func() error {
				if itest.ReadFile(volume(w.home, layout.VaultwardenVolume, "db.sqlite3")) != "vault db v1" {
					return errors.New("--volumes deleted the copy the app left here")
				}
				if itest.ReadFile(volume(w.home, "stirling_stirling-config", "settings.yml")) != "" {
					return errors.New("--volumes should still delete the data of what is here")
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

// TestSameMachineUnderTwoNames: a machine that was registered a second time isn't a place to move
// an app to from its other name — the app running there would be cleared as a leftover.
func TestSameMachineUnderTwoNames(t *testing.T) {
	w := newWorld(t)
	w.mustMove(move("stirling", "nas"))
	if err := w.svc.RemoveOld("stirling", "stirling", false); err != nil {
		t.Fatal(err)
	}
	if err := w.svc.AddServer("twin", "ops@"+serverHost, 22); err != nil {
		t.Fatal(err)
	}
	w.clearLog()
	wantErr(t, w.svc.Move(move("stirling", "twin")), "nas and twin are the same machine")
	if !running(w.machines[serverHost].state, "stirling-pdf") || w.index(serverHost+"/stirling: compose down") >= 0 {
		t.Errorf("the app was touched on the machine it runs on:\n%s", strings.Join(w.log(), "\n"))
	}
}

// TestBusyKnowsAServerUnderAnotherName: whoever deletes a server asks by its address. A server
// that holds an app is that one also when it was registered under a name that resolves to the
// address, or shows the SSH host key pinned for the address — and with no address to ask by, no
// server can be told from the one that holds an app.
func TestBusyKnowsAServerUnderAnotherName(t *testing.T) {
	const addr = "203.0.113.7" // the address the server to delete is known by
	w := newWorld(t)
	s := w.svc
	wantErr(t, s.Busy(""), "") // no app anywhere: nothing to hold a server
	w.mustMove(move("stirling", "nas"))
	wantErr(t, s.Busy(addr), "") // another machine, as far as anything says

	t.Run("its name resolves to the address", func(t *testing.T) {
		relocate.ResolveTo(t, serverHost, "198.51.100.9", addr)
		wantErr(t, s.Busy(addr), "stirling runs there")
		wantErr(t, s.Busy("198.51.100.77"), "")
	})
	t.Run("the same SSH host key is pinned for both", func(t *testing.T) {
		wantErr(t, s.Busy(addr), "")
		const key = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIGVzdGtleWZvcnRlc3RzMDEyMzQ1Njc4OTAxMjM0NTY3\n"
		for _, host := range []string{serverHost, addr} {
			itest.WriteFile(t, filepath.Join(w.dir, "ssh"), "host-"+host+".pub", key)
		}
		if fp, _ := s.Keys.Pinned(addr); fp == "" {
			t.Fatal("the test's host key wasn't read as pinned")
		}
		wantErr(t, s.Busy(addr), "stirling runs there")
		if err := os.Remove(filepath.Join(w.dir, "ssh", "host-"+addr+".pub")); err != nil {
			t.Fatal(err)
		}
		wantErr(t, s.Busy(addr), "")
	})
	t.Run("no address on record", func(t *testing.T) {
		wantErr(t, s.Busy(""), "no address on record")
		wantErr(t, s.Busy(""), "stirling runs there")
		// The old copy an app left counts like the app.
		w.mustMove(relocate.MoveOptions{App: "stirling", To: "homeserver", Latest: true})
		wantErr(t, s.Busy(""), "the old copy of stirling is kept there")
		if err := s.RemoveOld("stirling", "stirling", false); err != nil {
			t.Fatal(err)
		}
		wantErr(t, s.Busy(""), "")
	})
}

// TestSourceGoneKeepsWhatItRestored: with the app's server gone there's nowhere to go back to. If
// the name can't be pointed at the restored app, the app stays, and the move run again finishes.
func TestSourceGoneKeepsWhatItRestored(t *testing.T) {
	w := newWorld(t)
	w.svc.Publish = publisher{w}
	w.mustMove(move("vaultwarden", "nas"))
	if err := w.backup.Run(); err != nil {
		t.Fatal(err)
	}
	w.machines[serverHost].off = true
	home := relocate.MoveOptions{App: "vaultwarden", To: "homeserver", SourceGone: true, Latest: true}
	w.pubFail = map[string]error{"publish vaultwarden homeserver": errors.New("the DNS zone refused")}
	err := w.svc.Move(home)
	wantErr(t, err, "runs there, with its data")
	if !running(w.home, "vaultwarden") || itest.ReadFile(volume(w.home, layout.VaultwardenVolume, "db.sqlite3")) == "" {
		t.Errorf("the restored app was removed again: %v", err)
	}
	if w.state().Apps["vaultwarden"].On != "nas" {
		t.Errorf("recorded %+v, want it still on nas until the name leads home", w.state().Apps["vaultwarden"])
	}
	// What was restored is whole: the backups take it, though it still counts as away.
	if _, serr := os.Stat(backup.IncompleteMark(w.repo, "vaultwarden")); serr == nil {
		t.Error("the restored copy at home is marked incomplete")
	}
	w.pubFail = nil
	w.mustMove(home)
	if _, away := w.state().Apps["vaultwarden"]; away || !running(w.home, "vaultwarden") {
		t.Errorf("after the move was run again: %+v", w.state().Apps["vaultwarden"])
	}
}
