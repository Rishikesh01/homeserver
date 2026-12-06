package web

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"strings"

	"github.com/Rishikesh01/homeserver/hsctl/internal/config"
	"github.com/Rishikesh01/homeserver/hsctl/internal/layout"
	"github.com/Rishikesh01/homeserver/hsctl/internal/provision"
	"github.com/Rishikesh01/homeserver/hsctl/internal/stack"
)

// The first-run setup wizard. `hsctl install` leaves the box with Caddy up and the dashboard
// running but no app configured; the dashboard notices that (no core .env yet) and sends
// the admin here instead of the home page. Three steps on one URL:
//
//  1. GET  /setup      confirm the autodetected settings (IP, timezone, …)
//  2. POST /setup      save them, generate every service's .env + logins; show the logins ONCE
//  3. POST /setup/up   stream `hsctl up` (same exec path as the Command Center)
//
// Once the core .env files exist the wizard is closed: /setup just points back at the
// dashboard, and re-configuring goes through the Command Center / setup.conf as before.

// appsFor lists the apps with c's on/off choices (the wizard re-shows what the admin ticked).
func (s *Server) appsFor(c config.Settings) []stack.App {
	apps := s.Stack.Apps(false)
	for i := range apps {
		apps[i].Enabled = !c.IsDisabled(apps[i].Dir)
	}
	return apps
}

type setupData struct {
	Apps    []stack.App
	Cfg     config.Settings
	Err     string
	Secrets []provision.Secret
	Step    int // 1 = form, 2 = logins + start
}

func (s *Server) handleSetup(w http.ResponseWriter, r *http.Request) {
	if s.Provision.Configured() {
		redirectFlash(w, r, "/admin", "Setup is already complete. Change settings with “Apply settings” in the Command Center (after editing setup.conf), or hsctl setup.", false)
		return
	}
	if r.Method != http.MethodPost {
		c := s.Settings.Loaded()
		render(w, setupTmpl, setupData{Cfg: c, Apps: s.appsFor(c), Step: 1})
		return
	}
	c, err := parseSetupForm(s.Settings.Loaded(), r)
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		render(w, setupTmpl, setupData{Cfg: c, Apps: s.appsFor(c), Err: err.Error(), Step: 1})
		return
	}
	s.Settings.Normalize(&c)
	if err := config.Validate(c); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		render(w, setupTmpl, setupData{Cfg: c, Apps: s.appsFor(c), Err: err.Error(), Step: 1})
		return
	}
	// Same lock as `hsctl setup`: two setups at once could write different secrets from the ones
	// this page then shows.
	lock, err := s.Lock.Acquire("dashboard: setup", 0)
	if err != nil {
		w.WriteHeader(http.StatusConflict)
		render(w, setupTmpl, setupData{Cfg: c, Apps: s.appsFor(c), Err: err.Error(), Step: 1})
		return
	}
	defer lock.Release()
	if err := s.Settings.Save(c); err != nil {
		http.Error(w, "saving setup.conf: "+err.Error(), http.StatusInternalServerError)
		return
	}
	// Generate also applies the confirmed settings to the caddy/.env the bootstrap wrote from
	// autodetected values, so Caddy follows a corrected IP or port.
	res, err := s.Provision.Generate(c, false)
	if err != nil {
		http.Error(w, "generating service configs: "+err.Error(), http.StatusInternalServerError)
		return
	}
	s.Log.Info("setup wizard: configs generated", "ip", c.ServerIP, "from", remoteIP(r))
	render(w, setupTmpl, setupData{Cfg: c, Secrets: res.Secrets, Step: 2})
}

// setupRunStatus is what the wizard's progress view polls: the "Start everything" job's state and
// its whole output so far.
type setupRunStatus struct {
	Active bool   `json:"active"`
	Done   bool   `json:"done"`
	OK     bool   `json:"ok"`
	Output string `json:"output"`
}

// handleSetupUp starts `hsctl up` as a dashboard job, independent of the browser connection. The
// status endpoint below makes it safe for the page to reconnect while images are downloading.
func (s *Server) handleSetupUp(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST required", http.StatusMethodNotAllowed)
		return
	}
	s.setupMu.Lock()
	defer s.setupMu.Unlock()
	if j, ok := s.Jobs.Get(s.setupJob); ok && !j.Done {
		w.WriteHeader(http.StatusAccepted) // already starting: the page just keeps polling
		return
	}
	s.Log.Info("setup wizard: starting stack", "from", remoteIP(r))
	j, ok := s.startJob(w, r, "up", "Start everything", []string{"up"})
	if !ok {
		return
	}
	s.setupJob = j.ID
	w.WriteHeader(http.StatusAccepted)
}

