//go:build integration

package relocate_test

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Rishikesh01/homeserver/hsctl/internal/infra"
	"github.com/Rishikesh01/homeserver/hsctl/internal/itest"
	"github.com/Rishikesh01/homeserver/hsctl/internal/layout"
	"github.com/Rishikesh01/homeserver/hsctl/internal/relocate"
)

// wantErr checks an error against the text it must carry ("" = no error).
func wantErr(t *testing.T, err error, want string) {
	t.Helper()
	if want == "" {
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		return
	}
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("error = %v, want one containing %q", err, want)
	}
}

func move(app, to string) relocate.MoveOptions { return relocate.MoveOptions{App: app, To: to} }

// mustMove moves an app and fails the test when that doesn't work.
func (w *world) mustMove(o relocate.MoveOptions) {
	w.t.Helper()
	if err := w.svc.Move(o); err != nil {
		w.t.Fatalf("move %+v: %v\n%s", o, err, w.out.String())
	}
}

// TestServerRegistry: machines are registered by name with the login hsctl uses, names that mean
// something else are refused, and a machine isn't forgotten while something of an app is on it.
func TestServerRegistry(t *testing.T) {
	w := newWorld(t)
	s := w.svc
	steps := []struct {
		name    string
		run     func() error
		wantErr string
		check   func() error
	}{
		{"a name that isn't one", func() error { return s.AddServer("My_Box", "ops@"+otherHost, 22) }, "lower-case letters", nil},
		{"homeserver is this box", func() error { return s.AddServer("homeserver", "ops@"+otherHost, 22) }, "names this server", nil},
		{"vps is the control plane's", func() error { return s.AddServer("vps", "ops@"+otherHost, 22) }, "the control plane's VPS", nil},
		{"no login", func() error { return s.AddServer("box2", otherHost, 22) }, "user@host", nil},
		{"a host that would be a shell word", func() error { return s.AddServer("box2", "ops@a;reboot", 22) }, "isn't a host name", nil},
		{"a port out of range", func() error { return s.AddServer("box2", "ops@"+otherHost, 70000) }, "--port", nil},
		{"a name twice", func() error { return s.AddServer("nas", "ops@"+otherHost, 22) }, "already a server called nas", nil},
		{"added, with the key to install", func() error { return s.AddServer("box2", "ops@"+otherHost, 2222) }, "", func() error {
			pub, _ := s.Keys.Public()
			if out := w.out.String(); !strings.Contains(out, pub) || !strings.Contains(out, "It lets hsctl in") {
				return fmt.Errorf("output:\n%s", out)
			}
			if srv := w.state().Servers["box2"]; srv != (relocate.Server{Host: otherHost, User: "ops", Port: 2222}) {
				return fmt.Errorf("saved %+v", srv)
			}
			if fi, err := os.Stat(relocate.StatePath(w.repo)); err != nil || fi.Mode().Perm() != 0600 {
				return fmt.Errorf("the state file isn't the owner's alone: %v %v", fi, err)
			}
			return nil
		}},
		{"the key to compare is the kind that was pinned", func() error {
			// Go's SSH prefers a machine's ECDSA key, so that is usually the one pinned — not the ed25519 one.
			itest.WriteFile(t, s.Keys.Dir, "host-ecdsa.example.net.pub",
				"ecdsa-sha2-nistp256 AAAAE2VjZHNhLXNoYTItbmlzdHAyNTYAAAAIbmlzdHAyNTYAAABBBEmKSENjQEezOmxkZMy7opKgwFB9nkt5YRrYMjNuG5N87uRgg6CLrbo5wAdT/y6v0mKV0U2w0WZ2YB/++Tpockg=\n")
			return s.AddServer("ecdsa", "ops@ecdsa.example.net", 22)
		}, "", func() error {
			if out := w.out.String(); !strings.Contains(out, "pinned: SHA256:") || !strings.Contains(out, "ssh-keygen -lf /etc/ssh/ssh_host_ecdsa_key.pub") {
				return fmt.Errorf("output:\n%s", out)
			}
			return nil
		}},
		{"added while it's still off", func() error {
			w.machine("late.example.net").off = true
			return s.AddServer("late", "ops@late.example.net", 22)
		}, "", func() error {
			if !strings.Contains(w.out.String(), "doesn't let hsctl in yet") || !strings.Contains(w.out.String(), "hsctl server check late") {
				return fmt.Errorf("output:\n%s", w.out.String())
			}
			return nil
		}},
		{"listed by name", nil, "", func() error {
			var names []string
			for _, srv := range s.Servers() {
				names = append(names, srv.Name)
			}
			if got := strings.Join(names, ","); got != "box2,ecdsa,late,nas" {
				return fmt.Errorf("servers: %s", got)
			}
			return nil
		}},
		{"check: no such server", func() error { _, err := s.CheckServer("nosuch"); return err }, "hsctl server add nosuch", nil},
		{"check: this box isn't one", func() error { _, err := s.CheckServer("homeserver"); return err }, "this server", nil},
		{"check: it's off", func() error { _, err := s.CheckServer("late"); return err }, "hsctl's key in ~/.ssh/authorized_keys", nil},
		{"check: no VPS", func() error { _, err := s.CheckServer("vps"); return err }, "only while the control plane", nil},
		{"check: fit", nil, "", func() error {
			itest.WriteFile(t, w.machines[serverHost].state, "free-kb", "2048")
			r, err := s.CheckServer("nas")
			if err != nil || len(r.Problems()) > 0 {
				return fmt.Errorf("%+v %v", r, err)
			}
			if r.OS != "Linux" || r.Compose == "" || !r.Tar || r.FreeDisk != 2048*1024 || r.FreeMem <= 0 {
				return fmt.Errorf("report %+v", r)
			}
			return os.Remove(filepath.Join(w.machines[serverHost].state, "free-kb"))
		}},
		{"check: its user may not use Docker", nil, "", func() error {
			itest.WriteFile(t, w.machines[otherHost].state, "denied", "")
			r, err := s.CheckServer("box2")
			if err != nil || len(r.Problems()) != 1 || !strings.Contains(r.Problems()[0], "permission denied") {
				return fmt.Errorf("%+v %v", r, err)
			}
			return os.Remove(filepath.Join(w.machines[otherHost].state, "denied"))
		}},
		{"remove: unknown", func() error { return s.RemoveServer("nosuch") }, "no server called nosuch", nil},
		{"remove: vps was never registered", func() error { return s.RemoveServer("vps") }, "isn't a server you registered", nil},
		{"remove: an app runs there", func() error {
			w.mustMove(move("stirling", "nas"))
			return s.RemoveServer("nas")
		}, "stirling runs there", nil},
		{"remove: an old copy is kept there", func() error {
			w.mustMove(relocate.MoveOptions{App: "stirling", To: "homeserver", Latest: true})
			return s.RemoveServer("nas")
		}, "the old copy of stirling is kept there", nil},
		{"removed once nothing is on it", func() error {
			if err := s.RemoveOld("stirling", "stirling", false); err != nil {
				return err
			}
			return s.RemoveServer("nas")
		}, "", func() error {
			if _, ok := w.state().Servers["nas"]; ok {
				return errors.New("still registered")
			}
			return nil
		}},
	}
	for _, st := range steps {
		w.out.Reset()
		var err error
		if st.run != nil {
			err = st.run()
		}
		if (st.wantErr == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), st.wantErr)) {
			t.Fatalf("%s: error = %v, want %q", st.name, err, st.wantErr)
		}
		if st.check != nil {
			if err := st.check(); err != nil {
				t.Fatalf("%s: %v", st.name, err)
			}
		}
	}
}

