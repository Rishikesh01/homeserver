//go:build integration

package access_test

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Rishikesh01/homeserver/hsctl/internal/access"
	"github.com/Rishikesh01/homeserver/hsctl/internal/config"
	"github.com/Rishikesh01/homeserver/hsctl/internal/envfile"
	"github.com/Rishikesh01/homeserver/hsctl/internal/infra"
	"github.com/Rishikesh01/homeserver/hsctl/internal/itest"
)

// An app's VPN name following it to another server: the server's place on the VPN, its front
// door, the name's record and the policy in NetBird, and this box's Caddy.

const (
	serversToken = "ZYXWVUTSRQPONMLKJIHGzyxwvutsrqponmlkjihg"
	nasVPN       = "100.92.0.40" // a machine of the operator's, once it's on the VPN
	vault        = "vault.home.example.com"
)

// hosting sets remote access up with the control plane at on, in a repo that has the real Caddy
// files, with the servers' token stored and one registered machine, nas, to move apps to.
func hosting(t *testing.T, on string) (*access.Service, *world) {
	t.Helper()
	s, w, store := setup(t)
	if err := os.CopyFS(s.Repo.Path("caddy-src"), os.DirFS(filepath.Join(itest.SourceRoot(t), "caddy"))); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"Caddyfile", "vpn.caddy", "docker-compose.yml", "docker-compose.vpn.yml"} {
		itest.WriteFile(t, s.Repo.Root, "caddy/"+f, itest.ReadFile(s.Repo.Path("caddy-src", f)))
	}
	w.dnsIP = homeIP
	if on == config.OnVPS {
		w.dnsIP = vpsIP
	}
	if err := s.Setup(selfHosted(on)); err != nil {
		t.Fatalf("%v\n%s", err, strings.Join(w.log, "\n"))
	}
	c := store.Load()
	c.VPN = true // what the real VPN mode records once Caddy serves the names
	if err := store.Save(c); err != nil {
		t.Fatal(err)
	}
	if err := s.SetToken(access.CloudflareServers, serversToken); err != nil {
		t.Fatal(err)
	}
	w.public["vps"] = vpsIP + "\n"
	s.Servers = func(place string) (access.AppServer, func(), error) {
		w.note("connect %s", place)
		if w.offline[place] {
			return nil, nil, fmt.Errorf("%s can't be reached", place)
		}
		switch place {
		case "nas":
			return host{w, "nas", nasVPN}, func() {}, nil
		case config.OnVPS:
			return host{w, "vps", vpsVPN}, func() {}, nil
		}
		return nil, nil, fmt.Errorf("there's no server called %s", place)
	}
	s.CheckDoor = func(srv access.AppServer, addr, name string) error {
		w.note("door %s %s on %s", name, addr, srv.Name())
		return w.doorErr
	}
	return s, w
}

// records are the names NetBird's zone was last told lead away from this box.
func records(w *world) string {
	return fmt.Sprint(w.applied[infra.NetBird]["records"])
}

func appServers(w *world) string {
	return fmt.Sprint(w.applied[infra.NetBird]["app_servers"])
}

// clean reports what is left of an app's publishing anywhere: in hsctl's state, NetBird's
// configuration, this box's Caddy and on the machines. "" when nothing is.
func clean(s *access.Service, w *world) string {
	st := s.LoadState()
	nb := w.applied[infra.NetBird]
	var left []string
	if len(st.Names) > 0 || len(st.Doors) > 0 || len(st.PublicBind) > 0 {
		left = append(left, fmt.Sprintf("state: names %v, doors %v, public bind %v", st.Names, st.Doors, st.PublicBind))
	}
	if records(w) != "map[]" || appServers(w) != "[]" || nb["apps_on_vps"] != false {
		left = append(left, fmt.Sprintf("NetBird: records %v, servers %v, apps on the VPS %v", nb["records"], nb["app_servers"], nb["apps_on_vps"]))
	}
	if len(w.moved) > 0 {
		left = append(left, fmt.Sprintf("this server's Caddy still treats %v as away", w.moved))
	}
	for _, k := range []string{"nas/front-door", "nas/netbird-client", "vps/front-door"} {
		if w.running[k] || w.pushed[k] != nil {
			left = append(left, k+" is still there")
		}
	}
	if w.joined["nas"] || slices.Contains(w.peers, "app-server-nas") {
		left = append(left, "nas is still on the VPN")
	}
	if env := w.pushed["vps/controlplane"][".env"]; env != "" && !strings.Contains(env, "NB_HTTPS_BIND=0.0.0.0") {
		left = append(left, "the control plane's public port is still narrowed")
	}
	return strings.Join(left, "; ")
}

