package web

import (
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/Rishikesh01/homeserver/hsctl/internal/access"
	"github.com/Rishikesh01/homeserver/hsctl/internal/config"
	"github.com/Rishikesh01/homeserver/hsctl/internal/provider"
)

// The Remote access page: everything `hsctl controlplane`, `hsctl infra` and `hsctl vpn` do, from
// the browser. The long-running operations (setup, move, undo, deleting the old server) are
// dashboard jobs that run hsctl with arguments built here from the form — never raw from the
// browser: each value is checked against a strict shape first. Tokens are the exception: a job's
// arguments are written to its log, so tokens are stored straight from the POST and never passed
// along.

type remoteData struct {
	access.Overview
	Flash       flash
	Busy, JobID string
	// Is* say where the control plane runs, for the template.
	IsHome, IsVPS, IsCloud, IsSetUp bool
	// Working says remote access is fully on: the names are served, this server's client is
	// connected to the control plane right now, and a control plane hosted here is running.
	Working                   bool
	HasCloudflare, HasNetBird bool
	// PreviousWords is where the control plane was before the last move, in words.
	PreviousWords string
	// MovedWords is when the last move finished, as people write it.
	MovedWords string
	CloudURL   string
	// Usable are the VPS providers that can be chosen; Sel is the one the forms start on.
	Usable []access.ProviderStatus
	Sel    string
	// MoveHome says the control plane can move to this server; MoveTo are the providers it can
	// move to; MoveSel the one that form starts on. While an old copy is kept, the only move
	// there is leads back to it.
	MoveHome bool
	MoveTo   []moveTarget
	MoveSel  string
}

// moveTarget is a provider the control plane can move to. Standing says its server is already
// there (the old one, from before the last move), so there's no region to choose.
type moveTarget struct {
	access.ProviderStatus
	Standing bool
}

func (s *Server) remoteData() remoteData {
	o := s.Access.Overview()
	d := remoteData{Overview: o, CloudURL: config.NetBirdCloudURL,
		IsHome: o.Settings.ControlPlane == config.OnHomeserver, IsVPS: o.Settings.ControlPlane == config.OnVPS,
		IsCloud: o.Settings.ControlPlane == config.OnCloud, IsSetUp: o.Settings.ControlPlane != "",
		HasCloudflare: o.Tokens[access.Cloudflare], HasNetBird: o.Tokens[access.NetBird]}
	for _, p := range o.Providers {
		if p.Problem != "" {
			continue
		}
		d.Usable = append(d.Usable, p)
		if p.Chosen || d.Sel == "" {
			d.Sel = p.ID
		}
	}
	switch o.Previous {
	case config.OnVPS:
		d.PreviousWords = "the VPS at " + o.Old.IP
	case config.OnHomeserver:
		d.PreviousWords = "this server"
	}
	d.MovedWords = o.MovedAt
	if t, err := time.Parse(time.RFC3339, o.MovedAt); err == nil {
		d.MovedWords = t.Local().Format("2 Jan 2006, 15:04")
	}
	d.MoveHome = d.IsVPS && o.Previous != config.OnVPS
	ready := false // the provider the form starts on can be moved to as things are
	for _, p := range d.Usable {
		back := o.Previous == config.OnVPS && p.ID == o.OldProvider
		if (d.IsVPS && p.ID == o.Settings.VPSProvider) || (o.Previous != "" && !back) {
			continue
		}
		d.MoveTo = append(d.MoveTo, moveTarget{ProviderStatus: p, Standing: back})
		if d.MoveSel == "" || (back || p.HasKeys) && !ready {
			d.MoveSel, ready = p.ID, back || p.HasKeys
		}
	}
	d.Working = o.Settings.VPN && o.Link.Connected && (!d.IsHome || o.Server == "running")
	d.Busy, d.JobID = s.busyNote()
	return d
}

func (s *Server) handleRemote(w http.ResponseWriter, r *http.Request) {
	// The providers' regions and plans are asked for again when they're old. Not waited for: the
	// page shows the last list, and the new one the next time it's opened.
	if s.listing.CompareAndSwap(false, true) {
		go func() {
			defer s.listing.Store(false)
			if err := s.Access.RefreshProviders(access.ListingAge); err != nil {
				s.Log.Warn("listing the VPS providers' regions and plans", "err", err)
			}
		}()
	}
	d := s.remoteData()
	d.Flash = takeFlash(w, r)
	render(w, remoteTmpl, d)
}

// handleRemoteLive renders the status card's live part again: the page asks for it every few
// seconds, so "connected" means the client said so just now.
func (s *Server) handleRemoteLive(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	render(w, remoteLiveTmpl, s.remoteData())
}

// handleRemoteToken stores one token. It takes the operation lock: a setup running at the same
// time reads the same file.
func (s *Server) handleRemoteToken(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Redirect(w, r, "/admin/remote", http.StatusSeeOther)
		return
	}
	kind := access.Token(r.FormValue("kind"))
	value := r.FormValue("value")
	// A VPS provider's keys: one field per key its manifest lists.
	var keys map[string]string
	var prov provider.Provider
	if kind == "provider" {
		var err error
		if prov, err = provider.Load(provider.Dir(s.Repo.Root), r.FormValue("provider")); err != nil {
			redirectFlash(w, r, "/admin/remote", "Not saved — "+err.Error(), true)
			return
		}
		keys = map[string]string{}
		for _, k := range prov.Keys {
			keys[k.Env] = r.FormValue("key." + k.Env)
			value += keys[k.Env]
		}
	}
	if strings.TrimSpace(value) == "" {
		redirectFlash(w, r, "/admin/remote", "Not saved — the box was empty.", true)
		return
	}
	lock, err := s.Lock.Acquire("dashboard: remote access token", 0)
	if err != nil {
		redirectFlash(w, r, "/admin/remote", "Not saved — "+err.Error(), true)
		return
	}
	defer lock.Release()
	what := string(kind) + " token"
	if keys != nil {
		what = "keys for " + prov.Name
		err = s.Access.SetProviderKeys(prov.ID, keys)
	} else {
		err = s.Access.SetToken(kind, value)
	}
	if err != nil {
		s.Log.Warn("token not stored", "kind", kind, "provider", prov.ID, "err", err, "from", remoteIP(r))
		redirectFlash(w, r, "/admin/remote", "Not saved — "+err.Error(), true)
		return
	}
	s.Log.Info("token stored", "kind", kind, "provider", prov.ID, "from", remoteIP(r))
	redirectFlash(w, r, "/admin/remote", "Saved the "+what+". It isn't shown again.", false)
}