// TestReportProblems: what a server says about itself is turned into what's wrong with it.
func TestReportProblems(t *testing.T) {
	fit := relocate.Report{OS: "Linux", Tar: true, Compose: "2.40.0"}
	cases := []struct {
		name   string
		change func(*relocate.Report)
		want   []string
	}{
		{"fit", func(*relocate.Report) {}, nil},
		{"not Linux", func(r *relocate.Report) { r.OS = "Darwin" }, []string{"it runs Darwin"}},
		{"no answer at all", func(r *relocate.Report) { *r = relocate.Report{DockerErr: "docker: not found"} },
			[]string{"an unknown system", "docker: not found", "tar is missing"}},
		{"Docker refuses the user", func(r *relocate.Report) { r.DockerErr, r.Compose = "permission denied", "" }, []string{"docker group"}},
		{"no compose plugin", func(r *relocate.Report) { r.Compose = "" }, []string{"compose plugin is missing"}},
		{"no tar", func(r *relocate.Report) { r.Tar = false }, []string{"tar is missing"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := fit
			tc.change(&r)
			got := r.Problems()
			if len(got) != len(tc.want) {
				t.Fatalf("problems = %q, want %d", got, len(tc.want))
			}
			for i, want := range tc.want {
				if !strings.Contains(got[i], want) {
					t.Errorf("problem %d = %q, want it to contain %q", i, got[i], want)
				}
			}
		})
	}
}