func (s *Server) handleSetupUpStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "GET required", http.StatusMethodNotAllowed)
		return
	}
	s.setupMu.Lock()
	id := s.setupJob
	s.setupMu.Unlock()
	var st setupRunStatus
	if j, ok := s.Jobs.Get(id); ok {
		// The page shows the whole log, so read every chunk of it.
		var out strings.Builder
		js := j.Status(0)
		for out.WriteString(js.Out); js.Out != "" && !js.Done; out.WriteString(js.Out) {
			js = j.Status(js.Next)
		}
		st = setupRunStatus{Active: !js.Done, Done: js.Done, OK: js.Done && js.OK, Output: out.String()}
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(st)
}

// parseSetupForm applies the wizard's fields over base, validating the ones a typo would
// quietly break (the IP ends up in certificates and every app's trusted-domain list).
func parseSetupForm(base config.Settings, r *http.Request) (config.Settings, error) {
	c := base
	c.ServerIP = strings.TrimSpace(r.FormValue("server_ip"))
	c.TZ = strings.TrimSpace(r.FormValue("tz"))
	c.PiholeDNSBind = strings.TrimSpace(r.FormValue("pihole_dns_bind"))
	// The bind is pre-filled from the detected IP; when the admin corrects the IP but leaves the
	// bind as it was, let Normalize derive it from the new one.
	if c.ServerIP != base.ServerIP && c.PiholeDNSBind == base.ServerIP {
		c.PiholeDNSBind = ""
	}
	c.VWSignupsAllowed = r.FormValue("vw_signups") == "on"
	// Apps: every checked box is on; anything unchecked is switched off (browsers omit
	// unchecked boxes, so compute the complement against the registry).
	_ = r.ParseForm()
	on := map[string]bool{}
	for _, a := range r.Form["apps"] {
		on[a] = true
	}
	c.DisabledApps = nil
	for _, d := range layout.Apps() {
		if !on[d] {
			c.DisabledApps = append(c.DisabledApps, d)
		}
	}

	if len(c.DisabledApps) == len(layout.Apps()) {
		return c, fmt.Errorf("tick at least one app to run")
	}
	if ip := net.ParseIP(c.ServerIP); ip == nil || ip.To4() == nil {
		return c, fmt.Errorf("%q isn't a valid IPv4 address — use the server's LAN IP, e.g. 192.168.1.10", c.ServerIP)
	}
	if c.TZ == "" || strings.ContainsAny(c.TZ, " \t\n") {
		return c, fmt.Errorf("timezone must look like Europe/Brussels or Asia/Kolkata")
	}
	if c.PiholeDNSBind != "" && net.ParseIP(c.PiholeDNSBind) == nil {
		return c, fmt.Errorf("%q isn't a valid IP for Pi-hole to listen on (use 0.0.0.0 or the server IP)", c.PiholeDNSBind)
	}
	return c, nil
}