// TestServersToken: the token another server's front door proves the certificate with is a kind
// of its own, and never this box's own Cloudflare token — that one doesn't leave this box.
func TestServersToken(t *testing.T) {
	s, _, _ := setup(t)
	if s.HasToken(access.CloudflareServers) {
		t.Fatal("the servers' token counts as stored before it is")
	}
	err := s.SetToken(access.CloudflareServers, cfToken)
	if err == nil || !strings.Contains(err.Error(), "this server's own Cloudflare token") || !strings.Contains(err.Error(), "Zone → DNS → Edit") {
		t.Fatalf("this server's own Cloudflare token was accepted for other servers: %v", err)
	}
	if s.HasToken(access.CloudflareServers) {
		t.Fatal("a refused token was stored")
	}
	if err := s.SetToken(access.CloudflareServers, "not a token"); err == nil {
		t.Error("something that isn't a Cloudflare token was accepted")
	}
	if err := s.SetToken(access.CloudflareServers, serversToken); err != nil {
		t.Fatal(err)
	}
	// The other way round too: the servers' token can't become this server's own.
	if err := s.SetToken(access.Cloudflare, serversToken); err == nil || !strings.Contains(err.Error(), "the token stored for the other servers") {
		t.Errorf("storing the servers' token as this server's own = %v", err)
	}
	if kv := infraEnv(t, s.Repo); kv["CF_SERVERS_API_TOKEN"] != serversToken || kv["CLOUDFLARE_API_TOKEN"] != cfToken {
		t.Errorf("infra/.env = %v, want the servers' token beside this server's own", kv)
	}
	if fi, err := os.Stat(s.Repo.Path("infra", ".env")); err != nil || fi.Mode().Perm() != 0600 {
		t.Errorf("infra/.env: %v %v, want 0600", fi, err)
	}
}