// TestMoveRefusals: a move that can't go ahead says why and what to do, before anything is
// touched — no backup, no docker call that changes something, no change of the record.
func TestMoveRefusals(t *testing.T) {
	cases := []struct {
		name    string
		prep    func(w *world)
		opts    relocate.MoveOptions
		wantErr string
	}{
		{"an app there isn't", nil, move("nosuch", "nas"), `unknown app "nosuch"`},
		{"pihole stays at home", nil, move("pihole", "nas"), "has to stay on the home network"},
		{"nowhere to go", nil, move("vaultwarden", ""), "say where to"},
		{"switched off", func(w *world) {
			c := w.store.Loaded()
			c.SetDisabled("vaultwarden", true)
			if err := w.store.Save(c); err != nil {
				w.t.Fatal(err)
			}
		}, move("vaultwarden", "nas"), "hsctl apps enable vaultwarden"},
		{"already there", nil, move("vaultwarden", "homeserver"), "already runs on this server"},
		{"remote access isn't set up", func(w *world) {
			c := w.store.Loaded()
			c.VPN = false
			if err := w.store.Save(c); err != nil {
				w.t.Fatal(err)
			}
			itest.WriteFile(w.t, w.repo.Root, "caddy/.env", "SERVER_IP=10.0.0.5\n")
		}, move("vaultwarden", "nas"), "hsctl controlplane setup"},
		{"a server nobody registered", nil, move("vaultwarden", "elsewhere"), "hsctl server add elsewhere"},
		{"vps without a control plane on one", nil, move("vaultwarden", "vps"), "only while the control plane"},
		{"the server is off", func(w *world) { w.machines[serverHost].off = true }, move("vaultwarden", "nas"), "can't log in to nas"},
		{"the server can't run an app", func(w *world) { itest.WriteFile(w.t, w.machines[serverHost].state, "denied", "") },
			move("vaultwarden", "nas"), "nas can't run an app yet"},
		{"no snapshot yet to choose from", nil, relocate.MoveOptions{App: "vaultwarden", To: "nas", Snapshot: "deadbeef"}, "there are no snapshots yet"},
		{"a snapshot there isn't", func(w *world) {
			if err := w.backup.Run(); err != nil {
				w.t.Fatal(err)
			}
		}, relocate.MoveOptions{App: "vaultwarden", To: "nas", Snapshot: "deadbeef"}, "hsctl backup list"},
		{"a snapshot name that isn't an id", func(w *world) {
			if err := w.backup.Run(); err != nil {
				w.t.Fatal(err)
			}
		}, relocate.MoveOptions{App: "vaultwarden", To: "nas", Snapshot: "--target=/"}, "isn't a snapshot id"},
		{"both ways of choosing a snapshot", nil, relocate.MoveOptions{App: "vaultwarden", To: "nas", Snapshot: "a1a1", Latest: true}, "give one of them"},
		{"source-gone for an app that's here", nil, relocate.MoveOptions{App: "vaultwarden", To: "nas", SourceGone: true}, "this one runs here"},
		{"someone else's container of that name", func(w *world) {
			itest.WriteFile(w.t, w.machines[serverHost].state, "containers/vaultwarden", "running\n")
		}, move("vaultwarden", "nas"), "a container that hsctl didn't put there: vaultwarden"},
		{"someone else's volume of that name", func(w *world) {
			itest.WriteFile(w.t, volume(w.machines[serverHost].state, "vaultwarden_vw-data"), "theirs.txt", "theirs")
		}, move("vaultwarden", "nas"), "a volume that hsctl didn't put there: vaultwarden_vw-data"},
		{"someone else's folder of that name", func(w *world) {
			itest.WriteFile(w.t, w.machines[serverHost].root, filepath.Join(relocate.Base, "vaultwarden", "docker-compose.yml"), "services: {}\n")
		}, move("vaultwarden", "nas"), "a folder that hsctl didn't put there: ~/homeserver-apps/vaultwarden"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := newWorld(t)
			if tc.prep != nil {
				tc.prep(w)
			}
			before, backups := itest.ReadFile(relocate.StatePath(w.repo)), w.restic.backups
			w.clearLog()
			wantErr(t, w.svc.Move(tc.opts), tc.wantErr)
			if w.restic.backups != backups {
				t.Error("a backup was taken")
			}
			for _, l := range w.log() {
				for _, verb := range []string{"compose up", "compose down", "volume create", "volume rm", " run ", "restic"} {
					if strings.Contains(l, verb) {
						t.Errorf("something was changed: %s", l)
					}
				}
			}
			if got := itest.ReadFile(relocate.StatePath(w.repo)); got != before {
				t.Errorf("the record changed:\n%s", got)
			}
			if !running(w.home, "vaultwarden") || len(w.machines[serverHost].has("stirling")) > 0 {
				t.Error("the app isn't where it was")
			}
		})
	}
}

// TestMoveRefusalsAfterTheBackup: what can only be known once the snapshot exists — that it holds
// the app's data, and that the data fits — still stops the move before the server is written to.
func TestMoveRefusalsAfterTheBackup(t *testing.T) {
	cases := []struct {
		name      string
		prep      func(w *world) relocate.MoveOptions
		wantErr   string
		wantWhere string // it was stopped for its own snapshot and started again, or never stopped
	}{
		{"no room on the server", func(w *world) relocate.MoveOptions {
			itest.WriteFile(w.t, w.machines[serverHost].state, "free-kb", "1024")
			return move("vaultwarden", "nas")
		}, "doesn't have the room", "is running"},
		{"a snapshot from before the app had its data", func(w *world) relocate.MoveOptions {
			// A snapshot taken while Vaultwarden's volume didn't exist yet, nor Vaultwarden.
			vol := filepath.Dir(volume(w.home, layout.VaultwardenVolume))
			if err := os.Rename(vol, vol+".aside"); err != nil {
				w.t.Fatal(err)
			}
			itest.WriteFile(w.t, filepath.Join(w.home, "containers"), "vaultwarden", "exited")
			if err := w.backup.Run(); err != nil {
				w.t.Fatal(err)
			}
			if err := os.Rename(vol+".aside", vol); err != nil {
				w.t.Fatal(err)
			}
			itest.WriteFile(w.t, filepath.Join(w.home, "containers"), "vaultwarden", "running")
			return relocate.MoveOptions{App: "vaultwarden", To: "nas", Snapshot: w.restic.snaps[0].ID}
		}, "doesn't hold vaultwarden's volume vaultwarden_vw-data", "still runs"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := newWorld(t)
			err := w.svc.Move(tc.prep(w))
			wantErr(t, err, tc.wantErr)
			wantErr(t, err, "; nothing was changed on nas")
			wantErr(t, err, "vaultwarden "+tc.wantWhere+" on this server")
			if found := w.machines[serverHost].has("vaultwarden"); len(found) > 0 {
				t.Errorf("left on the server: %v", found)
			}
			if !running(w.home, "vaultwarden") || len(w.state().Apps) > 0 {
				t.Error("the app isn't where it was")
			}
			if _, err := os.Stat(w.repo.Path("backups", "move")); err == nil {
				t.Error("the extracted copy of the app's data was left behind")
			}
		})
	}
}