const setupTmpl = `{{head "Set up your home server"}}
<style>
.secret{display:grid;grid-template-columns:minmax(0,1fr) auto;gap:10px;align-items:center;padding:11px 0;border-bottom:1px solid var(--line)}
.secret:last-child{border-bottom:0}.secret .l{color:var(--muted);font-size:0.867rem}
.secret code{font-size:1rem;background:none;border:0;padding:0;word-break:break-all}
#done{display:none}
</style>{{top "" "bare" "mid"}}
<h1>Set up your home server</h1>
<p class="sub">Four short steps. Everything can be changed later.</p>
<ol class="stepper">
<li class="{{if eq .Step 1}}on{{else}}done{{end}}"><i>{{if eq .Step 1}}1{{else}}✓{{end}}</i>Settings</li>
<li{{if eq .Step 2}} class="on"{{end}}><i>2</i>Your logins</li>
<li><i>3</i>Start</li><li><i>4</i>Certificate</li></ol>

{{if eq .Step 1}}
{{if .Err}}<div class="banner">{{.Err}}</div>{{end}}
<form method="post" action="/setup">
<section class="panel">
  <h2>Settings</h2>
  <p class="muted">These were detected automatically — check them and continue.</p>
  <div class="field"><label for="server_ip">Server address (LAN IP)</label>
  <input class="in" id="server_ip" name="server_ip" value="{{.Cfg.ServerIP}}" required>
  <p class="hint">The address everyone will use, e.g. <code>https://{{.Cfg.ServerIP}}</code>. Give the server a fixed IP (a “DHCP reservation”) in your router so it never changes.</p></div>
  <div class="cols">
  <div class="field"><label for="tz">Timezone</label>
  <input class="in" id="tz" name="tz" value="{{.Cfg.TZ}}" required>
  <p class="hint">For Pi-hole's statistics and backup times, e.g. <code>Europe/Brussels</code>.</p></div>
  <div class="field"><label for="pihole_dns_bind">Pi-hole DNS listen address</label>
  <input class="in" id="pihole_dns_bind" name="pihole_dns_bind" value="{{.Cfg.PiholeDNSBind}}">
  <p class="hint">Leave as is. <code>0.0.0.0</code> = all interfaces; the server IP is suggested when something on this machine already uses port 53.</p></div>
  </div>
</section>
<section class="panel">
  <h2>Apps to run</h2>
  <p class="muted">Untick anything you don't want. You can switch apps on or off later from Admin → Apps; nothing is deleted.</p>
  {{range .Apps}}<label class="pick"><input type="checkbox" name="apps" value="{{.Dir}}" {{if .Enabled}}checked{{end}}><span>{{.Icon}} <b>{{.Name}}</b><small>{{.Desc}}</small></span></label>
  {{end}}
  <label class="pick" style="margin-top:14px"><input type="checkbox" name="vw_signups" {{if .Cfg.VWSignupsAllowed}}checked{{end}}><span><b>Let anyone on the network create a password-manager account</b><small>Handy while your family signs up to Vaultwarden. You can switch it off later for invitation-only.</small></span></label>
</section>
<div class="row"><button class="btn" type="submit">Continue →</button></div>
</form>
<p class="foot">Dashboard port: {{.Cfg.UIPort}} (set by <code>hsctl install</code>). · <a href="/help">Setup guide</a> · <a href="/logout">Log out</a></p>

{{else}}
<section class="panel">
<h2>Your logins</h2>
<p class="muted">Settings saved and every app configured. These are the admin logins it just created.</p>
<div class="note"><b>Save these now</b> — into a notes app for the moment, then into Vaultwarden once it's running. The Vaultwarden admin token is only ever shown here; the others can be shown again from the Command Center (“Show logins”).</div>
{{range .Secrets}}<div class="secret"><div><div class="l">{{.Label}}</div><code>{{.Value}}</code></div>
<button class="btn gray sm" type="button" data-copy="{{.Value}}">Copy</button></div>{{end}}
{{if not .Secrets}}<p>(No new logins — the configs already existed, so nothing was regenerated.)</p>{{end}}
</section>

<section class="panel">
<h2>Start everything</h2>
<p class="muted">Downloads the apps the first time (a few minutes on a slow connection) and starts them. Progress shows below.</p>
<label class="pick"><input type="checkbox" id="saved"><span>I've saved the logins above</span></label>
<div class="row" style="margin:12px 0"><button class="btn green" id="start" disabled>Start everything</button></div>
<div id="out" class="out" role="log" aria-live="polite">Waiting…</div>
</section>

<section class="panel" id="done">
<h2>Install the certificate on each device</h2>
<p class="muted">Your server makes its own HTTPS certificate. Each phone or laptop trusts it <b>once</b> — then the warnings disappear and the Bitwarden / Nextcloud apps connect.</p>
<div class="row"><a class="btn" href="/root.crt">Download the certificate (homeserver-ca.crt)</a> <a class="btn gray" href="/help">How to install it (per device)</a></div>
<p>Then you're done: <a href="/"><b>open the dashboard →</b></a> (Nextcloud takes a minute or two on its first start).</p>
</section>

<script>
document.querySelectorAll('button[data-copy]').forEach(function(b){
  b.addEventListener('click',function(){
    navigator.clipboard.writeText(b.dataset.copy).then(function(){ b.textContent='Copied'; setTimeout(function(){ b.textContent='Copy'; },1500); });
  });
});
var saved=document.getElementById('saved'), start=document.getElementById('start');
saved.addEventListener('change',function(){ start.disabled=!saved.checked; });
start.addEventListener('click',async function(){
  var out=document.getElementById('out');
  start.disabled=true; saved.disabled=true; out.textContent='Starting…\n';
  var shown=false;
  function poll(){
    fetch('/setup/up/status').then(function(res){
      if(!res.ok) throw new Error('status '+res.status);
      return res.json();
    }).then(function(st){
      out.textContent=st.output; out.scrollTop=out.scrollHeight;
      if(st.active){ setTimeout(poll,1000); return; }
      if(st.done && st.ok){ document.getElementById('done').style.display='block'; document.getElementById('done').scrollIntoView({behavior:'smooth'}); return; }
      start.disabled=false; saved.disabled=false;
      if(!shown){ out.textContent+='\n\nSomething went wrong — fix the problem above and press Start again (safe to repeat).'; shown=true; }
    }).catch(function(){ setTimeout(poll,1500); });
  }
  try{
    const res=await fetch('/setup/up',{method:'POST'});
    if(res.status===409){ out.textContent=await res.text(); start.disabled=false; saved.disabled=false; return; }
    if(!res.ok) throw new Error('start '+res.status);
  }catch(e){ out.textContent+='\nConnection interrupted; checking whether the server started the job…\n'; }
  poll();
});
</script>
{{end}}
` + topEnd
