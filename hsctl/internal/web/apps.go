package web

import (
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Rishikesh01/homeserver/hsctl/internal/access"
	"github.com/Rishikesh01/homeserver/hsctl/internal/layout"
	"github.com/Rishikesh01/homeserver/hsctl/internal/provider"
	"github.com/Rishikesh01/homeserver/hsctl/internal/relocate"
	"github.com/Rishikesh01/homeserver/hsctl/internal/stack"
	"github.com/Rishikesh01/homeserver/hsctl/internal/vpn"
)

// The Apps page: the switch of each app, and everything `hsctl apps where|move|remove-old` and
// `hsctl server` do. A move, deleting an old copy and the servers' add, check and remove are
// dashboard jobs that run hsctl with arguments built here: each form value is checked against a
// strict shape first, and a move also against what the page offers. The token for the other
// servers is stored straight from the POST and never passed along (a job's arguments are logged).

// appRow is one app in the list.
type appRow struct {
	stack.App
	// On is the server the app runs on when that isn't this one; URL its VPN address there, ""
	// while remote access is off.
	On, URL string
	// OldOn is where the copy the app left at its last move is kept, in words; "" when none is.
	OldOn string
}

// oldCopy is the stopped copy an app left where it ran before its last move.
type oldCopy struct {
	App, Name string
	On, Since string   // where it is and since when, in words
	Losses    []string // what deleting it removes, as hsctl says it
	Want      string   // what has to be typed to delete it
}

// movePlace is a place an app can be moved to.
type movePlace struct {
	ID, Label string
}

// moveApp is an app that can be moved now, and the places it can go to.
type moveApp struct {
	Dir, Name string
	On        string // where it runs, in words
	To        []string
}

// ToList is To as the page's script reads it.
func (a moveApp) ToList() string { return strings.Join(a.To, " ") }

// serverRow is a machine apps can be moved to.
type serverRow struct {
	Name, Login string
	Uses        []string
	Removable   bool // one the operator registered (not the control plane's VPS)
	// MadeAt is where hsctl made it (provider and region) when it did: it is deleted there, not
	// removed.
	MadeAt string
}

// appProvider is a VPS provider a server for apps can be made at.
type appProvider struct {
	ID, Name, Cost string
	HasKeys        bool
	Regions, Plans []provider.Option
	DefaultPlan    string
}

// snapshotOption is a snapshot a move can restore.
type snapshotOption struct {
	ID, Label string
}

// movePlan is what can be moved where right now, by the checks hsctl makes before a move that
// this server can make by itself.
type movePlan struct {
	// RemoteOff: remote access isn't on, so nothing can move away. NoToken: the Cloudflare token
	// the other servers need isn't stored. NoServers: there's no machine to move to.
	RemoteOff, NoToken, NoServers bool
	Apps                          []moveApp
	Places                        []movePlace // every place offered to at least one app
	Servers                       []serverRow
	// Providers are the VPS providers that can make a server for apps.
	Providers []appProvider
	Old       []oldCopy
	// Unsaved are the apps whose only move — back to their old copy — replaces data no backup has.
	Unsaved []unsavedCopy
}

// unsavedCopy is an app whose old copy holds what was written to it after the snapshot it left with.
type unsavedCopy struct {
	App, Name, On string
}

type appsData struct {
	movePlan
	Rows        []appRow
	Flash       flash
	Busy, JobID string
	Snapshots   []snapshotOption
	SnapErr     string // why the older snapshots can't be listed
	Example     string // a VPN name, for the explanation
}

// placeWords names a place in a sentence.
func placeWords(place string) string {
	if place == relocate.Home {
		return "this server"
	}
	return place
}

