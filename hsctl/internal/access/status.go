package access

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/Rishikesh01/homeserver/hsctl/internal/config"
	"github.com/Rishikesh01/homeserver/hsctl/internal/envfile"
	"github.com/Rishikesh01/homeserver/hsctl/internal/infra"
	"github.com/Rishikesh01/homeserver/hsctl/internal/layout"
	"github.com/Rishikesh01/homeserver/hsctl/internal/vpn"
)

// Overview is remote access at a glance, for `hsctl controlplane status` and the dashboard. It
// reads only what's on this box (no SSH, no provider calls), so it's cheap enough for a page load.
type Overview struct {
	Settings config.Settings
	// Where is Settings.ControlPlane in words; "" while remote access isn't set up.
	Where string
	// URL is what devices connect to.
	URL string
	// Tokens says which tokens are stored.
	Tokens map[Token]bool
	// VPNAddr is this box's address on the VPN, "" while it hasn't joined.
	VPNAddr string
	// Client and Server are the containers' states ("running", "exited", "" when there is none).
	Client, Server string
	// AddressChanged says that this line's public address is no longer the one the VPS accepts
	// SSH from, in words for the operator; "" when it is, or when that can't be told.
	AddressChanged string
	// VPSIP is the address of the VPS the control plane runs on, when it runs on one.
	VPSIP string
	// Old is the VPS the control plane left at the last move, and OldProvider where that is.
	Old         Server
	OldProvider string
	// Previous is where the control plane was before the last move; OldName is what to type to
	// delete that copy.
	Previous, OldName, MovedAt string
	// Hosts are the app names.
	Hosts []string
	// Providers are the VPS providers; Provider is the chosen one's name.
	Providers []ProviderStatus
	Provider  string
	// Link is this server's connection to the VPN as its client reports it right now.
	Link Link
	// Unfinished: the setup at the place the settings name never got to the end (State.Unfinished).
	Unfinished bool
	// Stray are the providers where a server hsctl made stands that nothing uses: neither the
	// control plane nor its kept old copy is on it. It costs money all the same.
	Stray []string
}

// Link is this server's live connection to the VPN: what its NetBird client says when asked, not
// what was true when it joined. An address on the VPN interface only shows it joined once.
type Link struct {
	// Known is false when the client couldn't be asked (it isn't running, or didn't answer).
	Known bool
	// Connected: the client is up and talking to the control plane. Management and Signal are
	// the two services that takes.
	Connected, Management, Signal bool
	// Problem is what the client says is wrong, "" when nothing is.
	Problem string
	// Peers are the devices this server may talk to; PeersConnected those with a tunnel up now
	// (tunnels are opened on demand, so an idle device isn't counted).
	Peers, PeersConnected int
}

// Words says the link in a few words, for the status line.
func (l Link) Words() string {
	switch {
	case !l.Known:
		return "unknown (its client didn't answer)"
	case l.Connected && l.Peers == 0:
		return "connected to the control plane, no other devices yet"
	case l.Connected:
		return fmt.Sprintf("connected to the control plane, %d of %d devices have a tunnel up", l.PeersConnected, l.Peers)
	case l.Problem != "":
		return "NOT connected: " + l.Problem
	default:
		return "NOT connected to the control plane"
	}
}

// askClient is how long the client gets to answer.
const askClient = 6 * time.Second

// link asks this server's NetBird client for its status.
func (s *Service) link() Link {
	cmd := s.Docker.Command(s.Repo.Root, "exec", layout.NetBirdClient, "netbird", "status", "--json")
	var out bytes.Buffer
	cmd.Stdout = &out
	if err := cmd.Start(); err != nil {
		return Link{}
	}
	kill := time.AfterFunc(askClient, func() { _ = cmd.Process.Kill() })
	err := cmd.Wait()
	kill.Stop()
	if err != nil {
		return Link{}
	}
	var st struct {
		DaemonStatus string `json:"daemonStatus"`
		Management   struct {
			Connected bool   `json:"connected"`
			Error     string `json:"error"`
		} `json:"management"`
		Signal struct {
			Connected bool   `json:"connected"`
			Error     string `json:"error"`
		} `json:"signal"`
		Peers struct {
			Total     int `json:"total"`
			Connected int `json:"connected"`
		} `json:"peers"`
	}
	if json.Unmarshal(out.Bytes(), &st) != nil {
		return Link{}
	}
	l := Link{Known: true, Management: st.Management.Connected, Signal: st.Signal.Connected,
		Peers: st.Peers.Total, PeersConnected: st.Peers.Connected}
	l.Connected = l.Management && l.Signal
	switch {
	case l.Connected:
	case st.Management.Error != "":
		l.Problem = "the control plane doesn't answer (" + st.Management.Error + ")"
	case !l.Management:
		l.Problem = "the control plane doesn't answer"
	case st.Signal.Error != "":
		l.Problem = "its signal service doesn't answer (" + st.Signal.Error + ")"
	default:
		l.Problem = "the control plane's signal service doesn't answer"
	}
	return l
}

var whereWords = map[string]string{
	config.OnHomeserver: "on this server",
	config.OnVPS:        "on a VPS",
	config.OnCloud:      "at NetBird Cloud",
}

