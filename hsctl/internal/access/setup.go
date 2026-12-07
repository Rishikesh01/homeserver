package access

import (
	"errors"
	"fmt"
	"maps"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Rishikesh01/homeserver/hsctl/internal/config"
	"github.com/Rishikesh01/homeserver/hsctl/internal/controlplane"
	"github.com/Rishikesh01/homeserver/hsctl/internal/envfile"
	"github.com/Rishikesh01/homeserver/hsctl/internal/fsutil"
	"github.com/Rishikesh01/homeserver/hsctl/internal/infra"
	"github.com/Rishikesh01/homeserver/hsctl/internal/layout"
	"github.com/Rishikesh01/homeserver/hsctl/internal/provider"
	"github.com/Rishikesh01/homeserver/hsctl/internal/remote"
	"github.com/Rishikesh01/homeserver/hsctl/internal/vpn"
)

// HomeserverHTTPSPort is where the control plane's public listener is published on this box: the
// port the router forwards 443 to (443 itself is the apps' Caddy).
const HomeserverHTTPSPort = 8449

// SetupOptions are `hsctl controlplane setup`'s choices; empty ones keep what's saved.
type SetupOptions struct {
	On        string // config.OnHomeserver, OnVPS or OnCloud
	Domain    string // the control plane's public name (self-hosted)
	Zone      string // the DNS zone that holds it
	URL       string // the management API (NetBird Cloud)
	Provider  string // the VPS's provider: a folder under infra/providers/
	Region    string // the VPS's region
	Plan      string // the VPS's plan
	AppDomain string // the base the app names live under
	Email     string // the owner's login and the certificates' contact
	// Rebuild allows switching between NetBird Cloud and a control plane of our own: nothing
	// carries over, and every device signs in again.
	Rebuild bool
	// Confirm is what the operator typed for a plan that deletes or replaces something.
	Confirm string
}

// merge lays the options over the saved settings.
func (o SetupOptions) merge(c *config.Settings) {
	clean := func(s string) string { return strings.ToLower(strings.TrimSuffix(strings.TrimSpace(s), ".")) }
	set := func(dst *string, v string) {
		if strings.TrimSpace(v) != "" {
			*dst = strings.TrimSpace(v)
		}
	}
	set(&c.ControlPlane, o.On)
	if o.Domain != "" {
		// A new name usually means a new zone too: let Normalize derive it again.
		if d := clean(o.Domain); d != c.NetBirdDomain && o.Zone == "" {
			c.DNSZone = ""
		}
		c.NetBirdDomain = clean(o.Domain)
	}
	if o.Zone != "" {
		c.DNSZone = clean(o.Zone)
	}
	if o.AppDomain != "" {
		c.AppDomain = clean(o.AppDomain)
	}
	set(&c.NetBirdURL, o.URL)
	// Another provider has other regions and plans: the saved ones don't carry over.
	if id := strings.TrimSpace(o.Provider); id != "" && id != c.VPSProvider {
		c.VPSProvider, c.VPSRegion, c.VPSPlan = id, "", ""
	}
	set(&c.VPSRegion, o.Region)
	set(&c.VPSPlan, o.Plan)
	set(&c.ACMEEmail, o.Email)
}