// TestMoveThereAndBack follows Vaultwarden to a server and home again: it's stopped at home, its
// data arrives as the backup taken right then holds it, the app answers on the server's loopback
// only, the copy left behind is kept until its name is typed, and coming back can restore a
// snapshot the operator chose (the newest there is, here) instead of the app as it is.
func TestMoveThereAndBack(t *testing.T) {
	w := newWorld(t)
	s := w.svc
	nas := w.machines[serverHost]
	onNas := func(elem ...string) string {
		return itest.ReadFile(volume(nas.state, layout.VaultwardenVolume, elem...))
	}
	atHome := func(elem ...string) string { return itest.ReadFile(volume(w.home, layout.VaultwardenVolume, elem...)) }
	steps := []struct {
		name    string
		run     func() error
		wantErr string
		wantOut []string
		check   func() error
	}{
		{"to the server", func() error { return s.Move(move("vaultwarden", "nas")) }, "",
			[]string{"stopping vaultwarden on this server", "a backup of vaultwarden as it is now", "restored vaultwarden_vw-data on " + serverHost,
				"ssh -L 8443:127.0.0.1:8443 ops@" + serverHost, "http://localhost:8443", "The nightly backup fetches its data from nas",
				"vault." + appDomain + ") doesn't lead there yet", "hsctl apps remove-old vaultwarden"},
			func() error {
				if got := onNas("db.sqlite3") + "|" + onNas("attachments", "a.txt"); got != "vault db v1|attachment v1" {
					return fmt.Errorf("data on the server: %s", got)
				}
				if !running(nas.state, "vaultwarden") || running(w.home, "vaultwarden") {
					return errors.New("it should run on the server and nowhere else")
				}
				if atHome("db.sqlite3") != "vault db v1" {
					return errors.New("the copy at home lost its data")
				}
				if itest.ReadFile(filepath.Join(nas.state, "ports", "8443")) == "" || itest.ReadFile(filepath.Join(nas.state, "public")) != "" {
					return errors.New("its port should be published on the server's loopback, and nowhere else")
				}
				env := filepath.Join(nas.root, relocate.Base, "vaultwarden", ".env")
				if fi, err := os.Stat(env); err != nil || fi.Mode().Perm() != 0600 || itest.ReadFile(env) != itest.ReadFile(w.repo.Path("vaultwarden", ".env")) {
					return fmt.Errorf("its .env on the server: %v %v", fi, err)
				}
				a := w.state().Apps["vaultwarden"]
				if a.On != "nas" || a.Previous != "homeserver" || a.Snapshot != w.restic.snaps[0].ID || a.MovedAt == "" {
					return fmt.Errorf("recorded %+v", a)
				}
				// The order that loses nothing: stop, backup, data, start.
				order := []string{"home/vaultwarden: compose down", "restic backup", "restic restore", serverHost + "/vaultwarden: compose up"}
				last := -1
				for _, step := range order {
					i := w.index(step)
					if i <= last {
						return fmt.Errorf("%q out of order in:\n%s", step, strings.Join(w.log(), "\n"))
					}
					last = i
				}
				if images := strings.Fields(itest.ReadFile(filepath.Join(nas.state, "images"))); len(images) == 0 ||
					slices.ContainsFunc(images, func(i string) bool { return i != itest.Image(t, "caddy", "caddy") }) {
					return fmt.Errorf("the data was unpacked with %v, not the stack's own Caddy image", images)
				}
				if _, err := os.Stat(w.repo.Path("backups", "move")); err == nil {
					return errors.New("the extracted copy of the app's data was left behind")
				}
				return nil
			}},
		{"where it runs now", nil, "", nil, func() error {
			for _, p := range s.Where() {
				want := relocate.Placement{App: p.App, On: "homeserver"}
				if p.App == "vaultwarden" {
					want = relocate.Placement{App: p.App, On: "nas", Previous: "homeserver", MovedAt: p.MovedAt, Snapshot: w.restic.snaps[0].ID}
				}
				if p != want {
					return fmt.Errorf("%+v, want %+v", p, want)
				}
			}
			return nil
		}},
		{"moving it there again", func() error { return s.Move(move("vaultwarden", "nas")) }, "already runs on nas", nil, nil},
		{"on to another server while the copy at home is kept", func() error {
			if err := s.AddServer("box2", "ops@"+otherHost, 22); err != nil {
				return err
			}
			return s.Move(relocate.MoveOptions{App: "vaultwarden", To: "box2", Latest: true})
		}, "hsctl apps remove-old vaultwarden --confirm vaultwarden", nil, nil},
		{"back, as the newest snapshot has it", func() error {
			// What happened on the server since the move isn't in any snapshot.
			itest.WriteFile(t, volume(nas.state, layout.VaultwardenVolume), "db.sqlite3", "vault db changed on the server")
			w.clearLog()
			return s.Move(relocate.MoveOptions{App: "vaultwarden", To: "homeserver", Latest: true})
		}, "", []string{"No backup is taken", "anything that changed on nas since then is NOT part of this move",
			"the old copy kept there is replaced", "The copy on nas is stopped"}, func() error {
			if atHome("db.sqlite3") != "vault db v1" || !running(w.home, "vaultwarden") || running(nas.state, "vaultwarden") {
				return fmt.Errorf("at home: %q", atHome("db.sqlite3"))
			}
			if onNas("db.sqlite3") != "vault db changed on the server" {
				return errors.New("the copy kept on the server lost its data")
			}
			if w.index("restic backup") >= 0 {
				return errors.New("a backup was taken, of a box the app isn't on")
			}
			if a := w.state().Apps["vaultwarden"]; a.On != "homeserver" || a.Previous != "nas" {
				return fmt.Errorf("recorded %+v", a)
			}
			if i, j := w.index("home/vaultwarden: compose up"), w.index(serverHost+"/vaultwarden: compose down"); i < 0 || j < i {
				return fmt.Errorf("the server's copy was stopped before the app ran here:\n%s", strings.Join(w.log(), "\n"))
			}
			return nil
		}},
		{"the old copy isn't deleted unasked", func() error { return s.RemoveOld("vaultwarden", "", false) }, "type vaultwarden to confirm", nil, func() error {
			var ce *infra.ConfirmError
			if err := s.RemoveOld("vaultwarden", "nas", false); !errors.As(err, &ce) || ce.Want != "vaultwarden" || !strings.Contains(ce.Losses[0], "on nas") {
				return fmt.Errorf("not a request for the app's name: %v", err)
			}
			if onNas("db.sqlite3") == "" {
				return errors.New("it was deleted all the same")
			}
			return nil
		}},
		{"the old copy on the server is deleted by name", func() error { return s.RemoveOld("vaultwarden", "vaultwarden", false) }, "", []string{"Deleted"}, func() error {
			if found := nas.has("vaultwarden"); len(found) > 0 {
				return fmt.Errorf("left on the server: %v", found)
			}
			if len(w.state().Apps) != 0 || !running(w.home, "vaultwarden") {
				return fmt.Errorf("recorded %+v", w.state().Apps)
			}
			return nil
		}},
		{"nothing left to delete", func() error { return s.RemoveOld("vaultwarden", "vaultwarden", false) }, "no old copy of vaultwarden", nil, nil},
		{"there again, and the copy at home deleted", func() error {
			w.setData("v2")
			if err := s.Move(move("vaultwarden", "nas")); err != nil {
				return err
			}
			return s.RemoveOld("vaultwarden", "vaultwarden", false)
		}, "", nil, func() error {
			if atHome("db.sqlite3") != "" || onNas("db.sqlite3") != "vault db v2" || !running(nas.state, "vaultwarden") {
				return errors.New("the copy at home should be gone, and the app untouched on the server")
			}
			if _, err := os.Stat(w.repo.Path("vaultwarden", "docker-compose.yml")); err != nil {
				return errors.New("the repo's own folder was deleted")
			}
			if a := w.state().Apps["vaultwarden"]; a.On != "nas" || a.Previous != "" {
				return fmt.Errorf("recorded %+v", a)
			}
			return nil
		}},
		{"home again, onto nothing", func() error {
			return s.Move(relocate.MoveOptions{App: "vaultwarden", To: "homeserver", Snapshot: w.restic.snaps[len(w.restic.snaps)-1].ID[:8]})
		}, "", nil, func() error {
			if atHome("db.sqlite3") != "vault db v2" || !running(w.home, "vaultwarden") {
				return fmt.Errorf("at home: %q", atHome("db.sqlite3"))
			}
			return nil
		}},
	}
	for _, st := range steps {
		w.out.Reset()
		var err error
		if st.run != nil {
			err = st.run()
		}
		if (st.wantErr == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), st.wantErr)) {
			t.Fatalf("%s: error = %v, want %q\n%s", st.name, err, st.wantErr, w.out.String())
		}
		for _, want := range st.wantOut {
			if !strings.Contains(w.out.String(), want) {
				t.Fatalf("%s: output lacks %q:\n%s", st.name, want, w.out.String())
			}
		}
		if st.check != nil {
			if err := st.check(); err != nil {
				t.Fatalf("%s: %v\n%s", st.name, err, w.out.String())
			}
		}
	}
}

