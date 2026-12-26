package web

import (
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/Rishikesh01/homeserver/hsctl/internal/access"
	"github.com/Rishikesh01/homeserver/hsctl/internal/layout"
	"github.com/Rishikesh01/homeserver/hsctl/internal/provider"
	"github.com/Rishikesh01/homeserver/hsctl/internal/relocate"
	"github.com/Rishikesh01/homeserver/hsctl/internal/stack"
	"github.com/Rishikesh01/homeserver/hsctl/internal/vpn"
)

// The Apps page: the switch of each app, and everything `hsctl apps where|move` and
// `hsctl server` do. A move and the servers' add, check and remove are
// dashboard jobs that run hsctl with arguments built here: each form value is checked against a
// strict shape first, and a move also against what the page offers. The token for the other
// servers is stored straight from the POST and never passed along (a job's arguments are logged).

// appRow is one app in the list.
type appRow struct {
	stack.App
	// On is the server the app runs on when that isn't this one; URL its VPN address there, ""
	// while remote access is off.
	On, URL string
}

// movePlace is a place an app can be moved to.
type movePlace struct {
	ID, Label string
}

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

// movePlan is what can be moved where right now, by the checks hsctl makes before a move that
// this server can make by itself.
type movePlan struct {
	// RemoteOff: remote access isn't on, so nothing can move away. NoToken: the Cloudflare token
	// the other servers need isn't stored. NoServers: there's no machine to move to.
	RemoteOff, NoToken, NoServers bool
	// NotShared: the backups aren't in S3 storage (or its keys aren't stored), where a server the
	// apps run on reaches them too. Nothing can move away, nor back in the ordinary way.
	NotShared bool
	// Apps are the names of the apps that move, together. Place is where they run now, in words,
	// and Away whether that is another machine; Apart says some of them are on record somewhere
	// else than the rest, which the next move puts right.
	Apps        []string
	Place       string
	Away, Apart bool
	Places      []movePlace // where they can be moved to
	Servers     []serverRow
	// Providers are the VPS providers that can make a server for apps.
	Providers []appProvider
}

