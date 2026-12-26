//go:build integration

package access_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Rishikesh01/homeserver/hsctl/internal/access"
	"github.com/Rishikesh01/homeserver/hsctl/internal/backup"
	"github.com/Rishikesh01/homeserver/hsctl/internal/config"
	"github.com/Rishikesh01/homeserver/hsctl/internal/controlplane"
	"github.com/Rishikesh01/homeserver/hsctl/internal/envfile"
	"github.com/Rishikesh01/homeserver/hsctl/internal/fsutil"
	"github.com/Rishikesh01/homeserver/hsctl/internal/infra"
	"github.com/Rishikesh01/homeserver/hsctl/internal/itest"
	"github.com/Rishikesh01/homeserver/hsctl/internal/layout"
	"github.com/Rishikesh01/homeserver/hsctl/internal/paths"
	"github.com/Rishikesh01/homeserver/hsctl/internal/provider"
	"github.com/Rishikesh01/homeserver/hsctl/internal/remote"
	"github.com/Rishikesh01/homeserver/hsctl/internal/vpn"
)

const (
	cfToken  = "0123456789abcdefghijABCDEFGHIJ0123456789"
	awsKey   = "AKIA" + "ABCDEFGHIJKLMNOP wJalrXUtnFEMI/" + "K7MDENG/bPxRfiCYEXAMPLEKEY"
	nbToken  = "nbp_0123456789abcdefghijABCDEFGHIJ"
	homeIP   = "198.51.100.4" // this line's public address
	vpsIP    = "203.0.113.7"  // the VPS's static IP (the one at AWS)
	doIP     = "203.0.113.8"  // the VPS at DigitalOcean
	mediaIP  = "203.0.113.20" // a server for apps made at AWS (hsctl server create)
	doVPN    = "100.92.0.30"  // and its address on the VPN
	homeVPN  = "100.92.0.10"  // this box on the VPN
	vpsVPN   = "100.92.0.20"  // the VPS on the VPN
	hsctlPAT = "nbp_hsctlServiceUserToken0123456789"
	setupPAT = "nbp_setupTokenSetupTokenSetupToken" // the day-long token the setup call hands out
)

// world is everything outside the code under test: Terraform, the two machines, the control
// plane's API, the public internet's view of the name. Every call lands in log, in order.
type world struct {
	t    *testing.T
	mu   sync.Mutex
	log  []string
	repo paths.Repo

	// Terraform
	vars    map[infra.Root]map[string]any // last planned
	applied map[infra.Root]map[string]any // last applied
	pending map[infra.Root]*infra.Plan
	tearing map[infra.Root]bool           // the pending plan is a teardown
	losses  map[infra.Root][]infra.Change // what the next plan of a root loses
	// onAPI sees the token of every request to NetBird's API.
	onAPI func(token string)
	// tokenLeft is how long hsctl's own token still lasts; zero means most of its year.
	tokenLeft time.Duration

	// The control plane: one database that follows the data wherever it's copied.
	api     *httptest.Server
	owner   bool
	peers   []string
	dataAt  map[string]string // host -> what its volumes hold
	volume  map[string]bool   // host -> the database's volume exists there
	staged  map[string]string // host -> a copy unpacked beside its data, not yet in its place
	cutCopy bool              // a copy breaks off before all of it arrived
	running map[string]bool   // host/project -> up
	joined  map[string]bool   // host -> on the VPN
	pushed  map[string]map[string]string

	// What each provider's API lists today, by "provider/regions" or "provider/plans"; askErr makes
	// every such question fail, askFail only the ones it names.
	lists   map[string][]provider.Option
	asked   int
	askErr  error
	askFail map[string]error

	// failOn makes a machine's docker command fail: the start of its line in the log
	// ("vps/controlplane: compose up").
	failOn string
	// failOnce is failOn for the first such command only.
	failOnce string

	// Apps on other servers (publish_test.go): the names this box's Caddy was last told are away,
	// what each server's public interface carries, the domains its Nextcloud trusts, and what fails.
	moved    map[string]string
	movedErr error
	public   map[string]string // host -> the addresses its default-route interface has, one a line
	trusted  []string
	doorErr  error
	offline  map[string]bool // place -> can't be connected to

	onImport func() // runs when a machine takes the data in
	dnsIP    string // what public DNS answers
	certErr  error
	vpnOn    []vpn.EnableOptions
	backups  int
	// backupErr is what the backup before a move ends with.
	backupErr error

	// planErr makes the plan of a root fail (a token or a zone Terraform can't use).
	planErr map[infra.Root]error
	// wipeOwner: deleting the bundle's data on a machine takes the owner along (the one database
	// of this world is the one being deleted), and with it every token it refused.
	wipeOwner bool
	// badToken is a token the control plane refuses: run out, or another database's.
	badToken string
	// onStep sees every docker command a machine is given, before it runs.
	onStep func(key, line string)
}

func (w *world) note(format string, a ...any) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.log = append(w.log, fmt.Sprintf(format, a...))
}

func (w *world) index(prefix string) int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.IndexFunc(w.log, func(l string) bool { return strings.HasPrefix(l, prefix) })
}

// ---- Terraform ----

func (w *world) Plan(root infra.Root, vars any) (*infra.Plan, error) {
	if err := w.planErr[root]; err != nil {
		return nil, err
	}
	b, _ := json.Marshal(vars)
	var m map[string]any
	_ = json.Unmarshal(b, &m)
	w.vars[root] = m
	p := w.newPlan(root)
	if !jsonEqual(w.applied[root], m) {
		p.Changes = append(p.Changes, infra.Change{Address: string(root) + ".thing", Type: "thing", Action: infra.Update})
	}
	p.Changes = append(p.Changes, w.losses[root]...)
	w.losses[root] = nil
	w.pending[root], w.tearing[root] = p, false
	w.note("plan %s", root)
	return p, nil
}

// newPlan is an empty plan for root, knowing its provider the way the real runner does.
func (w *world) newPlan(root infra.Root) *infra.Plan {
	p := &infra.Plan{Root: root}
	if root.IsProvider() {
		p.Provider, _ = provider.Load(provider.Dir(w.repo.Root), root.Provider())
	}
	return p
}

func (w *world) PlanReplacing(root infra.Root, vars any, addrs ...string) (*infra.Plan, error) {
	p, err := w.Plan(root, vars)
	for _, a := range addrs {
		p.Changes = append(p.Changes, infra.Change{Address: a, Type: "netbird_setup_key", Action: infra.Replace,
			Before: map[string]any{"name": "key"}, After: map[string]any{"name": "key"}})
	}
	if slices.Contains(addrs, "netbird_token.hsctl") {
		w.tokenLeft = 0 // the new one lasts its year
	}
	w.note("replace %s %s", root, strings.Join(addrs, ","))
	return p, err
}

func (w *world) PlanDestroy(root infra.Root) (*infra.Plan, error) {
	p := w.newPlan(root)
	// DigitalOcean's server stands in for one whose resource has no name: its teardown plan then
	// wants the provider's name, whatever the operator is asked to type.
	before := map[string]any{"name": access.VPSName}
	if root == "digitalocean" {
		before = map[string]any{}
	}
	p.Changes = []infra.Change{{Address: p.Provider.Server + ".control_plane",
		Type: p.Provider.Server, Action: infra.Delete, Before: before}}
	w.pending[root], w.tearing[root] = p, true
	w.note("plan-destroy %s", root)
	return p, nil
}

// PlanDestroyBut is a teardown of what NetBird's root made, less what is kept to log in with.
func (w *world) PlanDestroyBut(root infra.Root, keep func(string) bool) (*infra.Plan, error) {
	p := w.newPlan(root)
	for _, addr := range []string{"netbird_group.homeserver", "netbird_token.hsctl", "netbird_group.family"} {
		if !keep(addr) {
			p.Changes = append(p.Changes, infra.Change{Address: addr, Type: "netbird_group", Action: infra.Delete,
				Before: map[string]any{"name": "homeserver"}})
		}
	}
	w.pending[root], w.tearing[root] = p, true
	w.note("plan-destroy %s", root)
	return p, nil
}

func (w *world) Apply(root infra.Root, confirm string) error {
	p := w.pending[root]
	if p == nil {
		return errors.New("no saved plan")
	}
	if want := p.Confirmation(); want != "" && strings.TrimSpace(confirm) != want {
		return &infra.ConfirmError{Want: want, Losses: p.Sentences()}
	}
	if w.applied[root] = w.vars[root]; w.tearing[root] {
		delete(w.applied, root)
	}
	delete(w.pending, root)
	w.note("apply %s", root)
	return nil
}

