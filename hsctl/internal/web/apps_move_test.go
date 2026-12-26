//go:build integration

package web_test

import (
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/Rishikesh01/homeserver/hsctl/internal/config"
	"github.com/Rishikesh01/homeserver/hsctl/internal/envfile"
	"github.com/Rishikesh01/homeserver/hsctl/internal/itest"
	"github.com/Rishikesh01/homeserver/hsctl/internal/jobs"
	"github.com/Rishikesh01/homeserver/hsctl/internal/layout"
	"github.com/Rishikesh01/homeserver/hsctl/internal/paths"
	"github.com/Rishikesh01/homeserver/hsctl/internal/relocate"
)

// fakeMover is where the apps run, as a test says it.
type fakeMover struct {
	on      string // where the apps run; "" is this server
	apart   bool   // not all of them are there
	servers []relocate.ServerStatus
	vps     string
}

// The apps that move in the tests' checkout: the ones that are switched on, but Pi-hole.
var movers = []string{"vaultwarden", "it-tools", "imagetools"}

func (f *fakeMover) Where() []relocate.Placement {
	var out []relocate.Placement
	for _, app := range layout.Apps() {
		p := relocate.Placement{App: app, On: relocate.Home}
		if f.on != "" && slices.Contains(movers, app) && !(f.apart && app == "imagetools") {
			p.On = f.on
		}
		out = append(out, p)
	}
	return out
}

func (f *fakeMover) Group() []string { return movers }

func (f *fakeMover) Place() (string, bool) {
	if f.on == "" {
		return relocate.Home, true
	}
	return f.on, !f.apart
}

func (f *fakeMover) Servers() []relocate.ServerStatus { return f.servers }
func (f *fakeMover) VPSHost() string                  { return f.vps }

// fakeJobs records the jobs the dashboard starts instead of running them.
type fakeJobs struct {
	mu      sync.Mutex
	started []startedJob
}

type startedJob struct {
	slug, title string
	args        []string
}

func (f *fakeJobs) Start(slug, title string, args []string) (jobs.Job, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.started = append(f.started, startedJob{slug, title, args})
	return jobs.Job{ID: fmt.Sprintf("job-%d", len(f.started)), Slug: slug, Title: title}, nil
}
func (f *fakeJobs) Get(string) (jobs.Job, bool) { return jobs.Job{}, false }
func (f *fakeJobs) Running() *jobs.Job          { return nil }

func server(name, user, host string, port int, uses ...string) relocate.ServerStatus {
	return relocate.ServerStatus{Name: name, Server: relocate.Server{Host: host, User: user, Port: port}, Uses: uses}
}

// remoteAccess switches remote access on or off in a checkout, as the settings read it: a
// control plane is chosen, and the app names are served.
func remoteAccess(t *testing.T, repo paths.Repo, on bool) {
	t.Helper()
	cp := ""
	if on {
		cp = "vps"
	}
	place(t, repo, cp, "", "")
	store := config.NewStore(repo, config.LocalHost{})
	c := store.Load()
	c.VPN = on
	if err := store.Save(c); err != nil {
		t.Fatal(err)
	}
	if got := store.Loaded(); got.VPN != on || got.AppDomain != "home.example.com" {
		t.Fatalf("remote access on = %v under %q, want %v under home.example.com", got.VPN, got.AppDomain, on)
	}
}

// A token as Cloudflare makes them; the test's own, never a real one.
const serversToken = "itestServersToken0123456789abcdefghijklm"

// serversTokenStored stores or removes the Cloudflare token for the other servers.
func serversTokenStored(t *testing.T, repo paths.Repo, stored bool) {
	t.Helper()
	v := ""
	if stored {
		v = serversToken
	}
	itest.WriteFile(t, repo.Root, "infra/.env", "CF_SERVERS_API_TOKEN='"+v+"'\n")
}

// The keys of S3 storage as a provider makes them; the tests' own, never real ones.
const (
	s3KeyID  = "AKIAITESTKEY00000001"
	s3Secret = "itestS3SecretKey0123456789abcdefghijklmn"
)