// TestReadyRefusals: what stops an app's name following it, said before anything is changed
// anywhere — each with the way out.
func TestReadyRefusals(t *testing.T) {
	for _, tc := range []struct {
		name  string
		on    string
		place string
		undo  func(t *testing.T, s *access.Service, w *world)
		want  []string
	}{
		{"the servers' token isn't stored", config.OnHomeserver, "nas", func(t *testing.T, s *access.Service, _ *world) {
			if _, err := envfile.RemoveKeys(s.Repo.Path("infra", ".env"), "CF_SERVERS_API_TOKEN"); err != nil {
				t.Fatal(err)
			}
		}, []string{"hsctl infra token cloudflare-servers --file", "Zone → DNS → Edit", "Specific zone", "never leaves this server"}},
		{"VPN mode is off", config.OnHomeserver, "nas", func(t *testing.T, s *access.Service, _ *world) {
			store := config.NewStore(s.Repo, config.LocalHost{})
			c := store.Load()
			c.VPN = false
			if err := store.Save(c); err != nil {
				t.Fatal(err)
			}
		}, []string{"remote access isn't set up", "hsctl controlplane setup"}},
		{"the machine is on a NetBird network of someone else's making", config.OnHomeserver, "nas", func(_ *testing.T, _ *access.Service, w *world) {
			w.joined["nas"] = true
		}, []string{"already on a NetBird network", nasVPN, "take that client off"}},
		{"the VPS isn't on the VPN", config.OnVPS, "vps", func(_ *testing.T, _ *access.Service, w *world) {
			w.joined["vps"] = false
		}, []string{"the control plane's VPS isn't on the VPN", "hsctl controlplane setup"}},
		{"this server's NetBird client is down", config.OnHomeserver, "nas", func(_ *testing.T, _ *access.Service, w *world) {
			w.joined["home"] = false
		}, []string{"no address on the VPN right now", "hsctl up", "nothing was changed"}},
		{"the server can't be reached", config.OnHomeserver, "nas", func(_ *testing.T, _ *access.Service, w *world) {
			w.offline["nas"] = true
		}, []string{"nas can't be reached"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, w := hosting(t, tc.on)
			if err := s.Ready(tc.place); err != nil {
				t.Fatalf("Ready before anything was broken = %v", err)
			}
			tc.undo(t, s, w)
			before := snapshot(s, w)
			for name, call := range map[string]func() error{
				"Ready":   func() error { return s.Ready(tc.place) },
				"Publish": func() error { return s.Publish("vaultwarden", tc.place) },
			} {
				err := call()
				if err == nil {
					t.Fatalf("%s went ahead", name)
				}
				for _, want := range tc.want {
					if !strings.Contains(err.Error(), want) {
						t.Errorf("%s = %v\nwant it to say %q", name, err, want)
					}
				}
			}
			after := snapshot(s, w)
			if after.settings != before.settings || after.state != before.state {
				t.Errorf("a refusal changed the settings or hsctl's state:\n%s", after.state)
			}
			for _, l := range w.logSince(before.steps) {
				// Connecting and asking isn't doing.
				if !strings.HasPrefix(l, "connect ") && !strings.HasPrefix(l, "ssh ") && !strings.HasSuffix(l, "compose config --quiet") {
					t.Errorf("a refusal did something: %s", l)
				}
			}
		})
	}
	// Home needs nothing: the name's record is this box's by default.
	s, _, _ := setup(t)
	if err := s.Ready(config.OnHomeserver); err != nil {
		t.Errorf("Ready(homeserver) = %v", err)
	}
}