func (w *world) Outputs(root infra.Root) (map[string]any, error) {
	if root.IsProvider() && root.Server() != "" {
		name, _ := w.applied[root]["name"].(string)
		return map[string]any{"ipv4": serverIP[root], "ssh_user": "admin", "name": name}, nil
	}
	if root.IsProvider() {
		return map[string]any{"ipv4": serverIP[root], "ssh_user": "admin", "name": access.VPSName}, nil
	}
	switch root {
	case infra.NetBird:
		// A key for each machine of the operator's that has a place on the VPN.
		keys := map[string]any{}
		servers, _ := w.applied[root]["app_servers"].([]any)
		for _, name := range servers {
			keys[fmt.Sprint(name)] = "KEY-" + fmt.Sprint(name)
		}
		left := w.tokenLeft
		if left == 0 {
			left = 300 * 24 * time.Hour
		}
		return map[string]any{"homeserver_setup_key": "KEY-HOME", "controlplane_setup_key": "KEY-VPS", "app_server_setup_keys": keys,
			"hsctl_token": hsctlPAT, "hsctl_token_expires": time.Now().Add(left).Format(time.RFC3339)}, nil
	}
	return map[string]any{}, nil
}

// serverIP is the address of the server each provider makes; machines the host it is here.
var (
	serverIP = map[infra.Root]string{"aws": vpsIP, "digitalocean": doIP, "mine": "203.0.113.9", infra.ServerRoot("aws", "media"): mediaIP}
	machines = map[string]host{vpsIP: {name: "vps", vpn: vpsVPN}, doIP: {name: "vps2", vpn: doVPN}, mediaIP: {name: "media"}}
)

func (w *world) Applied(root infra.Root) bool { return w.applied[root] != nil }

func jsonEqual(a, b map[string]any) bool {
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return a != nil && bytes.Equal(x, y)
}

// ---- the machines ----

type host struct {
	w    *world
	name string // "home" or "vps"
	vpn  string
}

func (h host) Name() string { return h.name }

func (h host) Write(dir string, files map[string]string) error {
	if h.name == "home" {
		return remote.Local{Root: h.w.repo.Root}.Write(dir, files)
	}
	h.w.mu.Lock()
	defer h.w.mu.Unlock()
	key := h.name + "/" + dir
	if h.w.pushed[key] == nil {
		h.w.pushed[key] = map[string]string{}
	}
	for n, c := range files {
		h.w.pushed[key][n] = c
	}
	return nil
}

func (h host) Docker(dir string, stdin io.Reader, stdout, _ io.Writer, args ...string) error {
	line := strings.Join(args, " ")
	key := h.name + "/" + dir
	h.w.note("%s: %s", key, line)
	if h.w.onStep != nil {
		h.w.onStep(key, line)
	}
	if h.w.failOn != "" && strings.HasPrefix(key+": "+line, h.w.failOn) {
		return errors.New("the daemon refused")
	}
	if h.w.failOnce != "" && strings.HasPrefix(key+": "+line, h.w.failOnce) {
		h.w.failOnce = ""
		return errors.New("the daemon refused")
	}
	switch {
	case line == "compose config --quiet":
		// A project that was never put on the machine has no folder to read.
		h.w.mu.Lock()
		_, there := h.w.pushed[key]
		h.w.mu.Unlock()
		if !there {
			return errors.New("no such file or directory")
		}
	case strings.Contains(line, "occ config:system:get trusted_domains"):
		if h.w.trusted == nil {
			_, err := io.WriteString(stdout, "[]\n")
			return err
		}
		return json.NewEncoder(stdout).Encode(h.w.trusted)
	case strings.Contains(line, "occ config:system:set trusted_domains"):
		h.w.trusted = append(h.w.trusted, line[strings.Index(line, "--value=")+len("--value="):])
	case strings.Contains(line, ": save;"):
		// The databases and the certificate, as a tar stream.
		return savedTar(stdout, h.w.dataAt[h.name])
	case line == "inspect -f {{.State.Running}} netbird-server":
		_, err := fmt.Fprintln(stdout, h.w.running[h.name+"/controlplane"])
		return err
	case line == "stop netbird-server":
		h.w.running[h.name+"/controlplane"] = false
	case line == "start netbird-server":
		h.w.running[h.name+"/controlplane"] = true
	case strings.Contains(line, "tar -C /data -cf"):
		_, err := io.WriteString(stdout, h.w.dataAt[h.name])
		return err
	case line == "volume inspect "+layout.NetBirdVolume:
		// The database's volume is there from the bundle's first start until it is deleted.
		if !h.w.volume[h.name] {
			return errors.New("no such volume")
		}
	case strings.Contains(line, ": stage;"):
		// Unpacked beside the machine's data, which stays as it is.
		b, err := io.ReadAll(stdin)
		if err != nil || h.w.cutCopy {
			return errors.New("tar: short read")
		}
		// (A backup's copy comes as a real tar stream; a move's is this world's one string.)
		if db, ok := savedDB(b); ok {
			b = []byte(db)
		}
		h.w.staged[h.name] = string(b)
	case strings.Contains(line, ": commit;"):
		h.w.dataAt[h.name], h.w.volume[h.name] = h.w.staged[h.name], true
		delete(h.w.staged, h.name)
		if h.w.onImport != nil {
			h.w.onImport()
		}
	case strings.Contains(line, ": discard;"):
		delete(h.w.staged, h.name)
	case strings.HasPrefix(line, "compose up"):
		h.w.running[key] = true
		if dir == "controlplane" {
			h.w.volume[h.name] = true
		}
		if dir == "netbird-client" {
			h.w.joined[h.name] = true
		}
	case strings.HasPrefix(line, "compose stop"):
		h.w.running[key] = false
	case strings.HasPrefix(line, "compose down"):
		h.w.running[key] = false
		if dir == "netbird-client" {
			h.w.joined[h.name] = false
		}
		if dir == "controlplane" && strings.Contains(line, "-v") {
			h.w.dataAt[h.name], h.w.volume[h.name] = "", false
			if h.w.wipeOwner {
				h.w.owner, h.w.badToken = false, ""
			}
		}
	}
	return nil
}

// Run is the shell on a machine an app was moved to: what its public interface carries, whether
// a folder of hsctl's is there, and deleting one.
func (h host) Run(script string, _ io.Reader, stdout, _ io.Writer) error {
	h.w.note("%s: sh %s", h.name, strings.SplitN(script, "\n", 2)[0])
	if h.w.failOn != "" && strings.HasPrefix(h.name+": sh "+script, h.w.failOn) {
		return errors.New("the shell refused")
	}
	folder := func(after string) string {
		rest := strings.TrimPrefix(script[strings.Index(script, after)+len(after):], "'")
		rest = strings.TrimPrefix(rest, "homeserver-apps/")
		return h.name + "/" + rest[:strings.IndexAny(rest, "'/ ")]
	}
	h.w.mu.Lock()
	defer h.w.mu.Unlock()
	switch {
	case strings.Contains(script, "route show default"):
		_, err := io.WriteString(stdout, h.w.public[h.name])
		return err
	case strings.HasPrefix(script, "test -e "):
		if _, there := h.w.pushed[folder("test -e ")]; !there {
			return errors.New("exit status 1")
		}
	case strings.HasPrefix(script, "rm -rf "):
		delete(h.w.pushed, folder("rm -rf "))
	}
	return nil
}

// Dial reaches the control plane's API, which only answers on the machine that runs it.
func (h host) Dial(string) (net.Conn, error) {
	if !h.w.running[h.name+"/controlplane"] {
		return nil, errors.New("connection refused")
	}
	return net.Dial("tcp", strings.TrimPrefix(h.w.api.URL, "http://"))
}

func (h host) VPNAddr() (string, error) {
	if h.w.joined[h.name] {
		return h.vpn, nil
	}
	return "", nil
}

// ---- NetBird's API ----

func (w *world) serveAPI(rw http.ResponseWriter, r *http.Request) {
	w.note("api %s %s", r.Method, r.URL.Path)
	authed := r.Header.Get("Authorization") != ""
	if w.onAPI != nil {
		w.onAPI(r.Header.Get("Authorization"))
	}
	switch {
	case r.URL.Path == "/api/setup":
		if w.owner {
			rw.WriteHeader(http.StatusPreconditionFailed)
			return
		}
		w.owner, w.badToken = true, "" // a new database: it refuses none of the tokens it hands out
		fmt.Fprint(rw, `{"user_id":"owner-1","personal_access_token":"`+setupPAT+`"}`)
	case !authed:
		rw.WriteHeader(http.StatusUnauthorized)
	case w.badToken != "" && strings.HasSuffix(r.Header.Get("Authorization"), " "+w.badToken):
		rw.WriteHeader(http.StatusUnauthorized)
	case r.URL.Path == "/api/users":
		fmt.Fprint(rw, `[{"id":"owner-1","role":"owner","is_service_user":false},{"id":"svc","role":"admin","is_service_user":true}]`)
	case r.URL.Path == "/api/policies":
		fmt.Fprint(rw, `[]`)
	case r.URL.Path == "/api/peers" && r.Method == http.MethodGet:
		var out []map[string]string
		for _, p := range w.peers {
			out = append(out, map[string]string{"id": "id-" + p, "name": p})
		}
		_ = json.NewEncoder(rw).Encode(out)
	case strings.HasPrefix(r.URL.Path, "/api/peers/") && r.Method == http.MethodDelete:
		w.peers = slices.DeleteFunc(w.peers, func(p string) bool { return "id-"+p == strings.TrimPrefix(r.URL.Path, "/api/peers/") })
	default:
		rw.WriteHeader(http.StatusNotFound)
	}
}

