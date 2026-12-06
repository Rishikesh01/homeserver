//go:build integration

package config_test

import (
	"fmt"
	"net"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Rishikesh01/homeserver/hsctl/internal/config"
	"github.com/Rishikesh01/homeserver/hsctl/internal/envfile"
	"github.com/Rishikesh01/homeserver/hsctl/internal/itest"
)

// listen holds a real TCP port open for the rest of the test.
func listen(t *testing.T, port int) {
	t.Helper()
	ln, err := net.Listen("tcp", fmt.Sprintf(":%d", port))
	if err != nil {
		t.Skipf("can't listen on :%d here: %v", port, err)
	}
	t.Cleanup(func() { ln.Close() })
}

// TestLocalHost asks the machine itself: the default route's source address, a real timezone, and
// whether something listens on a port.
func TestLocalHost(t *testing.T) {
	h := config.LocalHost{}
	listen(t, 18765)
	cases := []struct {
		name string
		got  any
		want any
	}{
		{"IP is one of this machine's", config.LocalIPv4(h.IP()), true},
		{"IP is IPv4", config.ValidIPv4(h.IP()) == nil, true},
		{"timezone is real", config.ValidTZ(h.Timezone()) == nil, true},
		{"a listening port is busy", h.PortBusy(18765), true},
		{"a free port isn't", h.PortBusy(18766), false},
	}
	for _, tc := range cases {
		if tc.got != tc.want {
			t.Errorf("%s: got %v, want %v (IP %q, TZ %q)", tc.name, tc.got, tc.want, h.IP(), h.Timezone())
		}
	}
}

// TestStore: the defaults come from the host — the first free dashboard port, Pi-hole beside a
// resolver already on :53 — and what Save writes, Load reads back.
func TestStore(t *testing.T) {
	h := config.LocalHost{}
	cases := []struct {
		name string
		busy []int
		edit func(*config.Settings)
		want func(config.Settings) bool
	}{
		{"defaults", nil, nil, func(c config.Settings) bool {
			return c.ServerIP == h.IP() && c.UIPort == 8088 && c.TZ == h.Timezone() && c.PiholeDNSBind == "0.0.0.0" && c.VWSignupsAllowed &&
				!c.VPN && c.AppDomain == "" && c.DNSProvider == "cloudflare" && c.VPNRange == "100.64.0.0/10"
		}},
		{"busy ports skipped", []int{8088, 8089}, nil, func(c config.Settings) bool { return c.UIPort == 8090 }},
		{"resolver on :53 binds Pi-hole to the IP", []int{53}, nil, func(c config.Settings) bool { return c.PiholeDNSBind == h.IP() }},
		{"every field survives", nil, func(c *config.Settings) {
			*c = config.Settings{ServerIP: "10.0.0.9", TZ: "Asia/Kolkata", ACMEEmail: "me@example.com", UIPort: 9000,
				PiholeDNSBind: "10.0.0.9", VWSignupsAllowed: false, DisabledApps: []string{"stirling", "it-tools"},
				VPN: true, AppDomain: "home.example.com", DNSProvider: "cloudflare", VPNRange: "100.70.0.0/16",
				ControlPlane: "vps", NetBirdDomain: "netbird.example.com", DNSZone: "example.com", VPSProvider: "aws",
				VPSRegion: "eu-central-1", VPSPlan: "medium_3_0", NetBirdURL: "https://nb.example.net"}
		}, func(c config.Settings) bool {
			return c.ControlPlane == "vps" && c.NetBirdDomain == "netbird.example.com" && c.DNSZone == "example.com" &&
				c.VPSRegion == "eu-central-1" && c.VPSPlan == "medium_3_0" && c.NetBirdURL == "https://nb.example.net" &&
				c.SelfHosted() && c.ManagementURL() == "https://netbird.example.com" && c.ServerIP == "10.0.0.9" && c.TZ == "Asia/Kolkata" && c.ACMEEmail == "me@example.com" && c.UIPort == 9000 &&
				c.PiholeDNSBind == "10.0.0.9" && !c.VWSignupsAllowed && slices.Equal(c.DisabledApps, []string{"stirling", "it-tools"}) &&
				c.VPN && c.AppDomain == "home.example.com" && c.DNSProvider == "cloudflare" && c.VPNRange == "100.70.0.0/16"
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for _, p := range tc.busy {
				listen(t, p)
			}
			s := config.NewStore(itest.Repo(t), h)
			c := s.Loaded()
			if tc.edit != nil {
				tc.edit(&c)
			}
			if err := s.Save(c); err != nil {
				t.Fatal(err)
			}
			// A fresh store, as the next command would have.
			if got := config.NewStore(s.Repo, h).Loaded(); !tc.want(got) {
				t.Errorf("loaded %+v", got)
			}
		})
	}
}

