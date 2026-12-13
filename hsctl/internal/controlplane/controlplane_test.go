//go:build integration

package controlplane_test

import (
	"bytes"
	"context"
	"crypto/tls"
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
	"strings"
	"testing"
	"time"

	"github.com/Rishikesh01/homeserver/hsctl/internal/access"
	"github.com/Rishikesh01/homeserver/hsctl/internal/controlplane"
	"github.com/Rishikesh01/homeserver/hsctl/internal/docker"
	"github.com/Rishikesh01/homeserver/hsctl/internal/envfile"
	"github.com/Rishikesh01/homeserver/hsctl/internal/infra"
	"github.com/Rishikesh01/homeserver/hsctl/internal/itest"
	"github.com/Rishikesh01/homeserver/hsctl/internal/remote"
)

const (
	domain    = "netbird.example.test"
	adminURL  = "https://netbird-admin.home.example.test"
	httpsPort = 18443
	localAPI  = "http://127.0.0.1:8450"
)

func options() controlplane.Options {
	return controlplane.Options{
		Domain: domain, AdminURL: adminURL, Email: "owner@example.test", HTTPSPort: httpsPort,
		AdminBind: "127.0.0.1",
		// The test reaches the admin listener through Docker's port forward, which shows up as
		// the Docker network's gateway.
		AdminFrom: []string{"100.64.0.0/10", "172.16.0.0/12"},
	}
}

// Write renders the server's config and the bundle's .env, keeps the secrets it finds (a new
// database key would make the stored data unreadable), and refuses options that would put the
// admin dashboard on the public name.
func TestWrite(t *testing.T) {
	dir := t.TempDir()
	if err := controlplane.Write(dir, options()); err != nil {
		t.Fatal(err)
	}
	cfg := itest.ReadFile(filepath.Join(dir, "config.yaml"))
	for _, want := range []string{
		`exposedAddress: "https://netbird.example.test:443"`,
		`issuer: "https://netbird.example.test/oauth2"`,
		`- "https://netbird-admin.home.example.test/nb-auth"`,
		`disableAnonymousMetrics: true`,
	} {
		if !strings.Contains(cfg, want) {
			t.Errorf("config.yaml lacks %s:\n%s", want, cfg)
		}
	}
	env, err := envfile.Read(filepath.Join(dir, ".env"))
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"NB_AUTH_SECRET", "NB_STORE_ENCRYPTION_KEY", "NB_IDP_SESSION_COOKIE_ENCRYPTION_KEY"} {
		if len(env[k]) < 40 {
			t.Errorf("%s = %q, want a generated secret", k, env[k])
		}
		if strings.Contains(cfg, env[k]) {
			t.Errorf("config.yaml holds the secret %s", k)
		}
	}
	if strings.Contains(env["NB_AUTH_SECRET"], "=") || !strings.HasSuffix(env["NB_STORE_ENCRYPTION_KEY"], "=") {
		t.Errorf("the relay secret is used unpadded and the keys padded: %q %q", env["NB_AUTH_SECRET"], env["NB_STORE_ENCRYPTION_KEY"])
	}
	if env["ADMIN_FROM"] != "100.64.0.0/10 172.16.0.0/12" || env["NB_HTTPS_PORT"] != "18443" || env[controlplane.KeySetupToken] != "false" {
		t.Errorf(".env = %v", env)
	}
	for _, f := range []string{".env", "config.yaml"} {
		if fi, err := os.Stat(filepath.Join(dir, f)); err != nil || fi.Mode().Perm() != 0600 {
			t.Errorf("%s: %v %v, want 0600", f, fi, err)
		}
	}

	// A rewrite (new settings, an update pinned in .env) keeps the secrets.
	if err := envfile.Upsert(filepath.Join(dir, ".env"), "NETBIRD_SERVER_IMAGE", "netbirdio/netbird-server:9.9.9"); err != nil {
		t.Fatal(err)
	}
	o := options()
	o.HTTPSPort = 8449
	if err := controlplane.Write(dir, o); err != nil {
		t.Fatal(err)
	}
	again, _ := envfile.Read(filepath.Join(dir, ".env"))
	for _, k := range []string{"NB_AUTH_SECRET", "NB_STORE_ENCRYPTION_KEY", "NB_IDP_SESSION_COOKIE_ENCRYPTION_KEY"} {
		if again[k] != env[k] {
			t.Errorf("%s changed on a rewrite: %q -> %q", k, env[k], again[k])
		}
	}
	if again["NETBIRD_SERVER_IMAGE"] != "netbirdio/netbird-server:9.9.9" || again["NB_HTTPS_PORT"] != "8449" {
		t.Errorf("a rewrite must write the new port and keep other keys: %v", again)
	}

	for name, bad := range map[string]func(*controlplane.Options){
		"admin on the public name": func(o *controlplane.Options) { o.AdminURL = "https://" + domain },
		"admin over plain http":    func(o *controlplane.Options) { o.AdminURL = "http://netbird-admin.home.example.test" },
		"admin with a path":        func(o *controlplane.Options) { o.AdminURL = adminURL + "/x" },
		"bad domain":               func(o *controlplane.Options) { o.Domain = "Not A Domain" },
		"no admin ranges":          func(o *controlplane.Options) { o.AdminFrom = nil },
		"bad admin range":          func(o *controlplane.Options) { o.AdminFrom = []string{"everyone"} },
		"bad port":                 func(o *controlplane.Options) { o.HTTPSPort = 0 },
	} {
		o := options()
		bad(&o)
		if err := controlplane.Write(t.TempDir(), o); err == nil {
			t.Errorf("%s: Write accepted it", name)
		}
	}
}