// Setup makes the apps reachable from anywhere, with the control plane where o says: it creates
// what's missing (the VPS, the public record, the control plane and its owner, NetBird's groups,
// policies and VPN-only zone), joins this box to the VPN and switches Caddy's VPN sites on. Every
// step leaves things as it found them when they're already right, so a run that stopped half-way
// is finished by running it again. LAN access isn't touched at any point.
func (s *Service) Setup(o SetupOptions) error {
	if err := s.Docker.Require(); err != nil {
		return err
	}
	if !fsutil.Exists(s.Repo.Path(layout.Proxy, ".env")) {
		return errors.New("the stack isn't set up yet — run the setup first (dashboard, or hsctl setup), then set up remote access")
	}
	c := s.settings()
	was, wasAt := c.ControlPlane, c.VPSProvider
	o.merge(&c)
	s.Store.Normalize(&c)
	if c.ControlPlane == "" {
		return fmt.Errorf("choose where the control plane runs: --on %s", strings.Join(config.ControlPlanes, "|"))
	}
	if c.AppDomain == "" {
		return errors.New("choose the base the app names live under: --app-domain home.example.com")
	}
	check := c
	check.VPN = true // the VPN settings are needed from here on, whether the mode is on yet or not
	if err := config.Validate(check); err != nil {
		return err
	}
	if c.SelfHosted() && (c.ACMEEmail == "" || strings.HasSuffix(c.ACMEEmail, "@example.com")) {
		return errors.New("give your email address (--email): it becomes the control plane's owner login and the certificates' contact")
	}
	if was != "" && was != c.ControlPlane {
		if (was == config.OnCloud) == (c.ControlPlane == config.OnCloud) {
			return fmt.Errorf("the control plane already runs on the %s — move it with: hsctl controlplane move --to %s", was, c.ControlPlane)
		}
		if names := s.LoadState().Names; len(names) > 0 {
			return fmt.Errorf("%s runs on another server and is reached over the VPN that a rebuild replaces. "+
				"Bring every app home first (hsctl apps where; sudo hsctl apps move <app> --to homeserver)", s.movedWords(names))
		}
		if !o.Rebuild {
			return fmt.Errorf("switching between NetBird Cloud and your own control plane is a rebuild, not a move: " +
				"NetBird Cloud has no export, so every person signs each device in again and this server gets a new " +
				"VPN address. Run it again with --rebuild to go ahead")
		}
		if err := s.forgetNetwork(c.ControlPlane == config.OnCloud); err != nil {
			return err
		}
	}
	if c.ControlPlane == config.OnVPS {
		if _, err := provider.Load(s.providersDir(), c.VPSProvider); err != nil {
			return err
		}
		if was == config.OnVPS && wasAt != c.VPSProvider && s.TF.Applied(infra.Root(wasAt)) {
			return fmt.Errorf("the control plane runs on a server at %s — to have it at %s instead, move it there: "+
				"hsctl controlplane move --to vps --provider %s", wasAt, c.VPSProvider, c.VPSProvider)
		}
		if err := s.noStray(c.VPSProvider); err != nil {
			return err
		}
		if _, err := s.needProvider(c); err != nil {
			return err
		}
	}
	if err := s.Store.Save(c); err != nil {
		return err
	}

	var err error
	switch c.ControlPlane {
	case config.OnCloud:
		err = s.setupCloud(c, o.Confirm)
	default:
		err = s.setupSelfHosted(c, o.Confirm)
	}
	if err != nil {
		return err
	}
	s.say("\nRemote access is set up. On each device: install NetBird, set the server to")
	s.say("  %s", c.ManagementURL())
	s.say("and sign in. The apps are then at:")
	for _, h := range vpn.Hosts(c) {
		s.say("  https://%s", h)
	}
	if c.ControlPlane == config.OnCloud {
		s.say("\nIn NetBird's dashboard, put each person's devices in the group \"family\" (Team → Users →")
		s.say("auto-assigned groups): only that group resolves the app names and may reach this server.")
	}
	s.say("\nOn the home network, https://%s and the app ports work as before.", c.ServerIP)
	return nil
}

// forgetNetwork drops what belongs to the control plane being left behind: Terraform's record of
// its groups and keys (they don't exist on the new one) and this box's identity on it. The token
// goes too when it was hsctl's own on the control plane being left; one stored for NetBird Cloud,
// which only the operator can make, is what the rebuild is about to use (keepToken).
func (s *Service) forgetNetwork(keepToken bool) error {
	state := s.Repo.Path(infra.Folder, "state", string(infra.NetBird), "terraform.tfstate")
	if fsutil.Exists(state) {
		if err := os.Rename(state, state+".before-"+time.Now().Format("20060102-150405")); err != nil {
			return err
		}
	}
	if fsutil.Exists(s.Repo.Path(layout.NetBirdClient, ".env")) {
		_ = s.Local.Docker(layout.NetBirdClient, nil, s.Out, s.Err, "compose", "down", "-v")
		_ = os.Remove(s.Repo.Path(layout.NetBirdClient, ".env"))
	}
	drop := []string{envNetBirdURL}
	if !keepToken {
		drop = append(drop, envNetBird)
	}
	_, err := envfile.RemoveKeys(s.envPath(), drop...)
	return err
}

func (s *Service) setupCloud(c config.Settings, confirm string) error {
	if err := s.needTokens(Cloudflare, NetBird); err != nil {
		return err
	}
	s.say("== NetBird Cloud: groups, the access policy and the VPN-only zone %s ==", c.AppDomain)
	target := apiTarget{url: c.NetBirdURL}
	out, err := s.applyNetBird(c, target, s.joinedAddr(c), confirm)
	if err != nil {
		return err
	}
	return s.finish(c, target, out, confirm)
}

