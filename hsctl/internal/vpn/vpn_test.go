//go:build integration

package vpn_test

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Rishikesh01/homeserver/hsctl/internal/config"
	"github.com/Rishikesh01/homeserver/hsctl/internal/docker"
	"github.com/Rishikesh01/homeserver/hsctl/internal/envfile"
	"github.com/Rishikesh01/homeserver/hsctl/internal/images"
	"github.com/Rishikesh01/homeserver/hsctl/internal/itest"
	"github.com/Rishikesh01/homeserver/hsctl/internal/layout"
	"github.com/Rishikesh01/homeserver/hsctl/internal/paths"
	"github.com/Rishikesh01/homeserver/hsctl/internal/provision"
	"github.com/Rishikesh01/homeserver/hsctl/internal/vpn"
)

// tlsServer serves a certificate for name (a wildcard is fine) issued by a fresh CA, on a local
// port, and returns the address and a pool holding that CA — standing in for a public CA.
func tlsServer(t *testing.T, name string, notAfter time.Time) (string, *x509.CertPool) {
	t.Helper()
	key := func() *ecdsa.PrivateKey {
		k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		return k
	}
	caKey, leafKey := key(), key()
	caTmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "Test CA"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().AddDate(1, 0, 0),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	ca, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatal(err)
	}
	leafTmpl := &x509.Certificate{SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: name}, DNSNames: []string{name},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: notAfter,
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTmpl, ca, &leafKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{leafDER}, PrivateKey: leafKey}}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			_ = c.(*tls.Conn).Handshake()
			c.Close()
		}
	}()
	pool := x509.NewCertPool()
	pool.AddCert(ca)
	return ln.Addr().String(), pool
}

// vpnImage is the image VPN mode runs Caddy from: the overlay's pin.
func vpnImage(t *testing.T) string {
	t.Helper()
	pins, err := images.New(paths.Repo{Root: itest.SourceRoot(t)}, nil).Pins()
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range pins {
		if p.Var == "CADDY_DNS_IMAGE" {
			return p.Default
		}
	}
	t.Fatal("no CADDY_DNS_IMAGE pin")
	return ""
}

// lanPage asks Caddy for an app's LAN site (https://<server ip>:<port>) through the port it
// publishes on this machine.
func lanPage(serverIP, port string) (int, string, error) {
	client := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{
		TLSClientConfig: &tls.Config{ServerName: serverIP, InsecureSkipVerify: true}}}
	req, _ := http.NewRequest("GET", "https://"+net.JoinHostPort("127.0.0.1", port)+"/", nil)
	req.Host = net.JoinHostPort(serverIP, port)
	resp, err := client.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b), nil
}

// dropped reports whether a request failed because the server hung up on it (Caddy's abort), as
// opposed to nothing listening at all.
func dropped(err error) bool {
	return errors.Is(err, os.ErrDeadlineExceeded) || strings.Contains(err.Error(), "EOF") ||
		strings.Contains(err.Error(), "connection reset")
}