// TestPublishOnAServer: a machine of the operator's. It joins the VPN with a key of its own, gets
// the front door on its NetBird address — with the servers' token, never this box's — and only
// once that serves a certificate devices trust does the name's record move and this box's Caddy
// let go of the name. A second app shares the place; an app leaving takes only its own site with
// it; the last one takes the door, the client, the device and the key.
func TestPublishOnAServer(t *testing.T) {
	s, w := hosting(t, config.OnHomeserver)
	start := len(w.log)
	if err := s.Publish("vaultwarden", "nas"); err != nil {
		t.Fatalf("%v\n%s", err, strings.Join(w.logSince(start), "\n"))
	}
	last := -1
	log := w.logSince(start)
	for _, step := range []string{"apply netbird", "nas/netbird-client: compose up", "nas/front-door: compose up",
		"door " + vault + " " + nasVPN, "apply netbird", "caddy moved map[vaultwarden:nas]"} {
		i := slices.IndexFunc(log[last+1:], func(l string) bool { return strings.HasPrefix(l, step) })
		if i < 0 {
			t.Fatalf("step %q is missing or out of order:\n%s", step, strings.Join(log, "\n"))
		}
		last += 1 + i
	}
	client := w.pushed["nas/netbird-client"][".env"]
	if !strings.Contains(client, "NB_SETUP_KEY=KEY-nas") || !strings.Contains(client, "NB_HOSTNAME=app-server-nas") ||
		!strings.Contains(client, "NB_MANAGEMENT_URL=https://netbird.example.com") || w.pushed["nas/netbird-client"]["docker-compose.yml"] == "" {
		t.Errorf("the machine's NetBird client:\n%s", client)
	}
	door := w.pushed["nas/front-door"]
	for _, want := range []string{"VPN_ADDR=" + nasVPN, "APP_DOMAIN=home.example.com", "VPN_RANGE=100.64.0.0/10", "CF_API_TOKEN=" + serversToken,
		"ACME_EMAIL=owner@example.org"} {
		if !strings.Contains(door[".env"], want) {
			t.Errorf("the front door's .env lacks %s:\n%s", want, door[".env"])
		}
	}
	if strings.Contains(door[".env"], cfToken) {
		t.Error("this server's own Cloudflare token was copied to another machine")
	}
	if !strings.Contains(door["Caddyfile"], "import vpn_vault") || strings.Contains(door["Caddyfile"], "import vpn_cloud") ||
		!strings.Contains(door["Caddyfile"], "bind {$VPN_ADDR}") || !strings.Contains(door["docker-compose.yml"], "network_mode: host") ||
		strings.Contains(door["docker-compose.yml"], "ports:") || door[".moved-by-hsctl"] == "" {
		t.Errorf("the front door's bundle: %v", door)
	}
	if records(w) != "map[vault:"+nasVPN+"]" || appServers(w) != "[nas]" || w.applied[infra.NetBird]["apps_on_vps"] != false ||
		w.applied[infra.NetBird]["homeserver_ip"] != homeVPN {
		t.Errorf("NetBird's variables = %v", w.applied[infra.NetBird])
	}
	if st := s.LoadState(); st.Names["vault"] != "nas" || st.Doors["nas"] != nasVPN || len(st.PublicBind) != 0 {
		t.Errorf("state = %+v", st)
	}
	if url, place, addr := s.Name("vaultwarden"); url != "https://"+vault || place != "nas" || addr != nasVPN {
		t.Errorf("Name(vaultwarden) = %s, %s, %s", url, place, addr)
	}
	if url, place, addr := s.Name("nextcloud"); url != "https://cloud.home.example.com" || place != "homeserver" || addr != homeVPN {
		t.Errorf("Name(nextcloud) = %s, %s, %s", url, place, addr)
	}

	// Setting remote access up again keeps the name where its app is.
	if err := s.Setup(access.SetupOptions{}); err != nil {
		t.Fatal(err)
	}
	if records(w) != "map[vault:"+nasVPN+"]" || appServers(w) != "[nas]" {
		t.Errorf("after a repeated setup NetBird's variables = %v", w.applied[infra.NetBird])
	}

	// A second app: Nextcloud has to trust its name there. The machine doesn't join again.
	start = len(w.log)
	w.trusted = []string{"localhost", "10.0.0.5"}
	if err := s.Publish("nextcloud", "nas"); err != nil {
		t.Fatalf("%v\n%s", err, strings.Join(w.logSince(start), "\n"))
	}
	if slices.ContainsFunc(w.logSince(start), func(l string) bool { return strings.HasPrefix(l, "nas/netbird-client: compose up") }) {
		t.Error("the machine was joined to the VPN a second time")
	}
	if !slices.Contains(w.trusted, "cloud.home.example.com") {
		t.Errorf("Nextcloud's trusted domains on the server = %v", w.trusted)
	}
	if cf := w.pushed["nas/front-door"]["Caddyfile"]; !strings.Contains(cf, "import vpn_vault") || !strings.Contains(cf, "import vpn_cloud") {
		t.Errorf("the front door must serve both apps:\n%s", cf)
	}
	if records(w) != "map[cloud:"+nasVPN+" vault:"+nasVPN+"]" {
		t.Errorf("records = %s", records(w))
	}

	// Vaultwarden goes home: its name first, then its site leaves the door, which stays for Nextcloud.
	if err := s.Publish("vaultwarden", config.OnHomeserver); err != nil {
		t.Fatal(err)
	}
	if records(w) != "map[cloud:"+nasVPN+"]" || fmt.Sprint(w.moved) != "map[nextcloud:nas]" {
		t.Errorf("records = %s, this server's Caddy: %v", records(w), w.moved)
	}
	if err := s.Unpublish("vaultwarden", "nas"); err != nil {
		t.Fatal(err)
	}
	if cf := w.pushed["nas/front-door"]["Caddyfile"]; strings.Contains(cf, "import vpn_vault") || !strings.Contains(cf, "import vpn_cloud") {
		t.Errorf("the front door must serve Nextcloud only now:\n%s", cf)
	}
	if !w.running["nas/front-door"] || !w.joined["nas"] || appServers(w) != "[nas]" {
		t.Error("the server lost its front door or its place on the VPN though an app is still on it")
	}

	// The last app leaves: nothing of hsctl's stays on the machine or in NetBird.
	if err := s.Publish("nextcloud", config.OnHomeserver); err != nil {
		t.Fatal(err)
	}
	w.peers = append(w.peers, "app-server-nas")
	start = len(w.log)
	if err := s.Unpublish("nextcloud", "nas"); err != nil {
		t.Fatal(err)
	}
	if left := clean(s, w); left != "" {
		t.Errorf("after the last app left: %s\n%s", left, strings.Join(w.logSince(start), "\n"))
	}
	for _, want := range []string{"nas/front-door: compose down -v", "nas/netbird-client: compose down -v"} {
		if !slices.ContainsFunc(w.logSince(start), func(l string) bool { return strings.HasPrefix(l, want) }) {
			t.Errorf("%s was not run", want)
		}
	}
	// Unpublishing where nothing is published is nothing.
	before := snapshot(s, w)
	if err := s.Unpublish("nextcloud", "nas"); err != nil || len(w.logSince(before.steps)) != 0 {
		t.Errorf("Unpublish with nothing there = %v, did %v", err, w.logSince(before.steps))
	}
}

