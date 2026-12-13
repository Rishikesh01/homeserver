package access

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/Rishikesh01/homeserver/hsctl/internal/config"
	"github.com/Rishikesh01/homeserver/hsctl/internal/controlplane"
	"github.com/Rishikesh01/homeserver/hsctl/internal/layout"
	"github.com/Rishikesh01/homeserver/hsctl/internal/provision"
	"github.com/Rishikesh01/homeserver/hsctl/internal/remote"
	"github.com/Rishikesh01/homeserver/hsctl/internal/vpn"
)

// An app that runs on another server (hsctl apps move) keeps its VPN name, and the name leads
// straight to that server: nothing is forwarded through this box, so the app stays reachable when
// this box is off. That takes three things, all made here:
//
//   - the server has a place on the VPN: a machine of the operator's joins with a setup key of its
//     own and lands in the app-servers group; the control plane's VPS is on the VPN already;
//   - a front door on the server: Caddy on the server's NetBird address, port 443, with the same
//     wildcard certificate and VPN-only rule as here (vpn.DoorCaddyfile), serving only the names
//     of the apps that run there;
//   - NetBird's zone points the app's name at the server, and its policy lets people's devices
//     reach it on 443 (infra/netbird).
//
// On this box, Caddy stops answering the name and the app's LAN address says where it went.
//
// Which names lead where is kept in the state (Names, Doors): every apply of infra/netbird takes
// it along, so setting remote access up again or moving the control plane never points a name
// back by accident.

// AppServer is a server an app runs on, as its front door is set up there: a machine that runs
// compose projects and shell commands for hsctl (relocate.Machine). Its project folders are
// under layout.ServerBase in the login user's home.
type AppServer interface {
	remote.Host
	// Run runs a shell script on the machine, starting in the login user's home.
	Run(script string, stdin io.Reader, stdout, stderr io.Writer) error
}

// serversTokenHow says how to make and store the token another server's front door needs.
const serversTokenHow = "in Cloudflare (My Profile → API Tokens → Create Token → Custom token) give it " +
	"Zone → DNS → Edit and Zone → Zone → Read, with Zone Resources → Include → Specific zone → the zone your app " +
	"names are in, and nothing else; then store it: hsctl infra token cloudflare-servers --file <file>"

// peerName is what a registered server is called on the VPN.
func peerName(place string) string { return "app-server-" + place }

// keyAddress is the address of a registered server's setup key in infra/netbird.
func keyAddress(place string) string { return `netbird_setup_key.app_server["` + place + `"]` }

// hosting is what infra/netbird has to know of the apps that run on another server: the machines
// of the operator's own that have a place on the VPN, whether the control plane's VPS hosts an
// app, and the names that lead away from this box, with the address each leads to.
func (st State) hosting() map[string]any {
	servers := []string{}
	_, onVPS := st.Doors[config.OnVPS]
	for place := range st.Doors {
		if place != config.OnVPS {
			servers = append(servers, place)
		}
	}
	sort.Strings(servers)
	records := map[string]string{}
	for label, place := range st.Names {
		if addr := st.Doors[place]; addr != "" {
			records[label] = addr
		}
	}
	return map[string]any{"app_servers": servers, "apps_on_vps": onVPS, "records": records}
}

// appOf is the app whose VPN name starts with label.
func appOf(label string) string {
	for _, app := range layout.Apps() {
		if layout.AppWeb[app].Host == label {
			return app
		}
	}
	return ""
}

// appsOn are the apps whose names lead to place, in the stack's order.
func (st State) appsOn(place string) []string {
	var out []string
	for _, app := range layout.Apps() {
		if st.Names[layout.AppWeb[app].Host] == place {
			out = append(out, app)
		}
	}
	return out
}

// movedWords lists the apps whose names lead away, for a refusal.
func (s *Service) movedWords(names map[string]string) string {
	var out []string
	for _, app := range layout.Apps() {
		if place := names[layout.AppWeb[app].Host]; place != "" {
			out = append(out, app+" (on "+place+")")
		}
	}
	return strings.Join(out, ", ")
}

// hostsApps refuses to take the control plane off its VPS while an app's name leads to that VPS:
// the app is reached on the VPS's address on the VPN, and that address goes when the control
// plane leaves.
func (s *Service) hostsApps(from string) error {
	if from != config.OnVPS {
		return nil
	}
	apps := s.LoadState().appsOn(config.OnVPS)
	if len(apps) == 0 {
		return nil
	}
	return fmt.Errorf("%s runs on the control plane's VPS and is reached at the VPS's address on the VPN, which the VPS loses "+
		"when the control plane leaves it. Move it away first: sudo hsctl apps move %s --to homeserver (or to a server of yours)",
		strings.Join(apps, ", "), apps[0])
}