// s3Backups keeps the backups in S3 storage with its keys stored, where a server the apps move to
// reaches them too, or on this server's own disk.
func s3Backups(t *testing.T, repo paths.Repo, on bool) {
	t.Helper()
	if !on {
		itest.WriteFile(t, repo.Root, paths.BackupConf, "RESTIC_REPO="+repo.Path("backups", "restic")+"\n")
		itest.WriteFile(t, repo.Root, paths.BackupEnv, "")
		return
	}
	itest.WriteFile(t, repo.Root, paths.BackupConf, "RESTIC_REPO=s3:https://s3.example.org/bucket/homeserver\n")
	itest.WriteFile(t, repo.Root, paths.BackupEnv, "AWS_ACCESS_KEY_ID="+s3KeyID+"\nAWS_SECRET_ACCESS_KEY="+s3Secret+"\n")
}

var (
	movePanel   = regexp.MustCompile(`(?s)<details class="panel" id="move">.*?\n</details>\n`)
	moveForm    = regexp.MustCompile(`(?s)<form method="post" action="/admin/apps/move".*?</form>`)
	plainOption = regexp.MustCompile(`<option value="([a-z0-9-]*)">([^<]*)</option>`)
	selectOf    = func(id string) *regexp.Regexp {
		return regexp.MustCompile(`(?s)<select class="in" id="` + id + `".*?</select>`)
	}
	appRowOf = func(name string) *regexp.Regexp {
		return regexp.MustCompile(`(?s)<div class="item lead[^"]*">\s*<div class="emoji">[^<]*</div>\s*<div><h4>` + name + ` .*?</div>\n</div>`)
	}
	serverRowOf = func(name string) *regexp.Regexp {
		return regexp.MustCompile(`(?s)<tr><td><b>` + name + `</b></td>.*?</tr>`)
	}
)