// Where is where the control plane runs: "" (not set up), homeserver, vps or cloud.
func (s *Service) Where() string { return s.settings().ControlPlane }

// Overview gathers the overview.
func (s *Service) Overview() Overview {
	c := s.settings()
	st := s.LoadState()
	o := Overview{Settings: c, Where: whereWords[c.ControlPlane], Tokens: map[Token]bool{},
		Previous: st.Previous, Old: st.Old(), OldProvider: st.PreviousProvider, OldName: s.OldName(), MovedAt: st.MovedAt}
	for _, t := range Tokens {
		o.Tokens[t] = s.HasToken(t)
	}
	if c.ControlPlane == config.OnVPS {
		o.VPSIP = st.Servers[c.VPSProvider].IP
	}
	o.AddressChanged = s.addressChangedLately()
	o.Providers = s.Providers()
	o.Provider = c.VPSProvider
	o.Unfinished = st.Unfinished
	for _, p := range o.Providers {
		if p.Chosen {
			o.Provider = p.Name
		}
		current := c.ControlPlane == config.OnVPS && p.ID == c.VPSProvider
		old := st.Previous == config.OnVPS && p.ID == st.PreviousProvider
		if p.InUse && !current && !old {
			o.Stray = append(o.Stray, p.ID)
		}
	}
	if c.ControlPlane == "" {
		return o
	}
	o.URL = c.ManagementURL()
	o.VPNAddr, _ = s.Local.VPNAddr()
	o.Client = s.Docker.ContainerState(layout.NetBirdClient)
	if o.Client == "running" {
		o.Link = s.link()
	}
	if c.ControlPlane == config.OnHomeserver {
		o.Server = s.Docker.ContainerState("netbird-server")
	}
	if c.AppDomain != "" {
		o.Hosts = vpn.Hosts(c)
	}
	return o
}

// Status prints the overview.
func (s *Service) Status() error {
	o := s.Overview()
	stray := func() {
		for _, id := range o.Stray {
			s.say("\nA server hsctl made stands at %s and nothing uses it. It costs money until it's deleted: hsctl infra destroy %s", id, id)
		}
	}
	if o.Where == "" {
		s.say("Remote access isn't set up: the apps are on the home network only.")
		s.say("Set it up on the dashboard's Remote access page, or with: hsctl controlplane setup --on %s", strings.Join(config.ControlPlanes, "|"))
		stray()
		return nil
	}
	if o.Unfinished {
		s.say("Remote access is NOT set up yet: the setup of the control plane %s never got to the end.", o.Where)
		s.say("Finish it, or choose another place for it: hsctl controlplane setup --on %s\n", strings.Join(config.ControlPlanes, "|"))
	}
	if o.AddressChanged != "" {
		s.say("!! %s\n", o.AddressChanged)
	}
	s.say("The NetBird control plane runs %s.", o.Where)
	s.say("  devices connect to:   %s", o.URL)
	if o.Settings.ControlPlane == config.OnVPS {
		s.say("  the VPS:              %s (%s, %s, plan %s)", orNone(o.VPSIP), o.Provider, o.Settings.VPSRegion, orDefault(o.Settings.VPSPlan))
	}
	if o.Settings.ControlPlane == config.OnHomeserver {
		s.say("  its server here:      %s", orNone(o.Server))
	}
	s.say("  this server's client: %s", orNone(o.Client))
	s.say("  this server's VPN address: %s", orNone(o.VPNAddr))
	if o.Client == "running" {
		s.say("  its connection now:   %s", o.Link.Words())
	}
	var have []string
	for _, t := range Tokens {
		if o.Tokens[t] {
			have = append(have, string(t))
		}
	}
	if s.HasToken(CloudflareServers) {
		have = append(have, string(CloudflareServers))
	}
	for _, p := range o.Providers {
		if p.HasKeys {
			have = append(have, p.ID)
		}
	}
	s.say("  tokens stored:        %s", orNone(strings.Join(have, ", ")))
	if o.Previous != "" {
		s.say("\nThe control plane was %s until %s. That copy is stopped and kept:", whereWords[o.Previous], o.MovedAt)
		s.say("  go back to it:  hsctl controlplane rollback")
		s.say("  delete it:      hsctl controlplane remove-old --confirm %s", o.OldName)
	}
	stray()
	s.say("\nThe app names and their certificates: hsctl vpn status")
	return nil
}

func orNone(s string) string {
	if s == "" {
		return "none"
	}
	return s
}

// Start starts the control plane where the settings say it runs; Stop stops it there, keeping its
// data. Devices keep the tunnels they have while it's down, but nothing new connects.
func (s *Service) Start() error { return s.power(true) }

// Stop stops the control plane; see Start.
func (s *Service) Stop() error { return s.power(false) }