// Name is where an app's VPN name leads, as NetBird's zone was last told: the address people
// open, the place it leads to ("homeserver", "vps" or a server's name) and that place's address on
// the VPN. All empty while remote access isn't set up. It reads only what's on this box.
func (s *Service) Name(app string) (url, place, addr string) {
	c := s.settings()
	if !c.VPN || c.AppDomain == "" || layout.AppWeb[app].Host == "" {
		return "", "", ""
	}
	st := s.LoadState()
	url = vpn.URL(app, c.AppDomain)
	if place = st.Names[layout.AppWeb[app].Host]; place != "" {
		return url, place, st.Doors[place]
	}
	addr, _ = s.Local.VPNAddr()
	return url, config.OnHomeserver, addr
}

// Ready says why an app's name couldn't follow it to place yet, before anything is changed
// anywhere: the token the front door there proves the certificate with isn't stored, or the
// server can't take a place on the VPN.
func (s *Service) Ready(place string) error {
	if place == config.OnHomeserver {
		// A name that leads away is pointed back at this box, and what served it elsewhere is
		// cleared: both apply NetBird's configuration with this box's address.
		if st := s.LoadState(); len(st.Names) > 0 || len(st.Doors) > 0 {
			_, err := s.homeAddr()
			return err
		}
		return nil
	}
	if err := s.ready(); err != nil {
		return err
	}
	srv, done, err := s.Servers(place)
	if err != nil {
		return err
	}
	defer done()
	return s.canJoin(place, srv)
}

// ready is the part of Ready that this box can tell by itself.
func (s *Service) ready() error {
	c := s.settings()
	if c.ControlPlane == "" || !c.VPN {
		return errors.New("remote access isn't set up, so an app on another server couldn't be reached — set it up first: hsctl controlplane setup")
	}
	if !s.HasToken(CloudflareServers) {
		return fmt.Errorf("an app on another server needs a Cloudflare API token of that server's own: its front door proves the "+
			"certificate for the app names with it, and this server's own token never leaves this server. Make one: %s", serversTokenHow)
	}
	if err := s.needTokens(NetBird); err != nil {
		return err
	}
	if _, err := s.homeAddr(); err != nil {
		return err
	}
	_, err := vpn.DoorCompose(s.Repo)
	return err
}

// canJoin checks a server's place on the VPN before anything is made for it. The control plane's
// VPS has to be on the VPN already. A machine of the operator's must not be on a NetBird network
// through a client that isn't hsctl's: a machine has one address on one network, and hsctl's
// policy only covers the place it gives the machine itself.
func (s *Service) canJoin(place string, srv AppServer) error {
	addr, err := srv.VPNAddr()
	if err != nil {
		return fmt.Errorf("asking %s for its address on the VPN: %w", place, err)
	}
	if place == config.OnVPS {
		if addr == "" {
			return errors.New("the control plane's VPS isn't on the VPN — finish setting remote access up first: hsctl controlplane setup")
		}
		return nil
	}
	if addr != "" && !s.ownClient(srv) {
		return fmt.Errorf("%s is already on a NetBird network (%s) through a client hsctl didn't put there. A machine can be on one: "+
			"take that client off it (netbird down, or remove its container), then move the app", place, addr)
	}
	return nil
}

// ownClient reports whether the NetBird client on a registered server is the one hsctl put there:
// its compose folder is under hsctl's own folder on that machine.
func (s *Service) ownClient(srv AppServer) bool {
	return srv.Docker(layout.NetBirdClient, nil, io.Discard, io.Discard, "compose", "config", "--quiet") == nil
}

// plane is the control plane's API for an apply of infra/netbird, and its bundle when it's one of
// ours (nil at NetBird Cloud). done closes the connection to a VPS.
func (s *Service) plane(c config.Settings, st State) (apiTarget, func(), error) {
	if !c.SelfHosted() {
		return apiTarget{url: c.NetBirdURL}, func() {}, nil
	}
	site, done, err := s.site(c, st)
	if err != nil {
		return apiTarget{}, nil, fmt.Errorf("reaching the control plane: %w", err)
	}
	return apiTarget{site: site}, done, nil
}

