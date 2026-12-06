package web

import (
	"net/http"

	"github.com/Rishikesh01/homeserver/hsctl/internal/layout"
	"github.com/Rishikesh01/homeserver/hsctl/internal/stack"
)

type appsData struct {
	Apps        []stack.App
	Busy, JobID string
}

func (s *Server) handleApps(w http.ResponseWriter, r *http.Request) {
	d := appsData{Apps: s.Stack.Apps(true)}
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

const appsTmpl = `{{head "Apps"}}{{shell "apps"}}
<div class="head"><div><h1>Apps</h1><p class="sub">Switch an app off to stop it and hide it from the home page. Its data is kept, so switching it back on loses nothing.</p></div></div>
{{if and .Busy (not .JobID)}}<div class="note" role="status">Running now: {{.Busy}}</div>{{end}}
<div class="panel list">
{{range .Apps}}<div class="item lead{{if not .Enabled}} off{{end}}">
  <div class="emoji">{{.Icon}}</div>
  <div><h4>{{.Name}} {{if not .Enabled}}<span class="tag">off</span>{{else if .Running}}<span class="tag ok">running</span>{{else}}<span class="tag bad">stopped</span>{{end}}</h4>
    <p>{{.Desc}}{{if not .Desc}}{{.Dir}}{{end}}</p></div>
  <div>{{if .Enabled}}<button class="btn gray sm" data-post="/admin/apps/toggle" data-body="app={{.Dir}}&amp;action=disable" data-reload="1" data-ok="Switch off {{.Name}}" data-confirm="Switch off {{.Name}}? It stops now and disappears from the home page. Your data is kept.">Switch off</button>
    {{else}}<button class="btn green sm" data-post="/admin/apps/toggle" data-body="app={{.Dir}}&amp;action=enable" data-reload="1" data-confirm="">Switch on</button>{{end}}</div>
</div>{{end}}
</div>
<details class="more"><summary>What switching off does, and removing an app for good</summary>
<p>Anyone who opens a switched-off app's address sees a “this app isn't running” page that points back here. Caddy (the HTTPS front door) and this dashboard can't be switched off. To remove an app for good, including its data, use the terminal: <code>hsctl apps disable NAME</code> then <code>docker compose -f NAME/docker-compose.yml down -v</code>.</p></details>
{{foot .JobID "reload"}}` + shellEnd