// joinedAddr is this box's VPN address when it's already on c's control plane, else "". The app
// names keep pointing at it through a repeated setup, instead of vanishing until the end.
func (s *Service) joinedAddr(c config.Settings) string {
	kv, _ := envfile.Read(s.Repo.Path(layout.NetBirdClient, ".env"))
	if kv["NB_MANAGEMENT_URL"] != c.ManagementURL() {
		return ""
	}
	addr, _ := s.Local.VPNAddr()
	return addr
}

func (s *Service) setupSelfHosted(c config.Settings, confirm string) error {
	if err := s.needTokens(Cloudflare); err != nil {
		return err
	}
	st := s.LoadState()
	if c.ControlPlane == config.OnVPS {
		var err error
		if st, err = s.ensureVPS(c, confirm); err != nil {
			return err
		}
	}
	site, done, err := s.site(c, st)
	if err != nil {
		return err
	}
	defer done()

	s.say("== the control plane on %s ==", site.Host.Name())
	token := s.env()[envNetBird]
	fresh := token == "" || !controlplane.Bootstrapped(site.Source)
	if err := site.Deploy(s.options(c), fresh); err != nil {
		return err
	}
	if err := site.Up(); err != nil {
		return err
	}
	api := site.API()
	if err := api.WaitReady(3 * time.Minute); err != nil {
		return err
	}
	if fresh {
		owner := controlplane.NewOwner(c.ACMEEmail)
		setup, err := api.Bootstrap(owner)
		switch {
		case errors.Is(err, controlplane.ErrSetupDone):
			return errors.New("this control plane already has an owner, but hsctl has no token for it. " +
				"Create an access token in its dashboard and store it: hsctl infra token netbird --file <file>")
		case setup.Token == "":
			return err
		}
		// The setup call works once: keep its token before anything else can fail.
		if serr := s.setEnv(envNetBird, setup.Token); serr != nil {
			return serr
		}
		s.say("\nThe control plane's owner login (shown once — save it now):")
		s.say("  email:    %s", owner.Email)
		s.say("  password: %s\n", owner.Password)
		if err != nil {
			return err
		}
		if err := site.Deploy(s.options(c), false); err != nil {
			return err
		}
		if err := site.Up(); err != nil {
			return err
		}
		if err := api.WaitReady(2 * time.Minute); err != nil {
			return err
		}
	}

	// NetBird starts out letting every device reach every other; the policies hsctl declares are
	// to be the only ones. (Done at the bootstrap too; this catches a run that stopped there.)
	if _, err := api.RemoveDefaultPolicy(s.env()[envNetBird]); err != nil {
		return err
	}

	ip, err := s.point(c, st, confirm)
	if err != nil {
		return err
	}
	if err := s.waitPublic(c, ip, site.RetryCertificate); err != nil {
		return err
	}

	s.say("== NetBird: groups, access policies, setup keys and the VPN-only zone %s ==", c.AppDomain)
	target := apiTarget{site: site}
	out, err := s.applyNetBird(c, target, s.joinedAddr(c), confirm)
	if err != nil {
		return err
	}
	return s.finish(c, target, out, confirm)
}

// finish joins this box (and the VPS) to the VPN, points the app names at this box, and switches
// Caddy's VPN sites on.
func (s *Service) finish(c config.Settings, target apiTarget, out map[string]any, confirm string) error {
	s.say("== this server joins the VPN ==")
	key, _ := out["homeserver_setup_key"].(string)
	addr, err := s.join(s.Local, false, c.ManagementURL(), key, "homeserver")
	if errors.Is(err, errJoin) {
		// The key was used up or ran out (they last a week): make a new one and try once more.
		s.say("the setup key didn't work (used or expired) — making a new one")
		if out, err = s.applyNetBird(c, target, s.joinedAddr(c), confirm, "netbird_setup_key.homeserver"); err != nil {
			return err
		}
		key, _ = out["homeserver_setup_key"].(string)
		addr, err = s.join(s.Local, false, c.ManagementURL(), key, "homeserver")
	}
	if err != nil {
		return err
	}
	s.say("this server's VPN address: %s", addr)

	upstream := ""
	switch c.ControlPlane {
	case config.OnHomeserver:
		upstream = "host.docker.internal:" + strconv.Itoa(controlplane.AdminPort)
	case config.OnVPS:
		s.say("== the VPS joins the VPN (so this server can reach its admin dashboard) ==")
		if upstream, err = s.joinVPS(c, target, out, addr, confirm); err != nil {
			return err
		}
	}

	s.say("== the app names point at this server, on the VPN only ==")
	if _, err := s.applyNetBird(c, target, addr, confirm); err != nil {
		return err
	}
	return s.serve(c, upstream)
}