// peers is the control plane's API for removing a server's device.
func (s *Service) peers(c config.Settings, t apiTarget) *controlplane.Client {
	if t.site != nil {
		return t.site.API()
	}
	return &controlplane.Client{AdminURL: strings.TrimRight(c.NetBirdURL, "/"), HTTP: &http.Client{Timeout: 20 * time.Second}}
}

// Publish makes app's VPN name lead to place, where the app already answers: "homeserver", "vps"
// or a registered server's name. For a server that means a place on the VPN, the front door with
// a certificate that devices trust, the name's record and the policy that lets devices in; for
// this box, the record back. This box's Caddy follows either way. It changes nothing at the place
// the name led to before: that is Unpublish's, once the app has stopped there.
//
// Whatever it had done when it fails is undone by publishing the app where it still runs and
// unpublishing it at place, which is what a move that fails does.
func (s *Service) Publish(app, place string) error {
	label := layout.AppWeb[app].Host
	if label == "" {
		return fmt.Errorf("%s has no VPN name", app)
	}
	c := s.settings()
	st := s.LoadState()
	if place == config.OnHomeserver {
		return s.publishHome(c, st, label)
	}
	if err := s.ready(); err != nil {
		return err
	}
	srv, done, err := s.Servers(place)
	if err != nil {
		return err
	}
	defer done()
	target, tdone, err := s.plane(c, st)
	if err != nil {
		return err
	}
	defer tdone()
	homeIP, err := s.homeAddr()
	if err != nil {
		return err
	}
	host := label + "." + c.AppDomain

	addr, err := s.onVPN(c, &st, target, place, srv, homeIP)
	if err != nil {
		return err
	}
	// Recorded before anything is made there, so that Unpublish clears it if this stops half-way.
	st.Doors[place] = addr
	if err := s.saveState(st); err != nil {
		return err
	}
	if place == config.OnVPS {
		s.say("== the control plane's public port keeps to the VPS's public side ==")
		if err := s.shareVPS(c, &st, target, srv, addr, true); err != nil {
			return err
		}
	}
	s.say("== the front door on %s (%s:443) ==", place, addr)
	apps := st.appsOn(place)
	if !slices.Contains(apps, app) {
		apps = append(apps, app)
	}
	if err := s.door(c, srv, addr, apps); err != nil {
		return err
	}
	if app == layout.NextcloudFolder {
		if err := s.trustName(srv, host); err != nil {
			return err
		}
	}
	if err := s.waitDoor(srv, place, addr, host); err != nil {
		return err
	}

	s.say("== %s → %s (%s), on the VPN only ==", host, place, addr)
	st.Names[label] = place
	if err := s.saveState(st); err != nil {
		return err
	}
	if _, err := s.applyNetBird(c, target, homeIP, ""); err != nil {
		return err
	}
	return s.serveMoved(st)
}

// publishHome points a name back at this box.
func (s *Service) publishHome(c config.Settings, st State, label string) error {
	if _, away := st.Names[label]; !away {
		return s.serveMoved(st) // it leads here already; Caddy may still say otherwise
	}
	// Before the name is recorded as leading here: without this box's address it would lead nowhere.
	homeIP, err := s.homeAddr()
	if err != nil {
		return err
	}
	target, done, err := s.plane(c, st)
	if err != nil {
		return err
	}
	defer done()
	s.say("== %s.%s → this server ==", label, c.AppDomain)
	delete(st.Names, label)
	if err := s.saveState(st); err != nil {
		return err
	}
	if _, err := s.applyNetBird(c, target, homeIP, ""); err != nil {
		return err
	}
	return s.serveMoved(st)
}

// serveMoved brings this box's Caddy in step with the names that lead away.
func (s *Service) serveMoved(st State) error {
	away := map[string]string{}
	for label, place := range st.Names {
		if app := appOf(label); app != "" {
			away[app] = place
		}
	}
	if err := s.VPN.Moved(away); err != nil {
		return fmt.Errorf("this server's Caddy: %w", err)
	}
	return nil
}

