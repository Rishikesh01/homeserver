//go:build integration

package relocate_test

import (
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Rishikesh01/homeserver/hsctl/internal/backup"
	"github.com/Rishikesh01/homeserver/hsctl/internal/config"
	"github.com/Rishikesh01/homeserver/hsctl/internal/docker"
	"github.com/Rishikesh01/homeserver/hsctl/internal/itest"
	"github.com/Rishikesh01/homeserver/hsctl/internal/layout"
	"github.com/Rishikesh01/homeserver/hsctl/internal/paths"
	"github.com/Rishikesh01/homeserver/hsctl/internal/provision"
	"github.com/Rishikesh01/homeserver/hsctl/internal/relocate"
	"github.com/Rishikesh01/homeserver/hsctl/internal/remote"
	"github.com/Rishikesh01/homeserver/hsctl/internal/stack"
)

// fakeDocker is the docker CLI every machine of the world runs: see testdata/docker.
//
//go:embed testdata/docker
var fakeDocker string

// fakeDF is df on a server: what the test says is free (a file in the machine's Docker state),
// else the real answer.
const fakeDF = `#!/bin/sh
if [ -f "$FAKE_DOCKER_STATE/free-kb" ]; then
	echo "Filesystem 1024-blocks Used Available Capacity Mounted on"
	echo "/dev/fake 0 0 $(cat "$FAKE_DOCKER_STATE/free-kb") 0% /"
	exit 0
fi
PATH=/usr/bin:/bin exec df "$@"
`

const (
	s3Repo     = "s3:https://s3.example.org/bucket/homeserver"
	appDomain  = "home.example.com"
	pgFooter   = "\n" + backup.PgDumpFooter + "\n"
	serverHost = "box.example.net" // server "nas"
	otherHost  = "other.example.net"
	vpsHost    = "vps.example.net"
)

// world is everything outside the code under test: this box's Docker and the servers' (the fake
// docker CLI, each with its own state), the servers' shells and loopback ports, and restic. The
// homeserver checkout is the real stack's compose files. Every docker call lands in the log.
type world struct {
	t    *testing.T
	repo paths.Repo
	dir  string // where the world keeps its files
	bin  string // the fake tools

	home     string              // this box's Docker state
	machines map[string]*machine // the servers, by host name
	web      *httptest.Server    // what answers on a server's published port
	status   int                 // and with what

	restic *fakeRestic
	out    safeBuffer

	svc    *relocate.Service
	backup *backup.Service
	docker *docker.Client
	store  *config.Store
	pub    []string // the Publisher's calls
	pubErr error
	// readyErr is why an app's name couldn't follow it to another server.
	readyErr error
	// pubFail makes one call of the Publisher fail: "publish vaultwarden nas".
	pubFail map[string]error
	vps     string // the host of the control plane's VPS, "" when it doesn't run on one
	// onDocker sees every docker command a server is given, before it runs.
	onDocker func(host, dir string, args []string)
	// onBackup is called as a backup starts; onUnpublish as a name is cleared at a place.
	onBackup, onUnpublish func()
}

// safeBuffer is the output of everything under test: an interrupt's handler writes to it beside
// the move it interrupts.
type safeBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func (b *safeBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}

func (b *safeBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.String()
}

func (b *safeBuffer) Reset() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.b.Reset()
}