type vpnMode struct{ w *world }

func (v vpnMode) Enable(o vpn.EnableOptions) error {
	v.w.vpnOn = append(v.w.vpnOn, o)
	v.w.note("vpn enable")
	return nil
}

// Moved records which apps this box's Caddy was told run elsewhere.
func (v vpnMode) Moved(away map[string]string) error {
	if v.w.movedErr != nil {
		return v.w.movedErr
	}
	v.w.moved = maps.Clone(away)
	v.w.note("caddy moved %v", away)
	return nil
}

type backupRun struct{ w *world }

func (b backupRun) Run() error { b.w.backups++; b.w.note("backup"); return b.w.backupErr }

type fakeDocker struct{}

// clientStatus is what the fake NetBird client prints for `netbird status --json`.
var clientStatus string

func (fakeDocker) Command(_ string, args ...string) *exec.Cmd {
	if len(args) > 0 && args[0] == "exec" && clientStatus != "" {
		return exec.Command("printf", "%s", clientStatus)
	}
	return exec.Command("true")
}
func (fakeDocker) Require() error                           { return nil }
func (fakeDocker) Output(string, ...string) (string, error) { return "172.30.0.0/16", nil }
func (fakeDocker) BridgeGateway() string                    { return "172.17.0.1" }
func (fakeDocker) ContainerState(string) string             { return "running" }

// setup returns a service over a fresh world, in a repo whose stack is set up, with every token stored.
func setup(t *testing.T) (*access.Service, *world, *config.Store) {
	t.Helper()
	repo := itest.Repo(t)
	itest.WriteFile(t, repo.Root, "caddy/.env", "SERVER_IP=10.0.0.5\nACME_EMAIL=you@example.com\n")
	itest.WriteFile(t, repo.Root, "controlplane/docker-compose.yml", "services: {}\n")
	itest.WriteFile(t, repo.Root, "controlplane/Caddyfile", "# proxy\n")
	itest.WriteFile(t, repo.Root, "netbird-client/docker-compose.yml", "services: {}\n")
	// The providers the repo comes with.
	if err := os.CopyFS(provider.Dir(repo.Root), os.DirFS(provider.Dir(itest.SourceRoot(t)))); err != nil {
		t.Fatal(err)
	}
	w := &world{t: t, repo: repo, vars: map[infra.Root]map[string]any{}, applied: map[infra.Root]map[string]any{},
		pending: map[infra.Root]*infra.Plan{}, tearing: map[infra.Root]bool{}, losses: map[infra.Root][]infra.Change{}, dataAt: map[string]string{},
		volume: map[string]bool{}, staged: map[string]string{},
		running: map[string]bool{}, joined: map[string]bool{}, pushed: map[string]map[string]string{},
		public: map[string]string{}, offline: map[string]bool{},
		peers: []string{"homeserver", "phone", "laptop"}}
	w.api = httptest.NewServer(http.HandlerFunc(w.serveAPI))
	t.Cleanup(w.api.Close)
	store := config.NewStore(repo, config.LocalHost{})
	s := access.New(repo, store, w, fakeDocker{}, vpnMode{w})
	s.Out, s.Err = io.Discard, io.Discard
	s.Backup = backupRun{w}
	s.Local = host{w, "home", homeVPN}
	s.PublicIP = func() (string, error) { return homeIP, nil }
	w.lists, w.askFail = map[string][]provider.Option{}, map[string]error{}
	s.Ask = func(_ context.Context, l *provider.Listing, keys map[string]string) ([]provider.Option, error) {
		w.asked++
		if w.askErr != nil {
			return nil, w.askErr
		}
		id := "aws"
		switch {
		case strings.Contains(l.URL, "mine.test"): // a provider a test added (see mineLive)
			id = "mine"
		case l.Auth.Type == "bearer":
			id = "digitalocean"
		}
		if len(keys) == 0 {
			return nil, errors.New("asked without keys")
		}
		if err := w.askFail[id+"/"+l.Items]; err != nil {
			return nil, err
		}
		if got := w.lists[id+"/"+l.Items]; got != nil {
			return got, nil
		}
		// Unless a test says otherwise, a provider offers what its manifest lists.
		p, _ := provider.Load(provider.Dir(repo.Root), id)
		if l.Items == "regions" {
			return p.Regions, nil
		}
		return p.Plans, nil
	}
	s.ConnectVPS = func(ip, user string) (remote.Host, func(), error) {
		w.note("ssh %s@%s", user, ip)
		h, ok := machines[ip]
		if !ok {
			return nil, nil, fmt.Errorf("no machine at %s", ip)
		}
		h.w = w
		return h, func() {}, nil
	}
	s.Resolve = func(string) ([]string, error) { return []string{w.dnsIP}, nil }
	s.CheckCert = func(addr, name string) error { w.note("cert %s %s", name, addr); return w.certErr }
	// NetBird Cloud knows the token the operator made there, and no control plane's own.
	s.CheckToken = func(url, token string) error {
		w.note("token asked at %s", url)
		if token != nbToken {
			return controlplane.ErrNoToken
		}
		return nil
	}
	s.JoinWait, s.Settle = 200*time.Millisecond, 200*time.Millisecond
	for tok, v := range map[access.Token]string{access.Cloudflare: cfToken, "aws": awsKey, access.NetBird: nbToken} {
		if err := s.SetToken(tok, v); err != nil {
			t.Fatal(err)
		}
	}
	return s, w, store
}

func infraEnv(t *testing.T, repo paths.Repo) map[string]string {
	t.Helper()
	kv, err := envfile.Read(repo.Path("infra", ".env"))
	if err != nil {
		t.Fatal(err)
	}
	return kv
}

func selfHosted(on string) access.SetupOptions {
	return access.SetupOptions{On: on, AppDomain: "home.example.com", Domain: "netbird.example.com",
		Email: "owner@example.org", Region: "eu-central-1"}
}

// Tokens are checked before they're stored, kept out of everything but infra/.env (and Caddy's
// settings, for the one it shares), and reported as present or not.
func TestTokens(t *testing.T) {
	s, _, _ := setup(t)
	for _, c := range []struct {
		tok   access.Token
		value string
	}{
		{access.Cloudflare, "short"},
		{"aws", "AKIA" + "ABCDEFGHIJKLMNOP"},
		{"aws", "notakey wJalrXUtnFEMI/" + "K7MDENG/bPxRfiCYEXAMPLEKEY"},
		{"aws", "AKIA" + "ABCDEFGHIJKLMNOP:wJalrXUtnFEMI/" + "K7MDENG/bPxRfiCYEXAMPLEKEY"}, // one value, not two
		{"aws", "AWS_REGION=eu-central-1"},                                                 // not one of its names
		{"digitalocean", "dop_v1_short"},
		{access.NetBird, cfToken},
		{"github", "x"},
	} {
		if err := s.SetToken(c.tok, c.value); err == nil {
			t.Errorf("SetToken(%s, %q) was accepted", c.tok, c.value)
		}
	}
	kv := infraEnv(t, s.Repo)
	if kv["CLOUDFLARE_API_TOKEN"] != cfToken || kv["NB_PAT"] != nbToken || kv["AWS_ACCESS_KEY_ID"] != "" {
		t.Errorf("infra/.env = %v, want the Cloudflare and NetBird tokens and no provider's keys", kv)
	}
	// A provider's keys are in its own file, which only its Terraform is given.
	awsKeys := s.Repo.Path("infra", "state", "aws", "keys.env")
	if kv, _ := envfile.Read(awsKeys); kv["AWS_ACCESS_KEY_ID"] != "AKIA"+"ABCDEFGHIJKLMNOP" || len(kv["AWS_SECRET_ACCESS_KEY"]) != 40 {
		t.Errorf("%s = %v", awsKeys, kv)
	}
	if fi, err := os.Stat(awsKeys); err != nil || fi.Mode().Perm() != 0600 {
		t.Errorf("%s must be readable by its owner only: %v %v", awsKeys, fi, err)
	}
	if caddy, _ := envfile.Read(s.Repo.Path("caddy", ".env")); caddy["CF_API_TOKEN"] != cfToken {
		t.Errorf("Caddy didn't get the Cloudflare token it proves certificates with: %v", caddy)
	}
	if fi, err := os.Stat(s.Repo.Path("infra", ".env")); err != nil || fi.Mode().Perm() != 0600 {
		t.Errorf("infra/.env must be readable by its owner only: %v %v", fi.Mode(), err)
	}
	// On two lines, as AWS shows them.
	if err := s.SetToken("aws", "AKIA"+"ZZZZZZZZZZZZZZZZ\nwJalrXUtnFEMI/"+"K7MDENG/bPxRfiCYEXAMPLEKEY\n"); err != nil {
		t.Error(err)
	}
	// Or by name.
	if err := s.SetToken("digitalocean", "DIGITALOCEAN_TOKEN="+doToken+"\n"); err != nil {
		t.Error(err)
	}
	for _, p := range s.Providers() {
		if !p.HasKeys || p.Problem != "" || !p.Shipped {
			t.Errorf("provider %s: %+v", p.ID, p)
		}
	}
	for _, tok := range access.Tokens {
		if !s.HasToken(tok) {
			t.Errorf("HasToken(%s) = false", tok)
		}
	}
}