// TestAppsMovePage: the Apps page in each state of moving apps. It says where an app runs and
// where its old copy is kept, offers exactly the moves hsctl would carry out, and names what is
// missing before a move is tried.
func TestAppsMovePage(t *testing.T) {
	itest.NeedDocker(t)
	repo := configured(t) // nextcloud, pihole and stirling are switched off
	d := newDash(t, repo, nil)
	d.login()

	var (
		nas     = server("nas", "ops", "nas.example.net", 0)
		busy    = server("nas", "ops", "nas.example.net", 2222, "vaultwarden runs there", "it-tools runs there", "imagetools runs there")
		noRem   = "Remote access isn't set up"
		noToken = "need a Cloudflare token of their own"
		noSrv   = "There's no machine to move an app to yet"
		noS3    = "the backups have to be in S3 storage"
		finish  = ": finish a move that was cut off"
	)
	for _, c := range []struct {
		name          string
		remote, token bool
		local         bool // the backups are on this server's own disk, not in S3 storage
		mover         fakeMover

		wantPlaces []string // the destinations offered, as "id=label"; none: no form
		want, not  []string // what the page says, and doesn't
		rows       map[string][]string
		servers    map[string][]string
	}{
		{name: "nothing moved, nothing set up",
			// Home is offered all the same: it finishes a move home that was cut off.
			wantPlaces: []string{"homeserver=This server — where they are" + finish},
			want:       []string{noRem, noToken, noSrv, `<span class="tag bad">missing</span>`, `href="/admin/remote"`, "Add a machine", "Move the apps to another server", "They run on <b>this server</b>: Passwords, "},
			not:        []string{"Runs on", "old copy", "<table>", "No app can be moved", "is gone for good"},
			rows:       map[string][]string{"Passwords": {`data-body="app=vaultwarden&amp;action=disable"`}}},
		{name: "a machine, remote access off", token: true, mover: fakeMover{servers: []relocate.ServerStatus{nas}},
			wantPlaces: []string{"homeserver=This server — where they are" + finish},
			want:       []string{noRem}, not: []string{noToken, noSrv},
			servers: map[string][]string{"nas": {"<code>ops@nas.example.net</code>", "nothing", "Check", "Remove"}}},
		{name: "a machine, the token missing", remote: true, mover: fakeMover{servers: []relocate.ServerStatus{nas}},
			wantPlaces: []string{"homeserver=This server — where they are" + finish},
			want:       []string{noToken}, not: []string{noRem, noSrv}},
		{name: "a machine and the VPS, the apps at home", remote: true, token: true,
			mover:      fakeMover{servers: []relocate.ServerStatus{nas}, vps: "203.0.113.7"},
			wantPlaces: []string{"nas=nas (nas.example.net)", "vps=The control plane's VPS (203.0.113.7)", "homeserver=This server — where they are" + finish},
			want:       []string{"They run on <b>this server</b>", `<span class="tag ok">stored</span>`},
			not:        []string{noRem, noToken, noSrv, noS3, "Runs on", "is gone for good", "Not all of them"},
			servers:    map[string][]string{"vps": {"<code>203.0.113.7</code>", "Check", "!Remove"}}},
		{name: "everything but the backups in S3 storage", remote: true, token: true, local: true,
			mover: fakeMover{servers: []relocate.ServerStatus{nas}, vps: "203.0.113.7"},
			// No server could back the apps up: none is offered.
			wantPlaces: []string{"homeserver=This server — where they are" + finish},
			want:       []string{noS3, `href="/admin/backup"`}, not: []string{noRem, noToken, noSrv, "brought back as a lost server"}},
		{name: "the apps away, the backups moved out of S3 storage since", remote: true, token: true, local: true,
			mover:      fakeMover{on: "nas", servers: []relocate.ServerStatus{busy}},
			wantPlaces: []string{"homeserver=This server", "nas=nas (nas.example.net) — where they are" + finish + ", or set its backup up again"},
			want:       []string{noS3, "brought back as a lost server"}},
		{name: "the apps away on a machine", remote: true, token: true,
			mover: fakeMover{on: "nas", servers: []relocate.ServerStatus{busy}, vps: "203.0.113.7"},
			// From a machine the only way is home; another machine comes after that.
			wantPlaces: []string{"homeserver=This server", "nas=nas (nas.example.net) — where they are" + finish + ", or set its backup up again"},
			want:       []string{"They run on <b>nas</b>: Passwords, ", "<b>nas is gone for good</b>"},
			not:        []string{"Not all of them"},
			rows: map[string][]string{
				"Passwords": {`<span class="tag">on nas</span>`, "Runs on <b>nas</b>", `<a href="https://vault.home.example.com">https://vault.home.example.com</a>`,
					"It can't be switched here while it is there", "disabled", "!data-post", "!running", "!stopped"},
				"Utilities": {"Runs on <b>nas</b>"}},
			servers: map[string][]string{"nas": {"<code>ops@nas.example.net:2222</code>", "vaultwarden runs there", "Check", "Remove"}}},
		{name: "the apps away, remote access switched off since", token: true,
			mover:      fakeMover{on: "nas", servers: []relocate.ServerStatus{busy}},
			wantPlaces: []string{"homeserver=This server", "nas=nas (nas.example.net) — where they are" + finish + ", or set its backup up again"},
			want:       []string{noRem},
			rows:       map[string][]string{"Passwords": {"Runs on <b>nas</b>.", "!href"}}},
		{name: "not all of them in one place", remote: true, token: true,
			mover:      fakeMover{on: "nas", apart: true, servers: []relocate.ServerStatus{busy}},
			wantPlaces: []string{"homeserver=This server", "nas=nas (nas.example.net) — where they are" + finish + ", or set its backup up again"},
			want:       []string{"Not all of them are in the same place: moving brings them together."},
			rows:       map[string][]string{"Image tool": {"!Runs on"}}},
	} {
		t.Run(c.name, func(t *testing.T) {
			remoteAccess(t, repo, c.remote)
			serversTokenStored(t, repo, c.token)
			s3Backups(t, repo, !c.local)
			mover := c.mover
			d.s.Move = &mover
			resp, page := d.get("/admin/apps")
			if resp.StatusCode != 200 {
				t.Fatalf("the page = %d\n%s", resp.StatusCode, page)
			}
			panel := movePanel.FindString(page)
			if panel == "" {
				t.Fatalf("no collapsed panel to move the apps:\n%s", page)
			}
			for _, w := range c.want {
				if !strings.Contains(page, w) {
					t.Errorf("the page lacks %q", w)
				}
			}
			for _, n := range c.not {
				if strings.Contains(page, n) {
					t.Errorf("the page says %q", n)
				}
			}
			if strings.Contains(page, serversToken) {
				t.Error("the page shows the stored token")
			}

			form := moveForm.FindString(panel)
			if (form != "") != (len(c.wantPlaces) > 0) {
				t.Fatalf("a form to move the apps: %v, want %v", form != "", len(c.wantPlaces) > 0)
			}
			var places []string
			for _, m := range plainOption.FindAllStringSubmatch(selectOf("mvto").FindString(form), -1) {
				places = append(places, strings.ReplaceAll(m[1]+"="+m[2], "&#39;", "'"))
			}
			if !slices.Equal(places, c.wantPlaces) {
				t.Errorf("the places to move to = %q\nwant %q", places, c.wantPlaces)
			}
			// The apps move together: there is nothing to tick, and no snapshot to choose.
			for _, gone := range []string{`name="app"`, `name="snapshot"`, "remove-old"} {
				if strings.Contains(page, gone) {
					t.Errorf("the page still has %s", gone)
				}
			}

			check := func(what, in string, wants []string) {
				t.Helper()
				if in == "" {
					t.Errorf("no %s on the page", what)
					return
				}
				for _, w := range wants {
					if not, ok := strings.CutPrefix(w, "!"); ok {
						if strings.Contains(in, not) {
							t.Errorf("%s says %q:\n%s", what, not, in)
						}
					} else if !strings.Contains(in, w) {
						t.Errorf("%s lacks %q:\n%s", what, w, in)
					}
				}
			}
			for name, wants := range c.rows {
				check("row for "+name, appRowOf(name).FindString(page), wants)
			}
			for name, wants := range c.servers {
				check("server row for "+name, serverRowOf(name).FindString(panel), wants)
			}
		})
	}
}