// newWorld is a homeserver with its apps running and data in them, VPN mode on, a backup
// repository, and two servers that are on and fit: "nas" is registered, the other isn't.
func newWorld(t *testing.T) *world {
	t.Helper()
	w := &world{t: t, dir: t.TempDir(), machines: map[string]*machine{}, status: http.StatusOK}
	w.repo = itest.CheckoutFolders(t, "caddy", "vaultwarden", "nextcloud", "pihole", "stirling", "it-tools", "imagetools")
	w.bin = filepath.Join(w.dir, "bin")
	for name, body := range map[string]string{"docker": fakeDocker, "df": fakeDF} {
		itest.WriteFile(t, w.bin, name, body)
		if err := os.Chmod(filepath.Join(w.bin, name), 0755); err != nil {
			t.Fatal(err)
		}
	}
	w.home = filepath.Join(w.dir, "home")
	itest.WriteFile(t, w.dir, "log", "")
	itest.WriteFile(t, w.dir, "fail", "")
	// This box's docker is the process's own: the real client finds the fake on PATH.
	t.Setenv("PATH", w.bin+":"+os.Getenv("PATH"))
	for k, v := range w.env("home", w.home) {
		t.Setenv(k, v)
	}

	root := w.repo.Root
	itest.WriteFile(t, root, "caddy/.env", "SERVER_IP=10.0.0.5\nACME_EMAIL=you@example.org\nAPP_DOMAIN="+appDomain+
		"\nCOMPOSE_FILE="+layout.VPNComposeFiles+"\nCF_API_TOKEN=x\n")
	itest.WriteFile(t, root, "vaultwarden/.env", "VW_DOMAIN=https://vault."+appDomain+"\nVW_ADMIN_TOKEN=hash\n")
	itest.WriteFile(t, root, "nextcloud/.env", "POSTGRES_PASSWORD=pg\nREDIS_PASSWORD=rd\nNC_ADMIN_PASSWORD=nc\nNC_TRUSTED_DOMAINS=10.0.0.5\n")
	itest.WriteFile(t, root, "pihole/.env", "PIHOLE_PASSWORD=ph\n")
	itest.WriteFile(t, root, paths.ResticPassword, "pw-123456789\n")
	// The backups are in S3 storage: what a server needs to back the apps up itself.
	itest.WriteFile(t, root, paths.BackupConf, "RESTIC_REPO="+s3Repo+"\n")
	itest.WriteFile(t, root, paths.BackupEnv, "AWS_ACCESS_KEY_ID=key\nAWS_SECRET_ACCESS_KEY=secret\n")
	w.store = config.NewStore(w.repo, config.LocalHost{})
	c := w.store.Loaded()
	c.VPN, c.AppDomain = true, appDomain
	if err := w.store.Save(c); err != nil {
		t.Fatal(err)
	}

	w.docker = docker.New(root)
	w.docker.Stdout, w.docker.Stderr = &w.out, &w.out
	w.restic = &fakeRestic{w: w, clock: time.Date(2026, 3, 1, 3, 0, 0, 0, time.UTC)}
	w.backup = backup.New(w.repo, w.docker, w.restic, nil, nil)
	w.backup.Out, w.backup.Err = &w.out, &w.out
	away := func() map[string]string { return relocate.Away(w.repo) }
	w.backup.Away = away
	w.backup.AwaySince = func() time.Time { return relocate.AwaySince(w.repo) }

	w.web = httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, _ *http.Request) { rw.WriteHeader(w.status) }))
	t.Cleanup(w.web.Close)

	s := relocate.New(w.repo, w.store, w.backup, remote.Local{Root: root, CLI: w.docker}, remote.Keys{Dir: filepath.Join(w.dir, "ssh")})
	s.Out, s.Err = &w.out, &w.out
	s.StartWait, s.Poll = 300*time.Millisecond, 20*time.Millisecond
	s.HomeFree = func() (int64, error) { return 500 << 30, nil }
	s.Connect = func(srv relocate.Server) (relocate.Machine, func(), error) {
		m := w.machines[srv.Host]
		w.note("ssh %s@%s", srv.User, srv.Host)
		if m == nil || m.off {
			return nil, nil, errors.New("dial tcp: connection refused")
		}
		return m, func() {}, nil
	}
	s.VPS = func() (relocate.Server, bool) { return relocate.Server{Host: w.vps, User: "admin"}, w.vps != "" }
	w.svc = s

	for _, host := range []string{serverHost, otherHost, vpsHost} {
		w.machine(host)
	}
	if err := s.AddServer("nas", "ops@"+serverHost, 22); err != nil {
		t.Fatal(err)
	}

	// The stack, running, with data whose version a test can follow from place to place.
	w.homeDocker("", "network", "create", layout.EdgeNetwork)
	for _, app := range []string{"vaultwarden", "nextcloud", "stirling", "it-tools", "imagetools"} {
		w.homeDocker(app, "compose", "up", "-d")
	}
	w.setData("v1")
	w.clearLog()
	return w
}

// env is the environment a machine's docker runs in.
func (w *world) env(name, state string) map[string]string {
	return map[string]string{"FAKE_DOCKER_STATE": state, "FAKE_DOCKER_NAME": name,
		"FAKE_DOCKER_LOG": filepath.Join(w.dir, "log"), "FAKE_DOCKER_FAIL": filepath.Join(w.dir, "fail")}
}

func (w *world) note(format string, a ...any) {
	f, err := os.OpenFile(filepath.Join(w.dir, "log"), os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		w.t.Fatal(err)
	}
	defer f.Close()
	fmt.Fprintf(f, format+"\n", a...)
}

