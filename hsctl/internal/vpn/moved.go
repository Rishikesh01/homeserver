package vpn

import (
	"fmt"
	"os"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/Rishikesh01/homeserver/hsctl/internal/envfile"
	"github.com/Rishikesh01/homeserver/hsctl/internal/fsutil"
	"github.com/Rishikesh01/homeserver/hsctl/internal/images"
	"github.com/Rishikesh01/homeserver/hsctl/internal/layout"
	"github.com/Rishikesh01/homeserver/hsctl/internal/paths"
)

// What this box's Caddy does about an app that runs on another server (hsctl apps move), and the
// rules that server's front door serves the app's name by. Both come from caddy/vpn.caddy and the
// Caddyfile, so a VPN name is served one way wherever its app runs.

// movedHostsKey is caddy/.env's list of the VPN names this box no longer answers (caddy/vpn.caddy).
const movedHostsKey = "MOVED_HOSTS"

// pageKey is the caddy/.env setting that says what an app's LAN address shows instead of the app
// (the Caddyfile's app_offline and app_moved): VAULT_PAGE for the app whose port is VAULT_HTTPS.
func pageKey(app string) string {
	return strings.TrimSuffix(layout.AppWeb[app].PortKey, "_HTTPS") + "_PAGE"
}

// URL is the address of an app at its VPN name under domain.
func URL(app, domain string) string {
	return "https://" + layout.AppWeb[app].Host + "." + domain
}

// Moved tells this box's Caddy which apps run on another server (app -> the server's name), and
// restarts it when that changed anything: the VPN name of such an app gets no answer here (its
// record points at the other server), and its LAN address shows a page that says where it went
// and gives its VPN name. The new configuration is checked before Caddy restarts; if it can't be
// loaded, caddy/.env is put back as it was.
func (s *Service) Moved(away map[string]string) error {
	caddyEnv := s.Repo.Path(layout.Proxy, ".env")
	before, err := os.ReadFile(caddyEnv)
	if err != nil {
		return fmt.Errorf("reading Caddy's settings: %w", err)
	}
	c := s.Store.Load()
	kv, _ := envfile.Read(caddyEnv)
	var hosts []string
	changed := false
	set := func(key, val string) error {
		if kv[key] == val {
			return nil
		}
		changed = true
		if val == "" {
			_, err := envfile.RemoveKeys(caddyEnv, key)
			return err
		}
		return envfile.Set(caddyEnv, key, val)
	}
	for _, app := range layout.Apps() {
		if layout.HomeOnly[app] != "" {
			continue // it never leaves, and the Caddyfile gives it no such setting
		}
		page := ""
		if place := away[app]; place != "" {
			page = "app_moved " + place + " " + URL(app, c.AppDomain)
			hosts = append(hosts, layout.AppWeb[app].Host+"."+c.AppDomain)
		}
		if err := set(pageKey(app), page); err != nil {
			return err
		}
	}
	if err := set(movedHostsKey, strings.Join(hosts, " ")); err != nil {
		return err
	}
	if !changed {
		return nil
	}
	undo := func(why error) error {
		if err := fsutil.WritePrivate(caddyEnv, string(before)); err != nil {
			return fmt.Errorf("%w — and putting Caddy's settings back failed too: %v", why, err)
		}
		return why
	}
	caddy := s.Repo.Path(layout.Proxy)
	if out, err := s.Docker.Combined(caddy, "compose", "run", "--rm", "--no-deps", "-T", layout.Proxy,
		"caddy", "validate", "--config", "/etc/caddy/Caddyfile", "--adapter", "caddyfile"); err != nil {
		return undo(fmt.Errorf("Caddy can't load its configuration with the moved apps' pages: %s", lastLines(out, 3)))
	}
	if err := s.Docker.Run(caddy, s.Docker.ComposeUpArgs()...); err != nil {
		rerr := undo(err)
		_ = s.Docker.Run(caddy, s.Docker.ComposeUpArgs()...)
		return fmt.Errorf("Caddy didn't restart: %w", rerr)
	}
	return nil
}