// TestMoveEachApp: every app that may move arrives whole — Nextcloud with its database rebuilt
// from the dump and without its cache, the image tool with the pages its container reads, an app
// without data with nothing but its folder — each on the port it has at home, on the loopback.
func TestMoveEachApp(t *testing.T) {
	cases := []struct {
		app   string
		port  string
		check func(w *world, m *machine) error
	}{
		{"nextcloud", "8444", func(w *world, m *machine) error {
			if got := itest.ReadFile(volume(m.state, "nextcloud_nc-data", "admin", "files", "note.txt")); got != "note v1" {
				return fmt.Errorf("files: %q", got)
			}
			if got := itest.ReadFile(filepath.Join(m.state, "imported")); got != "CREATE TABLE notes_v1();"+pgFooter {
				return fmt.Errorf("the database wasn't rebuilt from the dump: %q", got)
			}
			if sql := itest.ReadFile(filepath.Join(m.state, "sql")); !strings.Contains(sql, "DROP DATABASE") || !strings.Contains(sql, "CREATE DATABASE") {
				return fmt.Errorf("sql on the server: %q", sql)
			}
			if got := itest.ReadFile(volume(m.state, "nextcloud_redis-data", "dump.rdb")); got != "" {
				return errors.New("the cache was copied")
			}
			over := itest.ReadFile(filepath.Join(m.root, relocate.Base, "nextcloud", layout.ComposeOverride))
			if !strings.Contains(over, `OVERWRITEPROTOCOL: ""`) || !strings.Contains(over, "  app:\n") {
				return fmt.Errorf("override:\n%s", over)
			}
			// The https its settings file forces on every link is taken out there: the loopback port is plain http.
			if w.index(serverHost+"/-: exec -u www-data nextcloud-app php occ config:system:delete overwriteprotocol") < 0 {
				return fmt.Errorf("Nextcloud still forces https links on the server's loopback port:\n%s", strings.Join(w.log(), "\n"))
			}
			for _, c := range []string{"nextcloud-app", "nextcloud-db", "nextcloud-redis"} {
				if !running(m.state, c) || running(w.home, c) {
					return fmt.Errorf("%s isn't running on the server only", c)
				}
			}
			return nil
		}},
		{"stirling", "8446", func(w *world, m *machine) error {
			if got := itest.ReadFile(volume(m.state, "stirling_stirling-config", "settings.yml")); got != "settings v1" {
				return fmt.Errorf("settings: %q", got)
			}
			return nil
		}},
		{"it-tools", "8447", func(w *world, m *machine) error {
			if vols, _ := filepath.Glob(volume(m.state, "it-tools_*")); len(vols) > 0 {
				return fmt.Errorf("volumes for an app that has none: %v", vols)
			}
			return nil
		}},
		{"imagetools", "8448", func(w *world, m *machine) error {
			page := filepath.Join(m.root, relocate.Base, "imagetools", "html", "index.html")
			fi, err := os.Stat(page)
			if err != nil || fi.Mode().Perm()&0004 == 0 {
				return fmt.Errorf("the page nginx serves isn't readable by its user: %v %v", fi, err)
			}
			if itest.ReadFile(page) != itest.ReadFile(w.repo.Path("imagetools", "html", "index.html")) {
				return errors.New("the page isn't the repo's")
			}
			return nil
		}},
	}
	for _, tc := range cases {
		t.Run(tc.app, func(t *testing.T) {
			w := newWorld(t)
			m := w.machines[serverHost]
			w.mustMove(move(tc.app, "nas"))
			if err := tc.check(w, m); err != nil {
				t.Fatalf("%v\n%s", err, w.out.String())
			}
			if itest.ReadFile(filepath.Join(m.state, "ports", tc.port)) == "" || itest.ReadFile(filepath.Join(m.state, "public")) != "" {
				t.Errorf("port %s should be published on the server's loopback, and nothing anywhere else", tc.port)
			}
			if itest.ReadFile(filepath.Join(m.root, relocate.Base, tc.app, ".env.example")) != "" {
				t.Error("a template was copied to the server")
			}
		})
	}
}