// log is every docker call (and SSH login, backup, restore) so far, in order.
func (w *world) log() []string {
	return strings.Split(strings.TrimSpace(itest.ReadFile(filepath.Join(w.dir, "log"))), "\n")
}

func (w *world) clearLog() { itest.WriteFile(w.t, w.dir, "log", "") }

// index is the position of the first log line starting with prefix, -1 when there is none.
func (w *world) index(prefix string) int {
	return slices.IndexFunc(w.log(), func(l string) bool { return strings.HasPrefix(l, prefix) })
}

// failOn makes the docker calls whose log line starts with one of the prefixes fail.
func (w *world) failOn(prefixes ...string) {
	itest.WriteFile(w.t, w.dir, "fail", strings.Join(prefixes, "\n")+"\n")
}

// homeDocker runs a docker command on this box, for a test's own setup.
func (w *world) homeDocker(dir string, args ...string) {
	w.t.Helper()
	c := exec.Command("docker", args...)
	c.Dir = w.repo.Path(dir)
	if out, err := c.CombinedOutput(); err != nil {
		w.t.Fatalf("docker %s: %v\n%s", strings.Join(args, " "), err, out)
	}
}

// volume is a file in one of a machine's volumes (state is the machine's Docker state).
func volume(state, name string, elem ...string) string {
	return filepath.Join(append([]string{state, "var", "lib", "docker", "volumes", name, "_data"}, elem...)...)
}

// setData writes one version of the apps' data into this box's volumes: Vaultwarden's database
// and a key file, Nextcloud's files and what its database dumps as, Stirling's settings.
func (w *world) setData(v string) {
	w.t.Helper()
	for path, body := range map[string]string{
		volume(w.home, layout.VaultwardenVolume, "db.sqlite3"):                "vault db " + v,
		volume(w.home, layout.VaultwardenVolume, "attachments", "a.txt"):      "attachment " + v,
		volume(w.home, "nextcloud_nc-data", "admin", "files", "note.txt"):     "note " + v,
		volume(w.home, "nextcloud_nc-html", "config", "config.php"):           "<?php // " + v,
		volume(w.home, "nextcloud_db-data-v18", "18", "docker", "PG_VERSION"): "18",
		volume(w.home, "nextcloud_redis-data", "dump.rdb"):                    "cache " + v,
		volume(w.home, "stirling_stirling-config", "settings.yml"):            "settings " + v,
		filepath.Join(w.home, "pgdump"):                                       "CREATE TABLE notes_" + v + "();" + pgFooter,
	} {
		itest.WriteFile(w.t, filepath.Dir(path), filepath.Base(path), body)
	}
}

// state is infra/state/apps.json as it is on disk.
func (w *world) state() relocate.State { return relocate.Load(w.repo) }

// running reports whether a container runs on a machine (state is its Docker state).
func running(state, container string) bool {
	return strings.TrimSpace(itest.ReadFile(filepath.Join(state, "containers", container))) == "running"
}

// ---- the servers ---------------------------------------------------------------

// machine is a server: a home folder, a Docker of its own, and loopback ports that answer when a
// container publishes them.
type machine struct {
	w     *world
	host  string
	root  string // the login user's home
	state string // its Docker's state
	off   bool   // it doesn't answer SSH
	// writeErr makes copying files to it fail.
	writeErr error
	// noRepo: it can't reach the backup repository. noDump: its Nextcloud database can't be dumped.
	noRepo, noDump bool
	mu             sync.Mutex
}

func (w *world) machine(host string) *machine {
	m := &machine{w: w, host: host, root: filepath.Join(w.dir, host, "home"), state: filepath.Join(w.dir, host, "docker")}
	for _, d := range []string{m.root, m.state} {
		if err := os.MkdirAll(d, 0700); err != nil {
			w.t.Fatal(err)
		}
	}
	// What its Nextcloud database dumps as, once Nextcloud runs there.
	itest.WriteFile(w.t, m.state, "pgdump", "CREATE TABLE notes_on_server();"+pgFooter)
	w.machines[host] = m
	return m
}

func (m *machine) Name() string { return m.host }

func (m *machine) command(dir, name string, args ...string) *exec.Cmd {
	c := exec.Command(name, args...)
	c.Dir = filepath.Join(m.root, dir)
	c.Env = append(os.Environ(), "HOME="+m.root)
	for k, v := range m.w.env(m.host, m.state) {
		c.Env = append(c.Env, k+"="+v)
	}
	return c
}