// maxProviderUpload bounds the files of one provider (they are a few kilobytes of text).
const maxProviderUpload = 4 << 20

// handleRemoteProviderAdd installs a VPS provider of the operator's own from uploaded files: its
// provider.json, main.tf and whatever those refer to. The files are checked against what hsctl
// needs from a provider before anything is written.
func (s *Server) handleRemoteProviderAdd(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Redirect(w, r, "/admin/remote", http.StatusSeeOther)
		return
	}
	fail := func(msg string) { redirectFlash(w, r, "/admin/remote#providers", "Not added — "+msg, true) }
	r.Body = http.MaxBytesReader(w, r.Body, maxProviderUpload)
	if err := r.ParseMultipartForm(maxProviderUpload); err != nil {
		fail("the files couldn't be read (together they may be at most 4 MB).")
		return
	}
	defer r.MultipartForm.RemoveAll()
	id := strings.ToLower(strings.TrimSpace(r.FormValue("name")))
	files := map[string][]byte{}
	for _, fh := range r.MultipartForm.File["files"] {
		f, err := fh.Open()
		if err != nil {
			fail(err.Error())
			return
		}
		b, err := io.ReadAll(f)
		f.Close()
		if err != nil {
			fail(err.Error())
			return
		}
		// Browsers send a picked folder's files with its name in front: keep the last part.
		name := fh.Filename
		if i := strings.LastIndexAny(name, `/\`); i >= 0 {
			name = name[i+1:]
		}
		files[name] = b
	}
	lock, err := s.Lock.Acquire("dashboard: add a VPS provider", 0)
	if err != nil {
		fail(err.Error())
		return
	}
	defer lock.Release()
	p, err := s.Access.AddProvider(id, files, r.FormValue("replace") == "yes")
	if err != nil {
		s.Log.Warn("provider not added", "id", id, "err", err, "from", remoteIP(r))
		fail(err.Error())
		return
	}
	s.Log.Info("provider added", "id", p.ID, "files", len(files), "from", remoteIP(r))
	redirectFlash(w, r, "/admin/remote#providers", "Added "+p.Name+". Choose it under “On a VPS” and give it its keys.", false)
}

// handleRemoteProviderRemove deletes a provider the operator added.
func (s *Server) handleRemoteProviderRemove(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Redirect(w, r, "/admin/remote", http.StatusSeeOther)
		return
	}
	id := r.FormValue("provider")
	lock, err := s.Lock.Acquire("dashboard: remove a VPS provider", 0)
	if err != nil {
		redirectFlash(w, r, "/admin/remote#providers", "Not removed — "+err.Error(), true)
		return
	}
	defer lock.Release()
	if err := s.Access.RemoveProvider(id); err != nil {
		redirectFlash(w, r, "/admin/remote#providers", "Not removed — "+err.Error(), true)
		return
	}
	s.Log.Info("provider removed", "id", id, "from", remoteIP(r))
	redirectFlash(w, r, "/admin/remote#providers", "Removed the provider "+id+".", false)
}

// argShape is what a form value may look like before it becomes an hsctl argument: a name, a
// domain, a URL, an email address. Nothing that could be read as a flag or split in two.
var argShape = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9@._:/+-]{0,252}$`)

// formArgs turns form fields into flags: for each pair (field, flag), a non-empty field adds
// "flag value". It reports the first field whose value isn't a plain word.
func formArgs(r *http.Request, pairs ...string) (args []string, bad string) {
	for i := 0; i+1 < len(pairs); i += 2 {
		v := strings.TrimSpace(r.FormValue(pairs[i]))
		if v == "" {
			continue
		}
		if !argShape.MatchString(v) {
			return nil, pairs[i]
		}
		args = append(args, pairs[i+1], v)
	}
	return args, ""
}

// handleRemoteSetup starts `hsctl controlplane setup` with the form's choices.
func (s *Server) handleRemoteSetup(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Redirect(w, r, "/admin/remote", http.StatusSeeOther)
		return
	}
	on := r.FormValue("on")
	if on != config.OnHomeserver && on != config.OnVPS && on != config.OnCloud {
		http.Error(w, "Choose where the control plane runs.", http.StatusBadRequest)
		return
	}
	// Only the fields that belong to the choice are passed on.
	pairs := []string{"app_domain", "--app-domain", "confirm", "--confirm"}
	switch on {
	case config.OnHomeserver:
		pairs = append(pairs, "domain", "--domain", "zone", "--zone", "email", "--email")
	case config.OnVPS:
		pairs = append(pairs, "domain", "--domain", "zone", "--zone", "email", "--email", "provider", "--provider", "region", "--region", "plan", "--plan")
	case config.OnCloud:
		pairs = append(pairs, "url", "--url")
	}
	args, bad := formArgs(r, pairs...)
	if bad != "" {
		http.Error(w, "The value for "+strings.ReplaceAll(bad, "_", " ")+" doesn't look right — nothing was started.", http.StatusBadRequest)
		return
	}
	args = append([]string{"controlplane", "setup", "--on", on}, args...)
	if r.FormValue("rebuild") == "yes" {
		args = append(args, "--rebuild")
	}
	if j, ok := s.startJob(w, r, "controlplane-setup", "Set up remote access", args); ok {
		writeJobID(w, j)
	}
}

