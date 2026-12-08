// Package vpn is VPN mode: every app also gets its own name under the app domain, reachable over
// NetBird only, with a publicly trusted certificate (caddy/vpn.caddy). It switches the mode on and
// off without ever leaving LAN access broken, and checks what the mode promises: every name carries
// a certificate a device trusts out of the box, and none of them is in public DNS.
package vpn

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"sync"
	"text/tabwriter"
	"time"

	"github.com/Rishikesh01/homeserver/hsctl/internal/config"
	"github.com/Rishikesh01/homeserver/hsctl/internal/envfile"
	"github.com/Rishikesh01/homeserver/hsctl/internal/fsutil"
	"github.com/Rishikesh01/homeserver/hsctl/internal/layout"
	"github.com/Rishikesh01/homeserver/hsctl/internal/paths"
)

// Store loads and saves the settings.
type Store interface {
	Load() config.Settings
	Normalize(*config.Settings)
	Save(config.Settings) error
}

// Provisioner applies settings to the .env files and to a running Nextcloud.
type Provisioner interface {
	Apply(config.Settings) ([]string, error)
	TrustNextcloudIP(host string)
}

// Docker runs compose in a service folder.
type Docker interface {
	Require() error
	Run(dir string, args ...string) error
	Combined(dir string, args ...string) (string, error)
	ComposeUpArgs(extra ...string) []string
	ComposePullArgs() []string
	ContainerState(name string) string
}

// Service is VPN mode for one repo.
type Service struct {
	Repo      paths.Repo
	Store     Store
	Provision Provisioner
	Docker    Docker

	// HTTPSAddr is where Caddy's port 443 answers on this machine; the certificate check connects
	// there, naming each app, so it needs no DNS.
	HTTPSAddr string
	// Resolvers are the public DNS servers asked whether an app name leaks.
	Resolvers []string
	// Roots are the CAs a certificate must chain to: nil means the system's — exactly what a phone
	// or browser trusts, and never Caddy's own local CA.
	Roots *x509.CertPool
	// Away lists the apps that run on another server (app -> its name); nil for none.
	Away func() map[string]string

	Out, Err io.Writer
}

// New returns VPN mode for repo.
func New(repo paths.Repo, store Store, prov Provisioner, dk Docker) *Service {
	return &Service{Repo: repo, Store: store, Provision: prov, Docker: dk,
		HTTPSAddr: "127.0.0.1:443", Resolvers: []string{"1.1.1.1:53", "8.8.8.8:53"},
		Out: os.Stdout, Err: os.Stderr}
}

// Hosts are the names VPN mode serves under c's app domain: the dashboard's, then each app's, and
// the NetBird admin dashboard's when the control plane is self-hosted.
func Hosts(c config.Settings) []string {
	var out []string
	for _, h := range c.VPNHosts() {
		out = append(out, h+"."+c.AppDomain)
	}
	return out
}

// EnableOptions are `hsctl vpn enable`'s flags; empty ones keep what's saved.
type EnableOptions struct {
	AppDomain string
	VPNRange  string
	Token     string // the DNS provider's API token
}

// tokenKey is where the DNS provider's token lives: caddy/.env, the only place that needs it.
const tokenKey = "CF_API_TOKEN"