// TestAppsMoveForms: what the forms about moving apps refuse before hsctl is started, and the
// arguments hsctl gets when they don't.
func TestAppsMoveForms(t *testing.T) {
	itest.NeedDocker(t)
	repo := configured(t)
	d := newDash(t, repo, nil)
	d.login()
	remoteAccess(t, repo, true)
	serversTokenStored(t, repo, true)
	s3Backups(t, repo, true)
	jr := &fakeJobs{}
	d.s.Jobs = jr
	// The apps are at home; two machines and the control plane's VPS can take them.
	d.s.Move = &fakeMover{vps: "203.0.113.7", servers: []relocate.ServerStatus{server("nas", "ops", "nas.example.net", 0), server("box2", "ops", "10.0.0.9", 0)}}

	t.Run("refused", func(t *testing.T) {
		const move, add, check, remove = "/admin/apps/move", "/admin/apps/server/add", "/admin/apps/server/check", "/admin/apps/server/remove"
		for _, c := range []struct {
			name, path string
			form       url.Values
			want       int
			say        string
		}{
			{"move: nowhere", move, url.Values{}, 400, "Choose where to move the apps"},
			{"move: a place that is a flag", move, url.Values{"to": {"--source-gone"}}, 400, "Choose where to move the apps"},
			{"move: a place of two words", move, url.Values{"to": {"nas --source-gone"}}, 400, "Choose where to move the apps"},
			{"move: a place with a command", move, url.Values{"to": {"nas;reboot"}}, 400, "Choose where to move the apps"},
			{"move: a place with a substitution", move, url.Values{"to": {"$(id)"}}, 400, "Choose where to move the apps"},
			{"move: a place that is a path", move, url.Values{"to": {"../nas"}}, 400, "Choose where to move the apps"},
			{"move: a place in capitals", move, url.Values{"to": {"NAS"}}, 400, "Choose where to move the apps"},
			{"move: a place with a line break", move, url.Values{"to": {"nas\n--source-gone"}}, 400, "Choose where to move the apps"},
			{"move: a machine that isn't registered", move, url.Values{"to": {"attic"}}, 400, "The apps can't be moved to attic"},
			{"move: a lost server, with the apps at home", move, url.Values{"to": {"homeserver"}, "gone": {"1"}}, 400, "Leaving a lost server behind"},
			{"move: a lost server, to another one", move, url.Values{"to": {"nas"}, "gone": {"1"}}, 400, "Leaving a lost server behind"},
			{"move: a flag to confirm", move, url.Values{"to": {"nas"}, "confirm": {"nas --source-gone"}}, 400, "nothing was started"},
			{"move: a command to confirm", move, url.Values{"to": {"nas"}, "confirm": {"$(id)"}}, 400, "nothing was started"},

			{"add: no name", add, url.Values{"target": {"ops@nas.example.net"}}, 400, "a server's name is"},
			{"add: a name in capitals", add, url.Values{"name": {"NAS"}, "target": {"ops@nas.example.net"}}, 400, "a server's name is"},
			{"add: a name that is a flag", add, url.Values{"name": {"--port"}, "target": {"ops@nas.example.net"}}, 400, "a server's name is"},
			{"add: a name of two words", add, url.Values{"name": {"nas two"}, "target": {"ops@nas.example.net"}}, 400, "a server's name is"},
			{"add: a name with a command", add, url.Values{"name": {"nas;id"}, "target": {"ops@nas.example.net"}}, 400, "a server's name is"},
			{"add: a name with a space after it", add, url.Values{"name": {"nas "}, "target": {"ops@nas.example.net"}}, 400, "a server's name is"},
			{"add: the name of this server", add, url.Values{"name": {"homeserver"}, "target": {"ops@nas.example.net"}}, 400, "is taken"},
			{"add: the name of the VPS", add, url.Values{"name": {"vps"}, "target": {"ops@nas.example.net"}}, 400, "is taken"},
			{"add: no login", add, url.Values{"name": {"attic"}}, 400, "user@host"},
			{"add: a host without a user", add, url.Values{"name": {"attic"}, "target": {"nas.example.net"}}, 400, "user@host"},
			{"add: a user that is a flag", add, url.Values{"name": {"attic"}, "target": {"-oProxyCommand=id@nas"}}, 400, "user@host"},
			{"add: a host with a command", add, url.Values{"name": {"attic"}, "target": {"ops@nas;reboot"}}, 400, "isn't a host name"},
			{"add: a host with a substitution", add, url.Values{"name": {"attic"}, "target": {"ops@$(id)"}}, 400, "isn't a host name"},
			{"add: a host and a flag", add, url.Values{"name": {"attic"}, "target": {"ops@nas --port 1"}}, 400, "isn't a host name"},
			{"add: a host that is a flag", add, url.Values{"name": {"attic"}, "target": {"ops@-oProxyCommand"}}, 400, "isn't a host name"},
			{"add: a login with a line break", add, url.Values{"name": {"attic"}, "target": {"ops@nas\n"}}, 400, "user@host"},
			{"add: a port that is a word", add, url.Values{"name": {"attic"}, "target": {"ops@nas"}, "port": {"ssh"}}, 400, "the port is a number"},
			{"add: port 0", add, url.Values{"name": {"attic"}, "target": {"ops@nas"}, "port": {"0"}}, 400, "the port is a number"},
			{"add: a port past the last", add, url.Values{"name": {"attic"}, "target": {"ops@nas"}, "port": {"65536"}}, 400, "the port is a number"},
			{"add: a negative port", add, url.Values{"name": {"attic"}, "target": {"ops@nas"}, "port": {"-22"}}, 400, "the port is a number"},
			{"add: a port with a sign", add, url.Values{"name": {"attic"}, "target": {"ops@nas"}, "port": {"+22"}}, 400, "the port is a number"},
			{"add: a port and a flag", add, url.Values{"name": {"attic"}, "target": {"ops@nas"}, "port": {"22 --x"}}, 400, "the port is a number"},

			{"check: no name", check, url.Values{}, 400, "isn't a machine's name"},
			{"check: this server", check, url.Values{"name": {"homeserver"}}, 400, "isn't a machine's name"},
			{"check: a name that is a flag", check, url.Values{"name": {"--help"}}, 400, "isn't a machine's name"},
			{"check: a name with a command", check, url.Values{"name": {"nas;id"}}, 400, "isn't a machine's name"},
			{"remove: no name", remove, url.Values{}, 400, "isn't a machine's name"},
			{"remove: the VPS", remove, url.Values{"name": {"vps"}}, 400, "isn't a machine's name"},
			{"remove: a name of two words", remove, url.Values{"name": {"nas box2"}}, 400, "isn't a machine's name"},
			{"remove: a name that is a path", remove, url.Values{"name": {"../nas"}}, 400, "isn't a machine's name"},
		} {
			resp, body := d.post(c.path, c.form)
			if resp.StatusCode != c.want || !strings.Contains(body, c.say) {
				t.Errorf("%s: %d %q, want %d saying %q", c.name, resp.StatusCode, strings.TrimSpace(body), c.want, c.say)
			}
		}
		// A move to another server is refused while what it needs is missing; the way home isn't.
		for _, missing := range []string{"remote access", "the token"} {
			remoteAccess(t, repo, missing != "remote access")
			serversTokenStored(t, repo, missing != "the token")
			if resp, body := d.post(move, url.Values{"to": {"nas"}}); resp.StatusCode != 400 || !strings.Contains(body, "can't be moved to nas") {
				t.Errorf("without %s, a move to nas: %d %q", missing, resp.StatusCode, body)
			}
		}
		remoteAccess(t, repo, true)
		serversTokenStored(t, repo, true)
		// Opened as a page, each of them leads back to Apps.
		for _, path := range []string{move, add, check, remove, "/admin/apps/token"} {
			if resp, _ := d.get(path); resp.StatusCode != 303 || resp.Header.Get("Location") != "/admin/apps" {
				t.Errorf("GET %s = %d to %q, want a redirect to the page", path, resp.StatusCode, resp.Header.Get("Location"))
			}
		}
		// From another site, none of them is listened to.
		for _, path := range []string{move, add, check, remove, "/admin/apps/token"} {
			if resp, _ := d.do("POST", path, url.Values{"app": {"imagetools"}, "to": {"nas"}, "name": {"nas"}, "value": {serversToken}},
				map[string]string{"Origin": "https://evil.example"}); resp.StatusCode != 403 {
				t.Errorf("POST %s from another site = %d, want 403", path, resp.StatusCode)
			}
		}
		if len(jr.started) != 0 {
			t.Errorf("a refused form started a job: %+v", jr.started)
		}
		if strings.Contains(d.log.String(), "job requested") || strings.Contains(d.log.String(), "removal requested") {
			t.Errorf("a refused form reached hsctl:\n%s", d.log.String())
		}
	})

	t.Run("started", func(t *testing.T) {
		for _, c := range []struct {
			name, path string
			form       url.Values
			slug       string
			title      string
			args       []string
		}{
			{"move to a machine", "/admin/apps/move", url.Values{"to": {"nas"}, "app": {"imagetools"}, "snapshot": {"a1a1a1a1"}},
				"apps-move", "Move the apps to nas", []string{"apps", "move", "--to", "nas"}},
			{"move to the VPS", "/admin/apps/move", url.Values{"to": {"vps"}},
				"apps-move", "Move the apps to vps", []string{"apps", "move", "--to", "vps"}},
			{"finish a move home", "/admin/apps/move", url.Values{"to": {"homeserver"}},
				"apps-move", "Move the apps to this server", []string{"apps", "move", "--to", "homeserver"}},
			{"move again after a run asked for a word", "/admin/apps/move", url.Values{"to": {"nas"}, "confirm": {" box2\n"}},
				"apps-move", "Move the apps to nas", []string{"apps", "move", "--to", "nas", "--confirm", "box2"}},

			{"add a machine", "/admin/apps/server/add", url.Values{"name": {"attic"}, "target": {"ops@nas.example.net"}, "port": {""}},
				"server-add", "Add the machine attic", []string{"server", "add", "attic", "ops@nas.example.net"}},
			{"add a machine by address, on a port", "/admin/apps/server/add", url.Values{"name": {"box-3"}, "target": {"_svc@192.168.1.20"}, "port": {" 2222 "}},
				"server-add", "Add the machine box-3", []string{"server", "add", "box-3", "_svc@192.168.1.20", "--port", "2222"}},
			{"check a machine", "/admin/apps/server/check", url.Values{"name": {"nas"}, "port": {"1"}},
				"server-check", "Check the machine nas", []string{"server", "check", "nas"}},
			{"check the VPS", "/admin/apps/server/check", url.Values{"name": {"vps"}},
				"server-check", "Check the machine vps", []string{"server", "check", "vps"}},
			{"remove a machine", "/admin/apps/server/remove", url.Values{"name": {"box2"}},
				"server-remove", "Remove the machine box2", []string{"server", "remove", "box2"}},
		} {
			t.Run(c.name, func(t *testing.T) {
				before := len(jr.started)
				id := d.startJob(c.path, c.form)
				if len(jr.started) != before+1 {
					t.Fatalf("%d jobs were started, want one", len(jr.started)-before)
				}
				got := jr.started[before]
				if id != fmt.Sprintf("job-%d", before+1) || got.slug != c.slug || got.title != c.title {
					t.Errorf("job %s %q called %q, want %q called %q", id, got.slug, got.title, c.slug, c.title)
				}
				if !slices.Equal(got.args, c.args) {
					t.Errorf("hsctl was started with %q\nwant %q", got.args, c.args)
				}
			})
		}
	})

	// While another operation holds the lock, nothing is started.
	t.Run("busy", func(t *testing.T) {
		lock, err := d.lock.Acquire("a backup", 0)
		if err != nil {
			t.Fatal(err)
		}
		defer lock.Release()
		before := len(jr.started)
		if resp, body := d.post("/admin/apps/move", url.Values{"to": {"nas"}}); resp.StatusCode != 409 || !strings.Contains(body, "a backup") {
			t.Errorf("a move during a backup: %d %q", resp.StatusCode, body)
		}
		if resp, _ := d.post("/admin/apps/token", url.Values{"value": {serversToken}}); resp.StatusCode != 303 {
			t.Errorf("a token during a backup: %d", resp.StatusCode)
		}
		if _, page := d.get("/admin/apps"); !strings.Contains(page, "Not saved") {
			t.Error("a token during a backup wasn't refused on the page")
		}
		if len(jr.started) != before {
			t.Error("a job was started during a backup")
		}
	})
}