// handleRemoteMove starts `hsctl controlplane move`.
func (s *Server) handleRemoteMove(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Redirect(w, r, "/admin/remote", http.StatusSeeOther)
		return
	}
	to := r.FormValue("to")
	if to != config.OnHomeserver && to != config.OnVPS {
		http.Error(w, "Choose where to move the control plane.", http.StatusBadRequest)
		return
	}
	pairs := []string{"confirm", "--confirm"}
	if to == config.OnVPS {
		pairs = append(pairs, "provider", "--provider", "region", "--region", "plan", "--plan")
	}
	args, bad := formArgs(r, pairs...)
	if bad != "" {
		http.Error(w, "The value for "+bad+" doesn't look right — nothing was started.", http.StatusBadRequest)
		return
	}
	title := map[string]string{config.OnVPS: "Move the control plane to a VPS", config.OnHomeserver: "Move the control plane to this server"}[to]
	if to == config.OnVPS && s.Access.Where() == config.OnVPS {
		title = "Move the control plane to another provider"
	}
	if j, ok := s.startJob(w, r, "controlplane-move", title, append([]string{"controlplane", "move", "--to", to}, args...)); ok {
		writeJobID(w, j)
	}
}

// handleRemoteRemoveOld deletes the control plane's old place — but only when the operator typed
// its name, checked here as well as by hsctl, so a stray or replayed POST can't delete a server.
func (s *Server) handleRemoteRemoveOld(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Redirect(w, r, "/admin/remote", http.StatusSeeOther)
		return
	}
	want := s.Access.OldName()
	if want == "" {
		http.Error(w, "There's no old control plane left to delete.", http.StatusConflict)
		return
	}
	if strings.TrimSpace(r.FormValue("confirm")) != want {
		http.Error(w, "Type "+want+" to confirm — nothing was deleted.", http.StatusForbidden)
		return
	}
	s.Log.Warn("old control plane removal requested", "name", want, "from", remoteIP(r))
	if j, ok := s.startJob(w, r, "controlplane-remove-old", "Delete the old control plane",
		[]string{"controlplane", "remove-old", "--confirm", want}); ok {
		writeJobID(w, j)
	}
}

// remoteLiveTmpl is the part of the status card that is re-rendered while the page is open.
const remoteLiveTmpl = `<h2 style="font-size:1.267rem;margin:0 0 4px">{{if .Working}}<span class="good">●</span> Remote access is on{{else}}<span class="poor">●</span> Remote access needs attention{{end}}</h2>
<p class="muted" style="margin:0 0 14px">The control plane runs {{.Where}}.{{if and .VPNAddr .Link.Known (not .Link.Connected)}} This server can't reach it right now, so devices away from home can't open the apps.{{end}}</p>
<div class="checks">
  {{if .IsHome}}<div class="check"><div class="k">Control plane on this server</div>{{if eq .Server "running"}}<span class="tag ok">running</span>{{else}}<span class="tag bad">{{if .Server}}{{.Server}}{{else}}not started{{end}}</span>{{end}}</div>{{end}}
  {{if .IsVPS}}<div class="check"><div class="k">The VPS</div>{{if .VPSIP}}<code>{{.VPSIP}}</code>{{else}}<span class="tag bad">not created yet</span>{{end}}<small>{{.Provider}}, {{.Settings.VPSRegion}}{{if .Settings.VPSPlan}}, plan {{.Settings.VPSPlan}}{{end}}</small></div>{{end}}
  <div class="check"><div class="k">This server on the VPN</div>{{if not .VPNAddr}}<span class="tag bad">not joined</span>{{if and .Client (ne .Client "running")}}<small>client {{.Client}}</small>{{end}}{{else if .Link.Connected}}<span class="tag ok">connected</span> <code>{{.VPNAddr}}</code><small>Control plane reachable · {{if .Link.Peers}}{{.Link.PeersConnected}} of {{.Link.Peers}} devices have a tunnel up{{else}}no other devices yet{{end}}</small>{{else if .Link.Known}}<span class="tag bad">not connected</span> <code>{{.VPNAddr}}</code><small>{{.Link.Problem}}</small>{{else}}<span class="tag warn">joined, state unknown</span> <code>{{.VPNAddr}}</code><small>{{if ne .Client "running"}}Its client is {{if .Client}}{{.Client}}{{else}}not there{{end}}{{else}}Its client didn't answer{{end}}</small>{{end}}</div>
  <div class="check"><div class="k">App names</div>{{if .Settings.VPN}}<span class="tag ok">served</span>{{else}}<span class="tag bad">off</span>{{end}}</div>
  <div class="check"><div class="k">Home network</div><span class="tag ok">unchanged</span></div>
</div>`