// onVPN gives a server its place on the VPN and returns its address there. The control plane's
// VPS has one. A registered machine joins with a setup key of its own, which puts it in the
// app-servers group; one that is used up or ran out is replaced once, like this box's own.
func (s *Service) onVPN(c config.Settings, st *State, target apiTarget, place string, srv AppServer, homeIP string) (string, error) {
	if err := s.canJoin(place, srv); err != nil {
		return "", err
	}
	if place == config.OnVPS {
		addr, _ := srv.VPNAddr()
		return addr, nil
	}
	if s.joinedElsewhere(srv, c.ManagementURL()) {
		// It joined while the control plane had another public name: its client is set to that
		// one, and joins again below.
		_ = srv.Docker(layout.NetBirdClient, nil, s.Out, s.Err, "compose", "down", "-v")
	} else if addr, _ := srv.VPNAddr(); addr != "" {
		return addr, nil // it joined at an earlier move (canJoin: with hsctl's own client)
	}
	s.say("== %s joins the VPN ==", place)
	if _, known := st.Doors[place]; !known {
		st.Doors[place] = "" // on the way: infra/netbird makes its key
		if err := s.saveState(*st); err != nil {
			return "", err
		}
	}
	// A device left from an earlier stay would keep the name, and this one would get a numbered one.
	if _, err := s.peers(c, target).RemovePeer(s.token(), peerName(place)); err != nil {
		return "", err
	}
	out, err := s.applyNetBird(c, target, homeIP, "")
	if err != nil {
		return "", err
	}
	key := serverKey(out, place)
	addr, err := s.join(srv, true, c.ManagementURL(), key, peerName(place))
	if errors.Is(err, errJoin) {
		s.say("the setup key didn't work (used or expired) — making a new one")
		if out, err = s.applyNetBird(c, target, homeIP, "", keyAddress(place)); err != nil {
			return "", err
		}
		addr, err = s.join(srv, true, c.ManagementURL(), serverKey(out, place), peerName(place))
	}
	if err != nil {
		return "", err
	}
	s.say("%s's VPN address: %s", place, addr)
	return addr, nil
}

// serverKey picks a registered server's setup key out of infra/netbird's outputs.
func serverKey(out map[string]any, place string) string {
	keys, _ := out["app_server_setup_keys"].(map[string]any)
	key, _ := keys[place].(string)
	return key
}

// publicAddrs is the script that prints the IPv4 addresses the internet reaches a machine on:
// every address of the interface its default route leaves by. (A provider may deliver a static IP
// to a second address on that interface, so all of them count.)
const publicAddrs = `dev=$(ip -4 -o route show default 2>/dev/null | awk '{for (i = 1; i < NF; i++) if ($i == "dev") {print $(i+1); exit}}')
[ -n "$dev" ] || exit 0
ip -4 -o addr show dev "$dev" scope global | awk '{split($4, a, "/"); print a[1]}'
`

// shareVPS makes room for the front door on the control plane's VPS, or gives the room back. The
// control plane's public listener holds port 443 on every address there; with share it's
// published on the VPS's public addresses only, which leaves 443 on the NetBird address free.
// The bundle is deployed again either way; devices keep their tunnels while its proxy restarts.
func (s *Service) shareVPS(c config.Settings, st *State, target apiTarget, srv AppServer, vpnAddr string, share bool) error {
	var want []string
	if share {
		var out, errb bytes.Buffer
		if err := srv.Run(publicAddrs, nil, &out, &errb); err != nil {
			return fmt.Errorf("asking the VPS for its public addresses: %w %s", err, strings.TrimSpace(errb.String()))
		}
		for _, a := range strings.Fields(out.String()) {
			if ip := net.ParseIP(a); ip != nil && ip.To4() != nil && a != vpnAddr && !slices.Contains(want, a) {
				want = append(want, a)
			}
		}
		if len(want) == 0 {
			return errors.New("couldn't tell which address the internet reaches the VPS on (no interface with a default route), " +
				"so the control plane's port 443 can't be told apart from the app's — move the app to a server of your own instead")
		}
	}
	if slices.Equal(st.PublicBind, want) {
		return nil
	}
	if target.site == nil {
		return errors.New("the control plane isn't on a VPS of hsctl's")
	}
	was := st.PublicBind
	st.PublicBind = want
	if err := s.saveState(*st); err != nil {
		return err
	}
	redeploy := func() error {
		if err := target.site.Deploy(s.options(c), false); err != nil {
			return err
		}
		if err := target.site.Up(); err != nil {
			return err
		}
		return target.site.API().WaitReady(2 * time.Minute)
	}
	if err := redeploy(); err != nil {
		// Devices must keep reaching the control plane whatever happens to an app: as it was.
		st.PublicBind = was
		_ = s.saveState(*st)
		if rerr := redeploy(); rerr != nil {
			return fmt.Errorf("%w — and putting the control plane's port back as it was failed too (%v): run hsctl controlplane setup", err, rerr)
		}
		return err
	}
	return nil
}

