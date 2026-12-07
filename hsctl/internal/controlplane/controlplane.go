// Package controlplane prepares the NetBird control-plane bundle (controlplane/): the server's
// config.yaml and the bundle's .env with its secrets, rendered from the install's choices, and the
// first-run bootstrap that makes the owner and hands hsctl an admin token. The same bundle and
// files run on the homeserver (`local` mode) and on a VPS, where hsctl copies them over SSH.
package controlplane

import (
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/Rishikesh01/homeserver/hsctl/internal/config"
	"github.com/Rishikesh01/homeserver/hsctl/internal/envfile"
	"github.com/Rishikesh01/homeserver/hsctl/internal/fsutil"
)

// Folder is the bundle's folder in the repo.
const Folder = "controlplane"

// AdminPort is nb-proxy's admin listener: the dashboard and REST API, for NetBird addresses only.
const AdminPort = 8450

// Options are one control plane's settings.
type Options struct {
	// Domain is the public name devices connect to, e.g. netbird.example.com.
	Domain string
	// AdminURL is the VPN-only origin of the admin dashboard and API, e.g.
	// https://netbird-admin.home.example.com.
	AdminURL string
	// Email is the ACME contact for the public certificate.
	Email string
	// HTTPSPort is where the public listener is published: 443 on a VPS; on the homeserver, the
	// port the router forwards 443 to.
	HTTPSPort int
	// HTTPSBind are the addresses the public listener is published on; none means every address
	// the machine has. Named on a VPS while an app runs there too: the app's front door takes 443
	// on the VPS's NetBird address, so this listener keeps to the addresses the internet arrives at.
	HTTPSBind []string
	// AdminBind is the address the admin listener is published on: all interfaces on a VPS (its
	// firewall keeps the port closed), the Docker bridge gateway on the homeserver.
	AdminBind string
	// AdminFrom are the ranges the admin listener answers: the NetBird range, plus on the
	// homeserver the Docker network its Caddy connects from.
	AdminFrom []string
}

// Validate checks the options before anything is written.
func (o Options) Validate() error {
	if err := config.ValidDomain(o.Domain); err != nil {
		return fmt.Errorf("the control plane's name: %w", err)
	}
	u, err := url.Parse(o.AdminURL)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.Path != "" {
		return fmt.Errorf("the admin URL must be an https:// origin, got %q", o.AdminURL)
	}
	if strings.EqualFold(u.Hostname(), o.Domain) {
		return fmt.Errorf("the admin dashboard needs its own VPN-only name, not the public %s", o.Domain)
	}
	if o.HTTPSPort < 1 || o.HTTPSPort > 65535 {
		return fmt.Errorf("the public port must be 1-65535, got %d", o.HTTPSPort)
	}
	for _, a := range o.HTTPSBind {
		if ip := net.ParseIP(a); ip == nil || ip.To4() == nil {
			return fmt.Errorf("the public listener is published on IPv4 addresses, not %q", a)
		}
	}
	if o.AdminBind == "" {
		return fmt.Errorf("the admin listener needs an address to be published on")
	}
	if len(o.AdminFrom) == 0 {
		return fmt.Errorf("the admin listener needs the ranges it answers")
	}
	for _, c := range o.AdminFrom {
		if err := config.ValidCIDR(c); err != nil {
			return fmt.Errorf("admin range %q: %w", c, err)
		}
	}
	return nil
}

// Config renders the combined server's config.yaml. It holds no secrets (those are in .env).
func Config(o Options) string {
	return fmt.Sprintf(`# NetBird's server, written by hsctl from the install's settings: change those (hsctl
# controlplane setup rewrites this file), not this. The secrets are in .env.
server:
  listenAddress: ":80"
  exposedAddress: "https://%[1]s:443"
  stunPorts:
    - 3478
  metricsPort: 9090
  healthcheckAddress: ":9000"
  logLevel: "info"
  logFile: "console"
  dataDir: "/var/lib/netbird"
  # No usage reports to NetBird, and no geolocation database: it only serves location-based
  # access checks, which this setup doesn't use.
  disableAnonymousMetrics: true
  disableGeoliteUpdate: true
  auth:
    issuer: "https://%[1]s/oauth2"
    signKeyRefreshEnabled: true
    # The dashboard lives at the VPN-only admin name; login stays on the public one.
    dashboardRedirectURIs:
      - "%[2]s/nb-auth"
      - "%[2]s/nb-silent-auth"
    cliRedirectURIs:
      - "http://localhost:53000/"
  # Only nb-proxy can reach the server (its own network; nothing published but STUN), so the
  # device addresses it passes on are believed.
  reverseProxy:
    trustedHTTPProxies:
      - "10.0.0.0/8"
      - "172.16.0.0/12"
      - "192.168.0.0/16"
  store:
    engine: "sqlite"
`, o.Domain, o.AdminURL)
}