// snippet is a top-level `(name) {` line of a Caddyfile.
var snippet = regexp.MustCompile(`^\(([a-z0-9_]+)\)\s*\{\s*$`)

// Rules reads the snippets of caddy/vpn.caddy — how a VPN name gets its certificate, who may reach
// it, and each app's route — as they are written there, and their names.
func Rules(repo paths.Repo) (text string, names []string, err error) {
	b, err := os.ReadFile(repo.Path(layout.Proxy, "vpn.caddy"))
	if err != nil {
		return "", nil, err
	}
	var out []string
	in := false
	for _, line := range strings.Split(string(b), "\n") {
		switch m := snippet.FindStringSubmatch(line); {
		case !in && m != nil:
			in = true
			names = append(names, m[1])
			out = append(out, line)
		case in:
			out = append(out, line)
			if line == "}" { // a snippet ends at the brace in the first column
				in = false
				out = append(out, "")
			}
		}
	}
	if in {
		return "", nil, fmt.Errorf("caddy/vpn.caddy: the snippet (%s) is never closed", names[len(names)-1])
	}
	return strings.Join(out, "\n"), names, nil
}

// DoorCaddyfile is the Caddyfile of a server's front door: the Caddy that serves the VPN names of
// the apps that run on that server. It is this box's VPN site cut down to those apps — the same
// wildcard certificate over DNS-01, the same drop of anything not from a NetBird address — built
// from caddy/vpn.caddy's own snippets, which are copied in as they are.
func DoorCaddyfile(repo paths.Repo, apps []string) (string, error) {
	rules, names, err := Rules(repo)
	if err != nil {
		return "", err
	}
	apps = slices.Clone(apps)
	sort.Strings(apps)
	var b strings.Builder
	b.WriteString("# Written by hsctl (hsctl apps move), and rewritten whenever an app comes to this server or leaves\n")
	b.WriteString("# it: the VPN names of the apps that run here. The rules are caddy/vpn.caddy's own.\n")
	b.WriteString("{\n\temail {$ACME_EMAIL}\n\t# Only 443 is served, and only on this machine's NetBird address (the site's bind).\n\tauto_https disable_redirects\n" +
		"\t# This Caddy is on the machine's own network: its admin port would be the machine's localhost:2019.\n\tadmin off\n}\n\n")
	b.WriteString(rules)
	b.WriteString("*.{$APP_DOMAIN} {\n\tbind {$VPN_ADDR}\n\timport vpn_tls\n\timport vpn_only\n")
	for _, app := range apps {
		name := "vpn_" + layout.AppWeb[app].Host
		if layout.AppWeb[app].Host == "" || !slices.Contains(names, name) {
			return "", fmt.Errorf("caddy/vpn.caddy has no (%s) snippet, so %s's name can't be served on another server", name, app)
		}
		b.WriteString("\timport " + name + "\n")
	}
	b.WriteString("\n\t# A name under APP_DOMAIN whose app doesn't run here.\n\thandle {\n\t\tabort\n\t}\n}\n")
	return b.String(), nil
}

// Port is an app's HTTPS port at this box's LAN address (caddy/.env, else the default). On another
// server the app's own port is published on that machine's loopback under the same number: that
// is where the front door there finds the app, and what `ssh -L` forwards.
func Port(repo paths.Repo, app string) int {
	web := layout.AppWeb[app]
	kv, _ := envfile.Read(repo.Path(layout.Proxy, ".env"))
	if p, err := strconv.Atoi(kv[web.PortKey]); err == nil && p > 0 && p < 65536 {
		return p
	}
	return web.LANPort
}

// upstreamKey is the setting caddy/vpn.caddy routes an app's name to: VAULT_UPSTREAM for the app
// whose port is VAULT_HTTPS.
func upstreamKey(app string) string {
	return strings.TrimSuffix(layout.AppWeb[app].PortKey, "_HTTPS") + "_UPSTREAM"
}