// joinVPS joins the VPS the control plane runs on to the VPN, with the setup key in out (infra/
// netbird's outputs) or, when that one was used up or ran out, a new one. It returns where this
// box then reaches the admin listener: the VPS's VPN address.
func (s *Service) joinVPS(c config.Settings, target apiTarget, out map[string]any, homeserverIP, confirm string) (string, error) {
	key, _ := out["controlplane_setup_key"].(string)
	addr, err := s.join(target.site.Host, true, c.ManagementURL(), key, "controlplane")
	if errors.Is(err, errJoin) {
		if out, err = s.applyNetBird(c, target, homeserverIP, confirm, "netbird_setup_key.controlplane[0]"); err != nil {
			return "", err
		}
		key, _ = out["controlplane_setup_key"].(string)
		addr, err = s.join(target.site.Host, true, c.ManagementURL(), key, "controlplane")
	}
	if err != nil {
		return "", err
	}
	return net.JoinHostPort(addr, strconv.Itoa(controlplane.AdminPort)), nil
}

// serve switches Caddy's VPN sites on (or re-applies them), with the admin dashboard's upstream.
func (s *Service) serve(c config.Settings, upstream string) error {
	caddyEnv := s.Repo.Path(layout.Proxy, ".env")
	if upstream == "" {
		if _, err := envfile.RemoveKeys(caddyEnv, "NETBIRD_ADMIN_UPSTREAM"); err != nil {
			return err
		}
	} else if err := envfile.Set(caddyEnv, "NETBIRD_ADMIN_UPSTREAM", upstream); err != nil {
		return err
	}
	s.say("== Caddy serves the app names, with public certificates ==")
	return s.VPN.Enable(vpn.EnableOptions{AppDomain: c.AppDomain, Token: s.env()[envCloudflare]})
}

// ---- the pieces --------------------------------------------------------------

// options are the bundle's settings where c puts it: on the homeserver or on a VPS.
func (s *Service) options(c config.Settings) controlplane.Options {
	o := controlplane.Options{Domain: c.NetBirdDomain, AdminURL: "https://" + c.AdminHost(), Email: c.ACMEEmail}
	// The admin listener answers NetBird addresses, and the machine's own connections: those come
	// through Docker's port forward, from one of its gateways.
	from := []string{c.VPNRange, controlplane.Gateway + "/32"}
	if c.ControlPlane == config.OnVPS {
		o.HTTPSPort, o.AdminBind = 443, "0.0.0.0" // the provider's firewall never opens the admin port
		// While an app runs on the VPS, its front door has 443 on the VPS's NetBird address.
		o.HTTPSBind = s.LoadState().PublicBind
		o.AdminFrom = append(from, "172.17.0.1/32")
		return o
	}
	gw := s.bridgeGateway()
	// Published on Docker's bridge gateway only: reachable from this box and its containers
	// (Caddy, which serves it as netbird-admin.<app domain>), never from the LAN.
	o.HTTPSPort, o.AdminBind = HomeserverHTTPSPort, gw
	from = append(from, gw+"/32")
	if out, err := s.Docker.Output(s.Repo.Root, "network", "inspect", layout.EdgeNetwork, "-f", "{{range .IPAM.Config}}{{.Subnet}} {{end}}"); err == nil {
		for _, f := range strings.Fields(out) {
			if config.ValidCIDR(f) == nil {
				from = append(from, f)
			}
		}
	}
	o.AdminFrom = from
	return o
}

// bridgeGateway is the address this box has on Docker's default bridge.
func (s *Service) bridgeGateway() string {
	if gw := s.Docker.BridgeGateway(); gw != "" {
		return gw
	}
	return "172.17.0.1"
}