// What a setup refuses before it changes anything.
func TestSetupRefusals(t *testing.T) {
	for _, c := range []struct {
		name string
		prep func(*access.Service, *config.Store)
		o    access.SetupOptions
		want string
	}{
		{"no choice", nil, access.SetupOptions{AppDomain: "home.example.com"}, "choose where the control plane runs"},
		{"no app domain", nil, access.SetupOptions{On: "cloud"}, "--app-domain"},
		{"unknown place", nil, access.SetupOptions{On: "moon", AppDomain: "home.example.com"}, "unknown CONTROL_PLANE"},
		{"public name inside the app domain", nil, access.SetupOptions{On: "vps", AppDomain: "home.example.com",
			Domain: "netbird.home.example.com", Email: "o@example.org", Region: "eu-central-1"}, "must be outside the app domain"},
		{"no region", nil, access.SetupOptions{On: "vps", AppDomain: "home.example.com", Domain: "netbird.example.com", Email: "o@example.org"}, "VPS_REGION"},
		{"placeholder email", nil, access.SetupOptions{On: "homeserver", AppDomain: "home.example.com", Domain: "netbird.example.com"}, "email"},
		{"vps to homeserver is a move", func(_ *access.Service, st *config.Store) {
			c := st.Load()
			c.ControlPlane = "vps"
			_ = st.Save(c)
		}, selfHosted("homeserver"), "hsctl controlplane move --to homeserver"},
		{"cloud to vps is a rebuild", func(_ *access.Service, st *config.Store) {
			c := st.Load()
			c.ControlPlane = "cloud"
			_ = st.Save(c)
		}, selfHosted("vps"), "--rebuild"},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, w, store := setup(t)
			if c.prep != nil {
				c.prep(s, store)
			}
			err := s.Setup(c.o)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("Setup = %v, want an error naming %q", err, c.want)
			}
			if len(w.log) != 0 {
				t.Errorf("something was done before the refusal: %v", w.log)
			}
		})
	}
	t.Run("missing tokens are named", func(t *testing.T) {
		s, _, _ := setup(t)
		if err := os.Remove(s.Repo.Path("infra", "state", "aws", "keys.env")); err != nil {
			t.Fatal(err)
		}
		err := s.Setup(selfHosted("vps"))
		if err == nil || !strings.Contains(err.Error(), "the keys for AWS Lightsail") || strings.Contains(err.Error(), "Cloudflare API token") {
			t.Fatalf("Setup = %v, want only the AWS key reported missing", err)
		}
	})
}

// NetBird Cloud: nothing is hosted. The code configures the account, this box joins it, and the
// app names (without an admin dashboard of ours) point at it.
func TestSetupCloud(t *testing.T) {
	s, w, store := setup(t)
	if err := s.Setup(access.SetupOptions{On: "cloud", AppDomain: "home.example.com"}); err != nil {
		t.Fatal(err)
	}
	c := store.Load()
	if c.ControlPlane != "cloud" || c.AppDomain != "home.example.com" {
		t.Errorf("settings = %+v", c)
	}
	if w.Applied("aws") || w.Applied(infra.DNS) {
		t.Error("NetBird Cloud needs no VPS and no public record")
	}
	v := w.applied[infra.NetBird]
	if v["homeserver_ip"] != homeVPN || v["control_plane_on_vps"] != false || v["owner_user_id"] != "" ||
		fmt.Sprint(v["hosts"]) != "[dash vault cloud pihole pdf tools image]" {
		t.Errorf("infra/netbird's variables = %v", v)
	}
	kv := infraEnv(t, s.Repo)
	if kv["NB_MANAGEMENT_URL"] != config.NetBirdCloudURL || kv["NB_PAT"] != hsctlPAT {
		t.Errorf("infra/.env = %v, want NetBird Cloud's API and hsctl's own token", kv)
	}
	client, _ := envfile.Read(s.Repo.Path("netbird-client", ".env"))
	if client["NB_MANAGEMENT_URL"] != config.NetBirdCloudURL || client["NB_SETUP_KEY"] != "KEY-HOME" || client["NB_HOSTNAME"] != "homeserver" {
		t.Errorf("netbird-client/.env = %v", client)
	}
	if len(w.vpnOn) != 1 || w.vpnOn[0].AppDomain != "home.example.com" || w.vpnOn[0].Token != cfToken {
		t.Errorf("Caddy's VPN sites: %+v", w.vpnOn)
	}
	if caddy, _ := envfile.Read(s.Repo.Path("caddy", ".env")); caddy["NETBIRD_ADMIN_UPSTREAM"] != "" {
		t.Errorf("there's no admin dashboard of ours with NetBird Cloud: %v", caddy)
	}
	if w.index("api ") >= 0 {
		t.Errorf("NetBird Cloud's account must be left as it is (no owner, policy or peer calls): %v", w.log)
	}
	// Run again: everything is as it should be, so nothing is applied or restarted.
	before := len(w.log)
	if err := s.Setup(access.SetupOptions{}); err != nil {
		t.Fatal(err)
	}
	for _, l := range w.log[before:] {
		if strings.HasPrefix(l, "apply ") || strings.Contains(l, "compose up") {
			t.Errorf("a second setup changed something: %s", l)
		}
	}
}

// A VPS: the server, the record, the bundle with a fresh owner, NetBird's configuration, both
// machines on the VPN, and the admin dashboard reached over it.
func TestSetupVPS(t *testing.T) {
	s, w, store := setup(t)
	w.dnsIP = vpsIP
	if err := s.Setup(selfHosted("vps")); err != nil {
		t.Fatalf("%v\n%s", err, strings.Join(w.log, "\n"))
	}
	c := store.Load()
	if c.ControlPlane != "vps" || c.NetBirdDomain != "netbird.example.com" || c.DNSZone != "example.com" || c.VPSRegion != "eu-central-1" {
		t.Errorf("settings = %+v", c)
	}
	aws := w.applied["aws"]
	if aws["region"] != "eu-central-1" || aws["plan"] != "small_3_0" || fmt.Sprint(aws["ssh_from"]) != "["+homeIP+"/32]" ||
		!strings.HasPrefix(fmt.Sprint(aws["ssh_public_key"]), "ssh-ed25519 ") {
		t.Errorf("infra/aws's variables = %v", aws)
	}
	if dns := w.applied[infra.DNS]; dns["name"] != "netbird.example.com" || dns["zone"] != "example.com" || dns["ipv4"] != vpsIP {
		t.Errorf("infra/dns's variables = %v", dns)
	}
	nb := w.applied[infra.NetBird]
	if nb["homeserver_ip"] != homeVPN || nb["control_plane_on_vps"] != true || nb["owner_user_id"] != "owner-1" ||
		!strings.Contains(fmt.Sprint(nb["hosts"]), "netbird-admin") {
		t.Errorf("infra/netbird's variables = %v", nb)
	}
	// The order that matters: server, SSH, bundle up, owner, then the record, then NetBird.
	order := []string{"apply aws", "ssh admin@" + vpsIP, "vps/controlplane: compose up", "api POST /api/setup", "apply dns",
		"cert netbird.example.com " + vpsIP + ":443", "apply netbird", "home/netbird-client: compose up", "vps/netbird-client: compose up", "vpn enable"}
	last := -1
	for _, step := range order {
		i := w.index(step)
		if i < 0 || i < last {
			t.Fatalf("step %q is missing or out of order (at %d, after %d):\n%s", step, i, last, strings.Join(w.log, "\n"))
		}
		last = i
	}
	// On the VPS: the public port is 443, the admin listener answers only the VPN and the box
	// itself, and the setup token's switch is off again.
	env := w.pushed["vps/controlplane"][".env"]
	for _, want := range []string{"NB_DOMAIN=netbird.example.com", "NB_HTTPS_PORT=443", "NB_ADMIN_BIND=0.0.0.0",
		"ADMIN_FROM=100.64.0.0/10 172.31.213.1/32 172.17.0.1/32", "NB_ADMIN_URL=https://netbird-admin.home.example.com",
		"NB_SETUP_PAT_ENABLED=false", "ACME_EMAIL=owner@example.org"} {
		if !strings.Contains(env, want) {
			t.Errorf("the VPS's .env lacks %s:\n%s", want, env)
		}
	}
	for _, f := range []string{"docker-compose.yml", "Caddyfile", "config.yaml"} {
		if w.pushed["vps/controlplane"][f] == "" {
			t.Errorf("%s wasn't put on the VPS", f)
		}
	}
	// This box keeps the secrets (for backups and a later move), and only those.
	local, _ := envfile.Read(s.Repo.Path("controlplane", ".env"))
	if len(local["NB_STORE_ENCRYPTION_KEY"]) < 40 || !strings.Contains(env, "NB_STORE_ENCRYPTION_KEY="+local["NB_STORE_ENCRYPTION_KEY"]) {
		t.Errorf("this box must hold the same database key the VPS runs with: %v", local)
	}
	if local["NB_HTTPS_PORT"] != "" {
		t.Errorf("the VPS's settings were written into this box's bundle: %v", local)
	}
	if vc := w.pushed["vps/netbird-client"][".env"]; !strings.Contains(vc, "NB_SETUP_KEY=KEY-VPS") || !strings.Contains(vc, "NB_HOSTNAME=controlplane") ||
		!strings.Contains(vc, "NB_MANAGEMENT_URL=https://netbird.example.com") {
		t.Errorf("the VPS's client settings:\n%s", vc)
	}
	if caddy, _ := envfile.Read(s.Repo.Path("caddy", ".env")); caddy["NETBIRD_ADMIN_UPSTREAM"] != vpsVPN+":8450" {
		t.Errorf("Caddy must reach the admin dashboard over the VPN: %v", caddy)
	}
	if kv := infraEnv(t, s.Repo); kv["NB_PAT"] != hsctlPAT || !strings.HasPrefix(kv["NB_MANAGEMENT_URL"], "http://127.0.0.1:") {
		t.Errorf("infra/.env = %v, want hsctl's own token and the API through a local forward", kv)
	}
	if st := s.LoadState(); st.Servers["aws"] != (access.Server{IP: vpsIP, User: "admin", Name: access.VPSName, Region: "eu-central-1", SSHFrom: homeIP}) || st.Previous != "" {
		t.Errorf("state = %+v", st)
	}
	o := s.Overview()
	if o.Where != "on a VPS" || o.URL != "https://netbird.example.com" || o.VPNAddr != homeVPN || len(o.Hosts) != 8 {
		t.Errorf("Overview = %+v", o)
	}
}