// TestSnapshotChoice: the operator may restore an older snapshot than the one the move takes, by
// its id or the start of it; the one used is recorded.
func TestSnapshotChoice(t *testing.T) {
	w := newWorld(t)
	if err := w.backup.Run(); err != nil { // holds v1
		t.Fatal(err)
	}
	w.setData("v2")
	old := w.restic.snaps[0].ID
	cases := []struct {
		app, snapshot, wantFile, wantData, wantSnap string
	}{
		{"vaultwarden", old[:8], layout.VaultwardenVolume + "/db.sqlite3", "vault db v1", old},
		{"stirling", "", "stirling_stirling-config/settings.yml", "settings v2", ""}, // the one just taken
	}
	for _, tc := range cases {
		w.mustMove(relocate.MoveOptions{App: tc.app, To: "nas", Snapshot: tc.snapshot})
		vol, file, _ := strings.Cut(tc.wantFile, "/")
		if got := itest.ReadFile(volume(w.machines[serverHost].state, vol, file)); got != tc.wantData {
			t.Errorf("%s: data on the server %q, want %q", tc.app, got, tc.wantData)
		}
		want := tc.wantSnap
		if want == "" {
			want = w.restic.snaps[len(w.restic.snaps)-1].ID
		}
		if got := w.state().Apps[tc.app].Snapshot; got != want {
			t.Errorf("%s: recorded snapshot %s, want %s", tc.app, got, want)
		}
	}
	// Every move from here takes its own backup first, whichever snapshot it then restores — and
	// one that restores an older snapshot a second, of the copy the app leaves once it is stopped.
	if w.restic.backups != 4 {
		t.Errorf("%d backups, want the one taken by hand, one per move, and one more for the move by snapshot", w.restic.backups)
	}
	// And that backup prunes nothing: the retention policy would drop this morning's snapshot for
	// the one just taken, and it's this morning's the operator asked for.
	forgets := 0
	for _, l := range w.log() {
		if strings.HasPrefix(l, "restic forget") {
			forgets++
		}
	}
	if forgets != 1 {
		t.Errorf("old snapshots were pruned %d times, want once: by the backup taken by hand, never by a move's", forgets)
	}
}

