package config

import (
	"fmt"
	"net"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	_ "time/tzdata" // validate timezone names even on a box without system zoneinfo

	"github.com/Rishikesh01/homeserver/hsctl/internal/layout"
)

// ValidIPv4 checks s is a dotted IPv4 address (the certificates and binds are IPv4-only).
func ValidIPv4(s string) error {
	if ip := net.ParseIP(s); ip == nil || ip.To4() == nil {
		return fmt.Errorf("%q isn't an IPv4 address (like 192.168.1.10)", s)
	}
	return nil
}

// ValidTZ checks s is an IANA timezone name.
func ValidTZ(s string) error {
	if _, err := time.LoadLocation(s); err != nil || s == "" || s == "Local" {
		return fmt.Errorf("%q isn't a timezone name (like Europe/Brussels or Asia/Kolkata)", s)
	}
	return nil
}

// ValidPort checks s is a TCP port number.
func ValidPort(s string) error {
	if n, err := strconv.Atoi(s); err != nil || n < 1 || n > 65535 {
		return fmt.Errorf("%q isn't a port number (1-65535)", s)
	}
	return nil
}

// ValidDomain checks s is a DNS name the app names can live under: lowercase labels of letters,
// digits and inner hyphens, at least two of them, not ending in a number.
func ValidDomain(s string) error {
	bad := fmt.Errorf("%q isn't a domain name (like home.example.com)", s)
	labels := strings.Split(s, ".")
	if len(s) > 240 || len(labels) < 2 { // leaves room for the app names under it
		return bad
	}
	for _, l := range labels {
		if !dnsLabel.MatchString(l) {
			return bad
		}
	}
	if _, err := strconv.Atoi(labels[len(labels)-1]); err == nil {
		return bad // an IP address, not a name
	}
	return nil
}

var dnsLabel = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// ValidCIDR checks s is an IPv4 network like 100.64.0.0/10.
func ValidCIDR(s string) error {
	if ip, _, err := net.ParseCIDR(s); err != nil || ip.To4() == nil {
		return fmt.Errorf("%q isn't an IPv4 network (like 100.64.0.0/10)", s)
	}
	return nil
}

// ValidDNSToken checks token has the shape provider's Caddy module accepts. The module checks it
// when Caddy loads its config, and refuses the WHOLE config over a malformed one — LAN sites
// included — so it's checked here first, before Caddy ever sees it. These are caddy-dns/cloudflare's
// own patterns (v0.2.4): classic tokens, and the newer user (cfut_) and account (cfat_) ones.
func ValidDNSToken(provider, token string) error {
	switch provider {
	case "cloudflare":
		if cloudflareToken.MatchString(token) || cloudflareTokenNew.MatchString(token) {
			return nil
		}
		return fmt.Errorf("that doesn't look like a Cloudflare API token (paste the token itself — " +
			"no quotes or braces; Cloudflare shows it once, when you create it)")
	}
	return fmt.Errorf("unknown DNS provider %q — one of: %s", provider, strings.Join(DNSProviders, ", "))
}

var (
	cloudflareToken    = regexp.MustCompile(`^[A-Za-z0-9_-]{35,50}$`)
	cloudflareTokenNew = regexp.MustCompile(`^cf(ut|at)_[A-Za-z0-9_-]{32,256}$`)
)

// Validate checks every setting before anything is written. A non-interactive run with a bad
// flag fails here; the prompts re-ask instead.
func Validate(c Settings) error {
	var errs []string
	add := func(err error) {
		if err != nil {
			errs = append(errs, err.Error())
		}
	}
	add(ValidIPv4(c.ServerIP))
	add(ValidTZ(c.TZ))
	add(ValidPort(strconv.Itoa(c.UIPort)))
	if c.PiholeDNSBind != "" && c.PiholeDNSBind != c.ServerIP { // same value: already reported
		add(ValidIPv4(c.PiholeDNSBind))
	}
	for _, d := range c.DisabledApps {
		if !layout.IsApp(d) {
			errs = append(errs, fmt.Sprintf("unknown app %q in DISABLED_APPS — one of: %s", d, strings.Join(layout.Apps(), ", ")))
		}
	}
	// The VPN settings only matter while VPN mode is on; they're kept (not checked) while it's off,
	// so switching it back on needs nothing re-entered.
	if c.VPN {
		add(ValidDomain(c.AppDomain))
		if !slices.Contains(DNSProviders, c.DNSProvider) {
			errs = append(errs, fmt.Sprintf("unknown DNS provider %q in DNS_PROVIDER — one of: %s", c.DNSProvider, strings.Join(DNSProviders, ", ")))
		}
		add(ValidCIDR(c.VPNRange))
	}
	if len(errs) > 0 {
		return fmt.Errorf("invalid settings, nothing was written:\n  %s", strings.Join(errs, "\n  "))
	}
	return nil
}

// LocalIPv4 reports whether ip is assigned to one of this machine's interfaces.
func LocalIPv4(ip string) bool {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return true // can't tell — don't warn
	}
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && n.IP.String() == ip {
			return true
		}
	}
	return false
}