// DoorCompose is the compose file of a server's front door: Caddy on the image this box's VPN
// mode runs (the pinned build with the Cloudflare DNS module), on the server's own network, where
// its Caddyfile binds 443 on the server's NetBird address and nowhere else. It reaches each app at
// the port the app publishes on that machine's loopback (Port). Its settings are the .env beside
// it: VPN_ADDR, APP_DOMAIN, VPN_RANGE, ACME_EMAIL and CF_API_TOKEN.
//
// Not a port Docker publishes on the NetBird address: Docker binds a published port when it starts
// the container and gives up for good when the address isn't there — as after every reboot, when
// NetBird's client hasn't brought its interface up yet. A Caddy that can't bind exits instead, and
// Docker starts it again until it can.
func DoorCompose(repo paths.Repo) (string, error) {
	image, err := composeImage(repo.Path(layout.Proxy, layout.VPNOverlay), repo.Path(layout.Proxy, ".env"))
	if err != nil {
		return "", err
	}
	rules, _, err := Rules(repo)
	if err != nil {
		return "", err
	}
	var ups []string
	for _, app := range layout.Apps() {
		// Only what the rules route to: the dashboard and Pi-hole never leave this box.
		if key := upstreamKey(app); strings.Contains(rules, "{$"+key+"}") {
			ups = append(ups, fmt.Sprintf("      %s: 127.0.0.1:%d\n", key, Port(repo, app)))
		}
	}
	return "# Written by hsctl (hsctl apps move): the front door for the apps that run on this server. It serves\n" +
		"# their VPN names, with a public certificate, to NetBird addresses only. Don't edit it here: hsctl\n" +
		"# rewrites it, and removes the folder when the last app leaves.\n" +
		"services:\n" +
		"  " + layout.FrontDoor + ":\n" +
		"    image: " + image + "\n" +
		"    container_name: " + layout.FrontDoorContainer + "\n" +
		"    restart: unless-stopped\n" +
		"    # This machine's own network: Caddy binds 443 on the NetBird address itself (the Caddyfile's\n" +
		"    # bind), never on an address the internet or the machine's own network reaches. After a reboot\n" +
		"    # it exits until NetBird's client has brought that address up, and Docker starts it again.\n" +
		"    network_mode: host\n" +
		"    environment:\n" +
		"      VPN_ADDR: ${VPN_ADDR:?hsctl sets it}\n" +
		"      APP_DOMAIN: ${APP_DOMAIN:?hsctl sets it}\n" +
		"      CF_API_TOKEN: ${CF_API_TOKEN:?hsctl sets it}\n" +
		"      VPN_RANGE: ${VPN_RANGE:-100.64.0.0/10}\n" +
		"      ACME_EMAIL: ${ACME_EMAIL:-you@example.com}\n" + // as caddy/docker-compose.yml: Caddy refuses an empty one
		"      # The apps, at the ports they publish on this machine's loopback.\n" +
		strings.Join(ups, "") +
		"    volumes:\n" +
		"      - ./Caddyfile:/etc/caddy/Caddyfile:ro\n" +
		"      - data:/data       # the certificate\n" +
		"      - config:/config\n\n" +
		"volumes:\n  data:\n  config:\n", nil
}

// composeImage is the image a compose file pins, with what the .env beside it overrides.
func composeImage(composeFile, envFile string) (string, error) {
	b, err := os.ReadFile(composeFile)
	if err != nil {
		return "", err
	}
	env, _ := envfile.Read(envFile)
	for _, line := range strings.Split(string(b), "\n") {
		if name, def, ok := images.ParseComposeImage(line); ok {
			if ref := images.EffectiveRef(name, def, env); ref != "" {
				return ref, nil
			}
		}
	}
	return "", fmt.Errorf("%s pins no image", composeFile)
}