// Enable switches VPN mode on, or re-applies it with new values. Before Caddy restarts, its new
// image is downloaded and checked against the new config: Caddy refuses a config it can't load as
// a whole, so a broken VPN site would otherwise take every LAN site down with it. If anything
// fails before the restart, the files are put back as they were and LAN mode carries on untouched.
func (s *Service) Enable(o EnableOptions) error {
	if err := s.Docker.Require(); err != nil {
		return err
	}
	caddyEnv := s.Repo.Path(layout.Proxy, ".env")
	if !fsutil.Exists(caddyEnv) {
		return errors.New("the stack isn't set up yet — run the setup first (dashboard, or hsctl setup), then switch VPN mode on")
	}
	c := s.Store.Load()
	c.VPN = true
	if o.AppDomain != "" {
		c.AppDomain = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(o.AppDomain), "."))
	}
	if o.VPNRange != "" {
		c.VPNRange = strings.TrimSpace(o.VPNRange)
	}
	s.Store.Normalize(&c)
	if err := config.Validate(c); err != nil {
		return err
	}
	token := strings.TrimSpace(o.Token)
	if token == "" {
		kv, _ := envfile.Read(caddyEnv)
		token = kv[tokenKey]
	}
	if token == "" {
		return errors.New("VPN mode needs a Cloudflare API token with Zone → Zone → Read and " +
			"Zone → DNS → Edit on " + c.AppDomain + "'s zone, for its certificate — give it with --token-file")
	}
	if err := config.ValidDNSToken(c.DNSProvider, token); err != nil {
		return err
	}

	saved, err := s.snapshot()
	if err != nil {
		return err
	}
	undo := func(why error) error {
		if err := s.restore(saved); err != nil {
			return fmt.Errorf("%w — and putting the old settings back failed too: %v", why, err)
		}
		return fmt.Errorf("%w\nnothing was changed: LAN access is as it was", why)
	}
	if err := envfile.Set(caddyEnv, tokenKey, token); err != nil {
		return undo(err)
	}
	if err := s.Store.Save(c); err != nil {
		return undo(err)
	}
	changed, err := s.Provision.Apply(c)
	if err != nil {
		return undo(err)
	}
	caddy := s.Repo.Path(layout.Proxy)
	fmt.Fprintln(s.Out, "Downloading VPN mode's Caddy (stock Caddy plus the Cloudflare DNS module)…")
	// Only when missing: pins are exact tags, so one already here is the right image (and switching
	// back on then works offline).
	if out, err := s.Docker.Combined(caddy, append(s.Docker.ComposePullArgs(), "--policy", "missing")...); err != nil {
		return undo(fmt.Errorf("couldn't download it: %s", lastLines(out, 3)))
	}
	fmt.Fprintln(s.Out, "Checking the new configuration before Caddy restarts…")
	if out, err := s.Docker.Combined(caddy, "compose", "run", "--rm", "--no-deps", "-T", layout.Proxy,
		"caddy", "validate", "--config", "/etc/caddy/Caddyfile", "--adapter", "caddyfile"); err != nil {
		return undo(fmt.Errorf("Caddy can't load the VPN configuration: %s", lastLines(out, 3)))
	}
	for _, l := range changed {
		fmt.Fprintln(s.Out, "  "+l)
	}
	fmt.Fprintln(s.Out, "Restarting Caddy with the VPN sites…")
	if err := s.Docker.Run(caddy, s.Docker.ComposeUpArgs()...); err != nil {
		// The config checked out, so this is Docker failing: go back to LAN mode and bring that up.
		rerr := s.restore(saved)
		_ = s.Docker.Run(caddy, s.Docker.ComposeUpArgs()...)
		if rerr != nil {
			return fmt.Errorf("Caddy didn't restart (%v), and putting LAN mode back failed: %v", err, rerr)
		}
		return fmt.Errorf("Caddy didn't restart (%v) — went back to LAN mode", err)
	}
	s.follow(c)

	fmt.Fprintf(s.Out, "\nVPN mode is on. Over NetBird, the apps are at:\n")
	for _, h := range Hosts(c) {
		fmt.Fprintf(s.Out, "  https://%s\n", h)
	}
	fmt.Fprintln(s.Out, "\nThese names resolve only on NetBird peers: they belong in your NetBird network's DNS zone")
	fmt.Fprintf(s.Out, "%s (never public DNS), pointing at this server's NetBird address.\n", c.AppDomain)
	fmt.Fprintln(s.Out, "The first certificate takes a minute or two; `hsctl vpn status` checks it. LAN access is unchanged.")
	return nil
}

// Disable switches VPN mode off: Caddy goes back to the stock image and the LAN sites alone, and
// Vaultwarden to its LAN address. The domain, range and token are kept for switching back on.
func (s *Service) Disable() error {
	if err := s.Docker.Require(); err != nil {
		return err
	}
	c := s.Store.Load()
	if !c.VPN {
		fmt.Fprintln(s.Out, "VPN mode is already off.")
		return nil
	}
	c.VPN = false
	if err := s.Store.Save(c); err != nil {
		return err
	}
	changed, err := s.Provision.Apply(c)
	if err != nil {
		return err
	}
	for _, l := range changed {
		fmt.Fprintln(s.Out, "  "+l)
	}
	fmt.Fprintln(s.Out, "Restarting Caddy without the VPN sites…")
	if err := s.Docker.Run(s.Repo.Path(layout.Proxy), s.Docker.ComposeUpArgs()...); err != nil {
		return fmt.Errorf("Caddy didn't restart: %w — run: hsctl up", err)
	}
	s.follow(c)
	fmt.Fprintln(s.Out, "\nVPN mode is off; the apps are on the LAN as before. `hsctl vpn enable` switches it back on.")
	return nil
}