// deadAddr is a local port where nothing listens.
func deadAddr(t *testing.T, network string) string {
	t.Helper()
	if network == "udp" {
		c, err := net.ListenPacket("udp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		addr := c.LocalAddr().String()
		c.Close()
		return addr
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()
	return addr
}

// TestCheckCert checks a certificate the way a device would: it has to chain to a CA the device
// already trusts — never one only this box knows — name the host, and be in date.
func TestCheckCert(t *testing.T) {
	notAfter := time.Now().AddDate(0, 0, 90)
	addr, roots := tlsServer(t, "*.home.test", notAfter)
	cases := []struct {
		name    string
		addr    string
		host    string
		roots   *x509.CertPool
		now     time.Time
		wantErr string // "" = good
	}{
		{"from a CA the device trusts", addr, "vault.home.test", roots, time.Now(), ""},
		{"from a CA only this box knows", addr, "vault.home.test", nil, time.Now(), `not from a public CA (issued by "Test CA")`},
		{"for another name", addr, "vault.other.test", roots, time.Now(), "vault.other.test"},
		{"expired", addr, "vault.home.test", roots, notAfter.Add(24 * time.Hour), "expired"},
		{"nothing answering", deadAddr(t, "tcp"), "vault.home.test", roots, time.Now(), "no certificate yet"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			days, err := vpn.CheckCert(tc.addr, tc.host, tc.roots, tc.now)
			if tc.wantErr == "" {
				if err != nil || days < 88 || days > 90 {
					t.Fatalf("CheckCert = %d days, %v; want about 89 days", days, err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("CheckCert = %v, want %q", err, tc.wantErr)
			}
		})
	}
}

// TestCheck asks real DNS servers about every VPN name: a name a public resolver knows is a leak, an
// unknown one is as it should be, and when no resolver answers the result is unknown, not "fine".
func TestCheck(t *testing.T) {
	leaky := itest.StartDNS(t, map[string]string{"vault.home.test": "203.0.113.7"})
	clean := itest.StartDNS(t, nil)
	dead := deadAddr(t, "udp")
	cases := []struct {
		name      string
		resolvers []string
		leaks     map[string][]string // host -> leaked addresses
		unknown   bool
	}{
		{"nothing public", []string{clean}, nil, false},
		{"one leaking name", []string{clean, leaky}, map[string][]string{"vault.home.test": {"203.0.113.7 (from " + leaky + ")"}}, false},
		{"a resolver down, another answering", []string{dead, clean}, nil, false},
		{"no resolver answering", []string{dead}, nil, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			v := vpn.New(paths.Repo{}, nil, nil, nil)
			v.HTTPSAddr, v.Resolvers = deadAddr(t, "tcp"), tc.resolvers
			checks := v.Check(config.Settings{AppDomain: "home.test"})
			var hosts []string
			for _, c := range checks {
				hosts = append(hosts, c.Host)
				if !slices.Equal(c.Leaks, tc.leaks[c.Host]) {
					t.Errorf("%s: leaks %v, want %v", c.Host, c.Leaks, tc.leaks[c.Host])
				}
				if (c.DNSErr != nil) != tc.unknown {
					t.Errorf("%s: DNS error %v, want unknown=%v", c.Host, c.DNSErr, tc.unknown)
				}
				if c.CertErr == nil || c.OK() {
					t.Errorf("%s: no certificate, yet %v / OK", c.Host, c.CertErr)
				}
			}
			if !slices.Equal(hosts, vpn.Hosts(config.Settings{AppDomain: "home.test"})) {
				t.Errorf("checked %v", hosts)
			}
		})
	}
}

// TestEnableDisable switches VPN mode on and off on a real Caddy. Whatever stops the new Caddy
// running — a token Caddy would refuse, an image that won't download, one without the DNS module —
// is caught before Caddy restarts, and every file goes back as it was. Switched on, Caddy runs the
// VPN image, drops whoever isn't on NetBird and keeps the LAN sites; switched off, it's the stock
// Caddy again, with the domain and token kept.
func TestEnableDisable(t *testing.T) {
	itest.NeedDocker(t)
	repo := itest.Checkout(t)
	var out bytes.Buffer
	dk := docker.New(repo.Root)
	dk.Stdout, dk.Stderr = &out, &out
	store := config.NewStore(repo, config.LocalHost{})
	prov := provision.New(repo, dk)
	prov.Out, prov.Err = &out, &out
	c := store.Loaded()
	if err := store.Save(c); err != nil {
		t.Fatal(err)
	}
	if _, err := prov.Generate(c, false); err != nil {
		t.Fatal(err)
	}
	if err := dk.EnsureNetwork(layout.EdgeNetwork); err != nil {
		t.Fatal(err)
	}
	caddy := repo.Path(layout.Proxy)
	stock := itest.Image(t, "caddy", "caddy")
	vpnCaddy := vpnImage(t)
	if err := dk.Run(caddy, dk.ComposeUpArgs()...); err != nil {
		t.Fatalf("start Caddy: %v\n%s", err, out.String())
	}
	resolver := itest.StartDNS(t, nil)
	v := vpn.New(repo, store, prov, dk)
	v.Out, v.Err, v.Resolvers = &out, &out, []string{resolver}

	const domain, token = "home.example.test", "abcdefghijklmnopqrstuvwxyz0123456789ABCD"
	files := []string{paths.SetupConf, "caddy/.env", "vaultwarden/.env", "nextcloud/.env"}
	snapshot := func() string {
		var b strings.Builder
		for _, f := range files {
			b.WriteString(f + ":\n" + itest.ReadFile(repo.Path(f)))
		}
		return b.String()
	}
	pin := func(image string) {
		if err := envfile.Set(repo.Path("caddy/.env"), "CADDY_DNS_IMAGE", image); err != nil {
			t.Fatal(err)
		}
	}
	// get asks Caddy's plain-HTTP port for host, once.
	get := func(host string) (int, string, error) {
		client := &http.Client{Timeout: 5 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		req, _ := http.NewRequest("GET", "http://127.0.0.1/", nil)
		req.Host = host
		resp, err := client.Do(req)
		if err != nil {
			return 0, "", err
		}
		resp.Body.Close()
		return resp.StatusCode, resp.Header.Get("Location"), nil
	}
	// ready waits until a restarted Caddy serves again. Until then Docker's port proxy accepts the
	// connection and resets it — just what a dropped request looks like — so every check of a VPN
	// name waits for the LAN page first.
	ready := func() error {
		if !docker.Wait(30*time.Second, func() bool { status, _, err := get(c.ServerIP); return err == nil && status == http.StatusOK }) {
			return errors.New("Caddy isn't serving the LAN page")
		}
		return nil
	}
	enable := func(o vpn.EnableOptions) error {
		out.Reset()
		err := v.Enable(o)
		if err != nil {
			err = fmt.Errorf("%w\n%s", err, out.String())
		}
		return err
	}
	rolledBack := func(err error, want, before string) error {
		switch {
		case err == nil || !strings.Contains(err.Error(), want):
			return fmt.Errorf("Enable = %v, want %q", err, want)
		case !strings.Contains(err.Error(), "nothing was changed"):
			return fmt.Errorf("doesn't say nothing changed: %v", err)
		case snapshot() != before:
			return fmt.Errorf("files changed:\n%s", snapshot())
		case dk.ContainerImage("caddy") != stock:
			return fmt.Errorf("Caddy runs %s", dk.ContainerImage("caddy"))
		}
		return nil
	}

	steps := []struct {
		name  string
		check func() error
	}{
		{"a token Caddy would refuse is refused first", func() error {
			before := snapshot()
			err := enable(vpn.EnableOptions{AppDomain: domain, Token: `"` + token + `"`})
			if err == nil || !strings.Contains(err.Error(), "doesn't look like a Cloudflare API token") || snapshot() != before {
				return fmt.Errorf("Enable = %v", err)
			}
			return nil
		}},
		{"an image that won't download puts everything back", func() error {
			pin("registry.invalid/hs/nope:1")
			before := snapshot()
			return rolledBack(enable(vpn.EnableOptions{AppDomain: domain, Token: token}), "couldn't download it", before)
		}},
		{"a Caddy without the DNS module puts everything back", func() error {
			pin(stock)
			before := snapshot()
			return rolledBack(enable(vpn.EnableOptions{AppDomain: domain, Token: token}), "Caddy can't load the VPN configuration", before)
		}},
		{"on", func() error {
			itest.Pull(t, vpnCaddy)
			pin(vpnCaddy)
			if err := enable(vpn.EnableOptions{AppDomain: domain, Token: token}); err != nil {
				return err
			}
			kv := itest.ReadFile(repo.Path("caddy/.env"))
			switch {
			case dk.ContainerImage("caddy") != vpnCaddy:
				return fmt.Errorf("Caddy runs %s", dk.ContainerImage("caddy"))
			case !strings.Contains(kv, "COMPOSE_FILE="+layout.VPNComposeFiles) || !strings.Contains(kv, "APP_DOMAIN="+domain) ||
				!strings.Contains(kv, "CF_API_TOKEN="+token):
				return fmt.Errorf("caddy/.env:\n%s", kv)
			case !strings.Contains(itest.ReadFile(repo.Path("vaultwarden/.env")), "VW_DOMAIN=https://vault."+domain):
				return fmt.Errorf("vaultwarden/.env:\n%s", itest.ReadFile(repo.Path("vaultwarden/.env")))
			case !store.Load().VPN:
				return errors.New("setup.conf doesn't say VPN mode is on")
			}
			return nil
		}},
		{"the LAN sites carry on", ready},
		{"one server holds port 443", func() error {
			// The dashboard's LAN site and the VPN names are both on 443. Were they two servers (one
			// per way of binding it), each would get every other connection, whatever name it's for.
			out, err := exec.Command("docker", "exec", "caddy", "caddy", "adapt", "--config", "/etc/caddy/Caddyfile", "--adapter", "caddyfile").Output()
			if err != nil {
				return fmt.Errorf("caddy adapt: %w", err)
			}
			var cfg struct {
				Apps struct {
					HTTP struct {
						Servers map[string]struct {
							Listen []string `json:"listen"`
						} `json:"servers"`
					} `json:"http"`
				} `json:"apps"`
			}
			if err := json.Unmarshal(out, &cfg); err != nil {
				return fmt.Errorf("caddy adapt: %w\n%s", err, out)
			}
			var on443 []string
			for name, srv := range cfg.Apps.HTTP.Servers {
				for _, l := range srv.Listen {
					if strings.HasSuffix(l, ":443") {
						on443 = append(on443, name+" "+l)
					}
				}
			}
			if len(on443) != 1 {
				return fmt.Errorf("%d servers listen on 443, so connections are split between them: %v", len(on443), on443)
			}
			return nil
		}},
		{"the VPN names drop whoever isn't on NetBird", func() error {
			if status, _, err := get("vault." + domain); err == nil || !dropped(err) {
				return fmt.Errorf("a request from outside NetBird's range got %d %v", status, err)
			}
			return nil
		}},
		{"re-applying with a range that includes us redirects to https, token kept", func() error {
			if err := enable(vpn.EnableOptions{VPNRange: "0.0.0.0/0"}); err != nil {
				return err
			}
			if err := ready(); err != nil {
				return err
			}
			status, location, err := get("vault." + domain)
			if err != nil || status != http.StatusMovedPermanently || location != "https://vault."+domain+"/" {
				return fmt.Errorf("got %d %q %v", status, location, err)
			}
			return nil
		}},
		{"an app that was moved away: its LAN address says where it went, and its name isn't answered here", func() error {
			out.Reset()
			if err := v.Moved(map[string]string{layout.Vaultwarden: "nas"}); err != nil {
				return fmt.Errorf("%v\n%s", err, out.String())
			}
			if err := ready(); err != nil {
				return err
			}
			kv, _ := envfile.Read(repo.Path("caddy/.env"))
			if kv["VAULT_PAGE"] != "app_moved nas https://vault."+domain || kv["MOVED_HOSTS"] != "vault."+domain || kv["CLOUD_PAGE"] != "" {
				return fmt.Errorf("caddy/.env = %v", kv)
			}
			status, body, err := lanPage(c.ServerIP, kv["VAULT_HTTPS"])
			if err != nil || status != http.StatusServiceUnavailable || !strings.Contains(body, "<b>nas</b>") ||
				!strings.Contains(body, `href="https://vault.`+domain+`"`) {
				return fmt.Errorf("the LAN address of the moved app answered %d %v:\n%s", status, err, body)
			}
			// Nothing changed: Caddy is left alone.
			started := itest.Docker(t, "inspect", "-f", "{{.State.StartedAt}}", "caddy")
			if err := v.Moved(map[string]string{layout.Vaultwarden: "nas"}); err != nil {
				return err
			}
			if again := itest.Docker(t, "inspect", "-f", "{{.State.StartedAt}}", "caddy"); again != started {
				return errors.New("Caddy was restarted though nothing changed")
			}
			return nil
		}},
		{"a configuration Caddy can't load leaves the moved apps as they were", func() error {
			rules := itest.ReadFile(repo.Path("caddy/vpn.caddy"))
			itest.WriteFile(t, repo.Root, "caddy/vpn.caddy", rules+"\nnot a site {\n")
			defer itest.WriteFile(t, repo.Root, "caddy/vpn.caddy", rules)
			before := itest.ReadFile(repo.Path("caddy/.env"))
			err := v.Moved(map[string]string{layout.Vaultwarden: "nas", layout.NextcloudFolder: "nas"})
			if err == nil || !strings.Contains(err.Error(), "Caddy can't load its configuration") {
				return fmt.Errorf("Moved = %v", err)
			}
			if itest.ReadFile(repo.Path("caddy/.env")) != before {
				return fmt.Errorf("caddy/.env changed:\n%s", itest.ReadFile(repo.Path("caddy/.env")))
			}
			return nil
		}},
		{"back home: the LAN address is the app's again", func() error {
			if err := v.Moved(nil); err != nil {
				return err
			}
			if err := ready(); err != nil {
				return err
			}
			kv, _ := envfile.Read(repo.Path("caddy/.env"))
			if kv["VAULT_PAGE"] != "" || kv["MOVED_HOSTS"] != "" {
				return fmt.Errorf("caddy/.env = %v", kv)
			}
			if _, body, err := lanPage(c.ServerIP, kv["VAULT_HTTPS"]); err != nil || strings.Contains(body, "another server") {
				return fmt.Errorf("the LAN address still says the app is away (%v):\n%s", err, body)
			}
			return nil
		}},
		{"status: no certificate here, and nothing in public DNS", func() error {
			out.Reset()
			err := v.Status()
			if err == nil || !strings.Contains(err.Error(), "7 of 7 names need attention") ||
				!strings.Contains(out.String(), "not in public DNS") || strings.Contains(out.String(), "LEAKS") {
				return fmt.Errorf("Status = %v\n%s", err, out.String())
			}
			return nil
		}},
		{"off: the stock Caddy again, the domain and token kept", func() error {
			out.Reset()
			if err := v.Disable(); err != nil {
				return fmt.Errorf("%v\n%s", err, out.String())
			}
			kv := itest.ReadFile(repo.Path("caddy/.env"))
			switch {
			case dk.ContainerImage("caddy") != stock:
				return fmt.Errorf("Caddy runs %s", dk.ContainerImage("caddy"))
			case strings.Contains(kv, "COMPOSE_FILE=") || !strings.Contains(kv, "APP_DOMAIN="+domain) || !strings.Contains(kv, "CF_API_TOKEN="+token):
				return fmt.Errorf("caddy/.env:\n%s", kv)
			case !strings.Contains(itest.ReadFile(repo.Path("vaultwarden/.env")), "VW_DOMAIN=https://"+c.ServerIP+":8443"):
				return fmt.Errorf("vaultwarden/.env:\n%s", itest.ReadFile(repo.Path("vaultwarden/.env")))
			case store.Load().VPN:
				return errors.New("setup.conf still says VPN mode is on")
			}
			if err := ready(); err != nil {
				return err
			}
			if status, _, err := get("vault." + domain); err != nil || status != http.StatusOK {
				return fmt.Errorf("a VPN name should land on the LAN page now: %d %v", status, err)
			}
			return nil
		}},
	}
	for _, s := range steps {
		if err := s.check(); err != nil {
			t.Fatalf("%s: %v", s.name, err)
		}
	}
}

// TestDoorBundle: the front door hsctl puts on a server an app was moved to. Its Caddyfile is this
// box's VPN site cut down to the apps there — the same certificate and the same drop of whoever
// isn't on NetBird, from caddy/vpn.caddy's own text — bound to the machine's NetBird address only,
// on the image VPN mode is pinned to. It is on the machine's own network and publishes no port:
// Docker would bind a published port when the machine boots, before NetBird's client has brought
// the address up, and never try again. The real Caddy must load it, and Compose must read the
// bundle the way it is written.
func TestDoorBundle(t *testing.T) {
	repo := paths.Repo{Root: itest.SourceRoot(t)}
	rules, names, err := vpn.Rules(repo)
	if err != nil {
		t.Fatal(err)
	}
	for _, app := range layout.Apps() {
		if layout.HomeOnly[app] != "" {
			continue
		}
		if name := "vpn_" + layout.AppWeb[app].Host; !slices.Contains(names, name) {
			t.Errorf("caddy/vpn.caddy has no (%s) snippet: %s couldn't be served on another server", name, app)
		}
	}
	for _, shared := range []string{"vpn_tls", "vpn_only"} {
		if !slices.Contains(names, shared) {
			t.Fatalf("caddy/vpn.caddy has no (%s) snippet", shared)
		}
	}
	apps := []string{layout.NextcloudFolder, layout.Vaultwarden}
	caddyfile, err := vpn.DoorCaddyfile(repo, apps)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(caddyfile, rules) {
		t.Error("the front door's rules aren't caddy/vpn.caddy's own text")
	}
	for _, want := range []string{"*.{$APP_DOMAIN} {", "import vpn_tls", "import vpn_only", "import vpn_vault", "import vpn_cloud", "auto_https disable_redirects",
		"bind {$VPN_ADDR}", "admin off"} {
		if !strings.Contains(caddyfile, want) {
			t.Errorf("the front door's Caddyfile lacks %q:\n%s", want, caddyfile)
		}
	}
	site := caddyfile[strings.Index(caddyfile, "*.{$APP_DOMAIN} {"):]
	for _, not := range []string{"import vpn_pdf", "import vpn_tools", "import vpn_image", "dash.", "pihole", "netbird-admin"} {
		if strings.Contains(site, not) {
			t.Errorf("the front door serves %q, which isn't one of its apps:\n%s", not, site)
		}
	}
	if strings.Index(site, "import vpn_only") > strings.Index(site, "import vpn_cloud") {
		t.Error("the VPN-only rule must come before any app's route")
	}
	if _, err := vpn.DoorCaddyfile(repo, []string{"pihole"}); err == nil {
		t.Error("a front door for Pi-hole, which never leaves, was written")
	}

	compose, err := vpn.DoorCompose(repo)
	if err != nil {
		t.Fatal(err)
	}
	image := vpnImage(t)
	// The apps answer on the machine's loopback, at the ports they have on the LAN here.
	for _, want := range []string{"image: " + image, "network_mode: host", "restart: unless-stopped", "VPN_ADDR: ${VPN_ADDR:?hsctl sets it}",
		"container_name: " + layout.FrontDoorContainer, "VAULT_UPSTREAM: 127.0.0.1:8443", "CLOUD_UPSTREAM: 127.0.0.1:8444"} {
		if !strings.Contains(compose, want) {
			t.Errorf("the front door's compose file lacks %q:\n%s", want, compose)
		}
	}
	if strings.Contains(compose, "ports:") || strings.Contains(compose, "DASHBOARD") || strings.Contains(compose, "PIHOLE") {
		t.Errorf("the front door publishes a port, or routes more than the apps' names:\n%s", compose)
	}
	// A port changed on the LAN is the port the app publishes on a server's loopback too (relocate).
	moved := itest.CheckoutFolders(t, "caddy")
	itest.WriteFile(t, moved.Root, "caddy/.env", "VAULT_HTTPS=9443\n")
	if c, err := vpn.DoorCompose(moved); err != nil || !strings.Contains(c, "VAULT_UPSTREAM: 127.0.0.1:9443") || vpn.Port(moved, layout.Vaultwarden) != 9443 {
		t.Errorf("the front door must follow the app's port in caddy/.env: %v\n%s", err, c)
	}

	itest.NeedDocker(t)
	itest.Pull(t, image)
	dir := t.TempDir()
	itest.WriteFile(t, dir, "Caddyfile", caddyfile)
	itest.WriteFile(t, dir, "docker-compose.yml", compose)
	itest.WriteFile(t, dir, ".env", "VPN_ADDR=100.92.0.40\nAPP_DOMAIN=home.example.test\nVPN_RANGE=100.64.0.0/10\n"+
		"CF_API_TOKEN=abcdefghijklmnopqrstuvwxyz0123456789ABCD\n")
	dk := docker.New(dir)
	cfg, err := dk.Combined(dir, "compose", "config", "--format", "json")
	if err != nil {
		t.Fatalf("Compose can't read the front door's bundle: %v\n%s", err, cfg)
	}
	if !strings.Contains(cfg, `"network_mode": "host"`) || strings.Contains(cfg, `"host_ip"`) || !strings.Contains(cfg, `"VPN_ADDR": "100.92.0.40"`) {
		t.Errorf("the front door must be on the machine's own network, with its NetBird address to bind:\n%s", cfg)
	}
	if out, err := dk.Combined(dir, "compose", "run", "--rm", "--no-deps", "-T", layout.FrontDoor,
		"caddy", "validate", "--config", "/etc/caddy/Caddyfile", "--adapter", "caddyfile"); err != nil {
		t.Fatalf("Caddy can't load the front door's Caddyfile: %v\n%s", err, out)
	}
}