// This box: the bundle runs here on the port the router forwards to, the record is this line's
// address, and a line that can't be reached from outside is explained, not left half-working.
func TestSetupHomeserver(t *testing.T) {
	s, w, store := setup(t)
	w.dnsIP = homeIP
	w.certErr = errors.New("connection timed out")
	err := s.Setup(selfHosted("homeserver"))
	if err == nil || !strings.Contains(err.Error(), "forward TCP 443 → 10.0.0.5:8449") || !strings.Contains(err.Error(), "CGNAT") {
		t.Fatalf("Setup on an unreachable line = %v, want the router and CGNAT explained", err)
	}
	if w.Applied(infra.NetBird) || len(w.vpnOn) != 0 {
		t.Error("nothing may be configured on top of a control plane devices can't reach")
	}
	// Caddy backs off further after every failed attempt, so the wait asks it to try again now.
	if w.index("home/controlplane: compose restart nb-proxy") < 0 {
		t.Errorf("the proxy wasn't asked for its certificate again:\n%s", strings.Join(w.log, "\n"))
	}
	// The ports get forwarded; the same command finishes the job, with the owner made only once.
	w.certErr = nil
	if err := s.Setup(access.SetupOptions{}); err != nil {
		t.Fatalf("%v\n%s", err, strings.Join(w.log, "\n"))
	}
	n := 0
	for _, l := range w.log {
		if l == "api POST /api/setup" {
			n++
		}
	}
	if n != 1 {
		t.Errorf("the owner was made %d times", n)
	}
	if w.Applied("aws") || w.index("ssh ") >= 0 {
		t.Error("no VPS is involved")
	}
	if dns := w.applied[infra.DNS]; dns["ipv4"] != homeIP {
		t.Errorf("the record must be this line's address: %v", dns)
	}
	env, _ := envfile.Read(s.Repo.Path("controlplane", ".env"))
	if env["NB_HTTPS_PORT"] != "8449" || env["NB_ADMIN_BIND"] != "172.17.0.1" ||
		env["ADMIN_FROM"] != "100.64.0.0/10 172.31.213.1/32 172.17.0.1/32 172.30.0.0/16" || env["NB_SETUP_PAT_ENABLED"] != "false" {
		t.Errorf("controlplane/.env = %v", env)
	}
	if caddy, _ := envfile.Read(s.Repo.Path("caddy", ".env")); caddy["NETBIRD_ADMIN_UPSTREAM"] != "host.docker.internal:8450" {
		t.Errorf("caddy/.env = %v", caddy)
	}
	if c := store.Load(); c.ControlPlane != "homeserver" {
		t.Errorf("settings = %+v", c)
	}
}