// Write puts files where remote.SSH does: under ~/homeserver/<dir>, the owner's alone.
func (m *machine) Write(dir string, files map[string]string) error {
	if m.writeErr != nil {
		return m.writeErr
	}
	for name, content := range files {
		p := filepath.Join(m.root, relocate.Base, dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
			return err
		}
		if err := os.WriteFile(p, []byte(content), 0600); err != nil {
			return err
		}
	}
	return nil
}

func (m *machine) Docker(dir string, stdin io.Reader, stdout, stderr io.Writer, args ...string) error {
	if m.w.onDocker != nil {
		m.w.onDocker(m.host, dir, args)
	}
	c := m.command(filepath.Join(relocate.Base, dir), "docker", args...)
	c.Stdin, c.Stdout, c.Stderr = stdin, stdout, stderr
	if err := c.Run(); err != nil {
		return err
	}
	// The server's own backup job: what its script does, the fake docker can't.
	if len(args) >= 5 && args[0] == "exec" && args[1] != "-d" && args[len(args)-4] == relocate.JobContainer {
		switch args[len(args)-1] {
		case "check":
			if m.noRepo {
				fmt.Fprintln(stderr, "Fatal: unable to open config file: dial tcp: i/o timeout")
				return errors.New("exit status 1")
			}
		case "once":
			return m.w.restic.takeOn(m)
		}
	}
	return nil
}

// name is what hsctl calls the machine: the name of the server registered at its address.
func (m *machine) name() string {
	for name, srv := range m.w.state().Servers {
		if srv.Host == m.host {
			return name
		}
	}
	return m.host
}

func (m *machine) Run(script string, stdin io.Reader, stdout, stderr io.Writer) error {
	c := m.command("", "sh", "-c", script)
	c.Stdin, c.Stdout, c.Stderr = stdin, stdout, stderr
	return c.Run()
}

// Dial reaches a loopback port of the server: open only while a container publishes it there.
func (m *machine) Dial(addr string) (net.Conn, error) {
	_, port, _ := net.SplitHostPort(addr)
	if !strings.HasPrefix(addr, "127.0.0.1:") || itest.ReadFile(filepath.Join(m.state, "ports", port)) == "" {
		return nil, errors.New("connection refused")
	}
	return net.Dial("tcp", strings.TrimPrefix(m.w.web.URL, "http://"))
}

func (m *machine) VPNAddr() (string, error) { return "", nil }

// has reports whether anything of the app is on the server: a container, a volume or its folder.
func (m *machine) has(app string) []string {
	var found []string
	for _, c := range layout.AppContainers(app) {
		if itest.ReadFile(filepath.Join(m.state, "containers", c)) != "" {
			found = append(found, "container "+c)
		}
	}
	vols, _ := filepath.Glob(filepath.Join(m.state, "var", "lib", "docker", "volumes", app+"_*"))
	for _, v := range vols {
		found = append(found, "volume "+filepath.Base(v))
	}
	if _, err := os.Stat(filepath.Join(m.root, relocate.Base, app)); err == nil {
		found = append(found, "folder "+app)
	}
	return found
}

// ---- restic ---------------------------------------------------------------------

// fakeRestic is a repository of snapshots kept as plain folders. A backup copies its targets in,
// under the paths restic would store them at; a restore copies out what the include patterns
// match, the way restic matches them. This box's volumes are stored as /var/lib/docker/volumes/…,
// where the real Docker keeps them.
type fakeRestic struct {
	w     *world
	clock time.Time
	snaps []fakeSnap
	// failBackup and failRestore make those commands fail.
	failBackup, failRestore error
	backups                 int
	keys                    []fakeKey
}

type fakeSnap struct {
	ID    string
	Time  time.Time
	dir   string
	Tags  []string
	Host  string
	Paths []string
}

// fakeKey is a key of the repository: the one of this box, or one a server was given.
type fakeKey struct {
	ID      string `json:"id"`
	User    string `json:"userName"`
	Host    string `json:"hostName"`
	Current bool   `json:"current"`
}

// keyHosts lists the servers that hold a key for the repository.
func (r *fakeRestic) keyHosts() []string {
	hosts := []string{}
	for _, k := range r.keys {
		if !k.Current {
			hosts = append(hosts, k.Host)
		}
	}
	sort.Strings(hosts)
	return hosts
}