// TestOverlays: settings follow the deployed .env files (so they match a running stack) — VPN mode
// is on exactly when Caddy's compose run includes its overlay — and a saved setup.conf, the admin's
// next values, wins over both.
func TestOverlays(t *testing.T) {
	deployed := map[string]string{
		"caddy/.env": "SERVER_IP=10.0.0.5\nACME_EMAIL=ops@example.com\nHOME_UPSTREAM=host.docker.internal:8099\n" +
			"COMPOSE_FILE=docker-compose.yml:docker-compose.vpn.yml\nAPP_DOMAIN=home.example.com\nVPN_RANGE=100.70.0.0/16\n",
		"vaultwarden/.env": "VW_SIGNUPS_ALLOWED=false\n",
		"pihole/.env":      "TZ=Europe/Berlin\nPIHOLE_DNS_BIND=10.0.0.5\n",
	}
	cases := []struct {
		name      string
		setupConf string
		want      config.Settings
	}{
		{"from the deployed .env files", "", config.Settings{ServerIP: "10.0.0.5", TZ: "Europe/Berlin", ACMEEmail: "ops@example.com",
			UIPort: 8099, PiholeDNSBind: "10.0.0.5", VWSignupsAllowed: false,
			VPN: true, AppDomain: "home.example.com", DNSProvider: "cloudflare", VPNRange: "100.70.0.0/16",
			NetBirdURL: config.NetBirdCloudURL, VPSProvider: "aws"}},
		{"setup.conf wins", "SERVER_IP=10.0.0.9\nTZ_VAL=Asia/Kolkata\nUI_PORT=9000\nVW_SIGNUPS_ALLOWED=true\nPIHOLE_DNS_BIND=\nDISABLED_APPS=pihole, stirling\n" +
			"VPN=false\nAPP_DOMAIN=int.example.org\nCONTROL_PLANE=vps\nNETBIRD_DOMAIN=netbird.example.org\nVPS_REGION=eu-west-1\n",
			config.Settings{ServerIP: "10.0.0.9", TZ: "Asia/Kolkata", ACMEEmail: "ops@example.com", UIPort: 9000,
				PiholeDNSBind: "0.0.0.0", VWSignupsAllowed: true, DisabledApps: []string{"pihole", "stirling"},
				VPN: false, AppDomain: "int.example.org", DNSProvider: "cloudflare", VPNRange: "100.70.0.0/16",
				ControlPlane: "vps", NetBirdDomain: "netbird.example.org", DNSZone: "example.org",
				NetBirdURL: config.NetBirdCloudURL, VPSProvider: "aws", VPSRegion: "eu-west-1"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repo := itest.Repo(t)
			for f, c := range deployed {
				itest.WriteFile(t, repo.Root, f, c)
			}
			if tc.setupConf != "" {
				itest.WriteFile(t, repo.Root, "setup.conf", tc.setupConf)
			}
			got := config.NewStore(repo, config.LocalHost{}).Loaded()
			if fmt.Sprint(got) != fmt.Sprint(tc.want) {
				t.Errorf("loaded\n %+v\nwant\n %+v", got, tc.want)
			}
		})
	}
}

// TestSetupConfExample: the shipped example pre-seeds cleanly — every value is a plain value, never
// a comment glued onto it — and loads as valid settings.
func TestSetupConfExample(t *testing.T) {
	example := filepath.Join(itest.SourceRoot(t), "setup.conf.example")
	kv, err := envfile.Read(example)
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct{ key, want string }{
		{"VW_SIGNUPS_ALLOWED", "true"},
	}
	for _, tc := range cases {
		if kv[tc.key] != tc.want {
			t.Errorf("%s = %q, want %q", tc.key, kv[tc.key], tc.want)
		}
	}
	for k, v := range kv {
		if strings.ContainsAny(v, "# ") {
			t.Errorf("%s=%q carries a comment or space", k, v)
		}
	}
	repo := itest.Repo(t)
	itest.WriteFile(t, repo.Root, "setup.conf", itest.ReadFile(example))
	if err := config.Validate(config.NewStore(repo, config.LocalHost{}).Loaded()); err != nil {
		t.Errorf("the example doesn't load as valid settings: %v", err)
	}
}