// follow brings the apps whose settings moved in step: Vaultwarden reads VW_DOMAIN only when its
// container is created, and a running Nextcloud keeps its own list of trusted names.
func (s *Service) follow(c config.Settings) {
	if !c.IsDisabled(layout.Vaultwarden) && s.Docker.ContainerState(layout.Vaultwarden) == "running" {
		fmt.Fprintln(s.Out, "Recreating Vaultwarden at its new address…")
		if err := s.Docker.Run(s.Repo.Path(layout.Vaultwarden), s.Docker.ComposeUpArgs()...); err != nil {
			fmt.Fprintf(s.Err, "  couldn't recreate Vaultwarden (%v) — run: hsctl up\n", err)
		}
	}
	// (A Nextcloud on another server isn't here to be told: its move saw to its names.)
	away := s.Away != nil && s.Away()[layout.NextcloudFolder] != ""
	if c.VPN && !c.IsDisabled(layout.NextcloudFolder) && !away {
		s.Provision.TrustNextcloudIP("cloud." + c.AppDomain)
	}
}

// snapshot is the content of every file Enable may change, to put back if it can't finish.
func (s *Service) snapshot() (map[string]*string, error) {
	files := map[string]*string{}
	for _, rel := range []string{paths.SetupConf, "caddy/.env", "vaultwarden/.env", "nextcloud/.env"} {
		b, err := os.ReadFile(s.Repo.Path(rel))
		switch {
		case os.IsNotExist(err):
			files[rel] = nil
		case err != nil:
			return nil, err
		default:
			content := string(b)
			files[rel] = &content
		}
	}
	return files, nil
}

func (s *Service) restore(files map[string]*string) error {
	var errs []error
	for rel, content := range files {
		path := s.Repo.Path(rel)
		if content == nil {
			if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
				errs = append(errs, err)
			}
			continue
		}
		if err := fsutil.WritePrivate(path, *content); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// lastLines is the tail of a command's output — where compose and Caddy put the error.
func lastLines(out string, n int) string {
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}

// Check is what Status found for one name.
type Check struct {
	Host string
	// CertErr is why the certificate a device would get for Host isn't good: none yet, not from a
	// public CA, wrong name, expired. nil when it is, with DaysLeft until it expires.
	CertErr  error
	DaysLeft int
	// Leaks are the addresses public DNS gives for Host — there should be none. DNSErr is set when
	// no public resolver could be asked, so the answer is unknown.
	Leaks  []string
	DNSErr error
}

// OK reports whether the name keeps both promises (an unknown DNS answer doesn't count against it).
func (c Check) OK() bool { return c.CertErr == nil && len(c.Leaks) == 0 }

// Check examines every VPN name concurrently: its certificate, and whether public DNS knows it.
func (s *Service) Check(c config.Settings) []Check {
	hosts := Hosts(c)
	checks := make([]Check, len(hosts))
	var wg sync.WaitGroup
	for i, h := range hosts {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ch := Check{Host: h}
			ch.DaysLeft, ch.CertErr = CheckCert(s.HTTPSAddr, h, s.Roots, time.Now())
			ch.Leaks, ch.DNSErr = s.publicAddrs(h)
			checks[i] = ch
		}()
	}
	wg.Wait()
	return checks
}

// CheckCert connects to addr asking for host, and verifies the certificate it gets as a device
// would: it must chain to roots (nil = the system's public CAs), name host, and be in date. It
// returns the whole days left before it expires.
func CheckCert(addr, host string, roots *x509.CertPool, now time.Time) (int, error) {
	d := &net.Dialer{Timeout: 5 * time.Second}
	raw, err := d.Dial("tcp", addr)
	if err != nil {
		return 0, fmt.Errorf("no certificate yet (%v) — Caddy may still be getting it; see: docker logs caddy", err)
	}
	return CheckCertOn(raw, host, roots, now)
}