// The secrets in .env.
const (
	keyAuthSecret = "NB_AUTH_SECRET"          // signs relay credentials
	keyStoreKey   = "NB_STORE_ENCRYPTION_KEY" // encrypts the database: never rotated
	keyCookieKey  = "NB_IDP_SESSION_COOKIE_ENCRYPTION_KEY"
	// KeySetupToken switches on the setup call's admin token. On only during the bootstrap.
	KeySetupToken = "NB_SETUP_PAT_ENABLED"
)

// Write renders config.yaml and .env into dir. Secrets already in .env are kept, above all the
// database's encryption key (a new one would make the stored data unreadable); missing ones are
// generated. Other keys in .env (an applied image update, say) are left alone.
func Write(dir string, o Options) error {
	if err := o.Validate(); err != nil {
		return err
	}
	if err := fsutil.WritePrivate(filepath.Join(dir, "config.yaml"), Config(o)); err != nil {
		return err
	}
	env := filepath.Join(dir, ".env")
	kv, _ := envfile.Read(env)
	set := [][2]string{
		{"NB_DOMAIN", o.Domain},
		{"NB_ADMIN_URL", o.AdminURL},
		{"ACME_EMAIL", o.Email},
		{"NB_HTTPS_PORT", strconv.Itoa(o.HTTPSPort)},
		{keyHTTPSBind, o.bind()},
		{"NB_ADMIN_BIND", o.AdminBind},
		{"ADMIN_FROM", strings.Join(o.AdminFrom, " ")},
	}
	for _, s := range [][2]string{
		// The relay's secret is used unpadded, the keys as standard base64 of 32 bytes.
		{keyAuthSecret, strings.TrimRight(randomBase64(), "=")},
		{keyStoreKey, randomBase64()},
		{keyCookieKey, randomBase64()},
	} {
		if kv[s[0]] == "" {
			set = append(set, s)
		}
	}
	if _, ok := kv[KeySetupToken]; !ok {
		set = append(set, [2]string{KeySetupToken, "false"})
	}
	for _, s := range set {
		if err := envfile.Upsert(env, s[0], s[1]); err != nil {
			return err
		}
	}
	return writeBindOverlay(dir, o)
}

// The public listener's address in .env, and the overlay that carries any further ones.
const (
	keyHTTPSBind = "NB_HTTPS_BIND"
	// BindOverlay is the compose file hsctl writes beside the bundle's own when the public
	// listener is published on more than one named address: a compose port takes one address, so
	// the first is NB_HTTPS_BIND and the rest are further ports here. .env's COMPOSE_FILE names it.
	BindOverlay      = "docker-compose.bind.yml"
	bindComposeFiles = "docker-compose.yml:" + BindOverlay
)

// bind is the first address the public listener is published on: every address when none is named.
func (o Options) bind() string {
	if len(o.HTTPSBind) == 0 {
		return "0.0.0.0"
	}
	return o.HTTPSBind[0]
}

// writeBindOverlay writes (or removes) the overlay for the public listener's further addresses,
// and has .env's COMPOSE_FILE name it (or not).
func writeBindOverlay(dir string, o Options) error {
	env, overlay := filepath.Join(dir, ".env"), filepath.Join(dir, BindOverlay)
	if len(o.HTTPSBind) < 2 {
		if kv, _ := envfile.Read(env); kv["COMPOSE_FILE"] == bindComposeFiles {
			if _, err := envfile.RemoveKeys(env, "COMPOSE_FILE"); err != nil {
				return err
			}
		}
		if err := os.Remove(overlay); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	}
	var b strings.Builder
	b.WriteString("# Written by hsctl: the public listener's further addresses (see docker-compose.yml).\n")
	b.WriteString("services:\n  nb-proxy:\n    ports:\n")
	for _, a := range o.HTTPSBind[1:] {
		fmt.Fprintf(&b, "      - \"%s:%d:443\"\n", a, o.HTTPSPort)
	}
	if err := fsutil.WritePrivate(overlay, b.String()); err != nil {
		return err
	}
	return envfile.Upsert(env, "COMPOSE_FILE", bindComposeFiles)
}

// SetSetupToken switches the setup call's admin token on or off in dir's .env. The server reads
// it at start, so it takes effect at the next `compose up`.
func SetSetupToken(dir string, on bool) error {
	return envfile.Upsert(filepath.Join(dir, ".env"), KeySetupToken, strconv.FormatBool(on))
}

func randomBase64() string {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		panic(err) // crypto/rand failing is fatal and unrecoverable
	}
	return base64.StdEncoding.EncodeToString(b)
}