// From this box to a VPS and back: the data goes along, the old place is kept until its name is
// typed, and a move can be undone.
func TestMove(t *testing.T) {
	s, w, store := setup(t)
	w.dnsIP = homeIP
	if err := s.Setup(selfHosted("homeserver")); err != nil {
		t.Fatal(err)
	}
	w.dataAt["home"] = "the database, key and certificate"

	for _, c := range []struct {
		o    access.MoveOptions
		want string
	}{
		{access.MoveOptions{To: "cloud"}, "homeserver or vps"},
		{access.MoveOptions{To: "homeserver"}, "already runs on the homeserver"},
		{access.MoveOptions{To: "vps", Region: "nowhere"}, "VPS_REGION"},
	} {
		if err := s.Move(c.o); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("Move(%+v) = %v, want %q", c.o, err, c.want)
		}
	}
	if err := s.RemoveOld("homeserver"); err == nil {
		t.Error("there's nothing old to delete before any move")
	}
	// A server nothing uses would be left behind, costing money.
	w.applied["digitalocean"] = map[string]any{}
	if err := s.Move(access.MoveOptions{To: "vps", Region: "eu-central-1"}); err == nil || !strings.Contains(err.Error(), "hsctl infra destroy digitalocean") {
		t.Errorf("Move while a forgotten server stands elsewhere = %v", err)
	}
	delete(w.applied, "digitalocean")
	if w.backups != 0 || len(w.pending) != 0 {
		t.Errorf("a refused move did something: backups %d, plans %v", w.backups, w.pending)
	}

	t.Run("a copy that loses devices stops the move", func(t *testing.T) {
		orig := w.peers
		w.mu.Lock()
		start := len(w.log)
		w.mu.Unlock()
		// The destination comes up knowing fewer devices than the source had.
		w.onImport = func() { w.peers = orig[:1] }
		w.dnsIP = vpsIP
		err := s.Move(access.MoveOptions{To: "vps", Region: "eu-central-1"})
		w.onImport = nil
		w.peers = orig
		if err == nil || !strings.Contains(err.Error(), "3 devices before, 1 after") || !strings.Contains(err.Error(), "untouched") {
			t.Fatalf("Move = %v", err)
		}
		if c := store.Load(); c.ControlPlane != "homeserver" {
			t.Errorf("the settings moved though the move failed: %s", c.ControlPlane)
		}
		w.mu.Lock()
		w.log = w.log[:start]
		w.mu.Unlock()
		w.running["home/controlplane"], w.running["vps/controlplane"] = true, false
		w.dataAt["vps"] = ""
	})

	t.Run("to a VPS", func(t *testing.T) {
		w.dnsIP = vpsIP
		if err := s.Move(access.MoveOptions{To: "vps", Region: "eu-central-1"}); err != nil {
			t.Fatalf("%v\n%s", err, strings.Join(w.log, "\n"))
		}
		if w.backups == 0 {
			t.Error("no backup was taken first")
		}
		if w.dataAt["vps"] != "the database, key and certificate" || w.dataAt["home"] != w.dataAt["vps"] {
			t.Errorf("data: vps=%q home=%q (the old copy must be kept)", w.dataAt["vps"], w.dataAt["home"])
		}
		stop, export, up := w.index("home/controlplane: compose stop"), w.index("home/controlplane: compose --profile tools run --rm -T data tar -C /data -cf"),
			w.index("vps/controlplane: compose up")
		pull := w.index("vps/controlplane: compose pull")
		if !(pull >= 0 && pull < stop && stop < export && export < up) {
			t.Errorf("order: pull %d, stop %d, export %d, up %d\n%s", pull, stop, export, up, strings.Join(w.log, "\n"))
		}
		if w.running["home/controlplane"] || !w.running["vps/controlplane"] {
			t.Errorf("running = %v", w.running)
		}
		if c := store.Load(); c.ControlPlane != "vps" || c.VPSRegion != "eu-central-1" {
			t.Errorf("settings = %+v", c)
		}
		if dns := w.applied[infra.DNS]; dns["ipv4"] != vpsIP || dns["name"] != "netbird.example.com" {
			t.Errorf("the record must follow the move, under the same name: %v", dns)
		}
		if nb := w.applied[infra.NetBird]; nb["control_plane_on_vps"] != true || nb["homeserver_ip"] != homeVPN {
			t.Errorf("infra/netbird = %v", nb)
		}
		if caddy, _ := envfile.Read(s.Repo.Path("caddy", ".env")); caddy["NETBIRD_ADMIN_UPSTREAM"] != vpsVPN+":8450" {
			t.Errorf("caddy/.env = %v", caddy)
		}
		if st := s.LoadState(); st.Previous != "homeserver" || st.MovedAt == "" {
			t.Errorf("state = %+v", st)
		}
		if env := w.pushed["vps/controlplane"][".env"]; !strings.Contains(env, "NB_HTTPS_PORT=443") {
			t.Errorf("the VPS's .env:\n%s", env)
		}
		local, _ := envfile.Read(s.Repo.Path("controlplane", ".env"))
		if !strings.Contains(w.pushed["vps/controlplane"][".env"], "NB_STORE_ENCRYPTION_KEY="+local["NB_STORE_ENCRYPTION_KEY"]) {
			t.Error("the database's key didn't move with the data")
		}
	})

	t.Run("the old copy goes only when its name is typed", func(t *testing.T) {
		var ce *infra.ConfirmError
		if err := s.RemoveOld(""); !errors.As(err, &ce) || ce.Want != "homeserver" || len(ce.Losses) != 1 {
			t.Fatalf("RemoveOld without a name = %v", err)
		}
		if err := s.RemoveOld("vps"); !errors.As(err, &ce) {
			t.Fatalf("RemoveOld with the wrong name = %v", err)
		}
		if w.dataAt["home"] == "" || s.LoadState().Previous != "homeserver" {
			t.Fatal("the old copy was deleted without confirmation")
		}
	})

	t.Run("undo", func(t *testing.T) {
		w.dnsIP = homeIP
		w.dataAt["vps"] = "changed since the move"
		if err := s.Rollback("", false); err != nil {
			t.Fatalf("%v\n%s", err, strings.Join(w.log, "\n"))
		}
		if c := store.Load(); c.ControlPlane != "homeserver" {
			t.Errorf("settings = %+v", c)
		}
		if w.dataAt["home"] != "the database, key and certificate" {
			t.Errorf("a rollback must bring the old data back as it was, got %q", w.dataAt["home"])
		}
		if !w.running["home/controlplane"] || w.running["vps/controlplane"] {
			t.Errorf("running = %v", w.running)
		}
		if w.applied[infra.DNS]["ipv4"] != homeIP || w.applied[infra.NetBird]["control_plane_on_vps"] != false {
			t.Errorf("dns = %v, netbird = %v", w.applied[infra.DNS], w.applied[infra.NetBird])
		}
		if slices.Contains(w.peers, "controlplane") {
			t.Error("the VPS must stop being a device on the VPN")
		}
		if st := s.LoadState(); st.Previous != "vps" {
			t.Errorf("after going back, the VPS is the old place: %+v", st)
		}
	})

	t.Run("deleting the old VPS", func(t *testing.T) {
		var ce *infra.ConfirmError
		if err := s.RemoveOld("homeserver"); !errors.As(err, &ce) || ce.Want != access.VPSName {
			t.Fatalf("RemoveOld with the wrong name = %v", err)
		}
		if w.index("apply aws") >= 0 && w.pending["aws"] == nil {
			t.Fatal("the server was deleted without its name")
		}
		if err := s.RemoveOld(access.VPSName); err != nil {
			t.Fatal(err)
		}
		if w.pending["aws"] != nil {
			t.Error("the teardown plan wasn't carried out")
		}
		if st := s.LoadState(); st.Previous != "" || len(st.Servers) != 0 || w.Applied("aws") {
			t.Errorf("state = %+v", st)
		}
		if err := s.Rollback("", false); err == nil || !strings.Contains(err.Error(), "nothing to go back to") {
			t.Errorf("Rollback after the old place is gone = %v", err)
		}
	})
}

// TestMoveBetweenProviders: the control plane goes from a VPS at one provider straight to a VPS at
// another, with its data; the first server is kept to go back to, and deleted only by name.
func TestMoveBetweenProviders(t *testing.T) {
	s, w, store := setup(t)
	w.dnsIP = vpsIP
	if err := s.Setup(selfHosted("vps")); err != nil {
		t.Fatal(err)
	}
	w.dataAt["vps"] = "the database, key and certificate"
	w.peers = append(w.peers, "controlplane")
	to := access.MoveOptions{To: "vps", Provider: "digitalocean", Region: "fra1"}

	for _, c := range []struct {
		name string
		o    access.MoveOptions
		want string
	}{
		{"the same provider", access.MoveOptions{To: "vps"}, "already runs on a VPS at aws"},
		{"the same provider, named", access.MoveOptions{To: "vps", Provider: "aws", Region: "eu-west-1"}, "already runs on a VPS at aws"},
		{"a provider for a move home", access.MoveOptions{To: "homeserver", Provider: "digitalocean"}, "only goes with --to vps"},
		{"no keys for the new one", to, "the keys for DigitalOcean"},
		{"an unknown one", access.MoveOptions{To: "vps", Provider: "moon", Region: "x"}, `no VPS provider "moon"`},
	} {
		if err := s.Move(c.o); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: Move = %v, want %q", c.name, err, c.want)
		}
	}
	if w.backups != 0 || w.Applied("digitalocean") {
		t.Fatal("a refused move did something")
	}
	if err := s.SetProviderKeys("digitalocean", map[string]string{"DIGITALOCEAN_TOKEN": doToken}); err != nil {
		t.Fatal(err)
	}
	if err := s.Move(access.MoveOptions{To: "vps", Provider: "digitalocean", Region: "eu-central-1"}); err == nil || !strings.Contains(err.Error(), "VPS_REGION") {
		t.Errorf("Move with the old provider's region = %v", err)
	}

	t.Run("there", func(t *testing.T) {
		w.dnsIP = doIP
		// A backup that failed stops the move. One that saved its snapshot with problems that
		// aren't the control plane's (the off-site copy) doesn't.
		w.backupErr = errors.New("the repository is locked")
		if err := s.Move(to); err == nil || !strings.Contains(err.Error(), "so nothing was moved") {
			t.Fatalf("Move after a failed backup = %v", err)
		}
		w.backups = 0
		w.backupErr = &backup.ProblemsError{Problems: []string{"copying it off-site failed"}}
		if err := s.Move(to); err != nil {
			t.Fatalf("%v\n%s", err, strings.Join(w.log, "\n"))
		}
		w.backupErr = nil
		if w.backups != 1 {
			t.Errorf("backups = %d", w.backups)
		}
		if w.dataAt["vps2"] != "the database, key and certificate" || w.dataAt["vps"] != w.dataAt["vps2"] {
			t.Errorf("data: new=%q old=%q (the old copy must be kept)", w.dataAt["vps2"], w.dataAt["vps"])
		}
		if w.running["vps/controlplane"] || !w.running["vps2/controlplane"] || w.joined["vps"] || !w.joined["vps2"] {
			t.Errorf("running = %v, on the VPN = %v", w.running, w.joined)
		}
		if c := store.Load(); c.ControlPlane != "vps" || c.VPSProvider != "digitalocean" || c.VPSRegion != "fra1" || c.VPSPlan != "" {
			t.Errorf("settings = %+v", c)
		}
		if do := w.applied["digitalocean"]; do["region"] != "fra1" || do["plan"] != "s-1vcpu-2gb" {
			t.Errorf("the new server's variables = %v", do)
		}
		if !w.Applied("aws") {
			t.Error("the old server was deleted by the move")
		}
		if w.applied[infra.DNS]["ipv4"] != doIP || w.applied[infra.NetBird]["control_plane_on_vps"] != true {
			t.Errorf("dns = %v, netbird = %v", w.applied[infra.DNS], w.applied[infra.NetBird])
		}
		if slices.Contains(w.peers, "controlplane") {
			t.Error("the old VPS is still a device on the VPN: the new one can't take its name")
		}
		// The old VPS used the one-time key: the new one joins with a new key, made before it tries.
		if key, join := w.index("replace netbird netbird_setup_key.controlplane[0]"), w.index("vps2/netbird-client: compose up"); key < 0 || key > join {
			t.Errorf("a new join key at %d, the new VPS joining at %d\n%s", key, join, strings.Join(w.log, "\n"))
		}
		if caddy, _ := envfile.Read(s.Repo.Path("caddy", ".env")); caddy["NETBIRD_ADMIN_UPSTREAM"] != doVPN+":8450" {
			t.Errorf("caddy/.env = %v", caddy)
		}
		st := s.LoadState()
		if st.Previous != "vps" || st.PreviousProvider != "aws" || st.Old().IP != vpsIP || st.Servers["digitalocean"].Region != "fra1" {
			t.Errorf("state = %+v", st)
		}
		if o := s.Overview(); o.VPSIP != doIP || o.Old.IP != vpsIP || o.OldProvider != "aws" || o.OldName != access.VPSName {
			t.Errorf("overview = %+v", o)
		}
	})

	t.Run("only back while the old copy is kept", func(t *testing.T) {
		before := w.backups
		for _, o := range []access.MoveOptions{{To: "homeserver"}, {To: "vps", Provider: "mine", Region: "x"}} {
			if err := s.Move(o); err == nil || !strings.Contains(err.Error(), "remove-old --confirm "+access.VPSName) {
				t.Errorf("Move(%+v) = %v", o, err)
			}
		}
		// Setting it up again where it is must still work, the old server notwithstanding.
		if err := s.Setup(access.SetupOptions{}); err != nil {
			t.Errorf("Setup again after the move = %v", err)
		}
		if w.backups != before || store.Load().VPSProvider != "digitalocean" {
			t.Error("a refused move did something")
		}
	})

	t.Run("undo", func(t *testing.T) {
		w.dnsIP = vpsIP
		w.dataAt["vps2"] = "changed since the move"
		if err := s.Rollback("", false); err != nil {
			t.Fatalf("%v\n%s", err, strings.Join(w.log, "\n"))
		}
		if c := store.Load(); c.VPSProvider != "aws" || c.VPSRegion != "eu-central-1" || c.ControlPlane != "vps" {
			t.Errorf("settings = %+v", c)
		}
		if w.dataAt["vps"] != "the database, key and certificate" || !w.running["vps/controlplane"] || w.running["vps2/controlplane"] {
			t.Errorf("data = %v, running = %v", w.dataAt, w.running)
		}
		if w.applied["aws"]["region"] != "eu-central-1" || w.applied[infra.DNS]["ipv4"] != vpsIP {
			t.Errorf("aws = %v, dns = %v", w.applied["aws"], w.applied[infra.DNS])
		}
		if st := s.LoadState(); st.Previous != "vps" || st.PreviousProvider != "digitalocean" {
			t.Errorf("state = %+v", st)
		}
	})

	t.Run("deleting the one that was left", func(t *testing.T) {
		var ce *infra.ConfirmError
		if err := s.RemoveOld(""); !errors.As(err, &ce) || ce.Want != access.VPSName {
			t.Fatalf("RemoveOld without the name = %v", err)
		}
		if err := s.RemoveOld(access.VPSName); err != nil {
			t.Fatal(err)
		}
		st := s.LoadState()
		if w.Applied("digitalocean") || !w.Applied("aws") || st.Previous != "" || len(st.Servers) != 1 || st.Servers["aws"].IP != vpsIP {
			t.Errorf("the wrong server went: aws %v, digitalocean %v, state %+v", w.Applied("aws"), w.Applied("digitalocean"), st)
		}
	})
}