// TestPublishOnTheVPS: the control plane's VPS is on the VPN already, but its public listener
// holds 443 on every address. With an app there it's published on the VPS's public addresses
// only — all the default-route interface has — so the front door can have 443 on the NetBird
// address; family devices are let in to the VPS on 443. When the app leaves, all of it is undone.
// And the control plane doesn't leave a VPS an app is reached on.
func TestPublishOnTheVPS(t *testing.T) {
	s, w := hosting(t, config.OnVPS)
	w.public["vps"] = vpsIP + "\n10.19.0.5\n" + vpsVPN + "\n" // a second address, and (wrongly listed) the VPN's own
	start := len(w.log)
	if err := s.Publish("vaultwarden", config.OnVPS); err != nil {
		t.Fatalf("%v\n%s", err, strings.Join(w.logSince(start), "\n"))
	}
	env := w.pushed["vps/controlplane"][".env"]
	if !strings.Contains(env, "NB_HTTPS_BIND="+vpsIP+"\n") || !strings.Contains(env, "COMPOSE_FILE=docker-compose.yml:docker-compose.bind.yml") {
		t.Errorf("the control plane's .env on the VPS:\n%s", env)
	}
	if o := w.pushed["vps/controlplane"]["docker-compose.bind.yml"]; !strings.Contains(o, `"10.19.0.5:443:443"`) || strings.Contains(o, vpsVPN) {
		t.Errorf("the overlay for the second public address:\n%s", o)
	}
	log := w.logSince(start)
	narrowed := slices.IndexFunc(log, func(l string) bool { return strings.HasPrefix(l, "vps/controlplane: compose up") })
	doorUp := slices.IndexFunc(log, func(l string) bool { return strings.HasPrefix(l, "vps/front-door: compose up") })
	if narrowed < 0 || doorUp < narrowed {
		t.Fatalf("the control plane must give up the NetBird address's 443 before the front door takes it:\n%s", strings.Join(log, "\n"))
	}
	if slices.ContainsFunc(log, func(l string) bool { return strings.Contains(l, "netbird-client: compose up") }) {
		t.Error("the VPS was joined again: it is on the VPN already")
	}
	if door := w.pushed["vps/front-door"][".env"]; !strings.Contains(door, "VPN_ADDR="+vpsVPN) || !strings.Contains(door, "CF_API_TOKEN="+serversToken) ||
		strings.Contains(door, cfToken) {
		t.Errorf("the front door's .env on the VPS:\n%s", door)
	}
	nb := w.applied[infra.NetBird]
	if nb["apps_on_vps"] != true || records(w) != "map[vault:"+vpsVPN+"]" || appServers(w) != "[]" || nb["control_plane_on_vps"] != true {
		t.Errorf("NetBird's variables = %v", nb)
	}
	if st := s.LoadState(); !slices.Equal(st.PublicBind, []string{vpsIP, "10.19.0.5"}) || st.Doors["vps"] != vpsVPN {
		t.Errorf("state = %+v", st)
	}

	// The control plane stays put while the app is reached on its VPS.
	before := snapshot(s, w)
	for name, call := range map[string]func() error{
		"move":     func() error { return s.Move(access.MoveOptions{To: config.OnHomeserver}) },
		"rollback": func() error { return s.Rollback("", false) },
	} {
		err := call()
		if name == "rollback" && err != nil && !strings.Contains(err.Error(), "vaultwarden") {
			continue // nothing to roll back to: refused earlier, for its own reason
		}
		if err == nil || !strings.Contains(err.Error(), "vaultwarden runs on the control plane's VPS") ||
			!strings.Contains(err.Error(), "hsctl apps move vaultwarden --to homeserver") {
			t.Errorf("%s of the control plane away from a VPS with an app on it = %v", name, err)
		}
	}
	if after := snapshot(s, w); after.state != before.state || after.steps != before.steps {
		t.Errorf("the refusal did something: %v", w.logSince(before.steps))
	}
	// Neither is the network rebuilt from under it.
	if err := s.Setup(access.SetupOptions{On: config.OnCloud, Rebuild: true}); err == nil || !strings.Contains(err.Error(), "vaultwarden (on vps)") {
		t.Errorf("a rebuild at NetBird Cloud with an app on another server = %v", err)
	}

	if err := s.Publish("vaultwarden", config.OnHomeserver); err != nil {
		t.Fatal(err)
	}
	start = len(w.log)
	if err := s.Unpublish("vaultwarden", config.OnVPS); err != nil {
		t.Fatal(err)
	}
	if left := clean(s, w); left != "" {
		t.Errorf("after the app left the VPS: %s\n%s", left, strings.Join(w.logSince(start), "\n"))
	}
	if env := w.pushed["vps/controlplane"][".env"]; strings.Contains(env, "COMPOSE_FILE=") {
		t.Errorf("the overlay is still named:\n%s", env)
	}
	if !w.joined["vps"] || !w.running["vps/controlplane"] || !slices.Contains(w.peers, "homeserver") {
		t.Error("the VPS lost its own place on the VPN, or the control plane isn't running")
	}
}