// The real bundle, end to end: the public listener answers only the client paths, the admin
// listener only NetBird addresses, the bootstrap makes the owner and a token, and the repo's own
// Terraform code then configures the running server.
func TestBundle(t *testing.T) {
	itest.NeedDocker(t)
	repo := itest.CheckoutFolders(t, controlplane.Folder, infra.Folder)
	dir := repo.Path(controlplane.Folder)
	// No public CA reaches a test network: nb-proxy issues its own certificate here.
	itest.WriteFile(t, dir, "docker-compose.override.yml", `services:
  nb-proxy:
    environment:
      NB_CERT_ISSUER: internal
      NB_CERT_ISSUER_OPTION: sign_with_root
`)
	if err := controlplane.Write(dir, options()); err != nil {
		t.Fatal(err)
	}
	if err := controlplane.SetSetupToken(dir, true); err != nil {
		t.Fatal(err)
	}
	var log bytes.Buffer
	dk := docker.New(repo.Root)
	dk.Stdout, dk.Stderr = &log, &log
	up := func() {
		t.Helper()
		if err := dk.Run(dir, "compose", "up", "-d", "--quiet-pull"); err != nil {
			t.Fatalf("compose up: %v\n%s", err, log.String())
		}
	}
	t.Cleanup(func() {
		if t.Failed() {
			out, _ := dk.Combined(dir, "compose", "logs", "--no-color", "--tail", "60")
			t.Logf("compose output:\n%s\nlogs:\n%s", log.String(), out)
		}
		_ = dk.Quiet(dir, "compose", "down", "-v", "--remove-orphans")
	})
	up()

	api := &controlplane.Client{AdminURL: localAPI, HTTP: &http.Client{Timeout: 10 * time.Second}}
	if err := api.WaitReady(2 * time.Minute); err != nil {
		t.Fatal(err)
	}

	t.Run("public listener serves only the client paths", func(t *testing.T) {
		pub := publicClient()
		waitFor(t, func() bool { return status(pub, "GET", "/oauth2/.well-known/openid-configuration", "") == 200 })
		for _, c := range []struct {
			method, path, ctype string
			want                int
		}{
			{"GET", "/oauth2/.well-known/openid-configuration", "", 200},
			{"GET", "/relay", "", http.StatusUpgradeRequired}, // the relay itself, asking for a WebSocket
			{"POST", "/management.ManagementService/GetServerKey", "application/grpc", 200},
			{"GET", "/", "", 404},
			{"GET", "/nb-auth", "", 404},
			{"GET", "/api/users", "", 404},
			{"POST", "/api/setup", "application/json", 404},
			{"GET", "/ws-proxy/signal", "", 404},
			{"GET", "/relay/../api/users", "", 404},
			{"GET", "/oauth2/../api/users", "", 404},
			{"POST", "/api/users", "application/grpc", 404},
		} {
			if got := status(pub, c.method, c.path, c.ctype); got != c.want {
				t.Errorf("%s %s (%s) = %d, want %d", c.method, c.path, c.ctype, got, c.want)
			}
		}
	})

	t.Run("admin listener serves the dashboard and API", func(t *testing.T) {
		if got := status(api.HTTP, "GET", localAPI+"/", ""); got != 200 {
			t.Errorf("the dashboard = %d, want 200", got)
		}
		if got := status(api.HTTP, "GET", localAPI+"/api/users", ""); got != 401 {
			t.Errorf("the API without a token = %d, want 401", got)
		}
	})

	setup, err := api.Bootstrap(controlplane.NewOwner("owner@example.test"))
	if err != nil {
		t.Fatal(err)
	}
	if setup.OwnerID == "" || !strings.HasPrefix(setup.Token, "nbp_") {
		t.Fatalf("Bootstrap = %+v, want the owner's ID and a token", setup)
	}
	if again, err := api.RemoveDefaultPolicy(setup.Token); err != nil || again {
		t.Errorf("the default policy must be gone already: removed again %v, %v", again, err)
	}
	if _, err := api.Bootstrap(controlplane.NewOwner("someone@example.test")); !errors.Is(err, controlplane.ErrSetupDone) {
		t.Errorf("a second Bootstrap = %v, want ErrSetupDone", err)
	}

	// The setup token's switch goes off again; the owner and data stay.
	if err := controlplane.SetSetupToken(dir, false); err != nil {
		t.Fatal(err)
	}
	up()
	if env := itest.Docker(t, "inspect", "-f", "{{range .Config.Env}}{{println .}}{{end}}", "netbird-server"); !strings.Contains(env, controlplane.KeySetupToken+"=false") {
		t.Errorf("the server still runs with the setup token on:\n%s", env)
	}
	if err := api.WaitReady(time.Minute); err != nil {
		t.Fatal(err)
	}

	t.Run("the NetBird Terraform code configures the real server", func(t *testing.T) {
		r := infra.New(repo, dk)
		var tf bytes.Buffer
		r.Out, r.Err = &tf, &tf
		defer func() {
			if t.Failed() {
				t.Logf("terraform:\n%s", tf.String())
			}
		}()
		env := repo.Path(infra.Folder, ".env")
		for k, v := range map[string]string{"NB_MANAGEMENT_URL": localAPI, "NB_PAT": setup.Token} {
			if err := envfile.Upsert(env, k, v); err != nil {
				t.Fatal(err)
			}
		}
		vars := map[string]any{
			"app_domain": "home.example.test", "hosts": []string{"dash", "vault", "netbird-admin"},
			"owner_user_id": setup.OwnerID,
		}
		apply := func() {
			t.Helper()
			if _, err := r.Plan(infra.NetBird, vars); err != nil {
				t.Fatal(err)
			}
			if err := r.Apply(infra.NetBird, ""); err != nil {
				t.Fatal(err)
			}
		}
		apply()
		out, err := r.Outputs(infra.NetBird)
		if err != nil {
			t.Fatal(err)
		}
		token, _ := out["hsctl_token"].(string)
		if !strings.HasPrefix(token, "nbp_") {
			t.Fatalf("no service-user token in the outputs: %v", out["hsctl_token"] != nil)
		}
		// From here on hsctl uses its own token, not the one-day setup token.
		if err := envfile.Upsert(env, "NB_PAT", token); err != nil {
			t.Fatal(err)
		}
		vars["homeserver_ip"] = "100.92.0.10"
		apply()
		if out, err = r.Outputs(infra.NetBird); err != nil {
			t.Fatal(err)
		}
		records, _ := out["records"].(map[string]any)
		if len(records) != 3 || records["vault.home.example.test"] != "100.92.0.10" {
			t.Errorf("records = %v", records)
		}
		p, err := r.Plan(infra.NetBird, vars)
		if err != nil {
			t.Fatal(err)
		}
		if !p.Empty() {
			t.Errorf("a second plan wants changes (the code and the real server disagree): %v", p.Sentences())
		}

		// hsctl renews its own token while logged in with it: the new one has to exist before the
		// old one goes, or the renewal locks hsctl out.
		p, err = r.PlanReplacing(infra.NetBird, vars, "netbird_token.hsctl")
		if err != nil {
			t.Fatal(err)
		}
		if err := r.Apply(infra.NetBird, p.Confirmation()); err != nil {
			t.Fatalf("renewing the token Terraform is logged in with: %v", err)
		}
		if out, err = r.Outputs(infra.NetBird); err != nil {
			t.Fatal(err)
		}
		renewed, _ := out["hsctl_token"].(string)
		if renewed == token || !strings.HasPrefix(renewed, "nbp_") {
			t.Fatalf("the renewal left the same token, or none")
		}
		if err := api.CheckToken(renewed); err != nil {
			t.Errorf("the renewed token = %v", err)
		}
		if err := api.CheckToken(token); !errors.Is(err, controlplane.ErrNoToken) {
			t.Errorf("the token that was replaced = %v, want it refused", err)
		}
		token = renewed
		if err := envfile.Upsert(env, "NB_PAT", token); err != nil {
			t.Fatal(err)
		}
		if p, err = r.Plan(infra.NetBird, vars); err != nil || !p.Empty() {
			t.Errorf("a plan after the renewal: %v, %v", p, err)
		}

		// hsctl infra destroy netbird: everything goes but the login Terraform works with, the
		// owner and the group their devices are in. With the login in the same teardown it would
		// saw off the branch it sits on, and NetBird refuses to delete the other two.
		kept := access.KeptLogin
		p, err = r.PlanDestroyBut(infra.NetBird, kept)
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range p.Changes {
			if kept(c.Address) {
				t.Errorf("the teardown plans to delete %s", c.Address)
			}
		}
		if len(p.Changes) < 5 {
			t.Errorf("the teardown plans too little: %v", p.Sentences())
		}
		if err := r.Apply(infra.NetBird, p.Confirmation()); err != nil {
			t.Fatalf("tearing NetBird's configuration down: %v", err)
		}
		if err := api.CheckToken(token); err != nil {
			t.Errorf("hsctl's token after the teardown = %v", err)
		}
		if p, err = r.PlanDestroyBut(infra.NetBird, kept); err != nil || !p.Empty() {
			t.Errorf("a second teardown: %v, %v", p, err)
		}
		// And a setup makes it all again, with the login that was kept.
		apply()
		if p, err = r.Plan(infra.NetBird, vars); err != nil || !p.Empty() {
			t.Errorf("a plan after everything was made again: %v, %v", p, err)
		}

		var users []struct {
			Role       string   `json:"role"`
			AutoGroups []string `json:"auto_groups"`
			Service    bool     `json:"is_service_user"`
		}
		if err := getJSON(api.HTTP, localAPI+"/api/users", token, &users); err != nil {
			t.Fatal(err)
		}
		var owner, service bool
		for _, u := range users {
			owner = owner || (u.Role == "owner" && len(u.AutoGroups) == 1)
			service = service || (u.Service && u.Role == "admin")
		}
		if !owner || !service {
			t.Errorf("users = %+v, want the owner with family as their devices' group, and hsctl's service user", users)
		}
	})

	// What a move does to the data: stopped, copied out, wiped, copied back in, started. The owner,
	// hsctl's token and the encryption key's hold on the database all have to survive it.
	t.Run("the data survives being copied out and in again", func(t *testing.T) {
		site := &controlplane.Site{Host: remote.Local{Root: repo.Root, CLI: dk}, Source: dir, Admin: "127.0.0.1:8450", Out: &log, Err: &log}
		kv, err := envfile.Read(repo.Path(infra.Folder, ".env"))
		if err != nil {
			t.Fatal(err)
		}
		token := kv["NB_PAT"] // hsctl's own, made by the Terraform code above
		api := site.API()
		before, err := api.Peers(token)
		if err != nil {
			t.Fatal(err)
		}
		owner, err := api.OwnerID(token)
		if err != nil || owner != setup.OwnerID {
			t.Fatalf("OwnerID = %q, %v, want %q", owner, err, setup.OwnerID)
		}
		if !site.Running() {
			t.Fatal("Running() = false for a running server")
		}
		if err := site.Stop(); err != nil {
			t.Fatal(err)
		}
		if site.Running() {
			t.Fatal("Running() = true after Stop")
		}
		var data bytes.Buffer
		if err := site.Export(&data); err != nil {
			t.Fatal(err)
		}
		if data.Len() < 4096 {
			t.Fatalf("the export is %d bytes: not a database", data.Len())
		}
		if err := site.Remove(); err != nil { // containers and volumes gone: a fresh machine
			t.Fatal(err)
		}
		if err := site.Import(bytes.NewReader(data.Bytes())); err != nil {
			t.Fatalf("Import: %v\n%s", err, log.String())
		}
		// A copy that breaks off half-way must leave what the machine has: it is unpacked beside
		// the data, and takes its place only when all of it arrived. (The checks below then run on
		// the data of the whole import above.)
		if err := site.Import(bytes.NewReader(data.Bytes()[:data.Len()/2])); err == nil {
			t.Fatal("Import of half a stream went through")
		}
		// And without the key the database is encrypted with, the bundle is not rendered with a new
		// one over it.
		env := filepath.Join(dir, ".env")
		if err := os.Rename(env, env+".away"); err != nil {
			t.Fatal(err)
		}
		if err := site.Deploy(options(), false); !errors.Is(err, controlplane.ErrKeyMissing) {
			t.Errorf("Deploy without the key, over a database = %v, want ErrKeyMissing", err)
		}
		if _, err := os.Stat(env); err == nil {
			t.Error("a new .env was written over a database it has no key for")
		}
		if err := os.Rename(env+".away", env); err != nil {
			t.Fatal(err)
		}
		if err := site.Up(); err != nil {
			t.Fatalf("Up: %v\n%s", err, log.String())
		}
		if err := api.WaitReady(2 * time.Minute); err != nil {
			t.Fatal(err)
		}
		if err := api.CheckToken(token); err != nil {
			t.Fatalf("hsctl's token after the copy: %v", err)
		}
		if after, err := api.Peers(token); err != nil || after != before {
			t.Errorf("devices: %d before, %d after (%v)", before, after, err)
		}
		if _, err := api.Bootstrap(controlplane.NewOwner("someone@example.test")); !errors.Is(err, controlplane.ErrSetupDone) {
			t.Errorf("after the copy the control plane must still have its owner: %v", err)
		}
		if err := api.CheckToken("nbp_notARealTokenNotARealTokenNotAReal"); !errors.Is(err, controlplane.ErrNoToken) {
			t.Errorf("CheckToken with a made-up token = %v", err)
		}
	})

	// hsctl and Terraform reach the admin listener from the machine itself, through Docker's port
	// forward. The listener must see those connections as coming from the bundle's own gateway
	// (or Docker's bridge gateway): that's all its allow-list holds besides the VPN range.
	t.Run("the machine's own connections pass the admin listener's allow-list", func(t *testing.T) {
		gw := dk.BridgeGateway()
		o := options()
		o.AdminBind = "0.0.0.0" // as on a VPS: reached at 127.0.0.1
		o.AdminFrom = []string{"100.64.0.0/10", controlplane.Gateway + "/32", gw + "/32"}
		site := &controlplane.Site{Host: remote.Local{Root: repo.Root, CLI: dk}, Source: dir, Out: &log, Err: &log}
		if err := site.Deploy(o, false); err != nil {
			t.Fatal(err)
		}
		up()
		for _, admin := range []string{"127.0.0.1:8450", gw + ":8450"} {
			site.Admin = admin
			if err := site.API().WaitReady(time.Minute); err != nil {
				t.Errorf("the admin listener at %s refused this machine: %v", admin, err)
			}
		}
		// And Terraform's way in: a local forward to it.
		site.Admin = "127.0.0.1:8450"
		local, stop, err := remote.Forward(site.Host, site.Admin)
		if err != nil {
			t.Fatal(err)
		}
		defer stop()
		if got := status(&http.Client{Timeout: 10 * time.Second}, "GET", "http://"+local+"/api/users", ""); got != 401 {
			t.Errorf("the API through the forward = %d, want 401", got)
		}
		if err := controlplane.Write(dir, options()); err != nil {
			t.Fatal(err)
		}
		up()
	})

	t.Run("admin listener refuses anyone outside its ranges", func(t *testing.T) {
		o := options()
		o.AdminFrom = []string{"100.64.0.0/10"}
		if err := controlplane.Write(dir, o); err != nil {
			t.Fatal(err)
		}
		up()
		waitFor(t, func() bool {
			return status(publicClient(), "GET", "/oauth2/.well-known/openid-configuration", "") == 200
		})
		if got := status(api.HTTP, "GET", localAPI+"/", ""); got != 0 {
			t.Errorf("the dashboard answered %d to an address outside the NetBird range, want the connection dropped", got)
		}
	})
}