// takeOn is the backup a server's own job takes: the volumes of its Docker, its Nextcloud's
// database dump when that runs, and Vaultwarden's database beside its volume, stored where the
// job's restic sees them.
func (r *fakeRestic) takeOn(m *machine) error {
	r.w.note("restic backup on %s", m.host)
	if r.failBackup != nil {
		return r.failBackup
	}
	r.backups++
	r.clock = r.clock.Add(24 * time.Hour)
	id := strings.Repeat(fmt.Sprintf("%02x", 0xa0+len(r.snaps)+1), 32)
	snap := fakeSnap{ID: id, Time: r.clock, dir: filepath.Join(r.w.dir, "restic", id), Tags: []string{"apps"}, Host: m.name()}
	vols := filepath.Join(snap.dir, "var", "lib", "docker")
	staging := filepath.Join(snap.dir, "job", "backups", "staging")
	for _, d := range []string{vols, staging} {
		if err := os.MkdirAll(d, 0700); err != nil {
			return err
		}
	}
	if out, err := exec.Command("cp", "-a", filepath.Join(m.state, "var", "lib", "docker", "volumes"), vols).CombinedOutput(); err != nil {
		return fmt.Errorf("%v: %s", err, out)
	}
	_ = os.RemoveAll(filepath.Join(vols, "volumes", "backup_staging"))
	if running(m.state, layout.NextcloudDB) && !m.noDump {
		itest.WriteFile(r.w.t, staging, "nextcloud-db.sql", itest.ReadFile(filepath.Join(m.state, "pgdump")))
	}
	db := filepath.Join(vols, "volumes", layout.VaultwardenVolume, "_data", "db.sqlite3")
	if b, err := os.ReadFile(db); err == nil {
		itest.WriteFile(r.w.t, filepath.Join(staging, "vaultwarden"), "db.sqlite3", string(b))
		_ = os.Remove(db)
	}
	r.snaps = append(r.snaps, snap)
	return nil
}

func (r *fakeRestic) Env(string) []string      { return nil }
func (r *fakeRestic) Installed() bool          { return true }
func (r *fakeRestic) Require() error           { return nil }
func (r *fakeRestic) Version() (string, error) { return "0.18.0", nil }

func (r *fakeRestic) Output(_ string, args ...string) (string, error) {
	if args[0] == "key" {
		switch args[1] {
		case "list":
			b, _ := json.Marshal(append([]fakeKey{{ID: "k0", User: "root", Host: "homeserver", Current: true}}, r.keys...))
			return string(b) + "\n", nil
		case "add":
			k := fakeKey{ID: fmt.Sprintf("k%d", r.backups*100+len(r.keys)+1)}
			for i := 2; i+1 < len(args); i += 2 {
				switch args[i] {
				case "--host":
					k.Host = args[i+1]
				case "--user":
					k.User = args[i+1]
				}
			}
			r.w.note("restic key add %s", k.Host)
			r.keys = append(r.keys, k)
			return "", nil
		case "remove":
			r.keys = slices.DeleteFunc(r.keys, func(k fakeKey) bool { return k.ID == args[2] })
			return "", nil
		}
	}
	if args[0] != "snapshots" {
		return "", fmt.Errorf("fake restic: %v", args)
	}
	type row struct {
		ID    string    `json:"id"`
		Short string    `json:"short_id"`
		Time  time.Time `json:"time"`
		Tags  []string  `json:"tags"`
		Host  string    `json:"hostname"`
		Paths []string  `json:"paths"`
	}
	rows := []row{}
	for _, s := range r.snaps {
		rows = append(rows, row{s.ID, s.ID[:8], s.Time, s.Tags, s.Host, s.Paths})
	}
	b, _ := json.Marshal(rows)
	return string(b) + "\n", nil
}

func (r *fakeRestic) Run(_ string, args ...string) error {
	switch args[0] {
	case "backup":
		r.w.note("restic backup")
		if r.w.onBackup != nil {
			r.w.onBackup()
		}
		if r.failBackup != nil {
			return r.failBackup
		}
		return r.take(args[1:])
	case "restore":
		r.w.note("restic restore %s", args[1])
		if r.failRestore != nil {
			return r.failRestore
		}
		return r.restore(args[1:])
	case "forget":
		r.w.note("restic forget")
		return nil
	}
	return fmt.Errorf("fake restic: %v", args)
}

// stored is the path a file of this box has inside a snapshot.
func (r *fakeRestic) stored(path string) string { return strings.TrimPrefix(path, r.w.home) }