// TestUnreadableState: a state file that can't be read isn't taken for "no app ever moved" — the
// stack would start a second copy of each moved app — and is never written over.
func TestUnreadableState(t *testing.T) {
	w := newWorld(t)
	w.mustMove(move("vaultwarden", "nas"))
	if err := relocate.Check(w.repo); err != nil {
		t.Fatalf("a good state file: %v", err)
	}
	good := itest.ReadFile(relocate.StatePath(w.repo))
	if err := os.WriteFile(relocate.StatePath(w.repo), []byte(good[:len(good)/2]), 0600); err != nil {
		t.Fatal(err)
	}
	wantErr(t, relocate.Check(w.repo), "can't be read")
	for name, err := range map[string]error{
		"adding a server": w.svc.AddServer("other", "admin@192.0.2.9", 0),
		"moving an app":   w.svc.Move(move("stirling", "nas")),
	} {
		if err == nil {
			t.Errorf("%s went through with an unreadable state file", name)
		}
	}
	if got := itest.ReadFile(relocate.StatePath(w.repo)); got != good[:len(good)/2] {
		t.Errorf("the unreadable state file was written over:\n%s", got)
	}
	if err := os.Remove(relocate.StatePath(w.repo)); err != nil {
		t.Fatal(err)
	}
	if err := relocate.Check(w.repo); err != nil {
		t.Errorf("no state file at all: %v", err)
	}
}

// TestMoveFailures: whatever step fails on the way to a server, the app keeps running at home,
// the server is left without a trace of it, and the error says so.
func TestMoveFailures(t *testing.T) {
	gone := "What was half-made on nas has been removed"
	cases := []struct {
		name    string
		app     string
		prep    func(w *world)
		wantErr string
		wantSay string
	}{
		{"the backup", "vaultwarden", func(w *world) { w.restic.failBackup = errors.New("disk full") },
			"the backup before the move failed", "nothing was changed on nas"},
		{"extracting the app", "vaultwarden", func(w *world) { w.restic.failRestore = errors.New("pack file damaged") },
			"pack file damaged", "nothing was changed on nas"},
		{"copying its folder", "vaultwarden", func(w *world) { w.machines[serverHost].writeErr = errors.New("no space left on device") },
			"no space left on device", gone},
		{"making the network", "vaultwarden", func(w *world) { w.failOn(serverHost + "/-: network create") }, "the daemon refused", gone},
		{"creating a volume", "vaultwarden", func(w *world) { w.failOn(serverHost + "/-: volume create") }, "create volume", gone},
		{"unpacking the data", "vaultwarden", func(w *world) { w.failOn(serverHost + "/-: run") }, "copy restored data", gone},
		// What arrived is read back and compared with the snapshot's data, file by file.
		{"a file arrives changed", "vaultwarden", arrives(func(p string) { _ = os.WriteFile(p, []byte("bit rot"), 0600) }, "attachments", "a.txt"),
			"is NOT the snapshot's: 1 of", gone},
		{"a file doesn't arrive", "vaultwarden", arrives(func(p string) { _ = os.Remove(p) }, "attachments", "a.txt"),
			"./attachments/a.txt is missing", gone},
		{"the database laid over the volume arrives changed", "vaultwarden", arrives(func(p string) { _ = os.WriteFile(p, []byte("torn"), 0600) }, "db.sqlite3"),
			"./db.sqlite3 differs", gone},
		{"starting it", "vaultwarden", func(w *world) { w.failOn(serverHost + "/vaultwarden: compose up") }, "the daemon refused", gone},
		{"it never answers", "vaultwarden", func(w *world) { w.status = http.StatusServiceUnavailable },
			"didn't answer within", gone},
		{"pointing its name there", "vaultwarden", func(w *world) { w.svc.Publish, w.pubErr = publisher{w}, errors.New("no DNS") },
			"no DNS", gone},
		{"stopping it at home", "vaultwarden", func(w *world) { w.failOn("home/vaultwarden: compose down") }, "the daemon refused", "nothing was changed on nas"},
		{"nextcloud's backup, with its database kept up for the dump", "nextcloud", func(w *world) { w.restic.failBackup = errors.New("disk full") },
			"the backup before the move failed", "nothing was changed on nas"},
		{"nextcloud, with its database already there", "nextcloud", func(w *world) { w.failOn(serverHost + "/nextcloud: compose up -d --quiet-pull") },
			"the daemon refused", gone},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := newWorld(t)
			tc.prep(w)
			err := w.svc.Move(move(tc.app, "nas"))
			wantErr(t, err, tc.wantErr)
			// It was stopped for its snapshot, and is started again whatever failed after that.
			wantErr(t, err, tc.app+" is running on this server again, as before")
			wantErr(t, err, tc.wantSay)
			if w.svc.Publish != nil {
				if got := strings.Join(w.pub, ", "); got != "publish "+tc.app+" nas, publish "+tc.app+" homeserver, unpublish "+tc.app+" nas" {
					t.Errorf("the name wasn't pointed back and the server cleared: %s", got)
				}
			}
			for _, c := range layout.AppContainers(tc.app) {
				if !running(w.home, c) {
					t.Errorf("%s isn't running at home any more", c)
				}
			}
			if found := w.machines[serverHost].has(tc.app); len(found) > 0 {
				t.Errorf("left on the server: %v", found)
			}
			if len(w.state().Apps) != 0 {
				t.Errorf("recorded as moved: %+v", w.state().Apps)
			}
			if _, err := os.Stat(w.repo.Path("backups", "move")); err == nil {
				t.Error("the extracted copy of the app's data was left behind")
			}
		})
	}
}