// publicClient talks HTTP/2 to the public listener as a device would, by name.
func publicClient() *http.Client {
	d := net.Dialer{Timeout: 5 * time.Second}
	return &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{
		ForceAttemptHTTP2: true,
		// nb-proxy's own test certificate; what's checked here is the routing.
		TLSClientConfig: &tls.Config{ServerName: domain, InsecureSkipVerify: true},
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return d.DialContext(ctx, network, fmt.Sprintf("127.0.0.1:%d", httpsPort))
		},
	}}
}

// status makes one request and returns its status code, 0 when there was no answer. A path
// without a scheme goes to the public listener.
func status(c *http.Client, method, target, ctype string) int {
	if strings.HasPrefix(target, "/") {
		target = "https://" + domain + target
	}
	var body io.Reader
	if ctype == "application/grpc" {
		body = bytes.NewReader(make([]byte, 5)) // one empty gRPC message
	}
	req, err := http.NewRequest(method, target, body)
	if err != nil {
		return 0
	}
	if ctype != "" {
		req.Header.Set("Content-Type", ctype)
	}
	resp, err := c.Do(req)
	if err != nil {
		return 0
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.StatusCode
}

func waitFor(t *testing.T, ok func() bool) {
	t.Helper()
	if !docker.Wait(time.Minute, ok) {
		t.Fatal("timed out")
	}
}

func getJSON(c *http.Client, url, token string, out any) error {
	req, _ := http.NewRequest("GET", url, nil)
	req.Header.Set("Authorization", "Token "+token)
	resp, err := c.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return fmt.Errorf("%s: %s", url, resp.Status)
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

// TestWriteBind: the public listener's addresses. None is every address, as before; with them
// (an app runs on the same VPS, and its front door has 443 on the NetBird address) the first goes
// into .env and any further one into an overlay that .env names — and all of it goes again when
// the listener is given every address back. Compose must then publish 443 on exactly those.
func TestWriteBind(t *testing.T) {
	dir := t.TempDir()
	read := func() map[string]string {
		t.Helper()
		kv, err := envfile.Read(filepath.Join(dir, ".env"))
		if err != nil {
			t.Fatal(err)
		}
		return kv
	}
	overlay := filepath.Join(dir, controlplane.BindOverlay)
	o := options()
	o.HTTPSPort = 443

	if err := controlplane.Write(dir, o); err != nil {
		t.Fatal(err)
	}
	if kv := read(); kv["NB_HTTPS_BIND"] != "0.0.0.0" || kv["COMPOSE_FILE"] != "" {
		t.Errorf("no addresses given: .env = %v, want every address and no overlay", kv)
	}

	o.HTTPSBind = []string{"203.0.113.7"}
	if err := controlplane.Write(dir, o); err != nil {
		t.Fatal(err)
	}
	if kv := read(); kv["NB_HTTPS_BIND"] != "203.0.113.7" || kv["COMPOSE_FILE"] != "" {
		t.Errorf("one address: .env = %v", kv)
	}
	if _, err := os.Stat(overlay); err == nil {
		t.Error("one address needs no overlay")
	}

	o.HTTPSBind = []string{"203.0.113.7", "10.19.0.5"}
	if err := controlplane.Write(dir, o); err != nil {
		t.Fatal(err)
	}
	if kv := read(); kv["NB_HTTPS_BIND"] != "203.0.113.7" || kv["COMPOSE_FILE"] != "docker-compose.yml:"+controlplane.BindOverlay {
		t.Errorf("two addresses: .env = %v", kv)
	}
	if got := itest.ReadFile(overlay); !strings.Contains(got, `- "10.19.0.5:443:443"`) || strings.Contains(got, "203.0.113.7") {
		t.Errorf("the overlay must publish the further address only:\n%s", got)
	}

	o.HTTPSBind = nil
	if err := controlplane.Write(dir, o); err != nil {
		t.Fatal(err)
	}
	if kv := read(); kv["NB_HTTPS_BIND"] != "0.0.0.0" || kv["COMPOSE_FILE"] != "" {
		t.Errorf("given every address back: .env = %v", kv)
	}
	if _, err := os.Stat(overlay); err == nil {
		t.Error("the overlay stayed after the listener got every address back")
	}

	for _, bad := range []string{"", "everywhere", "::1", "203.0.113.7/32"} {
		o.HTTPSBind = []string{bad}
		if err := controlplane.Write(t.TempDir(), o); err == nil {
			t.Errorf("Write accepted the address %q", bad)
		}
	}
}

// TestBundlePublishesOnTheGivenAddresses: the repo's own compose file, as Compose reads it with
// what Write rendered. By default the public listener is on every address; narrowed, on those
// given and no other — which is what leaves 443 free on a VPS's NetBird address.
func TestBundlePublishesOnTheGivenAddresses(t *testing.T) {
	itest.NeedDocker(t)
	published := func(bind ...string) []string {
		t.Helper()
		dir := t.TempDir()
		if err := os.CopyFS(dir, os.DirFS(filepath.Join(itest.SourceRoot(t), controlplane.Folder))); err != nil {
			t.Fatal(err)
		}
		o := options()
		o.HTTPSPort, o.HTTPSBind = 443, bind
		if err := controlplane.Write(dir, o); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("docker", "compose", "config", "--format", "json")
		cmd.Dir = dir
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("compose config: %v", err)
		}
		var cfg struct {
			Services map[string]struct {
				Ports []struct {
					HostIP    string `json:"host_ip"`
					Published string `json:"published"`
					Target    int    `json:"target"`
				} `json:"ports"`
			} `json:"services"`
		}
		if err := json.Unmarshal(out, &cfg); err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, p := range cfg.Services["nb-proxy"].Ports {
			if p.Target == 443 {
				got = append(got, p.HostIP+":"+p.Published)
			}
		}
		slices.Sort(got)
		return got
	}
	for _, tc := range []struct {
		name string
		bind []string
		want []string
	}{
		{"every address, as before", nil, []string{"0.0.0.0:443"}},
		{"the public address only", []string{"203.0.113.7"}, []string{"203.0.113.7:443"}},
		{"both addresses of the public interface", []string{"203.0.113.7", "10.19.0.5"}, []string{"10.19.0.5:443", "203.0.113.7:443"}},
	} {
		if got := published(tc.bind...); !slices.Equal(got, tc.want) {
			t.Errorf("%s: 443 is published on %v, want %v", tc.name, got, tc.want)
		}
	}
}

// TestCheckToken: only the API answering 401 is a refused token. An outage whose answer happens
// to hold those digits is an outage.
func TestCheckToken(t *testing.T) {
	for _, tc := range []struct {
		name    string
		code    int
		body    string
		refused bool
		ok      bool
	}{
		{"accepted", 200, `[]`, false, true},
		{"refused", 401, `{"message":"token invalid"}`, true, false},
		{"unknown to this control plane", 404, `{"message":"invalid token: pat: c6xtkd8phftw= not found","code":404}`, true, false},
		{"no such path", 404, `404 page not found`, false, false},
		{"an outage that mentions 401", 502, `upstream 10.0.0.1:14010 failed (request 401aa)`, false, false},
		{"forbidden", 403, `{"code":403}`, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.code)
				fmt.Fprint(w, tc.body)
			}))
			defer srv.Close()
			err := (&controlplane.Client{AdminURL: srv.URL, HTTP: srv.Client()}).CheckToken("nbp_x")
			if (err == nil) != tc.ok || errors.Is(err, controlplane.ErrNoToken) != tc.refused {
				t.Errorf("CheckToken = %v", err)
			}
			var status *controlplane.StatusError
			if !tc.ok && !tc.refused && (!errors.As(err, &status) || status.Code != tc.code) {
				t.Errorf("the error doesn't carry the status %d: %v", tc.code, err)
			}
		})
	}
}