// site is the control plane's bundle where c puts it. For a VPS it opens the SSH connection; done closes it.
func (s *Service) site(c config.Settings, st State) (*controlplane.Site, func(), error) {
	source := s.Repo.Path(controlplane.Folder)
	if c.ControlPlane == config.OnVPS {
		srv := st.Servers[c.VPSProvider]
		if srv.IP == "" {
			return nil, nil, errors.New("there's no VPS yet (hsctl has no address for one)")
		}
		h, done, err := s.ConnectVPS(srv.IP, srv.User)
		if err != nil {
			return nil, nil, err
		}
		return &controlplane.Site{Host: h, Remote: true, Source: source, Out: s.Out, Err: s.Err,
			Admin: net.JoinHostPort("127.0.0.1", strconv.Itoa(controlplane.AdminPort))}, done, nil
	}
	gw := s.bridgeGateway()
	return &controlplane.Site{Host: s.Local, Source: source, Out: s.Out, Err: s.Err,
		Admin: net.JoinHostPort(gw, strconv.Itoa(controlplane.AdminPort))}, func() {}, nil
}

// apply shows a plan and carries it out. A plan that deletes or replaces something goes ahead
// only when every loss is one hsctl itself asked for (expected), or the operator typed confirm.
func (s *Service) apply(p *infra.Plan, confirm string, expected func(infra.Change) bool) error {
	if p.Empty() {
		return nil
	}
	for _, line := range p.Sentences() {
		s.say("  - %s", line)
	}
	if expected != nil && !slices.ContainsFunc(p.Losses(), func(c infra.Change) bool { return !expected(c) }) {
		confirm = p.Confirmation()
	}
	return s.TF.Apply(p.Root, confirm)
}

// vpsVars are the variables every provider's Terraform takes, but for the two that depend on this
// box (its SSH key and its address). Without a plan, the provider's own default applies.
func (s *Service) vpsVars(c config.Settings, prov provider.Provider) map[string]any {
	vars := map[string]any{"region": c.VPSRegion, "name": VPSName}
	if plan := c.VPSPlan; plan != "" {
		vars["plan"] = plan
	} else if plan := prov.Plan(); plan != "" {
		vars["plan"] = plan
	}
	return vars
}

func orDefault(v any) string {
	if s, _ := v.(string); s != "" {
		return s
	}
	return "the provider's default"
}

// ensureVPS creates the server (or brings its firewall up to date with this line's current
// address) and records where it is.
func (s *Service) ensureVPS(c config.Settings, confirm string) (State, error) {
	st := s.LoadState()
	prov, err := s.needProvider(c)
	if err != nil {
		return st, err
	}
	root := infra.Root(prov.ID)
	vars := s.vpsVars(c, prov)
	s.say("== the VPS (%s, %s, plan %s) ==", prov.Name, c.VPSRegion, orDefault(vars["plan"]))
	ip, err := s.PublicIP()
	if err != nil {
		return st, err
	}
	pub, err := s.keys().Public()
	if err != nil {
		return st, err
	}
	vars["ssh_public_key"], vars["ssh_from"] = pub, []string{ip + "/32"}
	p, err := s.TF.Plan(root, vars)
	if err != nil {
		return st, err
	}
	if err := s.apply(p, confirm, nil); err != nil {
		return st, err
	}
	out, err := s.TF.Outputs(root)
	if err != nil {
		return st, err
	}
	srv := Server{Region: c.VPSRegion, Plan: c.VPSPlan}
	srv.IP, _ = out["ipv4"].(string)
	srv.User, _ = out["ssh_user"].(string)
	srv.Name, _ = out["name"].(string)
	if srv.User == "" {
		srv.User = sshUser
	}
	if srv.IP == "" {
		return st, errors.New("the server was created, but Terraform reports no address for it")
	}
	s.say("the VPS is at %s", srv.IP)
	if st.Servers == nil {
		st.Servers = map[string]Server{}
	}
	st.Servers[prov.ID] = srv
	return st, s.saveState(st)
}

// dnsVars are infra/dns's variables: the control plane's public record, naming ip. Its TTL is a
// minute, so a move is over for every device soon after.
func dnsVars(c config.Settings, ip string) map[string]any {
	return map[string]any{"zone": c.DNSZone, "name": c.NetBirdDomain, "ipv4": ip, "ttl": 60}
}