// door writes the front door for apps on a server and starts it (again): its Caddyfile, compose
// file and settings. The Cloudflare token it gets is the servers' own, never this box's.
func (s *Service) door(c config.Settings, srv AppServer, addr string, apps []string) error {
	caddyfile, err := vpn.DoorCaddyfile(s.Repo, apps)
	if err != nil {
		return err
	}
	compose, err := vpn.DoorCompose(s.Repo)
	if err != nil {
		return err
	}
	env := fmt.Sprintf("VPN_ADDR=%s\nAPP_DOMAIN=%s\nVPN_RANGE=%s\nCF_API_TOKEN=%s\n", addr, c.AppDomain, c.VPNRange, s.env()[envServers])
	if c.ACMEEmail != "" {
		env += "ACME_EMAIL=" + c.ACMEEmail + "\n"
	}
	files := map[string]string{"Caddyfile": caddyfile, "docker-compose.yml": compose, ".env": env,
		layout.ServerMarker: "hsctl put this folder here for the apps that were moved to this machine, and deletes it when the last one leaves.\n"}
	if err := srv.Write(layout.FrontDoor, files); err != nil {
		return fmt.Errorf("copying the front door to %s: %w", srv.Name(), err)
	}
	// Recreated every time: the Caddyfile is mounted as a file, which a running container keeps
	// reading in its old version.
	var errb bytes.Buffer
	if err := srv.Docker(layout.FrontDoor, nil, s.Out, &errb, "compose", "up", "-d", "--quiet-pull", "--force-recreate", "--remove-orphans"); err != nil {
		return fmt.Errorf("starting the front door on %s: %w %s", srv.Name(), err, strings.TrimSpace(errb.String()))
	}
	return nil
}

// checkDoor connects to a front door from its own machine and verifies the certificate it serves
// for host the way a device would.
func checkDoor(srv AppServer, addr, host string) error {
	conn, err := srv.Dial(net.JoinHostPort(addr, "443"))
	if err != nil {
		return err
	}
	_, err = vpn.CheckCertOn(conn, host, nil, time.Now())
	return err
}

// waitDoor waits until the front door serves host with a certificate from a public CA. Until it
// does, the name must not be pointed there: devices would get a certificate error.
func (s *Service) waitDoor(srv AppServer, place, addr, host string) error {
	s.say("waiting for the certificate for %s on %s (a first one takes a minute or two)…", host, place)
	deadline := time.Now().Add(s.Settle)
	for {
		err := s.CheckDoor(srv, addr, host)
		if err == nil {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("the front door on %s got no public certificate for %s within %s: %v\n"+
				"The usual reason is its Cloudflare token (cloudflare-servers): it needs Zone → DNS → Edit and Zone → Zone → Read on "+
				"the zone of %s. Its log says more: docker logs %s (on %s)", place, host, s.Settle, err, parentOf(host), layout.FrontDoorContainer, place)
		}
		time.Sleep(min(5*time.Second, s.Settle/20+time.Millisecond))
	}
}

// parentOf is a name without its first label: vault.home.example.com -> home.example.com.
func parentOf(host string) string {
	_, rest, _ := strings.Cut(host, ".")
	return rest
}

// trustName adds Nextcloud's VPN name to the trusted domains of the Nextcloud on a server. The
// data it was restored from usually has it; a snapshot from before VPN mode doesn't, and
// Nextcloud would answer the name with "access through untrusted domain".
func (s *Service) trustName(srv AppServer, host string) error {
	docker := func(args ...string) (string, error) {
		var out bytes.Buffer
		err := srv.Docker("", nil, &out, &out, args...)
		return out.String(), err
	}
	deadline := time.Now().Add(s.JoinWait)
	for {
		added, err := provision.TrustNextcloud(docker, host)
		if err == nil {
			if added {
				s.say("  nextcloud: trusted_domains += %s", host)
			}
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("adding %s to Nextcloud's trusted domains on %s: %w", host, srv.Name(), err)
		}
		time.Sleep(min(2*time.Second, s.JoinWait/20+time.Millisecond))
	}
}