// CheckCertOn is CheckCert over a connection that is already open — to a port of another machine,
// reached through it (remote.Host's Dial). It closes the connection.
func CheckCertOn(raw net.Conn, host string, roots *x509.CertPool, now time.Time) (int, error) {
	defer raw.Close()
	_ = raw.SetDeadline(time.Now().Add(10 * time.Second))
	// Verified by hand below, so the handshake itself accepts anything: a bad certificate should be
	// reported as such, not as a failed connection.
	conn := tls.Client(raw, &tls.Config{ServerName: host, InsecureSkipVerify: true}) //nolint:gosec
	if err := conn.Handshake(); err != nil {
		return 0, fmt.Errorf("no certificate yet (%v) — Caddy may still be getting it; see: docker logs caddy", err)
	}
	certs := conn.ConnectionState().PeerCertificates
	if len(certs) == 0 {
		return 0, errors.New("no certificate offered")
	}
	inter := x509.NewCertPool()
	for _, c := range certs[1:] {
		inter.AddCert(c)
	}
	leaf := certs[0]
	if _, err := leaf.Verify(x509.VerifyOptions{DNSName: host, Roots: roots, Intermediates: inter, CurrentTime: now}); err != nil {
		var unknown x509.UnknownAuthorityError
		if errors.As(err, &unknown) {
			return 0, fmt.Errorf("not from a public CA (issued by %q) — devices won't trust it", leaf.Issuer.CommonName)
		}
		return 0, err
	}
	return int(leaf.NotAfter.Sub(now).Hours() / 24), nil
}

// publicAddrs asks each public resolver for host's addresses, returning any it gets. The name is
// asked fully qualified, so no search domain is tried after it.
func (s *Service) publicAddrs(host string) ([]string, error) {
	var leaks []string
	var errs []error
	asked := 0
	for _, server := range s.Resolvers {
		addrs, err := PublicLookup(server, host)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", server, err))
			continue
		}
		asked++
		for _, a := range addrs {
			leaks = append(leaks, a+" (from "+server+")")
		}
	}
	if asked == 0 {
		return nil, errors.Join(errs...)
	}
	return leaks, nil
}

// PublicLookup asks the DNS server at server (host:port) for host's addresses, bypassing this box's
// own resolver; a name it doesn't know yields none, not an error.
func PublicLookup(server, host string) ([]string, error) {
	r := &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "udp", server)
	}}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	addrs, err := r.LookupHost(ctx, host+".")
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) && dnsErr.IsNotFound {
		return nil, nil
	}
	return addrs, err
}

// Status prints VPN mode's state and checks every name, failing when a name breaks a promise.
func (s *Service) Status() error {
	c := s.Store.Load()
	if !c.VPN {
		fmt.Fprintln(s.Out, "VPN mode is off: the apps are on the LAN only. Switch it on with: hsctl vpn enable")
		return nil
	}
	fmt.Fprintf(s.Out, "VPN mode is on: the apps are also at <app>.%s, over NetBird only (%s).\n\n", c.AppDomain, c.VPNRange)
	checks := s.Check(c)
	tw := tabwriter.NewWriter(s.Out, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "NAME\tCERTIFICATE\tPUBLIC DNS")
	bad := 0
	for _, ch := range checks {
		cert := fmt.Sprintf("ok, public CA, %d days left", ch.DaysLeft)
		if ch.CertErr != nil {
			cert = "PROBLEM: " + ch.CertErr.Error()
		} else if ch.DaysLeft < 14 {
			cert = fmt.Sprintf("EXPIRES in %d days — Caddy renews 30 days ahead, so renewal is failing: docker logs caddy", ch.DaysLeft)
		}
		dns := "not in public DNS (as it should be)"
		switch {
		case len(ch.Leaks) > 0:
			dns = "LEAKS: " + strings.Join(ch.Leaks, ", ")
		case ch.DNSErr != nil:
			dns = "couldn't check: " + ch.DNSErr.Error()
		}
		if !ch.OK() || (ch.CertErr == nil && ch.DaysLeft < 14) {
			bad++
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\n", ch.Host, cert, dns)
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	if bad > 0 {
		for _, ch := range checks {
			if len(ch.Leaks) > 0 {
				fmt.Fprintf(s.Out, "\nA name that resolves publicly gives away what runs here. Remove its record from public DNS —\n"+
					"often a wildcard (*.%s) in the parent zone is what answers.\n", parent(c.AppDomain))
				break
			}
		}
		return fmt.Errorf("%d of %d names need attention", bad, len(checks))
	}
	return nil
}

// parent is domain without its first label: home.example.com -> example.com.
func parent(domain string) string {
	if _, rest, ok := strings.Cut(domain, "."); ok {
		return rest
	}
	return domain
}