type appsData struct {
	movePlan
	Rows        []appRow
	Flash       flash
	Busy, JobID string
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
	p := movePlan{RemoteOff: !c.VPN || c.ControlPlane == "", NoToken: !s.Access.HasToken(access.CloudflareServers),
		NotShared: s.Backup.Shared() != nil || !s.Backup.StorageKeys().Stored()}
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

	at, together := s.Move.Place()
	p.Place, p.Away, p.Apart = placeWords(at), at != relocate.Home, !together
	for _, dir := range s.Move.Group() {
		name := names[dir]
		if name == "" {
			name = dir
		}
		p.Apps = append(p.Apps, name)
	}
	if len(p.Apps) == 0 {
		return p
	}
	// The apps go between this server and one other machine: home from wherever they are, and
	// from home to any of the machines. (Where they are already is offered while they're apart,
	// or to finish a move that was cut off.)
	if p.Away {
		p.Places = append(p.Places, movePlace{relocate.Home, "This server"})
		if i := slices.IndexFunc(away, func(m movePlace) bool { return m.ID == at }); i >= 0 {
			p.Places = append(p.Places, movePlace{at, away[i].Label + " — where they are: finish a move that was cut off, or set its backup up again"})
		}
	} else {
		if !p.RemoteOff && !p.NoToken && !p.NotShared {
			p.Places = append(p.Places, away...)
		}
		p.Places = append(p.Places, movePlace{relocate.Home, "This server — where they are: finish a move that was cut off"})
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
	on := map[string]string{}
	for _, at := range s.Move.Where() {
		if at.On != relocate.Home {
			on[at.App] = at.On
		}
	}
	for _, a := range tiles {
		row := appRow{App: a, On: on[a.Dir]}
		if row.On != "" && c.VPN && c.AppDomain != "" {
			row.URL = vpn.URL(a.Dir, c.AppDomain)
		}
		d.Rows = append(d.Rows, row)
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

// handleAppsMove starts `hsctl apps move --to PLACE`: the apps go together, so the place is all
// there is to choose. Gone is --source-gone, and the confirmation the word a move asked for.
func (s *Server) handleAppsMove(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Redirect(w, r, "/admin/apps", http.StatusSeeOther)
		return
	}
	to, confirm := r.FormValue("to"), strings.TrimSpace(r.FormValue("confirm"))
	if to != relocate.Home && to != relocate.VPS && relocate.ValidName(to) != nil {
		http.Error(w, "Choose where to move the apps.", http.StatusBadRequest)
		return
	}
	plan := s.movePlan(nil)
	if !slices.ContainsFunc(plan.Places, func(m movePlace) bool { return m.ID == to }) {
		http.Error(w, "The apps can't be moved to "+placeWords(to)+" as things are — nothing was started. The Apps page says what is missing.", http.StatusBadRequest)
		return
	}
	args := []string{"apps", "move", "--to", to}
	if r.FormValue("gone") != "" {
		if to != relocate.Home || !plan.Away {
			http.Error(w, "Leaving a lost server behind only goes with bringing the apps back to this server — nothing was started.", http.StatusBadRequest)
			return
		}
		args = append(args, "--source-gone")
	}
	// What a move asks for before it gives data up is a place's name: typed here for the next run.
	if confirm != "" {
		if confirm != relocate.Home && confirm != relocate.VPS && relocate.ValidName(confirm) != nil {
			http.Error(w, "The confirmation field takes the word a move asked for, and only then. Empty it, or type that word — nothing was started.", http.StatusBadRequest)
			return
		}
		args = append(args, "--confirm", confirm)
	}
	if j, ok := s.startJob(w, r, "apps-move", "Move the apps to "+placeWords(to), args); ok {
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
	case len(p.Regions) == 0 && !provider.OptionShape.MatchString(region):
		// A provider of your own that lists no regions takes any, as `hsctl server create` does.
		http.Error(w, "Type one of "+p.Name+"'s regions, as "+p.Name+" spells it — nothing was started.", http.StatusBadRequest)
		return
	case len(p.Regions) > 0 && !has(p.Regions, region):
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

// handleServerDestroy starts `hsctl server destroy NAME --confirm NAME`, once the operator typed
// the server's name: checked here as well as by hsctl, so a stray or replayed POST can't delete a
// server. One that still holds something of an app isn't deleted: hsctl refuses it too.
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
	servers := s.movePlan(nil).Servers
	i := slices.IndexFunc(servers, func(row serverRow) bool { return row.Name == name && row.MadeAt != "" })
	if i < 0 {
		http.Error(w, "hsctl didn't make a server called "+name+", so there's none to delete — nothing was started.", http.StatusBadRequest)
		return
	}
	if strings.TrimSpace(r.FormValue("confirm")) != name {
		http.Error(w, "Type "+name+" to confirm — nothing was deleted.", http.StatusForbidden)
		return
	}
	if uses := servers[i].Uses; len(uses) > 0 {
		http.Error(w, name+" still holds: "+strings.Join(uses, "; ")+". Bring the apps back to this server first — nothing was deleted.", http.StatusConflict)
		return
	}
	s.Log.Warn("server deletion requested", "server", name, "from", remoteIP(r))
	if j, ok := s.startJob(w, r, "server-destroy", "Delete the server "+name, []string{"server", "destroy", name, "--confirm", name}); ok {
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
    {{if .On}}<p>Runs on <b>{{.On}}</b>{{if .URL}}, at <a href="{{.URL}}">{{.URL}}</a>{{end}}. It can't be switched here while it is there: move the apps back first.</p>{{end}}</div>
  <div>{{if .On}}<button class="btn gray sm" disabled title="{{.Name}} runs on {{.On}}. Move the apps back to switch it here.">Switch off</button>
    {{else if .Enabled}}<button class="btn gray sm" data-post="/admin/apps/toggle" data-body="app={{.Dir}}&amp;action=disable" data-reload="1" data-ok="Switch off {{.Name}}" data-confirm="Switch off {{.Name}}? It stops now and disappears from the home page. Your data is kept.">Switch off</button>
    {{else}}<button class="btn green sm" data-post="/admin/apps/toggle" data-body="app={{.Dir}}&amp;action=enable" data-reload="1" data-confirm="">Switch on</button>{{end}}</div>
</div>{{end}}
</div>
<details class="more"><summary>What switching off does, and removing an app for good</summary>
<p>Anyone who opens a switched-off app's address sees a “this app isn't running” page that points back here. Caddy (the HTTPS front door) and this dashboard can't be switched off. To remove an app for good, including its data, use the terminal: <code>hsctl apps disable NAME</code> then <code>docker compose -f NAME/docker-compose.yml down -v</code>.</p></details>

<details class="panel" id="move"><summary>Move the apps to another server</summary>
<p class="muted">The apps can run on another machine of yours, on a VPS this server makes for them, or on the control plane's VPS. They move together, all of them but Pi-hole, which answers the home network and stays here. They are stopped, backed up as they are at that moment, restored from that backup at the new place and started there. Afterwards they are reached at their VPN names (such as <code>{{.Example}}</code>) from any device on the VPN, also while this server is off. Nothing of them is kept on a server they leave. On this server their data stays, unused, until they come back or you delete it.</p>
{{if .RemoteOff}}<div class="note">Remote access isn't set up, so an app on another server couldn't be reached. <a href="/admin/remote">Set up remote access</a> first.</div>{{end}}
{{if .NoToken}}<div class="note">The other servers need a Cloudflare token of their own, for the certificate of the app names. Store it below.</div>{{end}}
{{if .NotShared}}<div class="note">On another server the apps are backed up by that server itself, into the same place as this server's backups, so the backups have to be in S3 storage, which both can reach. On the <a href="/admin/backup">Backups</a> page: set the destination to S3 storage, store its keys, click Initialize repo, then Back up now.{{if .Away}} Until then the apps can only be brought back as a lost server's are, from the newest backup.{{end}}</div>{{end}}
{{if .NoServers}}<div class="note">There's no machine to move an app to yet. Make one at a VPS provider, or add one of your own, under Servers below.</div>{{end}}

{{if .Apps}}<p>They run on <b>{{.Place}}</b>: {{range $i, $a := .Apps}}{{if $i}}, {{end}}{{$a}}{{end}}.{{if .Apart}} Not all of them are in the same place: moving brings them together.{{end}}</p>
{{if .Places}}<form method="post" action="/admin/apps/move" data-job="1" data-reload="1" data-confirm="Move the apps now? They are stopped until they run at the new place, which can take several minutes each. If it fails before they are all there, they are started again where they were.">
  <div class="field"><label for="mvto">Move to</label>
    <select class="in" id="mvto" name="to" style="max-width:36em">{{range .Places}}<option value="{{.ID}}">{{.Label}}</option>{{end}}</select>
    <p class="hint">If a move was cut off (the power went, the connection dropped), choose the place the page says they run on: that finishes it and moves nothing again.</p></div>
  {{if .Away}}<div class="field"><label class="pick"><input type="checkbox" name="gone" value="1"><span><b>{{.Place}} is gone for good</b><small>Bring the apps back without it, as the newest backup has them. What was written to them there after that backup is lost. The move asks for a word first.</small></span></label></div>{{end}}
  <div class="field"><label for="mvconfirm">Confirmation word</label>
    <input class="in" id="mvconfirm" name="confirm" placeholder="(usually empty)" autocomplete="off" style="max-width:20em">
    <p class="hint">Only if a move stopped and asked you to type a word because it gives data up. Type it here and move again.</p></div>
  <button class="btn">Move the apps</button>
</form>{{end}}{{else if not (or .RemoteOff .NoToken .NoServers)}}<p class="hint">No app can be moved right now: an app has to be switched on to move.</p>{{end}}

<h3>Servers</h3>
{{if .Servers}}<div class="scroll"><table><tr><th>Name</th><th>Login</th><th>On it</th><th></th></tr>
{{range .Servers}}<tr><td><b>{{.Name}}</b>{{if .MadeAt}}<div class="muted">made at {{.MadeAt}}</div>{{end}}</td><td><code>{{.Login}}</code></td>
  <td>{{range .Uses}}<div>{{.}}</div>{{else}}<span class="muted">nothing</span>{{end}}</td>
  <td><div class="row end"><button class="btn gray sm" data-post="/admin/apps/server/check" data-body="name={{.Name}}" data-ok="Check {{.Name}}" data-confirm="">Check</button>
  {{if .Removable}}<button class="btn gray sm red" data-post="/admin/apps/server/remove" data-body="name={{.Name}}" data-reload="1" data-ok="Remove {{.Name}}" data-confirm="Remove {{.Name}}? This server forgets the machine. Nothing is changed on the machine itself.">Remove</button>{{end}}</div></td></tr>
{{if .MadeAt}}<tr><td colspan="4"><details class="more"><summary>Delete {{.Name}} at {{.MadeAt}}</summary>
{{if .Uses}}<p class="hint" style="margin:0 0 8px">It can't be deleted yet. It still holds: {{range .Uses}}{{.}}; {{end}}bring the apps back to this server first, with <b>Move the apps</b> above.</p>{{else}}<form method="post" action="/admin/apps/server/destroy" data-job="1" data-reload="1">
  <input type="hidden" name="name" value="{{.Name}}">
  <p class="hint" style="margin:0 0 8px">Deletes the server at its provider, with its address and firewall. Nothing of the apps is on it. Type <code>{{.Name}}</code> to confirm.</p>
  <div class="row"><input class="in" name="confirm" autocomplete="off" required aria-label="Type {{.Name}} to confirm" style="max-width:20em">
  <button class="btn red">Delete the server</button></div>
</form>{{end}}</details></td></tr>{{end}}
{{end}}</table></div>
<p class="hint">Check logs in and says whether the machine can run an app. A machine can't be removed or deleted while the apps run on it.</p>{{end}}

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
    <input class="in" id="mkregiontext" name="region" placeholder="the region, as the provider spells it" autocomplete="off" required disabled hidden>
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
    return !!first;
  }
  // A provider that lists no regions gets a box to type one in.
  function both(){
    var region=document.getElementById('mkregion'), text=document.getElementById('mkregiontext');
    var listed=fit(region);
    region.hidden=region.disabled=!listed; text.hidden=text.disabled=listed;
    fit(document.getElementById('mkplan'));
  }
  if(prov.options[prov.selectedIndex] && prov.options[prov.selectedIndex].disabled){
    for(var i=0;i<prov.options.length;i++){ if(!prov.options[i].disabled){ prov.selectedIndex=i; break; } }
  }
  prov.addEventListener('change', both); both();
})();
</script>` + shellEnd