// movePlan works out the move form's choices. tiles are the apps with their names.
func (s *Server) movePlan(tiles []stack.App) movePlan {
	c := s.Settings.Loaded()
	p := movePlan{RemoteOff: !c.VPN || c.ControlPlane == "", NoToken: !s.Access.HasToken(access.CloudflareServers)}
	names := map[string]string{}
	for _, a := range tiles {
		names[a.Dir] = a.Name
	}

	var away []movePlace // the places that aren't this server
	for _, srv := range s.Move.Servers() {
		row := serverRow{Name: srv.Name, Login: srv.User + "@" + srv.Host, Uses: srv.Uses, Removable: srv.Name != relocate.VPS && srv.Made == nil}
		if srv.Port != 0 {
			row.Login += ":" + strconv.Itoa(srv.Port)
		}
		if m := srv.Made; m != nil {
			row.MadeAt = strings.TrimSpace(m.Provider + " " + m.Region)
		}
		label := srv.Name + " (" + srv.Host + ")"
		if srv.Name == relocate.VPS {
			label = "The control plane's VPS (" + srv.Host + ")"
		}
		p.Servers = append(p.Servers, row)
		away = append(away, movePlace{srv.Name, label})
	}
	// The control plane's VPS needs no registering.
	if host := s.Move.VPSHost(); host != "" && !slices.ContainsFunc(away, func(m movePlace) bool { return m.ID == relocate.VPS }) {
		p.Servers = append(p.Servers, serverRow{Name: relocate.VPS, Login: host})
		away = append(away, movePlace{relocate.VPS, "The control plane's VPS (" + host + ")"})
	}
	p.NoServers = len(away) == 0
	for _, pr := range s.Access.Providers() {
		if pr.Problem != "" || !pr.AppServers {
			continue
		}
		p.Providers = append(p.Providers, appProvider{ID: pr.ID, Name: pr.Name, Cost: pr.Cost, HasKeys: pr.HasKeys,
			Regions: pr.Regions, Plans: pr.Plans, DefaultPlan: pr.Plan()})
	}

	offered := map[string]bool{}
	for _, at := range s.Move.Where() {
		if at.Previous != "" && at.Previous != at.On {
			o := oldCopy{App: at.App, Name: names[at.App], On: placeWords(at.Previous), Since: at.MovedAt}
			if t, err := time.Parse(time.RFC3339, at.MovedAt); err == nil {
				o.Since = t.Local().Format("2 Jan 2006, 15:04")
			}
			if o.Want, o.Losses = s.Move.OldCopy(at.App); o.Want != "" {
				p.Old = append(p.Old, o)
			}
		}
		if layout.HomeOnly[at.App] != "" || c.IsDisabled(at.App) {
			continue
		}
		var to []string
		if at.On != relocate.Home {
			to = append(to, relocate.Home)
		}
		if !p.RemoteOff && !p.NoToken {
			for _, m := range away {
				if m.ID != at.On {
					to = append(to, m.ID)
				}
			}
		}
		// While an old copy is kept, the only move there is leads back to it.
		if at.Previous != "" {
			to = slices.DeleteFunc(to, func(id string) bool { return id != at.Previous })
		}
		if len(to) == 0 {
			continue
		}
		for _, id := range to {
			offered[id] = true
		}
		p.Apps = append(p.Apps, moveApp{Dir: at.App, Name: names[at.App], On: placeWords(at.On), To: to})
		if at.Unsaved && slices.Contains(to, at.Previous) {
			p.Unsaved = append(p.Unsaved, unsavedCopy{App: at.App, Name: names[at.App], On: placeWords(at.Previous)})
		}
	}
	for _, m := range append([]movePlace{{relocate.Home, "This server"}}, away...) {
		if offered[m.ID] {
			p.Places = append(p.Places, m)
		}
	}
	return p
}

func (s *Server) handleApps(w http.ResponseWriter, r *http.Request) {
	c := s.Settings.Loaded()
	tiles := s.Stack.Apps(true)
	d := appsData{movePlan: s.movePlan(tiles), Flash: takeFlash(w, r), Example: "vault.home.example.com"}
	if c.AppDomain != "" {
		d.Example = strings.TrimPrefix(vpn.URL("vaultwarden", c.AppDomain), "https://")
	}
	on, oldOn := map[string]string{}, map[string]string{}
	for _, at := range s.Move.Where() {
		if at.On != relocate.Home {
			on[at.App] = at.On
		}
	}
	for _, o := range d.Old {
		oldOn[o.App] = o.On
	}
	for _, a := range tiles {
		row := appRow{App: a, On: on[a.Dir], OldOn: oldOn[a.Dir]}
		if row.On != "" && c.VPN && c.AppDomain != "" {
			row.URL = vpn.URL(a.Dir, c.AppDomain)
		}
		d.Rows = append(d.Rows, row)
	}
	// The snapshots are asked for only when there is a move to choose them for.
	if len(d.Apps) > 0 {
		snaps, err := s.Move.Snapshots()
		if err != nil {
			d.SnapErr, _, _ = strings.Cut(strings.TrimSpace(err.Error()), "\n")
		}
		for _, sn := range slices.Backward(snaps) {
			d.Snapshots = append(d.Snapshots, snapshotOption{sn.ID, sn.Time.Local().Format("2 Jan 2006, 15:04") + " (" + sn.Short + ")"})
		}
	}
	d.Busy, d.JobID = s.busyNote()
	render(w, appsTmpl, d)
}

// handleAppsToggle flips one app as a dashboard job (`hsctl apps enable|disable NAME`), so a
// slow image download can't be cut short by the page closing. POST-only with a fixed action
// vocabulary; the dir is checked against the registry before anything is exec'd.
func (s *Server) handleAppsToggle(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Redirect(w, r, "/admin/apps", http.StatusSeeOther)
		return
	}
	dir, action := r.FormValue("app"), r.FormValue("action")
	if !layout.IsApp(dir) || (action != "enable" && action != "disable") {
		http.Error(w, "unknown app or action", http.StatusBadRequest)
		return
	}
	title := map[string]string{"enable": "Switch on ", "disable": "Switch off "}[action] + dir
	if j, ok := s.startJob(w, r, "apps-"+action, title, []string{"apps", action, dir}); ok {
		writeJobID(w, j)
	}
}

