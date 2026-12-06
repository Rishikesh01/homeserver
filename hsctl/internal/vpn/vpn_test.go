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
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"os"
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
