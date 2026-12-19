//go:build integration

package web_test

import (
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Rishikesh01/homeserver/hsctl/internal/backup"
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
	apps    map[string]relocate.Placement // the apps that were moved; the rest run at home
	servers []relocate.ServerStatus
	vps     string
	snaps   []backup.Snapshot
	snapErr error
	asked   int // how often the snapshots were listed
}

func (f *fakeMover) Where() []relocate.Placement {
	var out []relocate.Placement
	for _, app := range layout.Apps() {
		p := f.apps[app]
		p.App = app
		if p.On == "" {
			p.On = relocate.Home
		}
		out = append(out, p)
	}
	return out
}

func (f *fakeMover) Servers() []relocate.ServerStatus { return f.servers }
func (f *fakeMover) VPSHost() string                  { return f.vps }

func (f *fakeMover) Snapshots() ([]backup.Snapshot, error) {
	f.asked++
	return f.snaps, f.snapErr
}

// OldCopy asks for a word that isn't the app's name, so the page can only have it from here.
func (f *fakeMover) OldCopy(app string) (string, []string) {
	p := f.apps[app]
	if p.Previous == "" {
		return "", nil
	}
	return "bin-" + app, []string{"Delete the stopped copy of " + app + " on " + p.Previous}
}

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

var (
	movePanel   = regexp.MustCompile(`(?s)<details class="panel" id="move">.*?\n</details>\n`)
	moveForm    = regexp.MustCompile(`(?s)<form method="post" action="/admin/apps/move".*?</form>`)
	oldPanel    = regexp.MustCompile(`(?s)<section class="panel warn" id="old">.*?</section>`)
	appBox      = regexp.MustCompile(`<input type="checkbox" name="app" value="([a-z-]+)" data-to="([a-z0-9 -]*)">`)
	appBoxes    = regexp.MustCompile(`(?s)<div id="mvapps">.*?</div>`)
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
		moved   = "2026-12-01T10:00:00Z"
		older   = backup.Snapshot{ID: strings.Repeat("a1", 32), Short: "a1a1a1a1", Time: time.Date(2026, 11, 30, 3, 0, 0, 0, time.UTC)}
		newer   = backup.Snapshot{ID: strings.Repeat("b2", 32), Short: "b2b2b2b2", Time: time.Date(2026, 12, 1, 3, 0, 0, 0, time.UTC)}
		noRem   = "Remote access isn't set up"
		noToken = "need a Cloudflare token of their own"
		noSrv   = "There's no machine to move an app to yet"
	)
	for _, c := range []struct {
		name          string
		remote, token bool
		mover         fakeMover

		wantApps   []string // the apps that can be moved, as "app>the places it can go to"; none: no form
		wantPlaces []string // the destinations offered, as "id=label"
		wantSnaps  []string // the snapshot choices' values, in order
		want, not  []string // what the page says, and doesn't
		rows       map[string][]string
		old        []string // what the old copies' panel says; none: there is no such panel
		servers    map[string][]string
	}{
		{name: "nothing moved, nothing set up",
			want: []string{noRem, noToken, noSrv, `<span class="tag bad">missing</span>`, `href="/admin/remote"`, "Add a machine", "Move an app to another server"},
			not:  []string{"Runs on", "Its old copy is kept", "<table>", "No app can be moved"},
			rows: map[string][]string{"Passwords": {`data-body="app=vaultwarden&amp;action=disable"`}}},
		{name: "remote access on, the token missing, no machine", remote: true,
			want: []string{noToken, noSrv, `<span class="tag bad">missing</span>`}, not: []string{noRem}},
		{name: "the token stored, no machine", remote: true, token: true,
			want: []string{noSrv, `<span class="tag ok">stored</span>`}, not: []string{noRem, noToken}},
		{name: "a machine, remote access off", token: true, mover: fakeMover{servers: []relocate.ServerStatus{nas}},
			want: []string{noRem}, not: []string{noToken, noSrv},
			servers: map[string][]string{"nas": {"<code>ops@nas.example.net</code>", "nothing", "Check", "Remove"}}},
		{name: "a machine, the token missing", remote: true, mover: fakeMover{servers: []relocate.ServerStatus{nas}},
			want: []string{noToken}, not: []string{noRem, noSrv}},
		{name: "a machine, nothing moved", remote: true, token: true,
			mover:    fakeMover{servers: []relocate.ServerStatus{nas}, snaps: []backup.Snapshot{older, newer}},
			wantApps: []string{"vaultwarden>nas", "it-tools>nas", "imagetools>nas"}, wantPlaces: []string{"nas=nas (nas.example.net)"},
			wantSnaps: []string{"", newer.ID, older.ID},
			want:      []string{"A fresh backup taken now", "(b2b2b2b2)", "(a1a1a1a1)", "<b>Passwords</b><small>on this server</small>"},
			not:       []string{noRem, noToken, noSrv, "Runs on", "Its old copy is kept"}},
		{name: "the control plane's VPS and no machine", remote: true, token: true, mover: fakeMover{vps: "203.0.113.7"},
			wantApps: []string{"vaultwarden>vps", "it-tools>vps", "imagetools>vps"}, wantPlaces: []string{"vps=The control plane's VPS (203.0.113.7)"},
			wantSnaps: []string{""}, not: []string{noSrv},
			servers: map[string][]string{"vps": {"<code>203.0.113.7</code>", "Check", "!Remove"}}},
		{name: "the snapshots can't be listed", remote: true, token: true,
			mover:    fakeMover{servers: []relocate.ServerStatus{nas}, snapErr: errors.New("the backup disk isn't mounted at /mnt/backup\nmount it")},
			wantApps: []string{"vaultwarden>nas", "it-tools>nas", "imagetools>nas"}, wantPlaces: []string{"nas=nas (nas.example.net)"},
			wantSnaps: []string{""}, want: []string{"The older snapshots can't be listed: the backup disk isn&#39;t mounted at /mnt/backup"}, not: []string{"mount it"}},
		{name: "an app away on a machine", remote: true, token: true,
			mover: fakeMover{apps: map[string]relocate.Placement{"vaultwarden": {On: "nas", Previous: "homeserver", MovedAt: moved}},
				servers: []relocate.ServerStatus{server("nas", "ops", "nas.example.net", 2222, "vaultwarden runs there")}, vps: "203.0.113.7"},
			// While its old copy is at home, the only way for it is back.
			wantApps:   []string{"vaultwarden>homeserver", "it-tools>nas vps", "imagetools>nas vps"},
			wantPlaces: []string{"homeserver=This server", "nas=nas (nas.example.net)", "vps=The control plane's VPS (203.0.113.7)"}, wantSnaps: []string{""},
			want: []string{"<b>Passwords</b><small>on nas</small>"},
			rows: map[string][]string{
				"Passwords": {`<span class="tag">on nas</span>`, "Runs on <b>nas</b>", `<a href="https://vault.home.example.com">https://vault.home.example.com</a>`,
					"It can't be switched here while it is there", "Its old copy is kept on this server", "disabled", "!data-post", "!running", "!stopped"},
				"Utilities": {`data-body="app=it-tools&amp;action=disable"`, "!Runs on", "!old copy"}},
			old:     []string{"Passwords: kept on this server since 1 Dec 2026, ", "Delete the stopped copy of vaultwarden on homeserver.", "Type <code>bin-vaultwarden</code> to confirm", `name="app" value="vaultwarden"`, "Delete the old copy"},
			servers: map[string][]string{"nas": {"<code>ops@nas.example.net:2222</code>", "vaultwarden runs there", "Check", "Remove"}}},
		{name: "an app away, remote access switched off since", token: true,
			mover: fakeMover{apps: map[string]relocate.Placement{"vaultwarden": {On: "nas", Previous: "homeserver", MovedAt: moved}},
				servers: []relocate.ServerStatus{nas}},
			wantApps: []string{"vaultwarden>homeserver"}, wantPlaces: []string{"homeserver=This server"}, wantSnaps: []string{""},
			want: []string{noRem},
			rows: map[string][]string{"Passwords": {"Runs on <b>nas</b>.", "!href"}},
			old:  []string{"kept on this server"}},
		{name: "an app on the VPS, its old copy deleted", remote: true, token: true,
			mover: fakeMover{apps: map[string]relocate.Placement{"it-tools": {On: "vps", MovedAt: moved}},
				servers: []relocate.ServerStatus{nas, server("vps", "admin", "203.0.113.7", 0, "it-tools runs there")}, vps: "203.0.113.7"},
			wantApps:   []string{"vaultwarden>nas vps", "it-tools>homeserver nas", "imagetools>nas vps"},
			wantPlaces: []string{"homeserver=This server", "nas=nas (nas.example.net)", "vps=The control plane's VPS (203.0.113.7)"}, wantSnaps: []string{""},
			rows: map[string][]string{"Utilities": {"Runs on <b>vps</b>", `<a href="https://tools.home.example.com">`, "disabled", "!old copy"},
				"Passwords": {`data-body="app=vaultwarden&amp;action=disable"`}},
			servers: map[string][]string{"vps": {"<code>admin@203.0.113.7</code>", "it-tools runs there", "Check", "!Remove"}, "nas": {"Remove"}}},
		{name: "an app back home, its old copy on a machine", remote: true, token: true,
			mover: fakeMover{apps: map[string]relocate.Placement{"vaultwarden": {On: "homeserver", Previous: "nas", MovedAt: moved}},
				servers: []relocate.ServerStatus{server("nas", "ops", "nas.example.net", 0, "the old copy of vaultwarden is kept there")}, vps: "203.0.113.7"},
			wantApps:   []string{"vaultwarden>nas", "it-tools>nas vps", "imagetools>nas vps"},
			wantPlaces: []string{"nas=nas (nas.example.net)", "vps=The control plane's VPS (203.0.113.7)"}, wantSnaps: []string{""},
			rows:    map[string][]string{"Passwords": {"Its old copy is kept on nas", `data-body="app=vaultwarden&amp;action=disable"`, "!Runs on", "!disabled"}},
			old:     []string{"Passwords: kept on nas since 1 Dec 2026, ", "Type <code>bin-vaultwarden</code> to confirm"},
			servers: map[string][]string{"nas": {"the old copy of vaultwarden is kept there"}}},
		{name: "old copies at home and on a machine", remote: true, token: true,
			mover: fakeMover{apps: map[string]relocate.Placement{"vaultwarden": {On: "nas", Previous: "homeserver", MovedAt: moved},
				"it-tools": {On: "homeserver", Previous: "nas", MovedAt: "long ago"}}, servers: []relocate.ServerStatus{nas}},
			wantApps: []string{"vaultwarden>homeserver", "it-tools>nas", "imagetools>nas"}, wantPlaces: []string{"homeserver=This server", "nas=nas (nas.example.net)"},
			wantSnaps: []string{""},
			old: []string{"Passwords: kept on this server since 1 Dec 2026, ", "Utilities: kept on nas since long ago", "Type <code>bin-vaultwarden</code>", "Type <code>bin-it-tools</code>",
				`name="app" value="it-tools"`}},
	} {
		t.Run(c.name, func(t *testing.T) {
			remoteAccess(t, repo, c.remote)
			serversTokenStored(t, repo, c.token)
			mover := c.mover
			d.s.Move = &mover
			resp, page := d.get("/admin/apps")
			if resp.StatusCode != 200 {
				t.Fatalf("the page = %d\n%s", resp.StatusCode, page)
			}
			panel := movePanel.FindString(page)
			if panel == "" {
				t.Fatalf("no collapsed panel to move an app:\n%s", page)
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
			if (form != "") != (len(c.wantApps) > 0) {
				t.Fatalf("a form to move an app: %v, want %v", form != "", len(c.wantApps) > 0)
			}
			var apps, places, snaps []string
			for _, m := range appBox.FindAllStringSubmatch(appBoxes.FindString(form), -1) {
				apps = append(apps, m[1]+">"+m[2])
			}
			for _, m := range plainOption.FindAllStringSubmatch(selectOf("mvto").FindString(form), -1) {
				places = append(places, m[1]+"="+m[2])
			}
			for _, m := range plainOption.FindAllStringSubmatch(selectOf("mvsnap").FindString(form), -1) {
				snaps = append(snaps, m[1])
			}
			for i := range places {
				places[i] = strings.ReplaceAll(places[i], "&#39;", "'")
			}
			if !slices.Equal(apps, c.wantApps) {
				t.Errorf("the apps that can be moved = %q\nwant %q", apps, c.wantApps)
			}
			// Several apps can be ticked at once, and "All of them" ticks every one that can go.
			if all := strings.Contains(form, `<input type="checkbox" id="mvall">`); all != (len(c.wantApps) > 1) {
				t.Errorf("the shortcut to tick all apps: %v, want %v", all, len(c.wantApps) > 1)
			}
			if !slices.Equal(places, c.wantPlaces) {
				t.Errorf("the places to move to = %q\nwant %q", places, c.wantPlaces)
			}
			if !slices.Equal(snaps, c.wantSnaps) {
				t.Errorf("the snapshots to choose from = %q\nwant %q", snaps, c.wantSnaps)
			}
			// The snapshots are only asked for when there is a move to choose one for.
			if want := min(len(c.wantApps), 1); mover.asked != want {
				t.Errorf("the snapshots were listed %d times, want %d", mover.asked, want)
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
			old := oldPanel.FindString(page)
			if (old != "") != (len(c.old) > 0) {
				t.Fatalf("a panel for the old copies: %v, want %v", old != "", len(c.old) > 0)
			}
			if old != "" {
				check("the old copies' panel", old, c.old)
			}
			// Pi-hole and the apps that are switched off are never offered.
			for _, app := range []string{"pihole", "nextcloud", "stirling"} {
				if strings.Contains(form, `value="`+app+`"`) {
					t.Errorf("%s is offered for a move", app)
				}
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
	jr := &fakeJobs{}
	d.s.Jobs = jr
	// vaultwarden is away with its old copy at home, it-tools is back with its old copy on nas,
	// imagetools never moved.
	d.s.Move = &fakeMover{vps: "203.0.113.7", servers: []relocate.ServerStatus{server("nas", "ops", "nas.example.net", 0), server("box2", "ops", "10.0.0.9", 0)},
		apps: map[string]relocate.Placement{"vaultwarden": {On: "nas", Previous: "homeserver"}, "it-tools": {On: "homeserver", Previous: "nas"}}}
	snap := strings.Repeat("a1", 32)

	t.Run("refused", func(t *testing.T) {
		const move, old, add, check, remove = "/admin/apps/move", "/admin/apps/remove-old", "/admin/apps/server/add", "/admin/apps/server/check", "/admin/apps/server/remove"
		for _, c := range []struct {
			name, path string
			form       url.Values
			want       int
			say        string
		}{
			{"move: no app", move, url.Values{"to": {"nas"}}, 400, "Choose the app"},
			{"move: not an app", move, url.Values{"app": {"../../etc"}, "to": {"nas"}}, 400, "Choose the app"},
			{"move: the proxy", move, url.Values{"app": {"caddy"}, "to": {"nas"}}, 400, "Choose the app"},
			{"move: an app and a flag", move, url.Values{"app": {"imagetools --source-gone"}, "to": {"nas"}}, 400, "Choose the app"},
			{"move: an app with a space after it", move, url.Values{"app": {"imagetools "}, "to": {"nas"}}, 400, "Choose the app"},
			{"move: Pi-hole", move, url.Values{"app": {"pihole"}, "to": {"nas"}}, 400, "pihole can't be moved: it answers the home network's DNS"},
			{"move: nowhere", move, url.Values{"app": {"imagetools"}}, 400, "Choose where to move it"},
			{"move: a place that is a flag", move, url.Values{"app": {"imagetools"}, "to": {"--source-gone"}}, 400, "Choose where to move it"},
			{"move: a place of two words", move, url.Values{"app": {"imagetools"}, "to": {"nas --latest"}}, 400, "Choose where to move it"},
			{"move: a place with a command", move, url.Values{"app": {"imagetools"}, "to": {"nas;reboot"}}, 400, "Choose where to move it"},
			{"move: a place with a substitution", move, url.Values{"app": {"imagetools"}, "to": {"$(id)"}}, 400, "Choose where to move it"},
			{"move: a place that is a path", move, url.Values{"app": {"imagetools"}, "to": {"../nas"}}, 400, "Choose where to move it"},
			{"move: a place in capitals", move, url.Values{"app": {"imagetools"}, "to": {"NAS"}}, 400, "Choose where to move it"},
			{"move: a place with a line break", move, url.Values{"app": {"imagetools"}, "to": {"nas\n--latest"}}, 400, "Choose where to move it"},
			{"move: a machine that isn't registered", move, url.Values{"app": {"imagetools"}, "to": {"attic"}}, 400, "imagetools can't be moved to attic"},
			{"move: to where it runs", move, url.Values{"app": {"imagetools"}, "to": {"homeserver"}}, 400, "imagetools can't be moved to this server"},
			{"move: an app that is switched off", move, url.Values{"app": {"stirling"}, "to": {"nas"}}, 400, "stirling can't be moved to nas"},
			{"move: past the old copy that is kept", move, url.Values{"app": {"vaultwarden"}, "to": {"box2"}}, 400, "vaultwarden can't be moved to box2"},
			{"move: another app's name to confirm", move, url.Values{"app": {"imagetools"}, "to": {"nas"}, "confirm": {"vaultwarden"}}, 400, "takes the name of the app being moved (imagetools)"},
			{"move: a flag to confirm", move, url.Values{"app": {"imagetools"}, "to": {"nas"}, "confirm": {"imagetools --source-gone"}}, 400, "nothing was started"},
			{"move several: one that can't go there", move, url.Values{"app": {"imagetools", "vaultwarden"}, "to": {"box2"}}, 400, "vaultwarden can't be moved to box2"},
			{"move several: one that isn't an app", move, url.Values{"app": {"imagetools", "../../etc"}, "to": {"nas"}}, 400, "Choose the app"},
			{"move several: Pi-hole among them", move, url.Values{"app": {"imagetools", "pihole"}, "to": {"nas"}}, 400, "pihole can't be moved"},
			{"move several: a name to confirm that isn't one of them", move, url.Values{"app": {"imagetools", "it-tools"}, "to": {"nas"}, "confirm": {"vaultwarden"}},
				400, "takes the names of the apps being moved (imagetools, it-tools)"},
			{"move: a snapshot that is a flag", move, url.Values{"app": {"imagetools"}, "to": {"nas"}, "snapshot": {"--latest"}}, 400, "snapshot ID"},
			{"move: the snapshot called latest", move, url.Values{"app": {"imagetools"}, "to": {"nas"}, "snapshot": {"latest"}}, 400, "snapshot ID"},
			{"move: a snapshot of two words", move, url.Values{"app": {"imagetools"}, "to": {"nas"}, "snapshot": {"a1a1a1a1 --source-gone"}}, 400, "snapshot ID"},
			{"move: a snapshot with a command", move, url.Values{"app": {"imagetools"}, "to": {"nas"}, "snapshot": {"a1a1a1a1;id"}}, 400, "snapshot ID"},
			{"move: a snapshot in capitals", move, url.Values{"app": {"imagetools"}, "to": {"nas"}, "snapshot": {"A1A1A1A1"}}, 400, "snapshot ID"},
			{"move: a snapshot that is a path", move, url.Values{"app": {"imagetools"}, "to": {"nas"}, "snapshot": {"../a1a1a1a1"}}, 400, "snapshot ID"},
			{"move: too short a snapshot", move, url.Values{"app": {"imagetools"}, "to": {"nas"}, "snapshot": {"a1a1"}}, 400, "snapshot ID"},

			{"old copy: not an app", old, url.Values{"app": {"etc"}, "confirm": {"etc"}}, 400, "unknown app"},
			{"old copy: an app that has none", old, url.Values{"app": {"imagetools"}, "confirm": {"imagetools"}}, 409, "no old copy of imagetools"},
			{"old copy: nothing typed", old, url.Values{"app": {"vaultwarden"}}, 403, "Type bin-vaultwarden to confirm"},
			{"old copy: the app's name, which isn't the word", old, url.Values{"app": {"vaultwarden"}, "confirm": {"vaultwarden"}}, 403, "nothing was deleted"},
			{"old copy: another app's word", old, url.Values{"app": {"vaultwarden"}, "confirm": {"bin-it-tools"}}, 403, "nothing was deleted"},
			{"old copy: in capitals", old, url.Values{"app": {"vaultwarden"}, "confirm": {"BIN-VAULTWARDEN"}}, 403, "nothing was deleted"},
			{"old copy: the word and more", old, url.Values{"app": {"vaultwarden"}, "confirm": {"bin-vaultwarden --unreachable"}}, 403, "nothing was deleted"},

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
			if resp, body := d.post(move, url.Values{"app": {"imagetools"}, "to": {"nas"}}); resp.StatusCode != 400 || !strings.Contains(body, "can't be moved to nas") {
				t.Errorf("without %s, a move to nas: %d %q", missing, resp.StatusCode, body)
			}
		}
		remoteAccess(t, repo, true)
		serversTokenStored(t, repo, true)
		// Opened as a page, each of them leads back to Apps.
		for _, path := range []string{move, old, add, check, remove, "/admin/apps/token"} {
			if resp, _ := d.get(path); resp.StatusCode != 303 || resp.Header.Get("Location") != "/admin/apps" {
				t.Errorf("GET %s = %d to %q, want a redirect to the page", path, resp.StatusCode, resp.Header.Get("Location"))
			}
		}
		// From another site, none of them is listened to.
		for _, path := range []string{move, old, add, check, remove, "/admin/apps/token"} {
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
			{"move to a machine, with a fresh backup", "/admin/apps/move", url.Values{"app": {"imagetools"}, "to": {"nas"}, "snapshot": {""}},
				"apps-move", "Move imagetools to nas", []string{"apps", "move", "imagetools", "--to", "nas"}},
			{"move to the VPS", "/admin/apps/move", url.Values{"app": {"imagetools"}, "to": {"vps"}},
				"apps-move", "Move imagetools to vps", []string{"apps", "move", "imagetools", "--to", "vps"}},
			{"move with an older snapshot", "/admin/apps/move", url.Values{"app": {"imagetools"}, "to": {"box2"}, "snapshot": {" " + snap + "\n"}},
				"apps-move", "Move imagetools to box2", []string{"apps", "move", "imagetools", "--to", "box2", "--snapshot", snap}},
			{"move back home", "/admin/apps/move", url.Values{"app": {"vaultwarden"}, "to": {"homeserver"}, "latest": {"1"}, "source-gone": {"1"}},
				"apps-move", "Move vaultwarden to this server", []string{"apps", "move", "vaultwarden", "--to", "homeserver"}},
			{"move again after a run asked for the app's name", "/admin/apps/move", url.Values{"app": {"imagetools"}, "to": {"nas"}, "confirm": {" imagetools\n"}},
				"apps-move", "Move imagetools to nas", []string{"apps", "move", "imagetools", "--to", "nas", "--confirm", "imagetools"}},
			{"move several to a machine", "/admin/apps/move", url.Values{"app": {"imagetools", "it-tools"}, "to": {"nas"}},
				"apps-move", "Move imagetools and it-tools to nas", []string{"apps", "move", "imagetools", "it-tools", "--to", "nas"}},
			{"move several, one ticked twice, with one's name typed", "/admin/apps/move", url.Values{"app": {"imagetools", "it-tools", "imagetools"}, "to": {"nas"}, "confirm": {"it-tools"}},
				"apps-move", "Move imagetools and it-tools to nas", []string{"apps", "move", "imagetools", "it-tools", "--to", "nas", "--confirm", "it-tools"}},
			{"move several, with two names typed", "/admin/apps/move", url.Values{"app": {"imagetools", "it-tools"}, "to": {"nas"}, "confirm": {" it-tools, imagetools  it-tools"}},
				"apps-move", "Move imagetools and it-tools to nas", []string{"apps", "move", "imagetools", "it-tools", "--to", "nas", "--confirm", "it-tools,imagetools"}},
			{"move back to the old copy on a machine, from a snapshot", "/admin/apps/move", url.Values{"app": {"it-tools"}, "to": {"nas"}, "snapshot": {"a1a1a1a1"}},
				"apps-move", "Move it-tools to nas", []string{"apps", "move", "it-tools", "--to", "nas", "--snapshot", "a1a1a1a1"}},
			{"delete an old copy: the word as hsctl has it, however it was typed", "/admin/apps/remove-old", url.Values{"app": {"vaultwarden"}, "confirm": {"  bin-vaultwarden\n"}, "unreachable": {"1"}},
				"apps-remove-old", "Delete the old copy of vaultwarden", []string{"apps", "remove-old", "vaultwarden", "--confirm", "bin-vaultwarden"}},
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
		if resp, body := d.post("/admin/apps/move", url.Values{"app": {"imagetools"}, "to": {"nas"}}); resp.StatusCode != 409 || !strings.Contains(body, "a backup") {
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
	const state = `{"servers":{"nas":{"host":"127.0.0.1","user":"ops","port":1}},"apps":{"it-tools":{"on":"homeserver","previous":"nas","moved_at":"2026-12-01T10:00:00Z"}}}`
	itest.WriteFile(t, repo.Root, "infra/state/apps.json", state)

	_, page := d.get("/admin/apps")
	for _, want := range []string{
		"Utilities: kept on nas since 1 Dec 2026, ", "Delete the stopped copy of it-tools on nas", "Type <code>it-tools</code> to confirm",
		"<code>ops@127.0.0.1:1</code>", "the old copy of it-tools is kept there",
		`<input type="checkbox" name="app" value="it-tools" data-to="nas">`, `<input type="checkbox" name="app" value="vaultwarden" data-to="nas">`,
	} {
		if !strings.Contains(page, want) {
			t.Errorf("the page lacks %q:\n%s", want, oldPanel.FindString(page)+movePanel.FindString(page))
		}
	}
	if resp, body := d.post("/admin/apps/remove-old", url.Values{"app": {"it-tools"}, "confirm": {"nas"}}); resp.StatusCode != 403 || !strings.Contains(body, "Type it-tools to confirm") {
		t.Errorf("deleting the old copy with the wrong word: %d %q", resp.StatusCode, body)
	}
	for _, c := range []struct {
		name, path string
		form       url.Values
		cmd, say   string
	}{
		{"move", "/admin/apps/move", url.Values{"app": {"imagetools"}, "to": {"nas"}}, "apps move imagetools --to nas", "can't log in to nas"},
		{"delete the old copy", "/admin/apps/remove-old", url.Values{"app": {"it-tools"}, "confirm": {"it-tools"}}, "apps remove-old it-tools --confirm it-tools", "can't log in to nas"},
		{"check", "/admin/apps/server/check", url.Values{"name": {"nas"}}, "server check nas", "can't log in to nas"},
		{"remove", "/admin/apps/server/remove", url.Values{"name": {"nas"}}, "server remove nas", "nas is still in use: the old copy of it-tools is kept there"},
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

// TestAppsMoveOverUnsavedCopy: an app whose old copy holds data no backup has is only moved back
// over that copy once its name was typed, and the page says why.
func TestAppsMoveOverUnsavedCopy(t *testing.T) {
	itest.NeedDocker(t)
	repo := configured(t)
	d := newDash(t, repo, nil)
	d.login()
	remoteAccess(t, repo, true)
	serversTokenStored(t, repo, true)
	jr := &fakeJobs{}
	d.s.Jobs = jr
	d.s.Move = &fakeMover{servers: []relocate.ServerStatus{server("nas", "ops", "nas.example.net", 0)},
		apps: map[string]relocate.Placement{"it-tools": {On: "homeserver", Previous: "nas", Unsaved: true}}}

	_, page := d.get("/admin/apps")
	for _, want := range []string{"holds what was written to the app there", `name="confirm" placeholder="(usually empty)" autocomplete="off" style`, "To go ahead, type <code>it-tools</code>"} {
		if !strings.Contains(page, want) {
			t.Errorf("the page lacks %q:\n%s", want, oldPanel.FindString(page)+movePanel.FindString(page))
		}
	}
	for _, typed := range []string{"", "nas", "IT-TOOLS", "it-tools --source-gone"} {
		resp, body := d.post("/admin/apps/move", url.Values{"app": {"it-tools"}, "to": {"nas"}, "confirm": {typed}})
		if resp.StatusCode != 403 || !strings.Contains(body, "holds data no backup has") || !strings.Contains(body, "nothing was started") {
			t.Errorf("move back with %q typed: %d %q", typed, resp.StatusCode, body)
		}
	}
	if len(jr.started) != 0 {
		t.Fatalf("a refused move started a job: %+v", jr.started)
	}
	if resp, body := d.post("/admin/apps/move", url.Values{"app": {"it-tools"}, "to": {"nas"}, "confirm": {" it-tools "}}); resp.StatusCode != 200 {
		t.Fatalf("the confirmed move: %d %q", resp.StatusCode, body)
	}
	if want := []string{"apps", "move", "it-tools", "--to", "nas", "--confirm", "it-tools"}; len(jr.started) != 1 || !slices.Equal(jr.started[0].args, want) {
		t.Errorf("started %+v, want %v", jr.started, want)
	}
	// Another app's move asks for nothing, and takes no name but its own.
	jr.started = nil
	if resp, body := d.post("/admin/apps/move", url.Values{"app": {"imagetools"}, "to": {"nas"}, "confirm": {"it-tools"}}); resp.StatusCode != 400 || len(jr.started) != 0 {
		t.Fatalf("another app's move with this app's name typed: %d %q, started %+v", resp.StatusCode, body, jr.started)
	}
	if resp, body := d.post("/admin/apps/move", url.Values{"app": {"imagetools"}, "to": {"nas"}}); resp.StatusCode != 200 {
		t.Fatalf("another app's move: %d %q", resp.StatusCode, body)
	}
	if want := []string{"apps", "move", "imagetools", "--to", "nas"}; len(jr.started) != 1 || !slices.Equal(jr.started[0].args, want) {
		t.Errorf("started %+v, want %v", jr.started, want)
	}

	// Two apps that each replace such a copy are moved together once both names are typed.
	d.s.Move = &fakeMover{servers: []relocate.ServerStatus{server("nas", "ops", "nas.example.net", 0)},
		apps: map[string]relocate.Placement{"it-tools": {On: "homeserver", Previous: "nas", Unsaved: true},
			"vaultwarden": {On: "homeserver", Previous: "nas", Unsaved: true}}}
	jr.started = nil
	both := []string{"vaultwarden", "it-tools"}
	for _, typed := range []string{"", "it-tools", "vaultwarden", "vaultwarden it-tools nas"} {
		resp, body := d.post("/admin/apps/move", url.Values{"app": both, "to": {"nas"}, "confirm": {typed}})
		if resp.StatusCode != 403 || !strings.Contains(body, "holds data no backup has") {
			t.Errorf("both moved back with %q typed: %d %q", typed, resp.StatusCode, body)
		}
	}
	if len(jr.started) != 0 {
		t.Fatalf("a refused move started a job: %+v", jr.started)
	}
	if resp, body := d.post("/admin/apps/move", url.Values{"app": both, "to": {"nas"}, "confirm": {"it-tools vaultwarden"}}); resp.StatusCode != 200 {
		t.Fatalf("both moved back, confirmed: %d %q", resp.StatusCode, body)
	}
	if want := []string{"apps", "move", "vaultwarden", "it-tools", "--to", "nas", "--confirm", "it-tools,vaultwarden"}; len(jr.started) != 1 ||
		!slices.Equal(jr.started[0].args, want) {
		t.Errorf("started %+v, want %v", jr.started, want)
	}
}