// TestAppsServersToken: the Cloudflare token for the other servers is stored from the Apps page,
// and neither the page nor the log ever shows it again.
func TestAppsServersToken(t *testing.T) {
	itest.NeedDocker(t)
	repo := configured(t)
	d := newDash(t, repo, nil)
	d.login()
	jr := &fakeJobs{}
	d.s.Jobs = jr
	stored := func() string {
		kv, _ := envfile.Read(repo.Path("infra", ".env"))
		return kv["CF_SERVERS_API_TOKEN"]
	}
	// This server's own token, which the other servers must not get.
	const own = "itestOwnCloudflareToken0123456789abcdefg"
	itest.WriteFile(t, repo.Root, "infra/.env", "CLOUDFLARE_API_TOKEN='"+own+"'\n")

	for _, c := range []struct {
		name, value string
		wantErr     bool
		say         string
		want        string // what is stored afterwards
	}{
		{"empty", "  ", true, "Not saved — the box was empty.", ""},
		{"not a token", "hello; reboot", true, "Not saved — that doesn&#39;t look like a Cloudflare API token", ""},
		{"this server's own", own, true, "Not saved — that is this server&#39;s own Cloudflare token", ""},
		{"a token of their own", " " + serversToken + "\n", false, "Saved the Cloudflare token for the other servers. It isn&#39;t shown again.", serversToken},
		{"a bad one doesn't replace it", "nope", true, "Not saved", serversToken},
	} {
		t.Run(c.name, func(t *testing.T) {
			resp, body := d.post("/admin/apps/token", url.Values{"value": {c.value}})
			if resp.StatusCode != 303 || resp.Header.Get("Location") != "/admin/apps#move" {
				t.Fatalf("= %d to %q\n%s", resp.StatusCode, resp.Header.Get("Location"), body)
			}
			_, page := d.get("/admin/apps")
			flash := `<div class="flash" role="status">`
			if c.wantErr {
				flash = `<div class="flash err" role="status">`
			}
			if !strings.Contains(page, flash) || !strings.Contains(page, c.say) {
				t.Errorf("the page doesn't say %q (an error: %v):\n%s", c.say, c.wantErr, movePanel.FindString(page))
			}
			if got := stored(); got != c.want {
				t.Errorf("stored %q, want %q", got, c.want)
			}
			tag := `<span class="tag bad">missing</span>`
			if c.want != "" {
				tag = `<span class="tag ok">stored</span>`
			}
			if !strings.Contains(page, "Cloudflare token for the other servers "+tag) {
				t.Errorf("the page doesn't show the token as %s", tag)
			}
			// Shown once, the news is gone on the next visit.
			if _, again := d.get("/admin/apps"); strings.Contains(again, c.say) {
				t.Error("the message is shown twice")
			}
			for _, secret := range []string{serversToken, own} {
				if strings.Contains(page, secret) || strings.Contains(body, secret) || strings.Contains(resp.Header.Get("Set-Cookie"), secret) {
					t.Error("a token came back to the browser")
				}
				if strings.Contains(d.log.String(), secret) {
					t.Errorf("a token is in the log:\n%s", d.log.String())
				}
			}
		})
	}
	if !strings.Contains(d.log.String(), `msg="token stored" kind=cloudflare-servers`) {
		t.Errorf("storing the token wasn't logged:\n%s", d.log.String())
	}
	if len(jr.started) != 0 {
		t.Errorf("storing a token started a job: %+v", jr.started)
	}
}