// snapshotShape is a snapshot as the move form names it: restic's hex id, or the start of one.
var snapshotShape = regexp.MustCompile(`^[0-9a-f]{8,64}$`)

// handleAppsMove starts `hsctl apps move APP... --to PLACE [--snapshot ID]`, for apps and a place
// the page offers together: every app ticked has to be able to go there.
func (s *Server) handleAppsMove(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Redirect(w, r, "/admin/apps", http.StatusSeeOther)
		return
	}
	to, snap := r.FormValue("to"), strings.TrimSpace(r.FormValue("snapshot"))
	var apps []string
	for _, app := range r.Form["app"] {
		if !slices.Contains(apps, app) {
			apps = append(apps, app)
		}
	}
	if len(apps) == 0 {
		http.Error(w, "Choose the apps to move.", http.StatusBadRequest)
		return
	}
	for _, app := range apps {
		switch {
		case !layout.IsApp(app):
			http.Error(w, "Choose the apps to move.", http.StatusBadRequest)
			return
		case layout.HomeOnly[app] != "":
			http.Error(w, app+" can't be moved: "+layout.HomeOnly[app]+".", http.StatusBadRequest)
			return
		}
	}
	switch {
	case to != relocate.Home && to != relocate.VPS && relocate.ValidName(to) != nil:
		http.Error(w, "Choose where to move it.", http.StatusBadRequest)
		return
	case snap != "" && !snapshotShape.MatchString(snap):
		http.Error(w, "That doesn't look like a snapshot ID — nothing was started.", http.StatusBadRequest)
		return
	}
	plan := s.movePlan(nil)
	for _, app := range apps {
		i := slices.IndexFunc(plan.Apps, func(a moveApp) bool { return a.Dir == app })
		if i < 0 || !slices.Contains(plan.Apps[i].To, to) {
			http.Error(w, app+" can't be moved to "+placeWords(to)+" as things are — nothing was started. The Apps page says what is missing.", http.StatusBadRequest)
			return
		}
	}
	args := append(append([]string{"apps", "move"}, apps...), "--to", to)
	if snap != "" {
		args = append(args, "--snapshot", snap)
	}
	// The confirmation field names the apps whose moves asked for their names: several, with
	// spaces or commas between. Only ever apps being moved: anything else is a slip, and then
	// nothing typed there counts.
	var confirmed []string
	slip := false
	for _, n := range relocate.ConfirmNames(r.FormValue("confirm")) {
		switch {
		case !slices.Contains(apps, n):
			slip = true
		case !slices.Contains(confirmed, n):
			confirmed = append(confirmed, n)
		}
	}
	// Checked here as well as by hsctl, like the deletion of an old copy: the move back replaces
	// the only copy of what was written to the app on that server.
	for _, app := range apps {
		if slices.ContainsFunc(plan.Unsaved, func(u unsavedCopy) bool { return u.App == app }) && (slip || !slices.Contains(confirmed, app)) {
			http.Error(w, "The copy of "+app+" kept on "+placeWords(to)+" holds data no backup has, and this move replaces it. Type "+
				app+" in the confirmation field to go ahead — nothing was started.", http.StatusForbidden)
			return
		}
	}
	// A move can also meet a copy nothing here records (one a cut-off move left at the new
	// place): it stops then and asks for the app's name, which is typed here for the next run.
	switch {
	case slip && len(apps) == 1:
		http.Error(w, "The confirmation field takes the name of the app being moved ("+apps[0]+"), and only when a move asked for it. "+
			"Empty it, or type the name it asked for — nothing was started.", http.StatusBadRequest)
		return
	case slip:
		http.Error(w, "The confirmation field takes the names of the apps being moved ("+strings.Join(apps, ", ")+"), and only those "+
			"a move asked for. Empty it, or type the names they asked for, with spaces between — nothing was started.", http.StatusBadRequest)
		return
	case len(confirmed) > 0:
		args = append(args, "--confirm", strings.Join(confirmed, ","))
	}
	title := "Move " + apps[0] + " to " + placeWords(to)
	if len(apps) > 1 {
		title = "Move " + strings.Join(apps[:len(apps)-1], ", ") + " and " + apps[len(apps)-1] + " to " + placeWords(to)
	}
	if j, ok := s.startJob(w, r, "apps-move", title, args); ok {
		writeJobID(w, j)
	}
}

// handleAppsRemoveOld deletes the copy an app left at its last move — but only when the operator
// typed what hsctl asks for, checked here as well as by hsctl, so a stray or replayed POST can't
// delete an app's data.
func (s *Server) handleAppsRemoveOld(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Redirect(w, r, "/admin/apps", http.StatusSeeOther)
		return
	}
	app := r.FormValue("app")
	if !layout.IsApp(app) {
		http.Error(w, "unknown app", http.StatusBadRequest)
		return
	}
	want, _ := s.Move.OldCopy(app)
	if want == "" {
		http.Error(w, "There's no old copy of "+app+" to delete.", http.StatusConflict)
		return
	}
	if strings.TrimSpace(r.FormValue("confirm")) != want {
		http.Error(w, "Type "+want+" to confirm — nothing was deleted.", http.StatusForbidden)
		return
	}
	s.Log.Warn("old copy removal requested", "app", app, "from", remoteIP(r))
	if j, ok := s.startJob(w, r, "apps-remove-old", "Delete the old copy of "+app,
		[]string{"apps", "remove-old", app, "--confirm", want}); ok {
		writeJobID(w, j)
	}
}