// A plan that would delete something nobody asked for is never applied on hsctl's own say-so.
func TestUnexpectedLossNeedsConfirmation(t *testing.T) {
	s, w, _ := setup(t)
	w.dnsIP = vpsIP
	w.losses["aws"] = []infra.Change{{Address: "aws_lightsail_instance.control_plane", Type: "aws_lightsail_instance",
		Action: infra.Replace, Before: map[string]any{"name": access.VPSName}, After: map[string]any{"name": access.VPSName}}}
	var ce *infra.ConfirmError
	if err := s.Setup(selfHosted("vps")); !errors.As(err, &ce) || ce.Want != access.VPSName {
		t.Fatalf("Setup = %v, want the server's name asked for", err)
	}
	if w.Applied("aws") {
		t.Fatal("the plan was applied without confirmation")
	}
	w.losses["aws"] = []infra.Change{{Address: "aws_lightsail_instance.control_plane", Type: "aws_lightsail_instance",
		Action: infra.Replace, Before: map[string]any{"name": access.VPSName}, After: map[string]any{"name": access.VPSName}}}
	o := selfHosted("vps")
	o.Confirm = access.VPSName
	if err := s.Setup(o); err != nil {
		t.Fatal(err)
	}
}

// doToken has the shape of a DigitalOcean personal access token.
var doToken = "dop_v1_" + strings.Repeat("0123456789abcdef", 4)

// The VPS can be made at any provider that has a folder under infra/providers/: the one chosen
// gets the variables every provider takes, with its own default plan, and is the one a later
// teardown goes to. A second server is never made at another provider behind the first one's back.
func TestProviders(t *testing.T) {
	s, w, store := setup(t)
	w.dnsIP = doIP
	o := selfHosted("vps")
	o.Provider, o.Region = "digitalocean", "fra1"
	if err := s.Setup(o); err == nil || !strings.Contains(err.Error(), "the keys for DigitalOcean") {
		t.Fatalf("Setup without the provider's keys = %v", err)
	}
	if len(w.log) != 0 || store.Load().VPSProvider == "digitalocean" {
		t.Fatalf("something was done or saved before the refusal: %v", w.log)
	}
	if err := s.SetProviderKeys("digitalocean", map[string]string{"DIGITALOCEAN_TOKEN": doToken}); err != nil {
		t.Fatal(err)
	}
	if err := s.Setup(o); err != nil {
		t.Fatalf("%v\n%s", err, strings.Join(w.log, "\n"))
	}
	do := w.applied["digitalocean"]
	if do["region"] != "fra1" || do["plan"] != "s-1vcpu-2gb" || do["name"] != access.VPSName || w.Applied("aws") {
		t.Errorf("infra/providers/digitalocean's variables = %v (aws applied: %v)", do, w.Applied("aws"))
	}
	if c := store.Load(); c.VPSProvider != "digitalocean" || c.VPSRegion != "fra1" {
		t.Errorf("settings = %+v", c)
	}
	if st := s.LoadState(); st.Servers["digitalocean"].IP != doIP || len(st.Servers) != 1 {
		t.Errorf("state = %+v", st)
	}
	var chosen []string
	for _, p := range s.Overview().Providers {
		if p.Chosen && p.InUse {
			chosen = append(chosen, p.ID)
		}
	}
	if !slices.Equal(chosen, []string{"digitalocean"}) {
		t.Errorf("providers chosen and in use = %v", chosen)
	}

	// Another provider while that server stands is a move, not a setting.
	other := selfHosted("vps")
	other.Provider = "aws"
	if err := s.Setup(other); err == nil || !strings.Contains(err.Error(), "hsctl controlplane move --to vps --provider aws") {
		t.Fatalf("Setup at a second provider = %v", err)
	}
	if w.Applied("aws") || store.Load().VPSProvider != "digitalocean" {
		t.Error("a second server was started at aws")
	}
	// Unknown ones are named as such.
	other.Provider = "moon"
	if err := s.Setup(other); err == nil || !strings.Contains(err.Error(), `no VPS provider "moon"`) {
		t.Errorf("Setup at an unknown provider = %v", err)
	}

	// One of your own: added, listed, not removable while its server stands, gone afterwards.
	files := map[string][]byte{"provider.json": []byte(`{"name":"Mine","keys":[{"env":"MINE_TOKEN","label":"Token"}],"server":"mine_server"}`),
		"main.tf": []byte(mineTF)}
	if _, err := s.AddProvider("aws", files, true); err == nil {
		t.Error("a provider that comes with hsctl was replaced")
	}
	if _, err := s.AddProvider("mine", map[string][]byte{"provider.json": files["provider.json"], "main.tf": []byte("# nothing")}, false); err == nil ||
		!strings.Contains(err.Error(), `declares no variable "ssh_from"`) || !strings.Contains(err.Error(), `declares no output "ipv4"`) {
		t.Errorf("a provider whose code lacks the contract = %v", err)
	}
	if _, err := s.AddProvider("mine", files, false); err != nil {
		t.Fatal(err)
	}
	if err := s.SetToken("mine", "tok"); err != nil {
		t.Fatal(err)
	}
	w.applied["mine"] = map[string]any{}
	if err := s.RemoveProvider("mine"); err == nil || !strings.Contains(err.Error(), "still standing") {
		t.Errorf("removing a provider whose server stands = %v", err)
	}
	delete(w.applied, "mine")
	if err := s.RemoveProvider("mine"); err != nil {
		t.Fatal(err)
	}
	if fsutil.Exists(s.Repo.Path("infra", "providers", "mine")) || fsutil.Exists(s.Repo.Path("infra", "state", "mine", "keys.env")) {
		t.Error("the removed provider's code or keys are still there")
	}
	if err := s.RemoveProvider("digitalocean"); err == nil {
		t.Error("a provider that comes with hsctl was removed")
	}
}

const mineTF = `terraform {
  backend "local" {}
}
variable "region" {}
variable "plan" {}
variable "name" {}
variable "ssh_public_key" {}
variable "ssh_from" {}
resource "mine_server" "control_plane" {}
output "ipv4" { value = "203.0.113.9" }
output "ssh_user" { value = "root" }
output "name" { value = var.name }
`