// arrives has a file of Vaultwarden's volume on the server changed (by change, given its path)
// after it was unpacked there and before hsctl reads the volume back: a copy that went wrong
// without an error.
func arrives(change func(path string), file ...string) func(w *world) {
	return func(w *world) {
		w.onDocker = func(host, _ string, args []string) {
			if host != serverHost || !strings.Contains(strings.Join(args, " "), "sha256sum") {
				return
			}
			p := volume(w.machines[serverHost].state, layout.VaultwardenVolume, file...)
			if _, err := os.Stat(p); err == nil {
				change(p)
			}
		}
	}
}

// TestFailedMoveOverAnOldCopy: an app that came home left a stopped copy on the server. A move
// back there that fails after writing to it takes that copy away, and with it the last trace of
// the app ever having moved: `apps where` must not go on showing a move and a snapshot for an app
// that is at home with nothing kept anywhere.
func TestFailedMoveOverAnOldCopy(t *testing.T) {
	w := newWorld(t)
	w.mustMove(move("vaultwarden", "nas"))
	w.mustMove(move("vaultwarden", "homeserver"))
	if got := w.state().Apps["vaultwarden"]; got.On != relocate.Home || got.Previous != "nas" {
		t.Fatalf("before: %+v", got)
	}
	w.failOn(serverHost + "/vaultwarden: compose up")
	err := w.svc.Move(move("vaultwarden", "nas"))
	wantErr(t, err, "The old copy that was kept there went with it")
	if !running(w.home, "vaultwarden") {
		t.Error("vaultwarden isn't running at home any more")
	}
	if len(w.state().Apps) != 0 {
		t.Errorf("still recorded as moved, with nothing left of the move: %+v", w.state().Apps)
	}
}

// TestMoveFailsLayingTheDatabaseOver: a snapshot taken while Vaultwarden ran has its database as a
// staged copy that is laid over the volume. When that fails on the server, the app — which a move
// with a chosen snapshot never stopped — still runs at home, and the server is left clean.
func TestMoveFailsLayingTheDatabaseOver(t *testing.T) {
	w := newWorld(t)
	if err := w.backup.Run(); err != nil {
		t.Fatal(err)
	}
	// The volume's own unpack starts with find; the staged database's with tar.
	w.failOn(serverHost + "/-: run --rm -i --network none -v vaultwarden_vw-data:/data --entrypoint sh " + itest.Image(w.t, "caddy", "caddy") + " -c tar")
	w.clearLog()
	err := w.svc.Move(relocate.MoveOptions{App: "vaultwarden", To: "nas", Snapshot: w.restic.snaps[0].ID})
	wantErr(t, err, "cannot overlay the Vaultwarden DB")
	wantErr(t, err, "vaultwarden still runs on this server, as before. What was half-made on nas has been removed")
	if w.index("home/vaultwarden: compose down") >= 0 || !running(w.home, "vaultwarden") {
		t.Error("the app was stopped at home, for a move that restores an older snapshot")
	}
	if found := w.machines[serverHost].has("vaultwarden"); len(found) > 0 {
		t.Errorf("left on the server: %v", found)
	}
}

// TestForTheDashboard: what the dashboard asks before it offers anything. An old copy is named
// with the word that deletes it, and asking changes nothing; a login is checked as `server add`
// would; "vps" is offered only while the control plane runs on one.
func TestForTheDashboard(t *testing.T) {
	w := newWorld(t)
	s := w.svc
	if want, losses := s.OldCopy("vaultwarden"); want != "" || losses != nil {
		t.Errorf("an app that never moved has an old copy: %q %q", want, losses)
	}
	w.mustMove(move("vaultwarden", "nas"))
	before := w.state()
	want, losses := s.OldCopy("vaultwarden")
	if want != "vaultwarden" || len(losses) == 0 || !strings.Contains(losses[0], "Delete the stopped copy of vaultwarden on this server") {
		t.Errorf("the old copy at home: %q %q", want, losses)
	}
	if want, _ := s.OldCopy("no-such-app"); want != "" {
		t.Errorf("an unknown app has an old copy: %q", want)
	}
	if after := w.state(); after.Apps["vaultwarden"] != before.Apps["vaultwarden"] {
		t.Errorf("asking about the old copy changed the records: %+v", after.Apps)
	}
	snaps, err := s.Snapshots()
	if err != nil || len(snaps) == 0 || snaps[len(snaps)-1].ID != w.state().Apps["vaultwarden"].Snapshot {
		t.Errorf("the snapshots = %+v, %v; the last should be the one the move took", snaps, err)
	}
	for target, ok := range map[string]bool{
		"ops@nas.example.net": true, "_svc@192.168.1.20": true, "ops@::1": true,
		"nas.example.net": false, "@nas": false, "ops@": false, "Ops@nas": false, "-o@nas": false,
		"ops@nas;id": false, "ops@$(id)": false, "ops@nas box": false, "ops@-oProxyCommand": false, "ops@nas\n--port": false,
	} {
		if err := relocate.ValidTarget(target, 22); (err == nil) != ok {
			t.Errorf("ValidTarget(%q) = %v, want ok=%v", target, err, ok)
		}
	}
	if err := relocate.ValidTarget("ops@nas", 70000); err == nil {
		t.Error("port 70000 is accepted")
	}
	if got := s.VPSHost(); got != "" {
		t.Errorf("a VPS is offered though the control plane isn't on one: %q", got)
	}
	w.vps = "203.0.113.7"
	if got := s.VPSHost(); got != "203.0.113.7" {
		t.Errorf("the VPS = %q, want 203.0.113.7", got)
	}
}