// handleAppsToken stores the Cloudflare token the other servers get their certificates with. It
// takes the operation lock: a move running at the same time reads the same file.
func (s *Server) handleAppsToken(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Redirect(w, r, "/admin/apps", http.StatusSeeOther)
		return
	}
	value := r.FormValue("value")
	if strings.TrimSpace(value) == "" {
		redirectFlash(w, r, "/admin/apps#move", "Not saved — the box was empty.", true)
		return
	}
	lock, err := s.Lock.Acquire("dashboard: token for the other servers", 0)
	if err != nil {
		redirectFlash(w, r, "/admin/apps#move", "Not saved — "+err.Error(), true)
		return
	}
	defer lock.Release()
	if err := s.Access.SetToken(access.CloudflareServers, value); err != nil {
		s.Log.Warn("token not stored", "kind", access.CloudflareServers, "err", err, "from", remoteIP(r))
		redirectFlash(w, r, "/admin/apps#move", "Not saved — "+err.Error(), true)
		return
	}
	s.Log.Info("token stored", "kind", access.CloudflareServers, "from", remoteIP(r))
	redirectFlash(w, r, "/admin/apps#move", "Saved the Cloudflare token for the other servers. It isn't shown again.", false)
}

// handleServerAdd starts `hsctl server add NAME USER@HOST [--port N]`. Its output holds the key
// line the machine has to accept and the host key that was pinned.
func (s *Server) handleServerAdd(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Redirect(w, r, "/admin/apps", http.StatusSeeOther)
		return
	}
	name, target, port := r.FormValue("name"), r.FormValue("target"), strings.TrimSpace(r.FormValue("port"))
	if err := relocate.ValidName(name); err != nil {
		http.Error(w, "Not added — "+err.Error(), http.StatusBadRequest)
		return
	}
	n := 0
	if port != "" {
		var err error
		if n, err = strconv.Atoi(port); err != nil || n < 1 || n > 65535 || strconv.Itoa(n) != port {
			http.Error(w, "Not added — the port is a number from 1 to 65535.", http.StatusBadRequest)
			return
		}
	}
	// parseTarget forgives spaces around the login; the argument doesn't get them.
	if err := relocate.ValidTarget(target, n); err != nil || target != strings.TrimSpace(target) {
		msg := "say who to log in as and where: user@host"
		if err != nil {
			msg = err.Error()
		}
		http.Error(w, "Not added — "+msg, http.StatusBadRequest)
		return
	}
	args := []string{"server", "add", name, target}
	if port != "" {
		args = append(args, "--port", port)
	}
	if j, ok := s.startJob(w, r, "server-add", "Add the machine "+name, args); ok {
		writeJobID(w, j)
	}
}

// handleServerCreate starts `hsctl server create NAME --provider P --region R [--plan X]`, for a
// provider the page offers, with its keys stored, and one of its regions and plans.
func (s *Server) handleServerCreate(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Redirect(w, r, "/admin/apps", http.StatusSeeOther)
		return
	}
	name, prov, region, plan := r.FormValue("name"), r.FormValue("provider"), r.FormValue("region"), r.FormValue("plan")
	if err := relocate.ValidName(name); err != nil {
		http.Error(w, "Not started — "+err.Error(), http.StatusBadRequest)
		return
	}
	providers := s.movePlan(nil).Providers
	i := slices.IndexFunc(providers, func(p appProvider) bool { return p.ID == prov })
	if i < 0 {
		http.Error(w, "Choose a provider that can make a server for apps — nothing was started.", http.StatusBadRequest)
		return
	}
	p := providers[i]
	has := func(opts []provider.Option, id string) bool {
		return slices.ContainsFunc(opts, func(o provider.Option) bool { return o.ID == id })
	}
	switch {
	case !p.HasKeys:
		http.Error(w, p.Name+"'s keys aren't stored yet: enter them on the Remote access page, under VPS providers — nothing was started.", http.StatusBadRequest)
		return
	case !has(p.Regions, region):
		http.Error(w, "Choose one of "+p.Name+"'s regions — nothing was started.", http.StatusBadRequest)
		return
	case plan != "" && !has(p.Plans, plan) && plan != p.DefaultPlan:
		http.Error(w, "Choose one of "+p.Name+"'s plans — nothing was started.", http.StatusBadRequest)
		return
	}
	args := []string{"server", "create", name, "--provider", prov, "--region", region}
	if plan != "" {
		args = append(args, "--plan", plan)
	}
	if j, ok := s.startJob(w, r, "server-create", "Make the server "+name+" at "+p.Name, args); ok {
		writeJobID(w, j)
	}
}