// TestApps: switching apps keeps the list in start order and never touches the proxy; the start
// order skips switched-off apps but always ends with Caddy.
func TestApps(t *testing.T) {
	cases := []struct {
		name         string
		ops          [][2]any // dir, disabled
		wantDisabled []string
		wantEnabled  string
	}{
		{"none", nil, nil, "vaultwarden,nextcloud,pihole,stirling,it-tools,imagetools,caddy"},
		{"start order kept", [][2]any{{"it-tools", true}, {"vaultwarden", true}}, []string{"vaultwarden", "it-tools"},
			"nextcloud,pihole,stirling,imagetools,caddy"},
		{"toggle back", [][2]any{{"it-tools", true}, {"vaultwarden", true}, {"vaultwarden", false}}, []string{"it-tools"},
			"vaultwarden,nextcloud,pihole,stirling,imagetools,caddy"},
		{"proxy and junk ignored", [][2]any{{"caddy", true}, {"../etc", true}}, nil,
			"vaultwarden,nextcloud,pihole,stirling,it-tools,imagetools,caddy"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var c config.Settings
			for _, op := range tc.ops {
				c.SetDisabled(op[0].(string), op[1].(bool))
			}
			if !slices.Equal(c.DisabledApps, tc.wantDisabled) {
				t.Errorf("DisabledApps = %v, want %v", c.DisabledApps, tc.wantDisabled)
			}
			for _, d := range tc.wantDisabled {
				if !c.IsDisabled(d) {
					t.Errorf("IsDisabled(%s) = false", d)
				}
			}
			if got := strings.Join(c.Enabled(), ","); got != tc.wantEnabled {
				t.Errorf("Enabled = %s, want %s", got, tc.wantEnabled)
			}
		})
	}
}

// TestValidate refuses each kind of bad value before anything is written, naming every problem.
func TestValidate(t *testing.T) {
	good := config.Settings{ServerIP: "10.0.0.5", TZ: "Etc/UTC", UIPort: 8088, PiholeDNSBind: "0.0.0.0",
		DNSProvider: "cloudflare", VPNRange: "100.64.0.0/10"}
	cases := []struct {
		name string
		edit func(*config.Settings)
		want []string // "" = valid
	}{
		{"good", func(*config.Settings) {}, nil},
		{"bad ip", func(c *config.Settings) { c.ServerIP = "not-an-ip" }, []string{`"not-an-ip" isn't an IPv4 address`}},
		{"ipv6", func(c *config.Settings) { c.ServerIP = "fe80::1" }, []string{"isn't an IPv4 address"}},
		{"bad tz", func(c *config.Settings) { c.TZ = "Mars/Olympus" }, []string{"isn't a timezone name"}},
		{"Local isn't a zone", func(c *config.Settings) { c.TZ = "Local" }, []string{"isn't a timezone name"}},
		{"bad port", func(c *config.Settings) { c.UIPort = 70000 }, []string{"isn't a port number"}},
		{"bad bind", func(c *config.Settings) { c.PiholeDNSBind = "x" }, []string{`"x" isn't an IPv4 address`}},
		{"unknown app", func(c *config.Settings) { c.DisabledApps = []string{"nope"} }, []string{`unknown app "nope"`}},
		{"several at once", func(c *config.Settings) { c.ServerIP, c.TZ = "x", "y" }, []string{`"x" isn't`, `"y" isn't`}},
		{"vpn", func(c *config.Settings) { c.VPN, c.AppDomain = true, "home.example.com" }, nil},
		{"vpn without a domain", func(c *config.Settings) { c.VPN = true }, []string{`"" isn't a domain name`}},
		{"vpn domain with a scheme", func(c *config.Settings) { c.VPN, c.AppDomain = true, "https://home.example.com" }, []string{"isn't a domain name"}},
		{"vpn domain in capitals", func(c *config.Settings) { c.VPN, c.AppDomain = true, "Home.Example.com" }, []string{"isn't a domain name"}},
		{"vpn domain that's one label", func(c *config.Settings) { c.VPN, c.AppDomain = true, "home" }, []string{"isn't a domain name"}},
		{"vpn domain that's an IP", func(c *config.Settings) { c.VPN, c.AppDomain = true, "10.0.0.5" }, []string{"isn't a domain name"}},
		{"vpn domain with a wildcard", func(c *config.Settings) { c.VPN, c.AppDomain = true, "*.example.com" }, []string{"isn't a domain name"}},
		{"vpn label edge hyphen", func(c *config.Settings) { c.VPN, c.AppDomain = true, "home-.example.com" }, []string{"isn't a domain name"}},
		{"unknown dns provider", func(c *config.Settings) { c.VPN, c.AppDomain, c.DNSProvider = true, "home.example.com", "route53" },
			[]string{`unknown DNS provider "route53"`}},
		{"bad vpn range", func(c *config.Settings) { c.VPN, c.AppDomain, c.VPNRange = true, "home.example.com", "100.64.0.0" },
			[]string{`"100.64.0.0" isn't an IPv4 network`}},
		{"vpn off keeps old values unchecked", func(c *config.Settings) { c.AppDomain, c.VPNRange = "junk", "junk" }, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := good
			tc.edit(&c)
			err := config.Validate(c)
			if (err == nil) != (tc.want == nil) {
				t.Fatalf("Validate = %v, want errors %v", err, tc.want)
			}
			for _, w := range tc.want {
				if !strings.Contains(err.Error(), w) || !strings.Contains(err.Error(), "nothing was written") {
					t.Errorf("error lacks %q: %v", w, err)
				}
			}
		})
	}
}