// TestLiveListing: the regions and plans offered are the provider's own, asked for with its keys
// and again when the answer is old; the manifest's list is only what's shown before that.
func TestLiveListing(t *testing.T) {
	s, w, store := setup(t)
	find := func(id string) access.ProviderStatus {
		for _, p := range s.Providers() {
			if p.ID == id {
				return p
			}
		}
		t.Fatalf("no provider %s", id)
		return access.ProviderStatus{}
	}
	ids := func(opts []provider.Option) string {
		var out []string
		for _, o := range opts {
			out = append(out, o.ID)
		}
		return strings.Join(out, " ")
	}
	// Without keys nothing is asked, and the manifest's list shows.
	if do := find("digitalocean"); !do.ListedAt.IsZero() || !strings.Contains(ids(do.Regions), "fra1") {
		t.Errorf("digitalocean before its keys: listed %v, regions %s", do.ListedAt, ids(do.Regions))
	}
	// Storing the keys asks straight away.
	w.lists["digitalocean/regions"] = []provider.Option{{ID: "fra1", Name: "Frankfurt 1"}, {ID: "mars1", Name: "Mars 1"}}
	w.lists["digitalocean/sizes"] = []provider.Option{{ID: "s-9vcpu", Name: "Huge"}}
	if err := s.SetProviderKeys("digitalocean", map[string]string{"DIGITALOCEAN_TOKEN": doToken}); err != nil {
		t.Fatal(err)
	}
	do := find("digitalocean")
	if ids(do.Regions) != "fra1 mars1" || ids(do.Plans) != "s-9vcpu" || time.Since(do.ListedAt) > time.Minute {
		t.Errorf("digitalocean after its keys: regions %q, plans %q, listed %v", ids(do.Regions), ids(do.Plans), do.ListedAt)
	}
	if info, err := os.Stat(s.Repo.Path("infra", "state", "digitalocean", "options.json")); err != nil || info.Mode().Perm() != 0600 {
		t.Errorf("the saved list: %v %v", info, err)
	}

	// A fresh list isn't asked for again; an old one is, and so is one that lacks the region wanted.
	asked := w.asked
	if err := s.RefreshProviders(access.ListingAge); err != nil || w.asked != asked {
		t.Errorf("a fresh list was asked for again (%d → %d): %v", asked, w.asked, err)
	}
	if err := s.RefreshProviders(0); err != nil || w.asked != asked+4 {
		t.Errorf("RefreshProviders(0) asked %d times, want 4 (two providers, regions and plans): %v", w.asked-asked, err)
	}
	w.dnsIP = doIP
	o := selfHosted("vps")
	o.Provider, o.Region = "digitalocean", "venus1"
	if err := s.Setup(o); err == nil || !strings.Contains(err.Error(), "fra1, mars1") {
		t.Errorf("Setup in a region the provider doesn't list = %v", err)
	}
	w.lists["digitalocean/regions"] = append(w.lists["digitalocean/regions"], provider.Option{ID: "venus1"})
	if err := s.Setup(o); err != nil {
		t.Fatalf("Setup in a region the provider added since the last list = %v", err)
	}
	if c := store.Load(); c.VPSRegion != "venus1" || w.applied["digitalocean"]["region"] != "venus1" {
		t.Errorf("settings %+v, applied %v", c, w.applied["digitalocean"])
	}

	// A provider that can't be reached: the last list stays, with its date, and the error is told.
	was := find("digitalocean")
	w.askErr = errors.New("no route to host")
	err := s.RefreshProviders(0)
	if err == nil || !strings.Contains(err.Error(), "DigitalOcean's regions couldn't be listed: no route to host") {
		t.Errorf("RefreshProviders while unreachable = %v", err)
	}
	if now := find("digitalocean"); !strings.Contains(now.ListErr, "no route to host") || was.ListErr != "" {
		t.Errorf("why the provider couldn't be asked: before %q, now %q", was.ListErr, now.ListErr)
	}
	if now := find("digitalocean"); ids(now.Regions) != "fra1 mars1 venus1" || !now.ListedAt.Equal(was.ListedAt) {
		t.Errorf("the last list was lost: %q, %v (was %v)", ids(now.Regions), now.ListedAt, was.ListedAt)
	}
	// And a setup still goes by it.
	if err := s.Setup(access.SetupOptions{}); err != nil {
		t.Errorf("Setup while the provider's list can't be refreshed = %v", err)
	}
}

// TestRejoin: a fresh place on the VPN keeps whatever else is in the client's settings: above all
// the image an update pinned it to.
func TestRejoin(t *testing.T) {
	s, w, _ := setup(t)
	w.dnsIP = homeIP
	if err := s.Setup(selfHosted("homeserver")); err != nil {
		t.Fatal(err)
	}
	env := s.Repo.Path("netbird-client", ".env")
	if err := envfile.Upsert(env, "NETBIRD_CLIENT_IMAGE", "netbirdio/netbird:9.9.9"); err != nil {
		t.Fatal(err)
	}
	w.mu.Lock()
	w.log = nil
	w.mu.Unlock()
	if err := s.Rejoin(""); err != nil {
		t.Fatalf("%v\n%s", err, strings.Join(w.log, "\n"))
	}
	kv, _ := envfile.Read(env)
	if kv["NETBIRD_CLIENT_IMAGE"] != "netbirdio/netbird:9.9.9" || kv["NB_SETUP_KEY"] != "KEY-HOME" || kv["NB_MANAGEMENT_URL"] != "https://netbird.example.com" {
		t.Errorf("netbird-client/.env after rejoining = %v", kv)
	}
	if slices.Contains(w.peers, "homeserver") {
		t.Error("the place this server had on the VPN is still listed as a device")
	}
	down, up := w.index("home/netbird-client: compose down -v"), w.index("home/netbird-client: compose up")
	if !(w.index("replace netbird netbird_setup_key.homeserver") >= 0 && down >= 0 && down < up) {
		t.Errorf("a rejoin makes a new key, drops the old identity, then starts the client:\n%s", strings.Join(w.log, "\n"))
	}
}

// TestLink: the overview reports this server's connection as its client describes it right now,
// not merely that it joined once.
func TestLink(t *testing.T) {
	s, _, store := setup(t)
	c := store.Load()
	c.ControlPlane, c.NetBirdURL = config.OnCloud, config.NetBirdCloudURL
	if err := store.Save(c); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { clientStatus = "" })
	for _, tc := range []struct {
		name, status string
		want         access.Link
		words        string
	}{
		{"connected", `{"daemonStatus":"Connected","management":{"connected":true},"signal":{"connected":true},"peers":{"total":3,"connected":1}}`,
			access.Link{Known: true, Connected: true, Management: true, Signal: true, Peers: 3, PeersConnected: 1},
			"connected to the control plane, 1 of 3 devices have a tunnel up"},
		{"the control plane is gone", `{"management":{"connected":false,"error":"context deadline exceeded"},"signal":{"connected":false},"peers":{"total":3,"connected":0}}`,
			access.Link{Known: true, Peers: 3, Problem: "the control plane doesn't answer (context deadline exceeded)"},
			"NOT connected: the control plane doesn't answer (context deadline exceeded)"},
		{"only signal is down", `{"management":{"connected":true},"signal":{"connected":false,"error":"refused"}}`,
			access.Link{Known: true, Management: true, Problem: "its signal service doesn't answer (refused)"},
			"NOT connected: its signal service doesn't answer (refused)"},
		{"the client doesn't answer", "Error: daemon is not running", access.Link{}, "unknown (its client didn't answer)"},
	} {
		clientStatus = tc.status
		got := s.Overview().Link
		if got != tc.want || got.Words() != tc.words {
			t.Errorf("%s: %+v %q, want %+v %q", tc.name, got, got.Words(), tc.want, tc.words)
		}
	}
}

// TestUnreadableState: a state file that can't be read isn't taken for "nothing was ever set up" —
// the next change would point the moved apps' names home and delete their servers' places on the
// VPN — and is never written over.
func TestUnreadableState(t *testing.T) {
	s, _, _ := setup(t)
	path := s.Repo.Path("infra", "state", "access.json")
	if err := access.Check(s.Repo); err != nil {
		t.Fatalf("no state file: %v", err)
	}
	itest.WriteFile(t, s.Repo.Path("infra", "state"), "access.json", `{"names": {"vault": "nas"`)
	if err := access.Check(s.Repo); err == nil || !strings.Contains(err.Error(), "can't be read") {
		t.Errorf("Check = %v", err)
	}
	// Whatever a call does with such a state, it doesn't save it. (Every command refuses to
	// start on it: Check.)
	_ = s.Publish("vaultwarden", "homeserver")
	_ = s.Unpublish("vaultwarden", "nas")
	if got := itest.ReadFile(path); got != `{"names": {"vault": "nas"` {
		t.Errorf("the unreadable state file was written over: %s", got)
	}
}