func (r *fakeRestic) take(args []string) error {
	r.backups++
	r.clock = r.clock.Add(24 * time.Hour)
	id := strings.Repeat(fmt.Sprintf("%02x", 0xa0+len(r.snaps)+1), 32)
	snap := fakeSnap{ID: id, Time: r.clock, dir: filepath.Join(r.w.dir, "restic", id)}
	exclude := ""
	for i := 0; i < len(args); i++ {
		switch a := args[i]; {
		case a == "--tag", a == "--retry-lock":
			i++
		case a == "--exclude":
			i++
			exclude = args[i]
		default:
			snap.Paths = append(snap.Paths, r.stored(a))
			dst := filepath.Join(snap.dir, r.stored(a))
			if err := os.MkdirAll(filepath.Dir(dst), 0700); err != nil {
				return err
			}
			if out, err := exec.Command("cp", "-a", a, dst).CombinedOutput(); err != nil {
				return fmt.Errorf("%v: %s", err, out)
			}
		}
	}
	if exclude != "" {
		gone, _ := filepath.Glob(filepath.Join(snap.dir, r.stored(exclude)))
		for _, g := range gone {
			_ = os.Remove(g)
		}
	}
	r.snaps = append(r.snaps, snap)
	return nil
}

func (r *fakeRestic) restore(args []string) error {
	var snap *fakeSnap
	for i := range r.snaps {
		if args[0] == "latest" || r.snaps[i].ID == args[0] {
			snap = &r.snaps[i]
		}
	}
	if snap == nil {
		return fmt.Errorf("no snapshot %s", args[0])
	}
	target, includes := "", []string{}
	for i := 1; i < len(args); i += 2 {
		switch args[i] {
		case "--target":
			target = args[i+1]
		case "--include":
			includes = append(includes, args[i+1])
		}
	}
	return filepath.WalkDir(snap.dir, func(path string, d os.DirEntry, err error) error {
		if err != nil || path == snap.dir {
			return err
		}
		rel := strings.TrimPrefix(path, snap.dir)
		if !slices.ContainsFunc(includes, func(p string) bool { return included(p, rel) }) {
			return nil
		}
		dst := filepath.Join(target, rel)
		if err := os.MkdirAll(filepath.Dir(dst), 0700); err != nil {
			return err
		}
		if out, err := exec.Command("cp", "-a", path, dst).CombinedOutput(); err != nil {
			return fmt.Errorf("%v: %s", err, out)
		}
		if d.IsDir() {
			return filepath.SkipDir // copied whole
		}
		return nil
	})
}

// included matches a path against one of restic's patterns: one starting with / has to match
// from the root; any other matches the path's last elements.
func included(pattern, path string) bool {
	pat := strings.Split(strings.Trim(pattern, "/"), "/")
	elems := strings.Split(strings.Trim(path, "/"), "/")
	if len(pat) > len(elems) || (strings.HasPrefix(pattern, "/") && len(pat) != len(elems)) {
		return false
	}
	elems = elems[len(elems)-len(pat):]
	for i := range pat {
		if ok, _ := filepath.Match(pat[i], elems[i]); !ok {
			return false
		}
	}
	return true
}

// ---- the stack on this box --------------------------------------------------------

// stack is the stack service on the world's checkout, told which apps are away like the real one.
func (w *world) stack() *stack.Service {
	st := stack.New(w.repo, w.docker, w.store, provision.New(w.repo, w.docker))
	st.Out, st.Err = &w.out, &w.out
	st.Away = func() map[string]string { return relocate.Away(w.repo) }
	return st
}

// publisher records what the VPN names were pointed at.
type publisher struct{ w *world }

func (p publisher) Ready(place string) error {
	if place == relocate.Home {
		return nil
	}
	return p.w.readyErr
}

func (p publisher) Publish(app, place string) error {
	call := "publish " + app + " " + place
	p.w.pub = append(p.w.pub, call)
	p.w.note("%s", call)
	if err := p.w.pubFail[call]; err != nil {
		return err
	}
	if place != relocate.Home {
		return p.w.pubErr
	}
	return nil
}

func (p publisher) Unpublish(app, place string) error {
	call := "unpublish " + app + " " + place
	p.w.pub = append(p.w.pub, call)
	p.w.note("%s", call)
	if p.w.onUnpublish != nil {
		p.w.onUnpublish()
	}
	return p.w.pubFail[call]
}