// TestPublishFails: whatever step fails, the name isn't pointed at a server that can't serve it,
// and what a failed move then does — publish the app where it still runs, unpublish where it was
// going — leaves nothing behind: not in hsctl's state, NetBird, this box's Caddy or on the machine.
func TestPublishFails(t *testing.T) {
	for _, tc := range []struct {
		name  string
		on    string
		place string
		fail  func(w *world) (mend func())
		want  string
	}{
		{"the machine's NetBird client doesn't start", config.OnHomeserver, "nas",
			func(w *world) func() { w.failOn = "nas/netbird-client: compose up"; return func() { w.failOn = "" } },
			"starting NetBird's client"},
		{"the front door doesn't start", config.OnHomeserver, "nas",
			func(w *world) func() { w.failOn = "nas/front-door: compose up"; return func() { w.failOn = "" } },
			"starting the front door"},
		{"no public certificate comes", config.OnHomeserver, "nas",
			func(w *world) func() {
				w.doorErr = errors.New("certificate signed by unknown authority")
				return func() { w.doorErr = nil }
			}, "got no public certificate for " + vault},
		{"this server's Caddy can't take the change", config.OnHomeserver, "nas",
			func(w *world) func() {
				w.movedErr = errors.New("Caddy can't load its configuration")
				return func() { w.movedErr = nil }
			}, "this server's Caddy"},
		{"the VPS's public addresses can't be told", config.OnVPS, "vps",
			func(w *world) func() { w.public["vps"] = ""; return func() { w.public["vps"] = vpsIP + "\n" } },
			"couldn't tell which address the internet reaches the VPS on"},
		{"the control plane doesn't come back narrowed", config.OnVPS, "vps",
			func(w *world) func() {
				// The first start fails; the one that puts the port back as it was works.
				w.failOnce = "vps/controlplane: compose up"
				return func() {}
			}, "the daemon refused"},
		{"the front door on the VPS doesn't start", config.OnVPS, "vps",
			func(w *world) func() { w.failOn = "vps/front-door: compose up"; return func() { w.failOn = "" } },
			"starting the front door"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, w := hosting(t, tc.on)
			mend := tc.fail(w)
			start := len(w.log)
			err := s.Publish("vaultwarden", tc.place)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Publish = %v, want %q\n%s", err, tc.want, strings.Join(w.logSince(start), "\n"))
			}
			// Only the very last step is past the point where the record moved.
			if tc.want != "this server's Caddy" && records(w) != "map[]" {
				t.Errorf("the name was pointed at a server that doesn't serve it: %s", records(w))
			}
			mend()
			// What a failed move does next.
			if err := s.Publish("vaultwarden", config.OnHomeserver); err != nil {
				t.Fatalf("pointing the name back = %v", err)
			}
			if err := s.Unpublish("vaultwarden", tc.place); err != nil {
				t.Fatalf("clearing the server = %v", err)
			}
			if left := clean(s, w); left != "" {
				t.Errorf("left behind: %s\n%s", left, strings.Join(w.logSince(start), "\n"))
			}
			if tc.on == config.OnVPS && (!w.running["vps/controlplane"] || !w.joined["vps"]) {
				t.Error("the control plane isn't running on its VPS any more")
			}
			// And the move can be tried again.
			if err := s.Publish("vaultwarden", tc.place); err != nil {
				t.Fatalf("a second try = %v", err)
			}
		})
	}
}