// TestAppsMoveReal: the page over hsctl's own records, and the jobs run by the real hsctl. The
// machine is one nothing listens on, so each job stops at hsctl's first contact with it: its
// first line shows the arguments, and nothing is changed.
func TestAppsMoveReal(t *testing.T) {
	itest.Hsctl(t)
	itest.NeedRoot(t)
	itest.NeedDocker(t)
	repo := configured(t)
	d := newDash(t, repo, nil)
	d.login()
	remoteAccess(t, repo, true)
	serversTokenStored(t, repo, true)
	const state = `{"servers":{"nas":{"host":"127.0.0.1","user":"ops","port":1}},"apps":{"vaultwarden":{"on":"nas"},"it-tools":{"on":"nas"},"imagetools":{"on":"nas"}}}`
	itest.WriteFile(t, repo.Root, "infra/state/apps.json", state)
	// The backups are where a server reaches them too: what a move to or from one asks for first.
	itest.WriteFile(t, repo.Root, "backup.conf", "RESTIC_REPO=s3:https://s3.example.org/bucket/homeserver\n")

	_, page := d.get("/admin/apps")
	for _, want := range []string{
		"They run on <b>nas</b>: Passwords, ", "<code>ops@127.0.0.1:1</code>", "vaultwarden runs there",
		`<option value="homeserver">This server</option>`, "<b>nas is gone for good</b>",
	} {
		if !strings.Contains(page, want) {
			t.Errorf("the page lacks %q:\n%s", want, movePanel.FindString(page))
		}
	}
	for _, c := range []struct {
		name, path string
		form       url.Values
		cmd, say   string
	}{
		{"move home", "/admin/apps/move", url.Values{"to": {"homeserver"}}, "apps move --to homeserver", "can't log in to nas"},
		// (The snapshot they'd come back as is looked up before the word is asked for; this box has no backups.)
		{"move home without the server", "/admin/apps/move", url.Values{"to": {"homeserver"}, "gone": {"1"}},
			"apps move --to homeserver --source-gone", "no backup password"},
		{"finish a move there", "/admin/apps/move", url.Values{"to": {"nas"}}, "apps move --to nas", "can't be reached"},
		{"check", "/admin/apps/server/check", url.Values{"name": {"nas"}}, "server check nas", "can't log in to nas"},
		{"remove", "/admin/apps/server/remove", url.Values{"name": {"nas"}}, "server remove nas", "nas is still in use: vaultwarden runs there"},
	} {
		t.Run(c.name, func(t *testing.T) {
			st := d.waitJob(d.startJob(c.path, c.form))
			if st.OK {
				t.Errorf("the job succeeded, though the machine can't be reached:\n%s", st.Out)
			}
			if !strings.Contains(st.Out, "$ hsctl "+c.cmd+"\n") || !strings.Contains(st.Out, c.say) {
				t.Errorf("hsctl wasn't started as %q, or didn't say %q:\n%s", "$ hsctl "+c.cmd, c.say, st.Out)
			}
			if got := itest.ReadFile(repo.Path("infra", "state", "apps.json")); got != state {
				t.Errorf("hsctl's records changed:\n%s", got)
			}
		})
	}
}
