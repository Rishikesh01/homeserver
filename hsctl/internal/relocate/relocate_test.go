//go:build integration

package relocate_test

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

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

func move(_, to string) relocate.MoveOptions { return relocate.MoveOptions{To: to} }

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
		{"removed once the apps are home: nothing is kept there", func() error {
			w.mustMove(move("", "homeserver"))
			if left := w.machines[serverHost].has("stirling"); len(left) > 0 {
				return fmt.Errorf("left on the server: %v", left)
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
// TestMoveRefusalsAfterTheBackup: what can only be known once the snapshot exists — that it holds
// the app's data, and that the data fits — still stops the move before the server is written to.
// TestMoveThereAndBack follows Vaultwarden to a server and home again: it's stopped at home, its
// data arrives as the backup taken right then holds it, the app answers on the server's loopback
// only, the copy left behind is kept until its name is typed, and coming back can restore a
// snapshot the operator chose (the newest there is, here) instead of the app as it is.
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
	cases := []struct {
		name    string
		prep    func(w *world)
		wantErr string
	}{
		{"the backup", func(w *world) { w.restic.failBackup = errors.New("disk full") }, "the backup before the move failed"},
		{"extracting the app", func(w *world) { w.restic.failRestore = errors.New("pack file damaged") }, "pack file damaged"},
		{"copying its folder", func(w *world) { w.machines[serverHost].writeErr = errors.New("no space left on device") }, "no space left on device"},
		{"making the network", func(w *world) { w.failOn(serverHost + "/-: network create") }, "the daemon refused"},
		{"creating a volume", func(w *world) { w.failOn(serverHost + "/-: volume create") }, "create volume"},
		{"unpacking the data", func(w *world) { w.failOn(serverHost + "/-: run") }, "copy restored data"},
		// What arrived is read back and compared with the snapshot's data, file by file.
		{"a file arrives changed", arrives(func(p string) { _ = os.WriteFile(p, []byte("bit rot"), 0600) }, "attachments", "a.txt"),
			"is NOT the snapshot's: 1 of"},
		{"a file doesn't arrive", arrives(func(p string) { _ = os.Remove(p) }, "attachments", "a.txt"), "./attachments/a.txt is missing"},
		{"the database laid over the volume arrives changed", arrives(func(p string) { _ = os.WriteFile(p, []byte("torn"), 0600) }, "db.sqlite3"),
			"./db.sqlite3 differs"},
		{"starting the first app", func(w *world) { w.failOn(serverHost + "/vaultwarden: compose up") }, "the daemon refused"},
		{"starting the last app, with the others made already", func(w *world) { w.failOn(serverHost + "/imagetools: compose up") }, "the daemon refused"},
		{"it never answers", func(w *world) { w.status = http.StatusServiceUnavailable }, "didn't answer within"},
		{"stopping one at home", func(w *world) { w.failOn("home/stirling: compose down") }, "the daemon refused"},
		{"nextcloud, with its database already there", func(w *world) { w.failOn(serverHost + "/nextcloud: compose up -d --quiet-pull") },
			"the daemon refused"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := newWorld(t)
			w.svc.Publish = publisher{w}
			tc.prep(w)
			err := w.svc.Move(move("", "nas"))
			wantErr(t, err, tc.wantErr)
			// They were stopped for their snapshot, and are started again whatever failed after that.
			wantErr(t, err, "Nothing was moved: the apps run where they did before")
			w.allOn("homeserver", w.home, w.machines[serverHost].state)
			for _, app := range group {
				if found := w.machines[serverHost].has(app); len(found) > 0 {
					t.Errorf("left on the server: %v", found)
				}
			}
			if len(w.pub) != 0 {
				t.Errorf("a name was touched by a move that never happened: %v", w.pub)
			}
			if len(w.state().Apps) != 0 {
				t.Errorf("recorded as moved: %+v", w.state().Apps)
			}
			if _, err := os.Stat(w.repo.Path("backups", "move")); err == nil {
				t.Error("the extracted copy of the apps' data was left behind")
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