// TestUnpublishUnreachable: a server that is gone still leaves NetBird's configuration — its
// record, key, group and device — and the error says what stayed on the machine.
func TestUnpublishUnreachable(t *testing.T) {
	s, w := hosting(t, config.OnHomeserver)
	if err := s.Publish("vaultwarden", "nas"); err != nil {
		t.Fatal(err)
	}
	w.peers = append(w.peers, "app-server-nas")
	w.offline["nas"] = true
	// The name never came home (the app was brought back with --source-gone): unpublishing does it.
	err := s.Unpublish("vaultwarden", "nas")
	if err == nil || !strings.Contains(err.Error(), "nas can't be reached") || !strings.Contains(err.Error(), "front door and NetBird client stayed") {
		t.Fatalf("Unpublish = %v", err)
	}
	st := s.LoadState()
	if len(st.Names) != 0 || len(st.Doors) != 0 || records(w) != "map[]" || appServers(w) != "[]" || len(w.moved) != 0 ||
		slices.Contains(w.peers, "app-server-nas") {
		t.Errorf("state %+v, NetBird %v, Caddy %v, devices %v", st, w.applied[infra.NetBird], w.moved, w.peers)
	}
}

// TestRejoinWithoutAnAddress: a rejoin is for the very state in which this server has no address
// on the VPN. The names that lead here go for the moment it takes to join and come back with the
// new address: nothing to ask the operator about — the dashboard's button couldn't answer.
func TestRejoinWithoutAnAddress(t *testing.T) {
	s, w := hosting(t, config.OnHomeserver)
	gone := infra.Change{Address: `netbird_dns_record.app["vault"]`, Type: "netbird_dns_record", Action: infra.Delete,
		Before: map[string]any{"name": "vault.home.example.com"}}
	for name, call := range map[string]func() error{
		"Rejoin": func() error { return s.Rejoin("") },
		"Setup":  func() error { return s.Setup(access.SetupOptions{}) },
	} {
		w.joined["home"] = false
		w.losses[infra.NetBird] = []infra.Change{gone}
		if err := call(); err != nil {
			t.Fatalf("%s with this server off the VPN = %v", name, err)
		}
		if !w.joined["home"] || w.applied[infra.NetBird]["homeserver_ip"] != homeVPN {
			t.Errorf("after %s: joined %v, the names point at %v", name, w.joined["home"], w.applied[infra.NetBird]["homeserver_ip"])
		}
	}
}