// Unpublish clears what served app's name at place, once the app no longer runs there. Its site
// leaves the front door; with the last app the front door goes too, and what made room for it:
// on a registered machine the NetBird client, the machine's device and its key; on the control
// plane's VPS the narrowed public port. A server that can't be reached any more is still taken
// out of NetBird's configuration; what's on the machine itself then stays there.
func (s *Service) Unpublish(app, place string) error {
	if place == config.OnHomeserver {
		return nil // this box's Caddy follows the names in Publish
	}
	label := layout.AppWeb[app].Host
	c := s.settings()
	st := s.LoadState()
	if _, known := st.Doors[place]; !known && st.Names[label] != place {
		return nil // nothing of the app was ever published there
	}
	// A name still recorded as leading there has no app behind it any more: it falls back to this box.
	dropped := st.Names[label] == place
	if dropped {
		delete(st.Names, label)
	}
	left := st.appsOn(place)
	srv, done, cerr := s.Servers(place)
	if cerr == nil {
		defer done()
	}
	if len(left) > 0 {
		var errs []error
		if dropped {
			// In NetBird's zone too, and in this box's Caddy: recorded as leading here while the
			// zone still names the server, the name would lead to a door that no longer has it.
			homeIP, err := s.homeAddr()
			if err != nil {
				return err
			}
			target, tdone, err := s.plane(c, st)
			if err != nil {
				return err
			}
			defer tdone()
			if err := s.saveState(st); err != nil {
				return err
			}
			if _, err := s.applyNetBird(c, target, homeIP, ""); err != nil {
				errs = append(errs, fmt.Errorf("pointing %s's name back at this server: %w", app, err))
			}
			errs = append(errs, s.serveMoved(st))
		}
		if cerr != nil {
			errs = append(errs, fmt.Errorf("%s's site is still in the front door on %s, which can't be reached: %w", app, place, cerr))
		} else {
			errs = append(errs, s.door(c, srv, st.Doors[place], left))
		}
		return errors.Join(errs...)
	}

	// Before anything is cleared: NetBird's configuration is applied at the end, and the names
	// that lead here need this box's address then.
	homeIP, err := s.homeAddr()
	if err != nil {
		return err
	}
	target, tdone, err := s.plane(c, st)
	if err != nil {
		return err
	}
	defer tdone()
	var errs []error
	if cerr != nil {
		errs = append(errs, fmt.Errorf("%s can't be reached, so its front door%s stayed on it: %w", place,
			map[bool]string{true: " and NetBird client"}[place != config.OnVPS], cerr))
	} else {
		s.say("== the front door on %s goes: no app is left there ==", place)
		errs = append(errs, s.removeProject(srv, layout.FrontDoor))
	}
	if place == config.OnVPS {
		// The control plane's own port is put right whether or not the door could be cleared.
		errs = append(errs, s.shareVPS(c, &st, target, srv, "", false))
	} else {
		if cerr == nil {
			errs = append(errs, s.removeProject(srv, layout.NetBirdClient))
		}
		// Its group can only go once the device is out of it.
		if _, err := s.peers(c, target).RemovePeer(s.token(), peerName(place)); err != nil {
			errs = append(errs, err)
		}
	}
	delete(st.Doors, place)
	if err := s.saveState(st); err != nil {
		return err
	}
	if _, err := s.applyNetBird(c, target, homeIP, ""); err != nil {
		errs = append(errs, err)
	}
	errs = append(errs, s.serveMoved(st))
	return errors.Join(errs...)
}

// removeProject stops one of hsctl's compose projects on a server and deletes it with its volumes
// and its folder. One that was never put there is nothing to remove.
func (s *Service) removeProject(srv AppServer, dir string) error {
	folder := remote.Quote(layout.ServerBase + "/" + dir)
	if srv.Run("test -e "+folder+"/"+layout.ServerMarker+" || test -e "+folder+"/docker-compose.yml", nil, io.Discard, io.Discard) != nil {
		return nil
	}
	var errb bytes.Buffer
	if err := srv.Docker(dir, nil, io.Discard, &errb, "compose", "down", "-v", "--remove-orphans"); err != nil {
		return fmt.Errorf("removing %s on %s: %w %s", dir, srv.Name(), err, strings.TrimSpace(errb.String()))
	}
	if err := srv.Run("rm -rf "+folder, nil, io.Discard, &errb); err != nil {
		return fmt.Errorf("deleting ~/%s/%s on %s: %w %s", layout.ServerBase, dir, srv.Name(), err, strings.TrimSpace(errb.String()))
	}
	return nil
}