const remoteTmpl = `{{head "Remote access"}}
<style>
.only{display:none}
#ra[data-on="homeserver"] .only.homeserver,#ra[data-on="vps"] .only.vps,#ra[data-on="cloud"] .only.cloud{display:block}
.choice{display:grid;grid-template-columns:repeat(auto-fit,minmax(min(15rem,100%),1fr));gap:10px}
.choice label{display:block;position:relative;border:1px solid var(--line2);border-radius:10px;padding:12px 14px;cursor:pointer}
.choice label:hover{border-color:var(--dim)}.choice input{position:absolute;opacity:0}
.choice label.sel{border-color:var(--accent);background:rgba(91,140,255,.09);box-shadow:0 0 0 1px var(--accent) inset}
.choice label:focus-within{outline:2px solid var(--accent);outline-offset:2px}
.choice label.off{opacity:.45;cursor:not-allowed}.choice label.off:hover{border-color:var(--line2)}
.choice small{display:block;color:var(--muted);font-size:0.867rem;margin-top:3px}
.choice .cost{display:block;margin-top:8px;font-size:0.833rem;font-weight:600;color:var(--fg)}
.step{display:grid;grid-template-columns:auto minmax(0,1fr);gap:0 14px;margin:0 0 26px}
.step>.n{width:26px;height:26px;border-radius:50%;background:rgba(91,140,255,.16);color:var(--accent);display:grid;place-items:center;font-weight:700;font-size:0.867rem}
.step h3{margin:2px 0 12px}
.checks{display:grid;grid-template-columns:repeat(auto-fit,minmax(min(13rem,100%),1fr));gap:10px}
.check{border:1px solid var(--line);border-radius:10px;padding:10px 12px;background:var(--card2)}
.check .k{font-size:0.833rem;color:var(--muted);margin-bottom:3px}.check small{display:block;color:var(--muted);font-size:0.867rem;margin-top:4px}
.hosts{display:grid;grid-template-columns:repeat(auto-fill,minmax(min(17rem,100%),1fr));gap:6px 18px;margin:0 0 4px;padding:0;list-style:none;font-size:0.967rem}
.key{border-top:1px solid var(--line);padding:12px 0}.key:first-of-type{border-top:0;padding-top:0}
[data-prov][hidden],[data-mprov][hidden]{display:none!important}
.sublbl{margin:0 0 8px;font-size:.867rem;font-weight:600;color:var(--muted)}
.musts{margin:8px 0;padding-left:1.2em}.musts li{margin:5px 0}
.key summary{cursor:pointer;font-weight:600}.key form{margin-top:8px}.key .in{flex:1;min-width:min(200px,100%)}
@media(max-width:560px){.step{grid-template-columns:minmax(0,1fr)}.step>.n{margin-bottom:6px}}
ol.todo{margin:6px 0 0;padding-left:20px}ol.todo li{margin:3px 0}
</style>
{{shell "remote"}}
<div id="ra" data-setup="{{if .IsSetUp}}1{{end}}" data-on="{{if .IsSetUp}}{{.Settings.ControlPlane}}{{else}}vps{{end}}">
<div class="head"><div><h1>Remote access</h1><p class="sub">Reach every app from anywhere over NetBird, each at its own name. At home, <code>https://{{.Settings.ServerIP}}</code> and the app ports keep working as before.</p></div></div>
{{with .Flash}}{{if .Msg}}<div class="flash{{if .Err}} err{{end}}" role="status">{{.Msg}}</div>{{end}}{{end}}
{{if and .Busy (not .JobID)}}<div class="note" role="status">Running now: {{.Busy}}</div>{{end}}

{{range .Stray}}<div class="note" role="status"><b>A server hsctl made stands at {{.}} and nothing uses it.</b> It costs money until it's deleted. From the terminal: <code>hsctl infra destroy {{.}}</code></div>{{end}}
{{if .AddressChanged}}<div class="note" role="alert"><b>The VPS can't be reached from here:</b> {{.AddressChanged}}. Under <b>Settings and keys</b> below, run the setup again: it changes nothing else.</div>{{end}}
{{if .Unfinished}}<div class="note" role="status"><b>Remote access is not set up yet:</b> the setup of the control plane {{.Where}} never got to the end. Under <b>Settings and keys</b> below, run it again to finish it, or choose another place for the control plane first.{{if .IsVPS}} A server that was already made for it has to be deleted before another place is taken (<code>hsctl infra destroy {{.Settings.VPSProvider}}</code>).{{end}}</div>{{end}}
{{if .IsSetUp}}
<section class="panel">
<div class="ph" style="align-items:flex-start"><span class="live" id="rastamp">Live · rechecked every 15 seconds</span>
  <div class="row"><button class="btn gray sm" data-slug="vpn-status" data-confirm="">Check the app names and certificates</button>
  <button class="btn gray sm" data-slug="controlplane-status" data-confirm="">Show details</button></div></div>
<div data-live="/admin/remote/live" data-stamp="rastamp">` + remoteLiveTmpl + `</div>
<p class="muted" style="margin-top:14px">Devices connect to <code>{{.URL}}</code> <button type="button" class="lnk" data-copy="{{.URL}}">Copy</button></p>
</section>

<section class="panel">
<h2>Your apps, from anywhere</h2>
<ul class="hosts">{{range .Hosts}}<li><a href="https://{{.}}">{{.}}</a></li>{{end}}</ul>
<h3>Add a phone or laptop</h3>
<ol class="todo"><li>Install the NetBird app.</li><li>Set its server to <code>{{.URL}}</code>.</li><li>Sign in. There's no certificate to install.</li></ol>
{{if .IsCloud}}<p class="hint">In NetBird's dashboard, put each person's devices in the group <code>family</code>: only that group resolves the app names and may reach this server.</p>{{end}}
<div class="row" style="margin-top:16px">
{{if .Settings.VPN}}<button class="btn gray" data-slug="vpn-disable" data-reload="1" data-confirm="Stop serving the app names? Devices away from home lose access until you switch it back on. The home network is unaffected.">Stop serving the app names</button>
{{else}}<button class="btn green" data-slug="vpn-enable" data-reload="1" data-confirm="">Serve the app names</button>{{end}}
<button class="btn gray" data-slug="vpn-join" data-reload="1" data-confirm="Rejoin this server to the VPN? The apps are unreachable from outside for a minute, and its VPN address may change.">Rejoin this server to the VPN</button>
</div>
</section>

{{if .Previous}}<section class="panel warn">
<h2>The old control plane is still there</h2>
<p>On {{.PreviousWords}}, stopped, with its data as it was at the move ({{.MovedWords}}).{{if eq .Previous "vps"}} <b>The VPS keeps costing money until it's deleted.</b>{{end}}</p>
<div class="row"><button class="btn gray" data-slug="controlplane-rollback" data-reload="1" data-confirm="Undo the last move? The control plane goes back as it was then: devices that joined since have to join again.">Undo the move</button>
{{if .IsVPS}}<button class="btn gray" data-slug="controlplane-rollback-unreachable" data-reload="1" data-confirm="Go back without the VPS? Use this only if the VPS can't be reached. The control plane starts here from the copy kept at the last move: devices that joined since have to join again. If the VPS comes back, its control plane must not keep running: delete it as the old copy.">Undo the move — the VPS can't be reached</button>{{end}}</div>
<form method="post" action="/admin/remote/remove-old" data-job="1" data-reload="1" style="margin-top:16px">
  <label class="lbl" for="oldname">Or delete it for good</label>
  <p class="hint" style="margin:0 0 8px">Removes {{if eq .Previous "vps"}}the server and everything on it, and what was made with it at the provider{{else}}the stopped containers and their copy of the data on this server{{end}}. The move can't be undone afterwards. Type <code>{{.OldName}}</code> to confirm.</p>
  <div class="row"><input class="in" id="oldname" name="confirm" autocomplete="off" required style="max-width:20em">
  <button class="btn red">Delete the old control plane</button></div>
</form>
</section>{{end}}

{{if and (or .IsHome .IsVPS) (not .Unfinished)}}<section class="panel">
<h2>Move the control plane</h2>
<p class="muted">Its database, key and certificate move with it and its public name stays the same, so nobody signs in again. A backup of this server is taken first. The control plane is unavailable for a few minutes, and devices can take up to ten more to find it at its new address: direct connections that are already up keep working meanwhile, relayed ones drop until then.</p>
{{if .Previous}}<p class="hint">Only one old copy is kept. While the one above is there, the control plane can only move back to it; delete it to move somewhere else.</p>{{end}}
{{if .MoveHome}}<form method="post" action="/admin/remote/move" data-job="1" data-reload="1" data-confirm="Move the control plane to this server? It needs a public IPv4 address of your own (not CGNAT), TCP 443 and UDP 3478 forwarded on your router, and NAT loopback. The move stops with instructions if they're missing.">
  <input type="hidden" name="to" value="homeserver">
  <button class="btn">Move to this server</button>
</form>{{end}}
{{if .MoveTo}}<form method="post" action="/admin/remote/move" data-job="1" data-reload="1" class="row"{{if .MoveHome}} style="margin-top:12px"{{end}} data-confirm="Move the control plane to the VPS at the provider you chose? If a new server is made there, it costs money from then on. It takes a few minutes.">
  <input type="hidden" name="to" value="vps">
  <label for="moveprov">Provider</label> <select class="in" id="moveprov" name="provider" style="max-width:22em">{{range .MoveTo}}<option value="{{.ID}}"{{if eq .ID $.MoveSel}} selected{{end}}>{{.Name}}{{if .Standing}} (the old server){{else if not .HasKeys}} (keys missing){{end}}</option>{{end}}</select>
  {{range .MoveTo}}{{$p := .}}{{if not .Standing}}<span data-mprov="{{.ID}}" style="display:inline-flex;align-items:center;gap:8px"{{if ne .ID $.MoveSel}} hidden{{end}}><label for="mr-{{.ID}}" style="margin:0">Region</label>
  {{if .Regions}}<select class="in" id="mr-{{.ID}}" name="region" style="max-width:20em"{{if ne .ID $.MoveSel}} disabled{{end}}>{{range .Regions}}<option value="{{.ID}}"{{if and $p.Chosen (eq .ID $.Settings.VPSRegion)}} selected{{end}}>{{if .Name}}{{.Name}} ({{.ID}}){{else}}{{.ID}}{{end}}</option>{{end}}</select>
  {{else}}<input class="in" id="mr-{{.ID}}" name="region" style="max-width:14em" required{{if ne .ID $.MoveSel}} disabled{{end}}>{{end}}</span>{{end}}{{end}}
  <button class="btn">{{if .IsVPS}}Move to this provider{{else}}Move to a VPS{{end}}</button>
</form>{{end}}
<div class="row" style="margin-top:12px">
<button class="btn gray sm" data-slug="controlplane-up" data-confirm="">Start the control plane</button>
<button class="btn gray sm" data-slug="controlplane-down" data-confirm="Stop the control plane? Devices keep the direct connections they have; relayed ones drop, and no device can newly connect until you start it again.">Stop the control plane</button>
</div>
</section>{{end}}
{{else}}
<div class="note">Remote access is <b>not set up</b> — the apps are on the home network only. The three steps below switch it on; nothing about the home network changes.</div>
{{end}}

<details class="panel"{{if not .IsSetUp}} open{{end}}><summary>{{if .IsSetUp}}Settings and keys{{else}}Set it up{{end}}</summary>

<div class="step"><div class="n">1</div><div>
<h3>Where NetBird's control plane runs</h3>
<div class="choice">
  <label><input type="radio" name="on" value="vps" form="setup"{{if or .IsVPS (not .IsSetUp)}} checked{{end}}><b>On a VPS</b>
    <small>hsctl creates a small server at a cloud provider you choose. Works on any home line, also behind CGNAT; nothing at home is opened to the internet.</small><span class="cost">From about $12 a month</span></label>
  <label><input type="radio" name="on" value="homeserver" form="setup"{{if .IsHome}} checked{{end}}><b>On this server</b>
    <small>Needs a public IPv4 address of your own (not CGNAT) and two ports forwarded on your router.</small><span class="cost">No extra cost</span></label>
  <label><input type="radio" name="on" value="cloud" form="setup"{{if .IsCloud}} checked{{end}}><b>NetBird Cloud</b>
    <small>NetBird runs the control plane and its admin dashboard. The free plan limits users and machines.</small><span class="cost">Nothing to host</span></label>
</div>
<div class="only vps" style="margin-top:14px">
<h4 class="sublbl">At which provider</h4>
<div class="choice prov">{{range .Usable}}
  <label{{if and $.IsVPS (not $.Unfinished) (ne .ID $.Sel)}} class="off" title="The control plane runs at another provider: move it to change that"{{end}}><input type="radio" name="provider" value="{{.ID}}" form="setup" data-name="{{.Name}}" data-cost="{{.Cost}}"{{if .InUse}} data-standing="1"{{end}}{{if eq .ID $.Sel}} checked{{end}}{{if and $.IsVPS (not $.Unfinished) (ne .ID $.Sel)}} disabled{{end}}><b>{{.Name}}</b> {{if .HasKeys}}<span class="tag ok">keys stored</span>{{else}}<span class="tag warn">keys needed</span>{{end}}
    <small>{{.Summary}}</small>{{if .Cost}}<span class="cost">{{.Cost}}</span>{{end}}</label>{{end}}
</div>
<p class="hint">{{if and .IsVPS (not .Unfinished)}}The control plane runs at this provider. To have it at another, use <b>Move the control plane</b> above. {{end}}Not listed? <a href="#providers" id="toproviders">Add a provider of your own</a>.</p>
</div>
<p class="only homeserver hint">Forward on your router: TCP 443 → {{.Settings.ServerIP}}:8449 and UDP 3478 → {{.Settings.ServerIP}}:3478. The router also has to do NAT loopback.</p>
</div></div>

<div class="step"><div class="n">2</div><div>
<h3>Keys</h3>
<details class="key"{{if not .HasCloudflare}} open{{end}}><summary>Cloudflare API token {{if .HasCloudflare}}<span class="tag ok">stored</span>{{else}}<span class="tag bad">missing</span>{{end}}</summary>
<form method="post" action="/admin/remote/token" autocomplete="off">
  <input type="hidden" name="kind" value="cloudflare">
  <p class="hint">Proves the certificates and sets the control plane's one public DNS record. Permissions: Zone → Zone → Read and Zone → DNS → Edit, on your domain's zone only.</p>
  <div class="row"><input class="in" type="password" name="value" autocomplete="new-password" aria-label="Cloudflare API token" required>
  <button class="btn gray">Save Cloudflare token</button></div>
</form></details>
{{range .Usable}}<details class="key only vps" data-prov="{{.ID}}"{{if not .HasKeys}} open{{end}}{{if ne .ID $.Sel}} hidden{{end}}><summary>{{.Name}} keys {{if .HasKeys}}<span class="tag ok">stored</span>{{else}}<span class="tag bad">missing</span>{{end}}</summary>
<form method="post" action="/admin/remote/token" autocomplete="off">
  <input type="hidden" name="kind" value="provider"><input type="hidden" name="provider" value="{{.ID}}">
  {{if .KeysHelp}}<p class="hint">{{.KeysHelp}}</p>{{end}}
  <div class="row">{{range .Keys}}<input class="in"{{if not .Shown}} type="password" autocomplete="new-password"{{else}} autocomplete="off"{{end}} name="key.{{.Env}}" placeholder="{{.Label}}{{if .Hint}} ({{.Hint}}){{end}}" aria-label="{{.Label}}" required>
  {{end}}<button class="btn gray">Save {{.Name}} keys</button></div>
</form></details>
{{end}}<details class="key only cloud"{{if not .HasNetBird}} open{{end}}><summary>NetBird access token {{if .HasNetBird}}<span class="tag ok">stored</span>{{else}}<span class="tag bad">missing</span>{{end}}</summary>
<form method="post" action="/admin/remote/token" autocomplete="off">
  <input type="hidden" name="kind" value="netbird">
  <p class="hint">Create one in NetBird's dashboard (it starts with <code>nbp_</code>). For a control plane of your own, hsctl makes and renews its own.</p>
  <div class="row"><input class="in" type="password" name="value" autocomplete="new-password" aria-label="NetBird access token" required>
  <button class="btn gray">Save NetBird token</button></div>
</form></details>
<p class="hint">Kept on this server only and never shown again. The NetBird token and the providers' keys are never put in backups: after restoring one, enter them again. The Cloudflare token is the one Caddy renews the app names' certificates with, so its copy in Caddy's settings is in the (encrypted) backups.</p>
</div></div>

<div class="step" style="margin-bottom:0"><div class="n">3</div><div>
<h3>Names</h3>
<form method="post" action="/admin/remote/setup" data-job="1" data-reload="open" id="setup">
  <div class="cols">
  <div class="field"><label for="app_domain">Base name for the apps</label>
    <input class="in" id="app_domain" name="app_domain" value="{{.Settings.AppDomain}}" placeholder="home.example.com" required>
    <p class="hint">A subdomain used for nothing else: the apps become <code>vault.</code>, <code>cloud.</code>, … under it. None of them goes into public DNS.</p></div>
  <div class="field only homeserver vps"><label for="domain">The control plane's public name</label>
    <input class="in" id="domain" name="domain" value="{{.Settings.NetBirdDomain}}" placeholder="netbird.example.com">
    <p class="hint">The one name in public DNS, and what every device connects to. It stays the same if the control plane moves later.</p></div>
  <div class="field only homeserver vps"><label for="zone">Cloudflare zone</label>
    <input class="in" id="zone" name="zone" value="{{.Settings.DNSZone}}" placeholder="example.com">
    <p class="hint">Leave empty for the public name without its first part.</p></div>
  <div class="field only homeserver vps"><label for="email">Your email</label>
    <input class="in" id="email" type="email" name="email" value="{{.Settings.ACMEEmail}}" placeholder="you@example.com">
    <p class="hint">The control plane's owner login, and where certificate expiry notices go.</p></div>
  {{range .Usable}}{{$p := .}}<div class="field only vps" data-prov="{{.ID}}"{{if ne .ID $.Sel}} hidden{{end}}><label for="region-{{.ID}}">Region at {{.Name}}</label>
    {{if .Regions}}<select class="in" id="region-{{.ID}}" name="region"{{if ne .ID $.Sel}} disabled{{end}}>{{range .Regions}}<option value="{{.ID}}"{{if and $p.Chosen (eq .ID $.Settings.VPSRegion)}} selected{{end}}>{{if .Name}}{{.Name}} ({{.ID}}){{else}}{{.ID}}{{end}}</option>{{end}}</select>
    {{else}}<input class="in" id="region-{{.ID}}" name="region" value="{{if .Chosen}}{{$.Settings.VPSRegion}}{{end}}"{{if ne .ID $.Sel}} disabled{{end}}>{{end}}
    <p class="hint">Pick the one nearest home: relayed traffic goes through it.</p></div>
  <div class="field only vps" data-prov="{{.ID}}"{{if ne .ID $.Sel}} hidden{{end}}><label for="plan-{{.ID}}">Plan</label>
    {{if .Plans}}<select class="in" id="plan-{{.ID}}" name="plan"{{if ne .ID $.Sel}} disabled{{end}}>{{$cur := .Plan}}{{if and .Chosen $.Settings.VPSPlan}}{{$cur = $.Settings.VPSPlan}}{{end}}{{range .Plans}}<option value="{{.ID}}"{{if eq .ID $cur}} selected{{end}}>{{if .Name}}{{.Name}}{{else}}{{.ID}}{{end}}</option>{{end}}</select>
    {{else}}<input class="in" id="plan-{{.ID}}" name="plan" value="{{if .Chosen}}{{$.Settings.VPSPlan}}{{end}}" placeholder="{{.Plan}}"{{if ne .ID $.Sel}} disabled{{end}}>{{end}}
    <p class="hint">The server's size. The smallest listed is enough for a family.</p></div>
  {{end}}  <div class="field only cloud"><label for="url">Management address</label>
    <input class="in" id="url" name="url" value="{{.Settings.NetBirdURL}}" placeholder="{{.CloudURL}}">
    <p class="hint">Leave as it is for NetBird Cloud.</p></div>
  </div>
  <details class="more"><summary>Rarely needed</summary><div>
    {{if .IsSetUp}}<p><label><input type="checkbox" name="rebuild" value="yes"> Switch between NetBird Cloud and my own control plane. This is a rebuild: nothing carries over, every person signs each device in again, and this server gets a new VPN address.</label></p>{{end}}
    <div class="field"><label for="confirmname">Confirmation name</label>
    <input class="in" id="confirmname" name="confirm" placeholder="(usually empty)" autocomplete="off" style="max-width:20em">
    <p class="hint">Only if an earlier run stopped and asked you to type a name to confirm deleting or replacing something.</p></div>
    <p>Tearing down what was created outside this server is done from the terminal: <code>hsctl infra destroy</code>.</p>
  </div></details>
  <div class="row" style="margin-top:14px">
  <button class="btn green">{{if .IsSetUp}}Apply settings{{else}}Set up remote access{{end}}</button>
  <button type="button" class="btn gray" data-slug="infra-plan" data-confirm="">Preview what changes outside this server</button>
  </div>
  <p class="hint">Safe to run again: it creates what's missing and leaves the rest alone. A first setup takes several minutes. The owner login of a new control plane appears in the output, and again whenever you need it under Run a command → Show logins (<code>hsctl secrets show</code>). On a VPS, your Cloudflare token and zone are tried before the server is made.</p>
</form>
</div></div>
</details>

<details class="panel" id="providers"><summary>VPS providers</summary>
<p class="muted">Where the control plane's server can be made. Each provider is a folder of Terraform code with a short description of its keys, regions and plans; hsctl and this page read whatever is there.</p>
<div class="list">{{range .Providers}}
<div class="item"><div class="lead"><b>{{.Name}}</b> <code>{{.ID}}</code>
  {{if .Shipped}}<span class="tag">comes with hsctl</span>{{else}}<span class="tag">yours</span>{{end}}
  {{if .Problem}}<span class="tag bad">not usable</span>{{else if .HasKeys}}<span class="tag ok">keys stored</span>{{else}}<span class="tag warn">keys needed</span>{{end}}
  {{if .InUse}}<span class="tag ok">a server is standing here</span>{{end}}
  {{if .Problem}}<pre class="box" style="margin-top:8px">{{.Problem}}</pre>{{else}}<small class="muted" style="display:block;margin-top:3px">{{if not .ListedAt.IsZero}}Regions and plans as {{.Name}} listed them on {{.ListedAt.Local.Format "2 Jan 2006, 15:04"}}.{{else if and .Live.Regions (not .HasKeys)}}Regions and plans are hsctl's own list until the keys are stored; then {{.Name}} is asked for today's.{{else if .Live.Regions}}Regions and plans are hsctl's own list: {{.Name}} hasn't been asked yet.{{else}}Regions and plans are the ones its description lists.{{end}}</small>
  {{if .ListErr}}<small class="poor" style="display:block;margin-top:3px">The last try to ask failed (are the keys right?): {{.ListErr}}</small>{{end}}{{end}}</div>
  {{if not .Shipped}}<form method="post" action="/admin/remote/provider/remove" data-confirm="Remove the provider {{.ID}}? Its code and its stored keys are deleted from this server.">
  <input type="hidden" name="provider" value="{{.ID}}"><button class="btn gray sm red" data-ok="Remove provider">Remove</button></form>{{end}}
</div>{{end}}</div>

<h3 style="margin-top:22px">Add a provider of your own</h3>
<p class="muted">For any cloud that has a Terraform provider (Hetzner, Google Cloud, Vultr, …). Pick the files of a folder that holds:</p>
<ul class="musts">
  <li><code>provider.json</code> — its name, the keys it needs (as environment variables), the regions and plans to offer, and which resource is the server.</li>
  <li><code>main.tf</code> — Terraform that makes a Debian server from the variables <code>region</code>, <code>plan</code>, <code>name</code>, <code>ssh_public_key</code> and <code>ssh_from</code>, opens only 443/tcp, 3478/udp and SSH from <code>ssh_from</code>, and outputs <code>ipv4</code>, <code>ssh_user</code> and <code>name</code>.</li>
  <li>Anything those refer to, such as a first-boot script that installs Docker.</li>
</ul>
<p class="hint">The full contract, and the two providers that come with hsctl as examples to copy: <code>infra/providers/README.md</code>.</p>
<form method="post" action="/admin/remote/provider/add" enctype="multipart/form-data" data-confirm="Add this provider? Its Terraform code will run on this server with the keys you give it — add only code you wrote or have read.">
  <div class="cols">
  <div class="field"><label for="provname">Name</label>
    <input class="in" id="provname" name="name" placeholder="hetzner" pattern="[a-z][a-z0-9-]{1,30}" required autocomplete="off">
    <p class="hint">Lower-case letters, digits and dashes. It becomes the folder <code>infra/providers/&lt;name&gt;</code>.</p></div>
  <div class="field"><label for="provfiles">Files</label>
    <input class="in" id="provfiles" type="file" name="files" multiple required>
    <p class="hint">Select every file of the folder at once.</p></div>
  </div>
  <p><label><input type="checkbox" name="replace" value="yes"> Replace a provider of mine that has this name</label></p>
  <button class="btn gray" data-ok="Add provider">Add provider</button>
</form>
</details>
</div>
{{foot .JobID}}
<script>
(function(){
  var ra=document.getElementById('ra'), radios=document.querySelectorAll('input[name=on]'),
      provs=document.querySelectorAll('input[name=provider][form=setup]'), setUp=ra.dataset.setup==='1';
  // Before the first setup the choices made so far survive saving a key (which reloads the page).
  function recall(name, list){ if(setUp) return; try{ var v=sessionStorage.getItem('hsra-'+name); list.forEach(function(r){ if(r.value===v) r.checked=true; }); }catch(e){} }
  function keep(name, v){ try{ sessionStorage.setItem('hsra-'+name, v); }catch(e){} }
  function show(attr, id){ document.querySelectorAll('['+attr+']').forEach(function(el){
    var on=el.getAttribute(attr)===id; el.hidden=!on;
    el.querySelectorAll('select[name],input[name=region],input[name=plan]').forEach(function(i){ i.disabled=!on; });
  }); }
  function mark(){
    radios.forEach(function(r){ r.parentNode.classList.toggle('sel', r.checked); if(r.checked){ ra.dataset.on=r.value; keep('on', r.value); } });
    provs.forEach(function(r){ r.parentNode.classList.toggle('sel', r.checked); if(r.checked){ show('data-prov', r.value); keep('provider', r.value); } });
  }
  // A setup that makes a new server says so, with what it costs, before it starts.
  var setupForm=document.getElementById('setup');
  function cost(){
    var msg='', on='';
    radios.forEach(function(r){ if(r.checked) on=r.value; });
    if(on==='vps') provs.forEach(function(r){ if(r.checked && !r.dataset.standing)
      msg='Create a server at '+r.dataset.name+'? It costs money'+(r.dataset.cost?' ('+r.dataset.cost.toLowerCase()+')':'')+
        ' from the moment it is made until you delete it. Your Cloudflare token and zone are tried first, so a mistake there costs nothing.'; });
    if(msg) setupForm.dataset.confirm=msg; else delete setupForm.dataset.confirm;
  }
  radios.forEach(function(r){ r.addEventListener('change', cost); });
  provs.forEach(function(r){ r.addEventListener('change', cost); });
  recall('on', radios); recall('provider', provs);
  radios.forEach(function(r){ r.addEventListener('change', mark); });
  provs.forEach(function(r){ r.addEventListener('change', mark); });
  mark(); cost();
  var mp=document.getElementById('moveprov');
  if(mp){ mp.addEventListener('change', function(){ show('data-mprov', mp.value); }); show('data-mprov', mp.value); }
  // The providers panel opens when a link or a redirect points at it.
  function openProviders(){ if(location.hash==='#providers'){ var d=document.getElementById('providers'); d.open=true; d.scrollIntoView(); } }
  window.addEventListener('hashchange', openProviders); openProviders();
})();
</script>` + shellEnd