// point makes the public record name the machine the control plane is on, and returns that address.
func (s *Service) point(c config.Settings, st State, confirm string) (string, error) {
	ip := st.Servers[c.VPSProvider].IP
	if c.ControlPlane == config.OnHomeserver {
		var err error
		if ip, err = s.PublicIP(); err != nil {
			return "", err
		}
	}
	s.say("== the public DNS record %s → %s ==", c.NetBirdDomain, ip)
	p, err := s.TF.Plan(infra.DNS, dnsVars(c, ip))
	if err != nil {
		return "", err
	}
	// The record changing where it points is the whole idea; the provider may do it by replacing it.
	return ip, s.apply(p, confirm, func(ch infra.Change) bool { return ch.Type == "cloudflare_dns_record" && ch.Action == infra.Replace })
}

// waitPublic waits until devices can reach the control plane by its name: public DNS gives the
// new address, and a certificate from a public CA is served there. On the homeserver the check
// goes through the name itself, so it also proves the router forwards the port and lets this box
// reach its own public address.
//
// When the name resolves but no certificate is served yet, retry is called once: it makes the
// proxy ask for one now, instead of at the end of the back-off earlier failures left it in.
func (s *Service) waitPublic(c config.Settings, ip string, retry func() error) error {
	s.say("waiting for %s to answer at %s with a public certificate…", c.NetBirdDomain, ip)
	addr := net.JoinHostPort(ip, "443")
	deadline := time.Now().Add(s.Settle)
	var dnsOK bool
	var certErr error
	for {
		if !dnsOK {
			addrs, _ := s.Resolve(c.NetBirdDomain)
			dnsOK = slices.Contains(addrs, ip)
		}
		if dnsOK {
			if certErr = s.CheckCert(addr, c.NetBirdDomain); certErr == nil {
				return nil
			}
			if retry != nil {
				if err := retry(); err != nil {
					return err
				}
				retry = nil
			}
		}
		if time.Now().After(deadline) {
			break
		}
		time.Sleep(min(5*time.Second, s.Settle/20+time.Millisecond))
	}
	if !dnsOK {
		return fmt.Errorf("public DNS still doesn't give %s for %s after %s — check the record in your DNS provider, then finish with: hsctl controlplane setup", ip, c.NetBirdDomain, s.Settle)
	}
	if c.ControlPlane == config.OnHomeserver {
		return fmt.Errorf("%s doesn't answer from the internet with a public certificate (%v).\n"+
			"On your router, forward TCP 443 → %s:%d and UDP 3478 → %s:3478, and make sure it lets this box reach "+
			"its own public address (NAT loopback). If your provider puts you behind CGNAT (no public IPv4 of your own), "+
			"the control plane can't run here: use a VPS or NetBird Cloud instead", c.NetBirdDomain, certErr, c.ServerIP, HomeserverHTTPSPort, c.ServerIP)
	}
	return fmt.Errorf("%s doesn't answer at %s with a public certificate: %v", c.NetBirdDomain, ip, certErr)
}

// apiTarget is the control plane's REST API as Terraform reaches it: a URL (NetBird Cloud), or a
// site's admin listener, forwarded to a local port for the length of a run.
type apiTarget struct {
	url  string
	site *controlplane.Site
}