// TestComingHomeNeedsAnAddress: an app whose name leads away can only come home while this server
// has its address on the VPN, and that is said before the app is touched (Ready), not after it
// was stopped, restored and started.
func TestComingHomeNeedsAnAddress(t *testing.T) {
	s, w := hosting(t, config.OnHomeserver)
	if err := s.Publish("vaultwarden", "nas"); err != nil {
		t.Fatal(err)
	}
	if err := s.Ready(config.OnHomeserver); err != nil {
		t.Fatalf("Ready(homeserver) on the VPN = %v", err)
	}
	w.joined["home"] = false
	before := snapshot(s, w)
	for name, call := range map[string]func() error{
		"Ready":   func() error { return s.Ready(config.OnHomeserver) },
		"Publish": func() error { return s.Publish("vaultwarden", config.OnHomeserver) },
	} {
		if err := call(); err == nil || !strings.Contains(err.Error(), "no address on the VPN right now") {
			t.Errorf("%s = %v", name, err)
		}
	}
	if after := snapshot(s, w); after.state != before.state || len(w.logSince(before.steps)) > 0 {
		t.Errorf("a refusal did something: %v", w.logSince(before.steps))
	}
}

// TestUnpublishPointsTheNameBack: a name still recorded as leading to a server the app isn't on
// (a move there failed, and so did pointing the name back) is pointed back in NetBird's zone as
// well when it's cleared there, also while other apps keep the server's front door.
func TestUnpublishPointsTheNameBack(t *testing.T) {
	s, w := hosting(t, config.OnHomeserver)
	for _, app := range []string{"vaultwarden", "nextcloud"} {
		if err := s.Publish(app, "nas"); err != nil {
			t.Fatal(err)
		}
	}
	if !strings.Contains(records(w), "vault:") {
		t.Fatalf("records = %s", records(w))
	}
	start := len(w.log)
	if err := s.Unpublish("vaultwarden", "nas"); err != nil {
		t.Fatalf("%v\n%s", err, strings.Join(w.logSince(start), "\n"))
	}
	if st := s.LoadState(); st.Names["vault"] != "" || st.Names["cloud"] != "nas" {
		t.Errorf("names = %v", st.Names)
	}
	if strings.Contains(records(w), "vault:") || !strings.Contains(records(w), "cloud:") {
		t.Errorf("NetBird's zone still sends vault to the server it left, or lost cloud: %s", records(w))
	}
	if _, away := w.moved["vaultwarden"]; away || w.moved["nextcloud"] != "nas" {
		t.Errorf("this server's Caddy: away = %v", w.moved)
	}
	if cf := w.pushed["nas/front-door"]["Caddyfile"]; strings.Contains(cf, "import vpn_vault") || !strings.Contains(cf, "import vpn_cloud") {
		t.Errorf("the front door must serve Nextcloud only now:\n%s", cf)
	}
	// Without this server's address the name isn't dropped from the record either.
	if err := s.Publish("vaultwarden", "nas"); err != nil {
		t.Fatal(err)
	}
	w.joined["home"] = false
	before := snapshot(s, w)
	if err := s.Unpublish("vaultwarden", "nas"); err == nil || !strings.Contains(err.Error(), "no address on the VPN") {
		t.Errorf("Unpublish with this server off the VPN = %v", err)
	}
	if after := snapshot(s, w); after.state != before.state {
		t.Error("the name was dropped from the record though the zone couldn't follow")
	}
}