func (s *Service) power(on bool) error {
	c := s.settings()
	if !c.SelfHosted() {
		return errors.New("there's no control plane of your own to start or stop (it's NetBird Cloud's, or not set up)")
	}
	st := s.LoadState()
	if c.ControlPlane == config.OnVPS {
		// Starting or stopping never makes a server: one that isn't there costs money once it is.
		if !s.TF.Applied(infra.Root(c.VPSProvider)) {
			return fmt.Errorf("the settings put the control plane on a VPS at %s, but no server stands there: there's nothing to start "+
				"or stop. To make one: hsctl controlplane setup", c.VPSProvider)
		}
		var err error
		if st, err = s.ensureVPS(c, ""); err != nil {
			return err
		}
	}
	site, done, err := s.site(c, st)
	if err != nil {
		return err
	}
	defer done()
	if on {
		return site.Up()
	}
	return site.Stop()
}

// Rejoin gives this box a new place on the VPN: a fresh setup key, a fresh identity, and the app
// names pointed at the address it gets. For when its client lost its identity or was removed in
// NetBird's dashboard.
func (s *Service) Rejoin(confirm string) error {
	c := s.settings()
	if c.ControlPlane == "" {
		return errors.New("remote access isn't set up yet — set it up first: hsctl controlplane setup")
	}
	target := apiTarget{url: c.NetBirdURL}
	if c.SelfHosted() {
		st := s.LoadState()
		site, done, err := s.site(c, st)
		if err != nil {
			return err
		}
		defer done()
		target = apiTarget{site: site}
	}
	if err := s.needTokens(NetBird); err != nil {
		return err
	}
	// Without an address (the very state this is for) the names that lead here go for the moment
	// it takes to join: that is this command's own doing, and nothing to ask about.
	out, err := s.applyJoining(c, target, confirm, "netbird_setup_key.homeserver")
	if err != nil {
		return err
	}
	_ = s.Local.Docker(layout.NetBirdClient, nil, s.Out, s.Err, "compose", "down", "-v")
	// The place this box had is gone with its identity: left behind, it would stay in NetBird's
	// list as a device that never comes back, and the new one would get a numbered name.
	if _, err := s.peers(c, target).RemovePeer(s.token(), "homeserver"); err != nil {
		return err
	}
	key, _ := out["homeserver_setup_key"].(string)
	addr, err := s.joinFresh(c.ManagementURL(), key)
	if err != nil {
		return err
	}
	s.say("this server's VPN address: %s", addr)
	_, err = s.applyNetBird(c, target, addr, confirm)
	return err
}

// joinFresh joins this box with key whatever it was joined to before.
func (s *Service) joinFresh(url, key string) (string, error) {
	// join leaves a box alone that's already on this control plane; taking its settings away first
	// makes it start over.
	if _, err := envfile.RemoveKeys(s.Repo.Path(layout.NetBirdClient, ".env"), "NB_MANAGEMENT_URL"); err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	return s.join(s.Local, false, url, key, "homeserver")
}

// Preview plans every root the current settings use and returns what each would change, without
// applying anything. Roots that can't be planned yet (no token, no server to ask) say why.
func (s *Service) Preview() (map[infra.Root][]string, error) {
	c := s.settings()
	if c.ControlPlane == "" {
		return nil, errors.New("remote access isn't set up yet: choose where the control plane runs first")
	}
	out := map[infra.Root][]string{}
	note := func(r infra.Root, p *infra.Plan, err error) {
		switch {
		case err != nil:
			out[r] = []string{"couldn't be planned: " + err.Error()}
		case p.Empty():
			out[r] = []string{"nothing to change"}
		default:
			out[r] = p.Sentences()
		}
	}
	st := s.LoadState()
	if c.ControlPlane == config.OnVPS {
		root := infra.Root(c.VPSProvider)
		if prov, err := s.needProvider(c); err != nil {
			out[root] = []string{err.Error()}
		} else if ip, err := s.PublicIP(); err != nil {
			out[root] = []string{err.Error()}
		} else if pub, err := s.keys().Public(); err != nil {
			out[root] = []string{err.Error()}
		} else {
			vars := s.vpsVars(c, prov)
			vars["ssh_public_key"], vars["ssh_from"] = pub, []string{ip + "/32"}
			p, err := s.TF.Plan(root, vars)
			note(root, p, err)
		}
	}
	if c.SelfHosted() {
		ip := st.Servers[c.VPSProvider].IP
		var err error
		if c.ControlPlane == config.OnHomeserver {
			ip, err = s.PublicIP()
		}
		switch {
		case err != nil:
			out[infra.DNS] = []string{err.Error()}
		case ip == "":
			out[infra.DNS] = []string{fmt.Sprintf("Create the public DNS record %s → the VPS's address, once the VPS exists", c.NetBirdDomain)}
		// (Not needTokens: that hands Caddy's token to Terraform, and a preview writes nothing.)
		case !s.HasToken(Cloudflare):
			out[infra.DNS] = []string{"missing: " + tokenHelp[Cloudflare]}
		case s.env()[envCloudflare] == "":
			out[infra.DNS] = []string{"can't be planned yet: the Cloudflare token is stored for Caddy only so far. " +
				"hsctl controlplane setup hands it to Terraform as well"}
		default:
			p, err := s.TF.Plan(infra.DNS, dnsVars(c, ip))
			note(infra.DNS, p, err)
		}
	}
	return out, nil
}