// applyNetBird applies infra/netbird and returns its outputs. homeserverIP is this box's VPN
// address once it has one (the app names then point at it); replace names resources to make anew.
// It leaves hsctl's own token, which the code makes, as the one stored.
func (s *Service) applyNetBird(c config.Settings, t apiTarget, homeserverIP, confirm string, replace ...string) (map[string]any, error) {
	url, owner := t.url, ""
	if t.site != nil {
		local, stop, err := remote.Forward(t.site.Host, t.site.Admin)
		if err != nil {
			return nil, err
		}
		defer stop()
		url = "http://" + local
		// Taken over by the code so the owner's devices land in the group that may use the apps.
		if owner, err = t.site.API().OwnerID(s.env()[envNetBird]); err != nil {
			return nil, err
		}
	}
	if err := s.setEnv(envNetBirdURL, url); err != nil {
		return nil, err
	}
	vars := map[string]any{"app_domain": c.AppDomain, "hosts": c.VPNHosts(), "homeserver_ip": homeserverIP,
		"control_plane_on_vps": c.ControlPlane == config.OnVPS, "owner_user_id": owner}
	// The apps that run on another server, whatever this apply is for: their names keep leading
	// there, and their servers keep their place on the VPN.
	maps.Copy(vars, s.LoadState().hosting())
	// hsctl's own token lasts a year: renew it in the month before it runs out.
	if s.TF.Applied(infra.NetBird) {
		if out, err := s.TF.Outputs(infra.NetBird); err == nil {
			if exp, _ := out["hsctl_token_expires"].(string); exp != "" {
				if when, err := time.Parse(time.RFC3339, exp); err == nil && time.Until(when) < 30*24*time.Hour {
					replace = append(replace, "netbird_token.hsctl")
				}
			}
		}
	}
	var p *infra.Plan
	var err error
	if len(replace) > 0 {
		p, err = s.TF.PlanReplacing(infra.NetBird, vars, replace...)
	} else {
		p, err = s.TF.Plan(infra.NetBird, vars)
	}
	if err != nil {
		return nil, err
	}
	expected := func(ch infra.Change) bool {
		// What was asked to be made anew, and the VPS's group, policy and key going once the
		// control plane has left it.
		// And what follows an app from server to server: its name's record, and the group, key
		// and policy of the servers that host apps.
		return slices.Contains(replace, ch.Address) ||
			(c.ControlPlane != config.OnVPS && strings.Contains(ch.Address, "controlplane")) ||
			strings.Contains(ch.Address, "app_server") || strings.HasPrefix(ch.Address, "netbird_dns_record.app[")
	}
	if err := s.apply(p, confirm, expected); err != nil {
		return nil, err
	}
	out, err := s.TF.Outputs(infra.NetBird)
	if err != nil {
		return nil, err
	}
	if tok, _ := out["hsctl_token"].(string); tok != "" && tok != s.env()[envNetBird] {
		if err := s.setEnv(envNetBird, tok); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// errJoin is a machine that didn't come up on the VPN with the key it was given.
var errJoin = errors.New("didn't join the VPN")

// join connects a machine to the VPN with a setup key and returns the address NetBird gave it.
// A machine already on this control plane is left alone. pushCompose is set for a VPS, which has
// no checkout to take the project's compose file from.
func (s *Service) join(h remote.Host, pushCompose bool, url, key, hostname string) (string, error) {
	local := !pushCompose
	if local {
		kv, _ := envfile.Read(s.Repo.Path(layout.NetBirdClient, ".env"))
		if kv["NB_MANAGEMENT_URL"] == url {
			if addr, _ := h.VPNAddr(); addr != "" {
				return addr, nil
			}
		} else if kv["NB_MANAGEMENT_URL"] != "" {
			// An identity made for another control plane means nothing to this one.
			_ = h.Docker(layout.NetBirdClient, nil, s.Out, s.Err, "compose", "down", "-v")
		}
	} else if addr, _ := h.VPNAddr(); addr != "" {
		return addr, nil
	}
	if key == "" {
		return "", fmt.Errorf("%s: no setup key to join with: %w", h.Name(), errJoin)
	}
	env := fmt.Sprintf("NB_MANAGEMENT_URL=%s\nNB_SETUP_KEY=%s\nNB_HOSTNAME=%s\n", url, key, hostname)
	if local {
		// Whatever else is in the file stays: the image an update pinned the client to, above all.
		kv, _ := envfile.Read(s.Repo.Path(layout.NetBirdClient, ".env"))
		for _, k := range slices.Sorted(maps.Keys(kv)) {
			if !strings.HasPrefix(k, "NB_") {
				env += k + "=" + kv[k] + "\n"
			}
		}
	}
	files := map[string]string{".env": env}
	if pushCompose {
		b, err := os.ReadFile(filepath.Join(s.Repo.Root, layout.NetBirdClient, "docker-compose.yml"))
		if err != nil {
			return "", err
		}
		files["docker-compose.yml"] = string(b)
	}
	if err := h.Write(layout.NetBirdClient, files); err != nil {
		return "", err
	}
	if err := h.Docker(layout.NetBirdClient, nil, s.Out, s.Err, "compose", "up", "-d", "--quiet-pull", "--force-recreate"); err != nil {
		return "", fmt.Errorf("starting NetBird's client on %s: %w", h.Name(), err)
	}
	deadline := time.Now().Add(s.JoinWait)
	for {
		if addr, err := h.VPNAddr(); err == nil && addr != "" {
			return addr, nil
		}
		if time.Now().After(deadline) {
			return "", fmt.Errorf("%s got no VPN address within %s (see: docker logs netbird-client): %w", h.Name(), s.JoinWait, errJoin)
		}
		time.Sleep(min(2*time.Second, s.JoinWait/20+time.Millisecond))
	}
}