// TestValidateControlPlane: the control plane's settings are checked once one is chosen, whether
// VPN mode is on yet or not, and each place is asked only for what it needs.
func TestValidateControlPlane(t *testing.T) {
	good := config.Settings{ServerIP: "10.0.0.5", TZ: "Etc/UTC", UIPort: 8088, PiholeDNSBind: "0.0.0.0", AppDomain: "home.example.com",
		NetBirdDomain: "netbird.example.com", DNSZone: "example.com", NetBirdURL: config.NetBirdCloudURL,
		VPSProvider: "aws", VPSRegion: "eu-central-1"}
	cases := []struct {
		name string
		on   string
		edit func(*config.Settings)
		want []string // none = valid
	}{
		{"none chosen: nothing is checked", "", func(c *config.Settings) { c.NetBirdDomain, c.DNSZone, c.NetBirdURL, c.VPSRegion = "x", "y", "z", "a b" }, nil},
		{"an unknown place", "moon", nil, []string{`unknown CONTROL_PLANE "moon" — one of: homeserver, vps, cloud`}},
		{"a place in capitals", "VPS", nil, []string{`unknown CONTROL_PLANE "VPS"`}},

		{"cloud", "cloud", nil, nil},
		{"cloud needs no name, zone or region", "cloud", func(c *config.Settings) { c.NetBirdDomain, c.DNSZone, c.VPSRegion, c.VPSProvider = "", "", "", "" }, nil},
		{"cloud, a management address of one's own", "cloud", func(c *config.Settings) { c.NetBirdURL = "https://nb.example.net:8443" }, nil},
		{"cloud over plain http", "cloud", func(c *config.Settings) { c.NetBirdURL = "http://api.netbird.io" },
			[]string{`NETBIRD_URL "http://api.netbird.io" isn't an https:// address (NetBird Cloud is https://api.netbird.io)`}},
		{"cloud without an address", "cloud", func(c *config.Settings) { c.NetBirdURL = "" }, []string{`NETBIRD_URL "" isn't an https:// address`}},
		{"cloud with a bare host", "cloud", func(c *config.Settings) { c.NetBirdURL = "api.netbird.io" }, []string{"isn't an https:// address"}},
		{"cloud with a scheme and no host", "cloud", func(c *config.Settings) { c.NetBirdURL = "https://" }, []string{"isn't an https:// address"}},

		{"homeserver", "homeserver", nil, nil},
		{"homeserver needs no provider or region", "homeserver", func(c *config.Settings) { c.VPSProvider, c.VPSRegion, c.VPSPlan = "", "", "not a plan" }, nil},
		{"homeserver needs no management address", "homeserver", func(c *config.Settings) { c.NetBirdURL = "" }, nil},
		{"no public name", "homeserver", func(c *config.Settings) { c.NetBirdDomain = "" }, []string{`the control plane's public name: "" isn't a domain name`}},
		{"a public name with a scheme", "vps", func(c *config.Settings) { c.NetBirdDomain = "https://netbird.example.com" },
			[]string{"the control plane's public name:"}},
		{"the public name is the app domain", "homeserver", func(c *config.Settings) { c.NetBirdDomain, c.DNSZone = "home.example.com", "example.com" },
			[]string{"the control plane's public name home.example.com must be outside the app domain home.example.com (e.g. netbird.example.com)"}},
		{"the public name is inside the app domain", "vps", func(c *config.Settings) { c.NetBirdDomain = "netbird.home.example.com" },
			[]string{"must be outside the app domain home.example.com"}},
		{"a public name that only ends like the app domain", "homeserver", func(c *config.Settings) { c.NetBirdDomain = "nethome.example.com" }, nil},
		{"no app domain yet", "homeserver", func(c *config.Settings) { c.AppDomain = "" }, nil},
		{"the public name is the zone itself", "homeserver", func(c *config.Settings) { c.NetBirdDomain = "example.com" }, nil},
		{"a public name deep in the zone", "homeserver", func(c *config.Settings) { c.NetBirdDomain = "nb.vpn.example.com" }, nil},
		{"the public name is in another zone", "homeserver", func(c *config.Settings) { c.DNSZone = "example.org" },
			[]string{"the control plane's public name netbird.example.com isn't in the DNS zone example.org"}},
		{"a zone the name only ends like", "homeserver", func(c *config.Settings) { c.NetBirdDomain, c.DNSZone = "netbird.myexample.com", "example.com" },
			[]string{"isn't in the DNS zone example.com"}},
		{"no zone", "homeserver", func(c *config.Settings) { c.DNSZone = "" }, []string{`DNS_ZONE "" isn't a domain name`}},
		{"a zone of one label", "vps", func(c *config.Settings) { c.NetBirdDomain, c.DNSZone = "netbird.com", "com" }, []string{`DNS_ZONE "com" isn't a domain name`}},

		{"vps", "vps", nil, nil},
		{"vps with a plan", "vps", func(c *config.Settings) { c.VPSPlan = "small_3_0" }, nil},
		{"vps without a region", "vps", func(c *config.Settings) { c.VPSRegion = "" }, []string{`VPS_REGION "" isn't a region`, "hsctl infra providers"}},
		{"vps with a region of two words", "vps", func(c *config.Settings) { c.VPSRegion = "eu central" }, []string{`VPS_REGION "eu central" isn't a region`}},
		{"vps with a region that reads as a flag", "vps", func(c *config.Settings) { c.VPSRegion = "-auto-approve" }, []string{"isn't a region"}},
		{"vps with a plan of two words", "vps", func(c *config.Settings) { c.VPSPlan = "small 3" }, []string{`VPS_PLAN "small 3" isn't a plan (empty means the provider's default)`}},
		{"vps without a provider", "vps", func(c *config.Settings) { c.VPSProvider = "" }, []string{"VPS_PROVIDER: a provider's name is"}},
		{"vps with a provider that is a path", "vps", func(c *config.Settings) { c.VPSProvider = "../dns" }, []string{"VPS_PROVIDER: a provider's name is"}},
		{"vps with a provider named like hsctl's own state", "vps", func(c *config.Settings) { c.VPSProvider = "netbird" }, []string{`VPS_PROVIDER: "netbird" is taken`}},
		{"vps with a provider of one's own", "vps", func(c *config.Settings) { c.VPSProvider, c.VPSRegion = "hetzner", "fsn1" }, nil},
		{"everything wrong on a VPS", "vps", func(c *config.Settings) {
			c.NetBirdDomain, c.DNSZone, c.VPSProvider, c.VPSRegion, c.VPSPlan = "nope", "", "X", "", "a b"
		}, []string{"the control plane's public name:", "DNS_ZONE", "VPS_PROVIDER", "VPS_REGION", "VPS_PLAN"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Checked the same with VPN mode off (a setup that isn't finished) and on.
			for _, vpn := range []bool{false, true} {
				c := good
				c.ControlPlane, c.VPN, c.DNSProvider, c.VPNRange = tc.on, vpn, "cloudflare", config.DefaultVPNRange
				if tc.edit != nil {
					tc.edit(&c)
				}
				if vpn && c.AppDomain == "" {
					continue // VPN mode itself needs the app domain
				}
				err := config.Validate(c)
				if (err == nil) != (tc.want == nil) {
					t.Fatalf("VPN %v: Validate = %v, want errors %v", vpn, err, tc.want)
				}
				for _, w := range tc.want {
					if !strings.Contains(err.Error(), w) || !strings.Contains(err.Error(), "nothing was written") {
						t.Errorf("VPN %v: the error lacks %q: %v", vpn, w, err)
					}
				}
			}
		})
	}
}

// TestControlPlaneNames: what devices connect to, and the names served over the VPN, for each
// place the control plane can be.
func TestControlPlaneNames(t *testing.T) {
	for _, tc := range []struct {
		on         string
		selfHosted bool
		url        string
		admin      bool // the admin dashboard has a VPN name
	}{
		{"", false, "https://api.netbird.io", false},
		{"cloud", false, "https://api.netbird.io", false},
		{"homeserver", true, "https://netbird.example.com", true},
		{"vps", true, "https://netbird.example.com", true},
	} {
		c := config.Settings{ControlPlane: tc.on, NetBirdDomain: "netbird.example.com", NetBirdURL: config.NetBirdCloudURL, AppDomain: "home.example.com"}
		hosts := c.VPNHosts()
		if c.SelfHosted() != tc.selfHosted || c.ManagementURL() != tc.url || slices.Contains(hosts, "netbird-admin") != tc.admin ||
			len(hosts) != 7+map[bool]int{true: 1}[tc.admin] || hosts[0] != "dash" {
			t.Errorf("%q: self-hosted %v, devices connect to %s, VPN names %v; want %v, %s, admin dashboard %v",
				tc.on, c.SelfHosted(), c.ManagementURL(), hosts, tc.selfHosted, tc.url, tc.admin)
		}
		if c.AdminHost() != "netbird-admin.home.example.com" {
			t.Errorf("AdminHost = %s", c.AdminHost())
		}
	}
	// Asking for the names never changes the list every install shares.
	c := config.Settings{ControlPlane: "vps"}
	_ = append(c.VPNHosts(), "x")
	if got := (config.Settings{}).VPNHosts(); slices.Contains(got, "netbird-admin") || slices.Contains(got, "x") {
		t.Errorf("the shared list of VPN names was changed: %v", got)
	}
}

// TestParsers are the small parsers setup.conf and the .env files go through.
func TestParsers(t *testing.T) {
	cases := []struct {
		name string
		got  any
		want any
	}{
		{"port from upstream", config.PortFromUpstream("host.docker.internal:8082"), 8082},
		{"port from junk", config.PortFromUpstream("nope"), 0},
		{"csv", strings.Join(config.SplitCSV(" a, b,,c "), "|"), "a|b|c"},
		{"empty csv", len(config.SplitCSV("")), 0},
		{"atoi", config.AtoiDef(" 42 ", 7), 42},
		{"atoi junk", config.AtoiDef("x", 7), 7},
		{"atoi zero", config.AtoiDef("0", 7), 7},
		{"bool true", config.BoolStr(true, "yes", "no"), "yes"},
		{"bool false", config.BoolStr(false, "yes", "no"), "no"},
		{"loopback is local", config.LocalIPv4("127.0.0.1"), true},
		{"documentation address isn't", config.LocalIPv4("203.0.113.9"), false},
	}
	for _, tc := range cases {
		if tc.got != tc.want {
			t.Errorf("%s = %v, want %v", tc.name, tc.got, tc.want)
		}
	}
}

// TestValidDNSToken: a token Caddy's DNS module would refuse — which takes every site down with it —
// is refused first, with the module's own patterns.
func TestValidDNSToken(t *testing.T) {
	cases := []struct {
		name, provider, token string
		ok                    bool
	}{
		{"classic token", "cloudflare", "abcdefghijklmnopqrstuvwxyz0123456789ABCD", true},
		{"user token", "cloudflare", "cfut_abcdefghijklmnopqrstuvwxyz0123456789", true},
		{"account token", "cloudflare", "cfat_abcdefghijklmnopqrstuvwxyz0123456789", true},
		{"too short", "cloudflare", "abc123", false},
		{"quoted", "cloudflare", `"abcdefghijklmnopqrstuvwxyz0123456789ABCD"`, false},
		{"a placeholder", "cloudflare", "{env.CF_API_TOKEN}", false},
		{"trailing newline", "cloudflare", "abcdefghijklmnopqrstuvwxyz0123456789ABCD\n", false},
		{"empty", "cloudflare", "", false},
		{"unknown provider", "route53", "abcdefghijklmnopqrstuvwxyz0123456789ABCD", false},
	}
	for _, tc := range cases {
		if err := config.ValidDNSToken(tc.provider, tc.token); (err == nil) != tc.ok {
			t.Errorf("%s: ValidDNSToken = %v, want ok=%v", tc.name, err, tc.ok)
		}
	}
}