// handleServerDestroy starts `hsctl server destroy NAME --confirm NAME [--force]`, once the
// operator typed the server's name: checked here as well as by hsctl, so a stray or replayed POST
// can't delete a server and what is on it.
func (s *Server) handleServerDestroy(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Redirect(w, r, "/admin/apps", http.StatusSeeOther)
		return
	}
	name := r.FormValue("name")
	if relocate.ValidName(name) != nil {
		http.Error(w, "That isn't a server's name — nothing was started.", http.StatusBadRequest)
		return
	}
	i := slices.IndexFunc(s.movePlan(nil).Servers, func(row serverRow) bool { return row.Name == name && row.MadeAt != "" })
	if i < 0 {
		http.Error(w, "hsctl didn't make a server called "+name+", so there's none to delete — nothing was started.", http.StatusBadRequest)
		return
	}
	if strings.TrimSpace(r.FormValue("confirm")) != name {
		http.Error(w, "Type "+name+" to confirm — nothing was deleted.", http.StatusForbidden)
		return
	}
	args := []string{"server", "destroy", name, "--confirm", name}
	title := "Delete the server " + name
	if r.FormValue("force") == "1" {
		args = append(args, "--force")
		title += ", bringing its apps home first"
	}
	s.Log.Warn("server deletion requested", "server", name, "force", r.FormValue("force") == "1", "from", remoteIP(r))
	if j, ok := s.startJob(w, r, "server-destroy", title, args); ok {
		writeJobID(w, j)
	}
}

// handleServerCheck starts `hsctl server check NAME`; handleServerRemove `hsctl server remove
// NAME`, which hsctl refuses while something of an app is on the machine.
func (s *Server) handleServerCheck(w http.ResponseWriter, r *http.Request) {
	s.serverJob(w, r, "check", "Check the machine ", true)
}

func (s *Server) handleServerRemove(w http.ResponseWriter, r *http.Request) {
	s.serverJob(w, r, "remove", "Remove the machine ", false)
}

func (s *Server) serverJob(w http.ResponseWriter, r *http.Request, verb, title string, vpsToo bool) {
	if r.Method != http.MethodPost {
		http.Redirect(w, r, "/admin/apps", http.StatusSeeOther)
		return
	}
	name := r.FormValue("name")
	if !(vpsToo && name == relocate.VPS) && relocate.ValidName(name) != nil {
		http.Error(w, "That isn't a machine's name — nothing was started.", http.StatusBadRequest)
		return
	}
	if j, ok := s.startJob(w, r, "server-"+verb, title+name, []string{"server", verb, name}); ok {
		writeJobID(w, j)
	}
}

const appsTmpl = `{{head "Apps"}}{{shell "apps"}}
<div class="head"><div><h1>Apps</h1><p class="sub">Switch an app off to stop it and hide it from the home page. Its data is kept, so switching it back on loses nothing.</p></div></div>
{{with .Flash}}{{if .Msg}}<div class="flash{{if .Err}} err{{end}}" role="status">{{.Msg}}</div>{{end}}{{end}}
{{if and .Busy (not .JobID)}}<div class="note" role="status">Running now: {{.Busy}}</div>{{end}}
<div class="panel list">
{{range .Rows}}<div class="item lead{{if and (not .Enabled) (not .On)}} off{{end}}">
  <div class="emoji">{{.Icon}}</div>
  <div><h4>{{.Name}} {{if .On}}<span class="tag">on {{.On}}</span>{{else if not .Enabled}}<span class="tag">off</span>{{else if .Running}}<span class="tag ok">running</span>{{else}}<span class="tag bad">stopped</span>{{end}}</h4>
    <p>{{.Desc}}{{if not .Desc}}{{.Dir}}{{end}}</p>
    {{if .On}}<p>Runs on <b>{{.On}}</b>{{if .URL}}, at <a href="{{.URL}}">{{.URL}}</a>{{end}}. It can't be switched here while it is there: move it back first.{{if .OldOn}} Its old copy is kept on {{.OldOn}}.{{end}}</p>
    {{else if .OldOn}}<p>Its old copy is kept on {{.OldOn}}.</p>{{end}}</div>
  <div>{{if .On}}<button class="btn gray sm" disabled title="{{.Name}} runs on {{.On}}. Move it back to switch it here.">Switch off</button>
    {{else if .Enabled}}<button class="btn gray sm" data-post="/admin/apps/toggle" data-body="app={{.Dir}}&amp;action=disable" data-reload="1" data-ok="Switch off {{.Name}}" data-confirm="Switch off {{.Name}}? It stops now and disappears from the home page. Your data is kept.">Switch off</button>
    {{else}}<button class="btn green sm" data-post="/admin/apps/toggle" data-body="app={{.Dir}}&amp;action=enable" data-reload="1" data-confirm="">Switch on</button>{{end}}</div>
</div>{{end}}
</div>
<details class="more"><summary>What switching off does, and removing an app for good</summary>
<p>Anyone who opens a switched-off app's address sees a “this app isn't running” page that points back here. Caddy (the HTTPS front door) and this dashboard can't be switched off. To remove an app for good, including its data, use the terminal: <code>hsctl apps disable NAME</code> then <code>docker compose -f NAME/docker-compose.yml down -v</code>.</p></details>

{{if .Old}}<section class="panel warn" id="old">
<h2>Old copies</h2>
<p>A moved app leaves a stopped copy, with its data, where it ran before. Moving the app back there undoes the move. Delete the copy once you're sure.</p>
{{range .Unsaved}}<div class="note"><strong>{{.Name}}:</strong> the copy kept on {{.On}} holds what was written to the app there after the snapshot it came away with. No backup has it. Moving the app back there replaces that copy with a snapshot's data, and deleting the copy removes it: either way it is gone for good.</div>{{end}}
{{range .Old}}<form method="post" action="/admin/apps/remove-old" data-job="1" data-reload="1" style="margin-top:16px">
  <input type="hidden" name="app" value="{{.App}}">
  <label class="lbl" for="old-{{.App}}">{{.Name}}: kept on {{.On}}{{if .Since}} since {{.Since}}{{end}}</label>
  <p class="hint" style="margin:0 0 8px">{{range .Losses}}{{.}}. {{end}}The move can't be undone afterwards. Type <code>{{.Want}}</code> to confirm.</p>
  <div class="row"><input class="in" id="old-{{.App}}" name="confirm" autocomplete="off" required style="max-width:20em">
  <button class="btn red">Delete the old copy</button></div>
</form>{{end}}
</section>{{end}}

<details class="panel" id="move"><summary>Move an app to another server</summary>
<p class="muted">Any app but Pi-hole can run on another machine of yours, on a VPS this server makes for it, or on the control plane's VPS. The app is stopped while it moves, a backup is taken, and its data is restored from that backup at the new place. Afterwards it is reached at its VPN name (such as <code>{{.Example}}</code>) from any device on the VPN, also while this server is off. The old copy is kept, stopped, until you delete it.</p>
{{if .RemoteOff}}<div class="note">Remote access isn't set up, so an app on another server couldn't be reached. <a href="/admin/remote">Set up remote access</a> first.</div>{{end}}
{{if .NoToken}}<div class="note">The other servers need a Cloudflare token of their own, for the certificate of the app names. Store it below.</div>{{end}}
{{if .NoServers}}<div class="note">There's no machine to move an app to yet. Make one at a VPS provider, or add one of your own, under Servers below.</div>{{end}}

{{if .Apps}}<form method="post" action="/admin/apps/move" data-job="1" data-reload="1" data-confirm="Move now? Each app is stopped until it runs at the new place, one after the other, which can take several minutes each. If a move fails, that app is started again where it was, and the apps after it aren't moved.">
  <div class="field"><label for="mvto">Move to</label>
    <select class="in" id="mvto" name="to" style="max-width:28em">{{range .Places}}<option value="{{.ID}}">{{.Label}}</option>{{end}}</select></div>
  <div class="field"><label>Apps</label>
    <div id="mvapps">{{if gt (len .Apps) 1}}<label class="pick"><input type="checkbox" id="mvall"><span><b>All of them</b><small>Every app below that can go there, moved one after the other</small></span></label>{{end}}
{{range .Apps}}<label class="pick"><input type="checkbox" name="app" value="{{.Dir}}" data-to="{{.ToList}}"><span><b>{{.Name}}</b><small>on {{.On}}</small></span></label>
{{end}}</div>
    <p class="hint">An app that can't go to the place chosen is greyed out: one whose old copy is kept somewhere goes back only there.</p></div>
  <div class="cols">
  <div class="field"><label for="mvsnap">With its data from</label>
    <select class="in" id="mvsnap" name="snapshot"><option value="">A fresh backup taken now</option>{{range .Snapshots}}<option value="{{.ID}}">The snapshot of {{.Label}}</option>{{end}}</select>
    <p class="hint">{{if .SnapErr}}The older snapshots can't be listed: {{.SnapErr}}{{else}}With an older snapshot, what changed since then is not moved. From this server, it is in the backup the move takes first, and in the old copy here only until the next backup. From another server no backup is taken: it stays only in the old copy there.{{end}}</p></div>
  </div>
  <div class="field"><label for="mvconfirm">Confirmation name</label>
    {{range .Unsaved}}<p class="hint" style="margin:0 0 8px">Moving {{.Name}} back to {{.On}} replaces the copy kept there, which holds data no backup has. To go ahead, type <code>{{.App}}</code>.</p>{{end}}
    <input class="in" id="mvconfirm" name="confirm" placeholder="(usually empty)" autocomplete="off" style="max-width:20em">
    <p class="hint">Only if {{if .Unsaved}}an app is named above, or {{end}}an earlier move stopped and asked for <code>--confirm</code> with the app's name: it found a copy of the app at the new place that it would replace. Type that name here and move again. Several: with spaces between.</p></div>
  <button class="btn">Move</button>
</form>{{else if not (or .RemoteOff .NoToken .NoServers)}}<p class="hint">No app can be moved right now: an app has to be switched on to move.</p>{{end}}

<h3>Servers</h3>
{{if .Servers}}<div class="scroll"><table><tr><th>Name</th><th>Login</th><th>On it</th><th></th></tr>
{{range .Servers}}<tr><td><b>{{.Name}}</b>{{if .MadeAt}}<div class="muted">made at {{.MadeAt}}</div>{{end}}</td><td><code>{{.Login}}</code></td>
  <td>{{range .Uses}}<div>{{.}}</div>{{else}}<span class="muted">nothing</span>{{end}}</td>
  <td><div class="row end"><button class="btn gray sm" data-post="/admin/apps/server/check" data-body="name={{.Name}}" data-ok="Check {{.Name}}" data-confirm="">Check</button>
  {{if .Removable}}<button class="btn gray sm red" data-post="/admin/apps/server/remove" data-body="name={{.Name}}" data-reload="1" data-ok="Remove {{.Name}}" data-confirm="Remove {{.Name}}? This server forgets the machine. Nothing is changed on the machine itself.">Remove</button>{{end}}</div></td></tr>
{{if .MadeAt}}<tr><td colspan="4"><details class="more"><summary>Delete {{.Name}} at {{.MadeAt}}</summary>
<form method="post" action="/admin/apps/server/destroy" data-job="1" data-reload="1">
  <input type="hidden" name="name" value="{{.Name}}">
  <p class="hint" style="margin:0 0 8px">Deletes the server at its provider, with its address and firewall, and everything on it. {{if .Uses}}It still holds: {{range .Uses}}{{.}}; {{end}}so it is only deleted with the box below ticked.{{else}}Nothing of the apps is on it.{{end}} Type <code>{{.Name}}</code> to confirm.</p>
  <p><label><input type="checkbox" name="force" value="1"> Force: first bring every app on it home, or back to the machine its old copy is kept on (with its data as it is there if the server answers, otherwise from its newest backup — then what was written there since that backup is lost), and give up its old copies and unfinished moves</label></p>
  <div class="row"><input class="in" name="confirm" autocomplete="off" required aria-label="Type {{.Name}} to confirm" style="max-width:20em">
  <button class="btn red">Delete the server</button></div>
</form></details></td></tr>{{end}}
{{end}}</table></div>
<p class="hint">Check logs in and says whether the machine can run an app. A machine can't be removed or deleted while an app, or an app's old copy, is on it — unless you force the deletion of a server this server made.</p>{{end}}

<details class="more"{{if and .NoServers .Providers}} open{{end}}><summary>Make a server for apps at a VPS provider</summary><div>
<p>This server makes a VPS for apps and sets it up: Docker, security updates, and its key. Nothing on it is open to the internet but SSH from this line, and its apps are reached over the VPN only — whether NetBird Cloud or a control plane of your own runs it. The provider charges for it from the moment it is made until you delete it here.</p>
{{if .Providers}}<form method="post" action="/admin/apps/server/create" data-job="1" data-reload="open" data-confirm="Make the server now? The provider charges for it until you delete it. It takes a few minutes.">
  <div class="cols">
  <div class="field"><label for="mkname">Name</label>
    <input class="in" id="mkname" name="name" placeholder="media" pattern="[a-z][a-z0-9-]{1,30}" required autocomplete="off">
    <p class="hint">Lower-case letters, digits and dashes. It is called homeserver-apps-<i>name</i> at the provider.</p></div>
  <div class="field"><label for="mkprov">Provider</label>
    <select class="in" id="mkprov" name="provider">{{range .Providers}}<option value="{{.ID}}"{{if not .HasKeys}} disabled{{end}}>{{.Name}}{{if .Cost}} — {{.Cost}}{{end}}{{if not .HasKeys}} (keys missing){{end}}</option>{{end}}</select>
    <p class="hint">A provider's keys are entered on the <a href="/admin/remote">Remote access</a> page, under VPS providers.</p></div>
  <div class="field"><label for="mkregion">Region</label>
    <select class="in" id="mkregion" name="region">{{range .Providers}}{{$p := .ID}}{{range .Regions}}<option value="{{.ID}}" data-p="{{$p}}">{{.ID}}{{if .Name}} — {{.Name}}{{end}}</option>{{end}}{{end}}</select>
    <p class="hint">Near the people who use the apps.</p></div>
  <div class="field"><label for="mkplan">Plan</label>
    <select class="in" id="mkplan" name="plan">{{range .Providers}}{{$p := .ID}}{{$d := .DefaultPlan}}{{range .Plans}}<option value="{{.ID}}" data-p="{{$p}}"{{if eq .ID $d}} data-d="1"{{end}}>{{.ID}}{{if .Name}} — {{.Name}}{{end}}{{if eq .ID $d}} (default){{end}}</option>{{end}}{{end}}</select></div>
  </div>
  <button class="btn gray">Make the server</button>
</form>{{else}}<p class="hint">No VPS provider here can make a server for apps.</p>{{end}}
</div></details>

<details class="more"{{if not .Servers}} open{{end}}><summary>Add a machine</summary><div>
<p>A Linux machine of yours with Docker, its compose plugin and tar. This server logs in over SSH with its own key and installs nothing of itself there. Adding shows the line to put in that user's <code>~/.ssh/authorized_keys</code> on the machine, and the fingerprint of the machine's SSH host key, which is pinned from then on.</p>
<form method="post" action="/admin/apps/server/add" data-job="1" data-reload="open">
  <div class="cols">
  <div class="field"><label for="srvname">Name</label>
    <input class="in" id="srvname" name="name" placeholder="nas" pattern="[a-z][a-z0-9-]{1,30}" required autocomplete="off">
    <p class="hint">Lower-case letters, digits and dashes.</p></div>
  <div class="field"><label for="srvtarget">Login</label>
    <input class="in" id="srvtarget" name="target" placeholder="user@nas.example.net" required autocomplete="off">
    <p class="hint">The user to log in as, and the machine's name or address.</p></div>
  <div class="field"><label for="srvport">SSH port</label>
    <input class="in" id="srvport" name="port" inputmode="numeric" pattern="[0-9]{1,5}" placeholder="22" autocomplete="off"></div>
  </div>
  <button class="btn gray">Add machine</button>
</form></div></details>

<details class="more"{{if and .NoToken (not .RemoteOff)}} open{{end}}><summary>Cloudflare token for the other servers {{if .NoToken}}<span class="tag bad">missing</span>{{else}}<span class="tag ok">stored</span>{{end}}</summary><div>
<form method="post" action="/admin/apps/token" autocomplete="off">
  <p>A second token, not the one this server uses. Permissions: Zone → Zone → Read and Zone → DNS → Edit, on the zone your app names are in. It is kept on this server, handed to the servers apps move to, and never shown again.</p>
  <div class="row"><input class="in" type="password" name="value" autocomplete="new-password" aria-label="Cloudflare API token for the other servers" required style="max-width:28em">
  <button class="btn gray">Save token</button></div>
</form></div></details>
</details>
{{foot .JobID "reload"}}
<script>
(function(){
  var p=document.getElementById('move');
  // The panel stays open through the reload after a job, and opens when a redirect points at it.
  try{ if(sessionStorage.getItem('hsmove')==='1') p.open=true; }catch(e){}
  function byHash(){ if(location.hash==='#move') p.open=true; }
  window.addEventListener('hashchange', byHash); byHash();
  p.addEventListener('toggle', function(){ try{ sessionStorage.setItem('hsmove', p.open?'1':''); }catch(e){} });
  // Only the apps that can go to the place chosen can be ticked; "All of them" ticks every one.
  var to=document.getElementById('mvto'), all=document.getElementById('mvall');
  var boxes=document.querySelectorAll('#mvapps input[name=app]');
  if(!to || !boxes.length) return;
  var btn=to.form.querySelector('button.btn');
  function fit(){
    var can=0, n=0;
    for(var i=0;i<boxes.length;i++){
      var b=boxes[i], ok=(b.dataset.to||'').split(' ').indexOf(to.value)>=0;
      b.disabled=!ok; if(!ok) b.checked=false;
      b.parentNode.style.opacity=ok?'':'.5';
      if(ok){ can++; if(boxes.length===1) b.checked=true; }
      if(b.checked) n++;
    }
    if(all){ all.disabled=can===0; all.checked=can>0 && n===can; all.indeterminate=n>0 && n<can; }
    if(btn) btn.disabled=n===0;
  }
  to.addEventListener('change', fit);
  for(var i=0;i<boxes.length;i++) boxes[i].addEventListener('change', fit);
  if(all) all.addEventListener('change', function(){
    for(var i=0;i<boxes.length;i++){ if(!boxes[i].disabled) boxes[i].checked=all.checked; }
    fit();
  });
  fit();
})();
(function(){
  // The regions and plans offered are the chosen provider's.
  var prov=document.getElementById('mkprov');
  if(!prov) return;
  // A provider chosen anew gets its first region and its default plan.
  function fit(sel){
    var first=null;
    for(var i=0;i<sel.options.length;i++){ var o=sel.options[i], on=o.dataset.p===prov.value; o.hidden=!on; o.disabled=!on; if(on && (!first || (o.dataset.d && !first.dataset.d))) first=o; }
    if(first) first.selected=true;
  }
  function both(){ fit(document.getElementById('mkregion')); fit(document.getElementById('mkplan')); }
  if(prov.options[prov.selectedIndex] && prov.options[prov.selectedIndex].disabled){
    for(var i=0;i<prov.options.length;i++){ if(!prov.options[i].disabled){ prov.selectedIndex=i; break; } }
  }
  prov.addEventListener('change', both); both();
})();
</script>` + shellEnd
