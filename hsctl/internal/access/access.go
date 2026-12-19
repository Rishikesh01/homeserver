// Package access is remote access as a whole: it sets up everything the apps need to be reachable
// from anywhere, and changes where NetBird's control plane runs afterwards.
//
// The control plane runs in one of three places, chosen per install and changeable later: on this
// box, on a VPS hsctl creates, or at NetBird Cloud. Whichever it is, the apps and their data stay
// on this box, every app keeps its own VPN-only name with a publicly trusted certificate, and
// LAN access at https://<ip>:<port> carries on untouched.
//
// What lives outside the box (the VPS, the public DNS record, NetBird's groups, policies and DNS
// zone) is Terraform code under infra/, applied through the infra package. The ordered, stateful
// steps Terraform is bad at (deploying the bundle, copying its data, joining the VPN) are done
// here, on this box or over SSH.
package access

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Rishikesh01/homeserver/hsctl/internal/config"
	"github.com/Rishikesh01/homeserver/hsctl/internal/controlplane"
	"github.com/Rishikesh01/homeserver/hsctl/internal/envfile"
	"github.com/Rishikesh01/homeserver/hsctl/internal/fsutil"
	"github.com/Rishikesh01/homeserver/hsctl/internal/infra"
	"github.com/Rishikesh01/homeserver/hsctl/internal/interrupt"
	"github.com/Rishikesh01/homeserver/hsctl/internal/layout"
	"github.com/Rishikesh01/homeserver/hsctl/internal/paths"
	"github.com/Rishikesh01/homeserver/hsctl/internal/provider"
	"github.com/Rishikesh01/homeserver/hsctl/internal/remote"
	"github.com/Rishikesh01/homeserver/hsctl/internal/vpn"
)

// Store loads and saves the settings.
type Store interface {
	Load() config.Settings
	Normalize(*config.Settings)
	Save(config.Settings) error
}

// Terraform plans and applies the roots under infra/ (infra.Runner).
type Terraform interface {
	Plan(root infra.Root, vars any) (*infra.Plan, error)
	PlanReplacing(root infra.Root, vars any, addrs ...string) (*infra.Plan, error)
	PlanDestroy(root infra.Root) (*infra.Plan, error)
	PlanDestroyBut(root infra.Root, keep func(address string) bool) (*infra.Plan, error)
	Apply(root infra.Root, confirm string) error
	Outputs(root infra.Root) (map[string]any, error)
	Applied(root infra.Root) bool
}

// Docker is the docker CLI on this box.
type Docker interface {
	remote.DockerCLI
	Require() error
	Output(dir string, args ...string) (string, error)
	BridgeGateway() string
	ContainerState(name string) string
}

// VPNMode switches Caddy's VPN sites on, and tells Caddy which apps run on another server
// (vpn.Service).
type VPNMode interface {
	Enable(vpn.EnableOptions) error
	Moved(away map[string]string) error
}

// Backup takes a snapshot before a move.
type Backup interface {
	Run() error
}

// Service is remote access for one repo.
type Service struct {
	Repo   paths.Repo
	Store  Store
	TF     Terraform
	Docker Docker
	VPN    VPNMode
	Backup Backup // nil: no backup before a move

	// Ask puts one question to a provider's API, with its keys: what its regions or plans are.
	Ask func(ctx context.Context, l *provider.Listing, keys map[string]string) ([]provider.Option, error)
	// PublicIP finds the address this box's line has on the internet.
	PublicIP func() (string, error)
	// ConnectVPS opens the SSH connection to the VPS at ip.
	ConnectVPS func(ip, user string) (remote.Host, func(), error)
	// Local is this box as a host for the NetBird projects.
	Local remote.Host
	// CheckCert verifies the certificate served for host at addr chains to a public CA.
	CheckCert func(addr, host string) error
	// Resolve asks public DNS for host's addresses.
	Resolve func(host string) ([]string, error)
	// CheckToken asks the NetBird API at url whether it accepts token (controlplane.ErrNoToken
	// when it doesn't).
	CheckToken func(url, token string) error
	// ServerBusy says why the VPS at ip can't be deleted yet (an app was moved onto it), nil when
	// nothing but the control plane lives there.
	ServerBusy func(ip string) error
	// AppServersAt lists the servers for apps made at a provider (hsctl server create): while there
	// is one, the provider's code is neither changed nor removed.
	AppServersAt func(provider string) []string
	// Servers opens the connection to a place an app can run on besides this box: "vps", or a
	// machine the operator registered (relocate.Service.Open).
	Servers func(place string) (AppServer, func(), error)
	// CheckDoor verifies that the front door of a server serves host with a certificate from a
	// public CA, on the server's VPN address addr.
	CheckDoor func(srv AppServer, addr, host string) error
	// JoinWait is how long a machine gets to come up on the VPN; Settle how long DNS and
	// certificates get.
	JoinWait, Settle time.Duration

	// Saved extracts the copy of the control plane that a snapshot holds and returns the folder it
	// is in, when it was fetched, and what deletes the extraction (backup.Service.ExtractControlPlane).
	Saved func(snapshot string) (dir, fetched string, cleanup func(), err error)
	// restoring: a restore has just put the data back (Restore). savedToken is the token hsctl
	// had when that copy was taken, "" when the copy doesn't say.
	restoring  bool
	savedToken string
	// cutOff, in a test, ends a move at the point it names as a kill would: nothing after it runs.
	cutOff   func(point string) bool
	addrMu   sync.Mutex
	addrAt   time.Time
	addrSaid string
	// sshWait is how long a connection to the VPS is waited for; 0 is the five minutes a server
	// that was just made needs.
	sshWait time.Duration

	// onInterrupt has a function run when the process is told to stop, until the function it
	// returns is called (interrupt.On).
	onInterrupt func(func(os.Signal)) func()

	Out, Err io.Writer
}

// New returns remote access for repo.
func New(repo paths.Repo, store Store, tf Terraform, dk Docker, mode VPNMode) *Service {
	s := &Service{Repo: repo, Store: store, TF: tf, Docker: dk, VPN: mode,
		PublicIP: publicIP, JoinWait: 2 * time.Minute, Settle: 10 * time.Minute,
		Out: os.Stdout, Err: os.Stderr}
	s.Local = remote.Local{Root: repo.Root, CLI: dk}
	s.onInterrupt = interrupt.On
	s.ServerBusy = func(string) error { return nil }
	s.AppServersAt = func(string) []string { return nil }
	s.Servers = func(place string) (AppServer, func(), error) {
		return nil, nil, fmt.Errorf("hsctl has no way to reach %s", place)
	}
	s.CheckDoor = checkDoor
	s.ConnectVPS = s.connectVPS
	s.Ask = func(ctx context.Context, l *provider.Listing, keys map[string]string) ([]provider.Option, error) {
		return l.Fetch(ctx, keys)
	}
	s.CheckCert = func(addr, host string) error {
		_, err := vpn.CheckCert(addr, host, nil, time.Now())
		return err
	}
	s.Resolve = func(host string) ([]string, error) {
		return vpn.PublicLookup("1.1.1.1:53", host)
	}
	s.CheckToken = func(url, token string) error {
		api := &controlplane.Client{AdminURL: strings.TrimRight(url, "/"), HTTP: &http.Client{Timeout: 20 * time.Second}}
		return api.CheckToken(token)
	}
	return s
}

func (s *Service) say(format string, a ...any) { fmt.Fprintf(s.Out, format+"\n", a...) }

// settings are the saved settings, with their gaps filled in.
func (s *Service) settings() config.Settings {
	c := s.Store.Load()
	s.Store.Normalize(&c)
	return c
}

// ---- tokens ----------------------------------------------------------------

// Token is one of the credentials Terraform runs with. They live in infra/.env (0600), reach
// Terraform as environment variables, and never leave this box or go into backups.
type Token string

// The tokens.
const (
	Cloudflare Token = "cloudflare" // DNS: the certificates' proof and the control plane's public record
	NetBird    Token = "netbird"    // NetBird's API: made by hsctl when self-hosted, pasted for NetBird Cloud
	// CloudflareServers is the DNS token the front door of another server proves the apps'
	// certificate with (hsctl apps move). It is the one token that leaves this box, which is why
	// it is its own: this box's Cloudflare token is never copied anywhere.
	CloudflareServers Token = "cloudflare-servers"
)

// Tokens are the tokens every install has, in the order the dashboard lists them. A VPS
// provider's keys are its own (see SetProviderKeys): which ones there are is the provider's say.
var Tokens = []Token{Cloudflare, NetBird}

// The keys in infra/.env.
const (
	envCloudflare = "CLOUDFLARE_API_TOKEN"
	envServers    = "CF_SERVERS_API_TOKEN"
	envNetBird    = "NB_PAT"
	envNetBirdURL = "NB_MANAGEMENT_URL"
	caddyToken    = "CF_API_TOKEN"
)

var netbirdPAT = regexp.MustCompile(`^nbp_[A-Za-z0-9]{20,}$`)

func (s *Service) envPath() string { return s.Repo.Path(infra.Folder, ".env") }

func (s *Service) env() map[string]string {
	kv, _ := envfile.Read(s.envPath())
	if kv == nil {
		kv = map[string]string{}
	}
	return kv
}

func (s *Service) setEnv(pairs ...string) error {
	if err := fsutil.MkdirAllOwned(s.Repo.Path(infra.Folder), 0755); err != nil {
		return err
	}
	for i := 0; i+1 < len(pairs); i += 2 {
		if err := envfile.Upsert(s.envPath(), pairs[i], pairs[i+1]); err != nil {
			return err
		}
	}
	return nil
}

// SetToken stores a token after checking its shape. Any name but cloudflare and netbird is a VPS
// provider's: its keys in the order its manifest lists them, separated by spaces or line breaks
// (or as NAME=value lines).
func (s *Service) SetToken(t Token, value string) error {
	value = strings.TrimSpace(value)
	switch t {
	case Cloudflare:
		if err := config.ValidDNSToken("cloudflare", value); err != nil {
			return err
		}
		// The other way round too: the servers' token must not become this box's own.
		if value == s.env()[envServers] {
			return errors.New("that is the token stored for the other servers. This server keeps one of its own, " +
				"so that taking theirs away takes nothing from it")
		}
		// Caddy proves the certificates with the same token.
		if p := s.Repo.Path(layout.Proxy, ".env"); fsutil.Exists(p) {
			if err := envfile.Set(p, caddyToken, value); err != nil {
				return err
			}
		}
		return s.setEnv(envCloudflare, value)
	case NetBird:
		if !netbirdPAT.MatchString(value) {
			return errors.New("that doesn't look like a NetBird access token (it starts with nbp_; " +
				"NetBird shows it once, when you create it under Team → Service Users or your own user)")
		}
		return s.setEnv(envNetBird, value)
	case CloudflareServers:
		if err := config.ValidDNSToken("cloudflare", value); err != nil {
			return err
		}
		// The whole point of a second token is that it isn't this box's own.
		if value == s.env()[envCloudflare] || value == s.caddyToken() {
			return errors.New("that is this server's own Cloudflare token. Another server gets a token of its own, " +
				"so that taking it away from that server takes nothing from this one: " + serversTokenHow)
		}
		return s.setEnv(envServers, value)
	}
	prov, err := provider.Load(s.providersDir(), string(t))
	if err != nil {
		return fmt.Errorf("unknown token %q — cloudflare, cloudflare-servers, netbird, or a VPS provider (hsctl infra providers)", t)
	}
	vals := map[string]string{}
	// NAME=value lines when the text starts with one of the provider's names; else the values in order.
	first, _, named := strings.Cut(value, "=")
	if named && slices.ContainsFunc(prov.Keys, func(k provider.Key) bool { return k.Env == strings.TrimSpace(first) }) {
		for _, line := range strings.Split(value, "\n") {
			if k, v, ok := strings.Cut(strings.TrimSpace(line), "="); ok {
				vals[strings.TrimSpace(k)] = envfile.Value(v)
			}
		}
	} else {
		f := strings.Fields(value)
		if len(f) != len(prov.Keys) {
			var names []string
			for _, k := range prov.Keys {
				names = append(names, strings.ToLower(k.Label))
			}
			return fmt.Errorf("%s takes %d value(s), in this order, separated by a space or a line break: %s",
				prov.Name, len(prov.Keys), strings.Join(names, ", "))
		}
		for i, k := range prov.Keys {
			vals[k.Env] = f[i]
		}
	}
	return s.SetProviderKeys(prov.ID, vals)
}

// ---- VPS providers -----------------------------------------------------------

func (s *Service) providersDir() string { return provider.Dir(s.Repo.Root) }

func (s *Service) keysPath(id string) string {
	return s.Repo.Path(infra.Folder, "state", id, infra.KeysFile)
}

// SetProviderKeys stores a VPS provider's keys (by variable name) after checking them against the
// provider's manifest. They live in the provider's own state folder, so its Terraform sees them
// and no other root does; like every token they stay on this box and out of backups.
func (s *Service) SetProviderKeys(id string, vals map[string]string) error {
	prov, err := provider.Load(s.providersDir(), id)
	if err != nil {
		return err
	}
	vals, err = prov.CheckKeys(vals)
	if err != nil {
		return err
	}
	for _, d := range []string{s.Repo.Path(infra.Folder, "state"), s.Repo.Path(infra.Folder, "state", id)} {
		if err := fsutil.MkdirAllOwned(d, 0700); err != nil {
			return err
		}
	}
	var b strings.Builder
	for _, k := range prov.Keys {
		// Single quotes: compose reads the value as it is, with no $ expansion.
		fmt.Fprintf(&b, "%s='%s'\n", k.Env, vals[k.Env])
	}
	if err := fsutil.WritePrivate(s.keysPath(id), b.String()); err != nil {
		return err
	}
	// The keys are what lets the provider be asked what it offers today.
	if err := s.RefreshProvider(id); err != nil {
		s.say("The keys are saved, but %v", err)
	}
	return nil
}

// HasProviderKeys reports whether every key the provider needs is stored.
func (s *Service) HasProviderKeys(prov provider.Provider) bool {
	kv, _ := envfile.Read(s.keysPath(prov.ID))
	for _, k := range prov.Keys {
		if kv[k.Env] == "" {
			return false
		}
	}
	return len(prov.Keys) > 0
}

// stray is a provider other than the ones in keep where a server of ours still stands, "" when
// there is none. Such a server would be left behind, costing money, by making another elsewhere.
func (s *Service) stray(keep ...string) string {
	for _, p := range provider.List(s.providersDir()) {
		if !slices.Contains(keep, p.ID) && s.TF.Applied(infra.Root(p.ID)) {
			return p.ID
		}
	}
	return ""
}

// noStray refuses to make a server at provider id while one that is neither the control plane's
// old place nor at id still stands: it would be left behind, and keep costing money.
func (s *Service) noStray(id string, keep ...string) error {
	st := s.LoadState()
	if st.Previous == config.OnVPS {
		keep = append(keep, st.PreviousProvider)
	}
	if other := s.stray(append(keep, id)...); other != "" {
		return fmt.Errorf("a server hsctl made earlier still stands at %s, and nothing uses it. Delete it first: hsctl infra destroy %s", other, other)
	}
	return nil
}

// needProvider returns the provider c names once it's ready to make a server: it exists and is
// usable, and its keys are stored.
func (s *Service) needProvider(c config.Settings) (provider.Provider, error) {
	prov, err := provider.Load(s.providersDir(), c.VPSProvider)
	if err != nil {
		return prov, err
	}
	if !s.HasProviderKeys(prov) {
		help := ""
		if prov.KeysHelp != "" {
			help = " " + prov.KeysHelp
		}
		return prov, fmt.Errorf("missing: the keys for %s.%s\nenter them on the dashboard's Remote access page, or with: hsctl infra token %s --file <file>",
			prov.Name, help, prov.ID)
	}
	// The region is checked against what the provider offers now: its list is asked for again when
	// it's old, or doesn't have the region (it may be new).
	has := func() bool {
		return slices.ContainsFunc(prov.Regions, func(o provider.Option) bool { return o.ID == c.VPSRegion })
	}
	if at := s.listed(&prov); c.VPSRegion != "" && prov.Live.Regions != nil && (time.Since(at) > ListingAge || !has()) {
		if err := s.RefreshProvider(prov.ID); err != nil {
			s.say("(%v — going by the last list)", err)
		}
		s.listed(&prov)
	}
	if len(prov.Regions) > 0 && c.VPSRegion != "" && !has() {
		var ids []string
		for _, o := range prov.Regions {
			ids = append(ids, o.ID)
		}
		return prov, fmt.Errorf("VPS_REGION %q isn't one of %s's regions — pick the one nearest home: %s", c.VPSRegion, prov.Name, strings.Join(ids, ", "))
	}
	return prov, nil
}

// needProviders is needProvider for each of sides that has the control plane on a VPS: the one a
// move leaves, and the one it goes to.
func (s *Service) needProviders(sides ...config.Settings) error {
	for _, side := range sides {
		if side.ControlPlane != config.OnVPS {
			continue
		}
		if _, err := s.needProvider(side); err != nil {
			return err
		}
	}
	return nil
}

// ProviderStatus is one VPS provider as the dashboard lists it.
type ProviderStatus struct {
	provider.Provider
	HasKeys bool // its keys are stored
	Chosen  bool // the settings name it
	InUse   bool // a server of ours stands there
	// ListedAt is when the provider itself last listed the regions and plans shown; the zero time
	// when they're the manifest's.
	ListedAt time.Time
	// ListErr is why the provider couldn't be asked the last time, "" when it could.
	ListErr string
}

// Providers lists the VPS providers.
func (s *Service) Providers() []ProviderStatus {
	c := s.settings()
	var out []ProviderStatus
	for _, p := range provider.List(s.providersDir()) {
		at, why := s.listedWhy(&p)
		out = append(out, ProviderStatus{Provider: p, HasKeys: s.HasProviderKeys(p), Chosen: p.ID == c.VPSProvider,
			InUse: s.TF.Applied(infra.Root(p.ID)), ListedAt: at, ListErr: why})
	}
	return out
}

// AddProvider installs a provider of your own from a folder's files (name -> content).
func (s *Service) AddProvider(id string, files map[string][]byte, replace bool) (provider.Provider, error) {
	// The name first, before it is used for anything: it becomes a folder and a Terraform root,
	// and "dns" and "netbird" are roots of hsctl's own (ValidID refuses them).
	if err := provider.ValidID(id); err != nil {
		return provider.Provider{}, err
	}
	if s.TF.Applied(infra.Root(id)) {
		return provider.Provider{}, fmt.Errorf("a server made by %s is still standing — delete it before changing the code that manages it: hsctl infra destroy %s", id, id)
	}
	if made := s.appServersAt(id); len(made) > 0 {
		return provider.Provider{}, fmt.Errorf("the server %s made by %s is still standing — delete it before changing the code that manages it: hsctl server destroy %s",
			made[0], id, made[0])
	}
	return provider.Install(s.providersDir(), id, files, replace)
}

// ForgetDestroyed drops what is recorded of a provider's server once it has been torn down: its
// address, and its pinned SSH host key — the next server may get the same address. When it was
// the control plane's old place, there is no old place any more: a rollback would make a new,
// empty server there and stop the control plane that works for it.
func (s *Service) ForgetDestroyed(id string) error {
	if s.TF.Applied(infra.Root(id)) {
		return nil
	}
	st := s.LoadState()
	srv, known := st.Servers[id]
	old := st.Previous == config.OnVPS && st.PreviousProvider == id
	if !known && !old {
		return nil
	}
	if srv.IP != "" {
		s.keys().Forget(srv.IP)
	}
	delete(st.Servers, id)
	if old {
		st.Previous, st.PreviousProvider, st.MovedAt = "", "", ""
		was := s.settings()
		was.ControlPlane, was.VPSProvider = config.OnVPS, id
		_ = os.Remove(s.stateAt(was)) // Terraform's state of the database that went with the server
	}
	c := s.settings()
	current := c.ControlPlane == config.OnVPS && c.VPSProvider == id
	// The copy the control plane left at its last move is what there is to go back to.
	kept := current && st.Previous != "" && !st.leftAlready(c)
	if known && current && !kept {
		// Nothing runs where the settings say: a setup may put the control plane somewhere else.
		st.Unfinished = true
	}
	if err := s.saveState(st); err != nil {
		return err
	}
	switch {
	case known && kept:
		// Its network lives on in that copy: the token, Terraform's record and this box's identity
		// are what a rollback picks up again.
		s.say("The control plane ran on that server and is gone with it. The copy it left at its last move is still kept (%s): "+
			"go back to it with: hsctl controlplane rollback --unreachable", s.oldWords(st))
	case known && current:
		// The control plane itself went with the server, and its network with it: hsctl's token
		// for it, Terraform's record of its groups and keys, and this box's identity on it mean
		// nothing to the one a new setup makes — which, with the token still stored, would never
		// be given its owner.
		if err := s.forgetNetwork(false); err != nil {
			return err
		}
		s.say("The control plane ran on that server and is gone with it. A new one, here or anywhere else: " +
			"hsctl controlplane setup --on " + strings.Join(config.ControlPlanes, "|") + " (every device signs in again).")
	}
	if s.TF.Applied(infra.DNS) && (current || old && !c.SelfHosted()) {
		s.say("The public DNS record %s still names the address that was just given back. A new setup points it at the new server; "+
			"to delete it instead: hsctl infra destroy dns", c.NetBirdDomain)
	}
	return nil
}

// CheckDestroy says what tearing down provider id's server takes along besides the server, for
// `hsctl infra destroy` to show before it asks: the control plane, when it runs there. It refuses
// while the copy the control plane left at its last move is still kept: that copy is the way back,
// and it would be of no use once this server's network is forgotten.
func (s *Service) CheckDestroy(id string) (warning string, err error) {
	c := s.settings()
	st := s.LoadState()
	if c.ControlPlane != config.OnVPS || c.VPSProvider != id || !s.TF.Applied(infra.Root(id)) {
		return "", nil
	}
	if st.Previous != "" && !st.leftAlready(c) {
		return "", fmt.Errorf("the control plane runs on the server at %s, and the copy it left at its last move is still kept (%s). "+
			"Go back to that copy first — hsctl controlplane rollback, with --unreachable if this server can't be reached — "+
			"and then delete this server with: hsctl controlplane remove-old.\n"+
			"To give up this control plane with everything on it instead, delete the kept copy first "+
			"(hsctl controlplane remove-old --confirm %s), then run this again", id, s.oldWords(st), s.OldName())
	}
	if st.Unfinished {
		return "", nil // nothing has joined it yet
	}
	return "The control plane runs on this server and goes with it: after a new setup, every person signs each device in again", nil
}

// RemoveProvider deletes a provider of your own, and its stored keys. It refuses while a server
// it made still stands: that server could then only be deleted by hand.
func (s *Service) RemoveProvider(id string) error {
	if err := provider.ValidID(id); err != nil {
		return err
	}
	if s.TF.Applied(infra.Root(id)) {
		return fmt.Errorf("a server made by %s is still standing — delete it first: hsctl infra destroy %s", id, id)
	}
	if made := s.appServersAt(id); len(made) > 0 {
		return fmt.Errorf("the server %s made by %s is still standing — delete it first: hsctl server destroy %s", made[0], id, made[0])
	}
	if err := provider.Remove(s.providersDir(), id); err != nil {
		return err
	}
	if err := os.Remove(s.keysPath(id)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// HasToken reports whether a token is stored. Cloudflare's also counts when only Caddy has it.
func (s *Service) HasToken(t Token) bool {
	kv := s.env()
	switch t {
	case Cloudflare:
		return kv[envCloudflare] != "" || s.caddyToken() != ""
	case NetBird:
		return kv[envNetBird] != ""
	case CloudflareServers:
		return kv[envServers] != ""
	}
	return false
}

func (s *Service) caddyToken() string {
	kv, _ := envfile.Read(s.Repo.Path(layout.Proxy, ".env"))
	return kv[caddyToken]
}

// needTokens fails, naming what's missing, unless every token in ts is stored. Cloudflare's is
// copied from Caddy's settings when only `hsctl vpn enable` was given it.
func (s *Service) needTokens(ts ...Token) error {
	var missing []string
	for _, t := range ts {
		if t == Cloudflare && s.env()[envCloudflare] == "" && s.caddyToken() != "" {
			if err := s.setEnv(envCloudflare, s.caddyToken()); err != nil {
				return err
			}
		}
		if !s.HasToken(t) {
			missing = append(missing, tokenHelp[t])
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("missing:\n  - %s\nenter them on the dashboard's Remote access page, or with: hsctl infra token <name> --file <file>",
			strings.Join(missing, "\n  - "))
	}
	return nil
}

var tokenHelp = map[Token]string{
	Cloudflare: "the Cloudflare API token (cloudflare): Zone → Zone → Read and Zone → DNS → Edit on your domain's zone",
	NetBird:    "a NetBird access token (netbird): create one in NetBird's dashboard",
}

// ---- state -----------------------------------------------------------------

// State is what hsctl remembers between runs that isn't a setting: where things were put. It
// lives beside Terraform's state and, like it, isn't in backups; everything in it can be found
// again from the providers.
type State struct {
	// unreadable is why the file couldn't be parsed: such a state is never saved (Check).
	unreadable error
	// Servers are the VPSs hsctl made, by provider (a folder under infra/providers/): the one the
	// control plane runs on, and during and after a move the one it left.
	Servers map[string]Server `json:"servers,omitempty"`
	// Previous is where the control plane was before the last move, kept stopped there with its
	// data so the move can be undone. "" once that's been deleted, or nothing ever moved.
	Previous string `json:"previous,omitempty"`
	// PreviousProvider is the provider of that place, when it's a VPS.
	PreviousProvider string `json:"previous_provider,omitempty"`
	// MovedAt is when the last move finished (RFC 3339).
	MovedAt string `json:"moved_at,omitempty"`

	// Names are the app names that lead somewhere other than this box: the name's first label
	// (vault) to the place its app runs on ("vps", or a registered server's name).
	Names map[string]string `json:"names,omitempty"`
	// Doors are the places that have a front door for such names, with the VPN address it answers
	// on ("" while the server is still joining).
	Doors map[string]string `json:"doors,omitempty"`
	// PublicBind are the addresses the control plane's public listener keeps to on its VPS while an
	// app's front door has port 443 on the VPS's NetBird address. Empty: every address, as always.
	PublicBind []string `json:"public_bind,omitempty"`

	// Unfinished is set while remote access has never been set up to the end at the place the
	// settings name: a first setup or a rebuild that hasn't finished yet, or one whose server was
	// torn down. Nothing there is worth moving, so a setup may choose another place instead, and
	// start a control plane afresh that no longer accepts hsctl's token. An install from before
	// this was recorded has it unset, and counts as finished.
	Unfinished bool `json:"unfinished,omitempty"`

	// Switching is set for the moment a move or a rollback records the control plane's new place:
	// the settings and this file are two files, and a run killed between them is finished from
	// this (FinishSwitch). Unset the rest of the time.
	Switching *Switch `json:"switching,omitempty"`
}

// Switch is a change of the control plane's place that was being recorded: it runs at To already
// (started and checked there), and is stopped at From, where its old copy is kept.
type Switch struct {
	From         string `json:"from"`
	FromProvider string `json:"from_provider,omitempty"`
	To           string `json:"to"`
	Provider     string `json:"provider,omitempty"`
	Region       string `json:"region,omitempty"`
	Plan         string `json:"plan,omitempty"`
	Rollback     bool   `json:"rollback,omitempty"` // the place gone back to keeps its own data
	At           string `json:"at"`
}

// Server is one VPS: where it is, and what it was made with.
type Server struct {
	IP     string `json:"ip,omitempty"`
	User   string `json:"user,omitempty"`
	Name   string `json:"name,omitempty"` // its name at the provider: what the operator types to delete it
	Region string `json:"region,omitempty"`
	Plan   string `json:"plan,omitempty"`
	// SSHFrom is this line's public address as the server's firewall was last told it: the one
	// address the server accepts SSH from. "" on a server made before this was recorded.
	SSHFrom string `json:"ssh_from,omitempty"`
}

// Old is the VPS the control plane left at the last move; the zero Server when it left this box.
func (st State) Old() Server {
	if st.Previous != config.OnVPS {
		return Server{}
	}
	return st.Servers[st.PreviousProvider]
}

func (s *Service) statePath() string { return s.Repo.Path(infra.Folder, "state", "access.json") }

// Check refuses a state file that is there and can't be read. Read as empty it would say no app's
// name was ever pointed anywhere and no server is on the VPN: the next change would point the
// moved apps' names back at this box and delete their servers' places on the VPN.
func Check(repo paths.Repo) error {
	path := repo.Path(infra.Folder, "state", "access.json")
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	var st State
	if err == nil {
		err = json.Unmarshal(b, &st)
	}
	if err != nil {
		return fmt.Errorf("%s, the record of what remote access has set up, can't be read (%v). "+
			"Nothing is done until it can: repair it or put it back from a copy", path, err)
	}
	return nil
}

// LoadState reads the state; a missing file is an empty state.
func (s *Service) LoadState() State {
	var st State
	if b, err := os.ReadFile(s.statePath()); err == nil {
		if err := json.Unmarshal(b, &st); err != nil {
			st = State{unreadable: err}
		}
	}
	if st.Names == nil {
		st.Names = map[string]string{}
	}
	if st.Doors == nil {
		st.Doors = map[string]string{}
	}
	return st
}

func (s *Service) saveState(st State) error {
	// Written over an unreadable file, what it recorded would be gone.
	if st.unreadable != nil {
		return Check(s.Repo)
	}
	if err := fsutil.MkdirAllOwned(s.Repo.Path(infra.Folder, "state"), 0700); err != nil {
		return err
	}
	b, _ := json.MarshalIndent(st, "", "  ")
	return fsutil.WritePrivate(s.statePath(), string(b)+"\n")
}

// ---- this box's place on the internet ---------------------------------------

// publicIP asks Cloudflare which IPv4 address this box's requests come from.
func publicIP() (string, error) {
	d := &net.Dialer{Timeout: 8 * time.Second}
	c := &http.Client{Timeout: 15 * time.Second, Transport: &http.Transport{
		DialContext: d.DialContext, ForceAttemptHTTP2: false}}
	resp, err := c.Get("https://1.1.1.1/cdn-cgi/trace")
	if err != nil {
		return "", fmt.Errorf("couldn't find this line's public IP address: %w", err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	for _, line := range bytes.Split(b, []byte("\n")) {
		if v, ok := bytes.CutPrefix(line, []byte("ip=")); ok {
			if ip := net.ParseIP(strings.TrimSpace(string(v))); ip != nil && ip.To4() != nil {
				return ip.String(), nil
			}
		}
	}
	return "", errors.New("couldn't find this line's public IPv4 address (no answer from 1.1.1.1)")
}

// VPSName is the server's name at the provider: what the operator types to delete it.
const VPSName = "homeserver-netbird"

// sshUser is the login to use when a provider's Terraform doesn't say (Debian's cloud images).
const sshUser = "admin"

// addressChangedLately is AddressChanged for a page that is drawn often: this line's address is
// asked for at most once in ten minutes.
func (s *Service) addressChangedLately() string {
	s.addrMu.Lock()
	defer s.addrMu.Unlock()
	if s.addrAt.IsZero() || time.Since(s.addrAt) > 10*time.Minute {
		s.addrSaid, s.addrAt = s.AddressChanged(), time.Now()
	}
	return s.addrSaid
}

// Logins are the VPSs hsctl made and logs in to over SSH: the control plane's, and the one it left
// at its last move while that is kept.
func (s *Service) Logins() []remote.Target {
	st := s.LoadState()
	var out []remote.Target
	for _, id := range slices.Sorted(maps.Keys(st.Servers)) {
		srv := st.Servers[id]
		if srv.IP == "" {
			continue
		}
		user := srv.User
		if user == "" {
			user = sshUser
		}
		out = append(out, remote.Target{Name: "the VPS at " + srv.IP, Addr: net.JoinHostPort(srv.IP, "22"), User: user})
	}
	return out
}

// hardenSSH is run on the VPS at every connection: its sshd takes keys and nothing else, whatever
// the image's default is (the first-boot script sets the same; this reaches a server made before
// it did). Only written once, checked by sshd itself before it is put in force, and removed again
// when sshd doesn't accept it.
const hardenSSH = `f=/etc/ssh/sshd_config.d/00-homeserver.conf
[ -d /etc/ssh/sshd_config.d ] && [ ! -f "$f" ] || exit 0
as=; [ "$(id -u)" = 0 ] || as="sudo -n"
printf 'PasswordAuthentication no\nKbdInteractiveAuthentication no\nPermitEmptyPasswords no\n' | $as tee "$f" >/dev/null || exit 1
if $as sshd -t; then $as systemctl reload ssh 2>/dev/null || $as systemctl reload sshd; else $as rm -f "$f"; exit 1; fi`

// AddressChanged says, in words for the operator, that this line's public address is no longer
// the one the VPS's firewall accepts SSH from — the usual reason hsctl can't reach a VPS that is
// up, on a line whose address the provider changes. "" when it is the same, when there is no VPS,
// or when either address can't be told.
func (s *Service) AddressChanged() string {
	c := s.settings()
	st := s.LoadState()
	var srv Server
	switch {
	case c.ControlPlane == config.OnVPS:
		srv = st.Servers[c.VPSProvider]
	default:
		srv = st.Old()
	}
	if srv.IP == "" || srv.SSHFrom == "" {
		return ""
	}
	now, err := s.PublicIP()
	if err != nil || now == srv.SSHFrom {
		return ""
	}
	return fmt.Sprintf("This line's public address changed from %s to %s, and the VPS at %s only accepts SSH from the old one. "+
		"Until its firewall is told the new one, hsctl can't reach it and its control plane is not backed up. "+
		"Bring the firewall up to date: hsctl controlplane setup", srv.SSHFrom, now, srv.IP)
}

func (s *Service) keys() remote.Keys { return Keys(s.Repo) }

// Keys is where hsctl keeps its SSH identity and the pinned host keys of the servers it reaches:
// the VPS it makes, and the machines apps are moved to.
func Keys(repo paths.Repo) remote.Keys {
	return remote.Keys{Dir: repo.Path(infra.Folder, "state", "ssh")}
}

// VPS is the server the control plane runs on, when that's a VPS hsctl made: its address and the
// login hsctl uses there.
func (s *Service) VPS() (ip, user string, ok bool) {
	c := s.settings()
	if c.ControlPlane != config.OnVPS {
		return "", "", false
	}
	srv := s.LoadState().Servers[c.VPSProvider]
	return srv.IP, srv.User, srv.IP != ""
}

func (s *Service) connectVPS(ip, user string) (remote.Host, func(), error) {
	h := &remote.SSH{Addr: net.JoinHostPort(ip, "22"), User: user, Base: "homeserver", Keys: s.keys()}
	// A server that was just made takes minutes to answer; one that doesn't answer at all is
	// waited for as long. Said, so the wait isn't a silent one.
	wait := s.sshWait
	if wait == 0 {
		wait = 5 * time.Minute
		s.say("reaching the server at %s over SSH (this waits up to 5 minutes for it to answer)…", ip)
	}
	if err := h.Connect(wait); err != nil {
		// A server for apps (hsctl server create) says itself how to bring its firewall up to date:
		// what follows is about the control plane's.
		if !slices.ContainsFunc(slices.Collect(maps.Values(s.LoadState().Servers)), func(srv Server) bool { return srv.IP == ip }) {
			return nil, nil, err
		}
		// The server's firewall lets SSH in from this line's public address only, as it was when
		// hsctl last told it.
		if moved := s.AddressChanged(); moved != "" {
			return nil, nil, fmt.Errorf("%w\n%s", err, moved)
		}
		return nil, nil, fmt.Errorf("%w\n(the server only accepts SSH from this line's public address as it was when hsctl last "+
			"told its firewall. If your internet provider has changed that address since, bring the firewall up to date: hsctl controlplane setup)", err)
	}
	// A new server is still installing Docker (the provider's launch.sh) when SSH first answers.
	if out, err := h.Output("cloud-init status --wait >/dev/null 2>&1; docker compose version"); err != nil {
		h.Close()
		return nil, nil, fmt.Errorf("the server at %s has no Docker (its first-boot setup failed?): %w\n%s", ip, err, out)
	}
	// The first-boot setup may put the login into the docker group as its last step (AWS's
	// launch.sh): a connection that was open by then never gets the group, and every docker call
	// over it is refused on the socket. A new login has it.
	if _, err := h.Output("docker info >/dev/null 2>&1"); err != nil {
		h.Close()
		if err := h.Connect(time.Minute); err != nil {
			return nil, nil, fmt.Errorf("logging in to the server at %s again, once its first-boot setup was through: %w", ip, err)
		}
		if out, err := h.Output("docker info 2>&1 >/dev/null"); err != nil {
			h.Close()
			return nil, nil, fmt.Errorf("%s can't use Docker on the server at %s (its first-boot setup failed?): %w\n%s", user, ip, err, strings.TrimSpace(out))
		}
	}
	if out, err := h.Output(hardenSSH); err != nil {
		fmt.Fprintf(s.Err, "warning: the server at %s couldn't be set to accept SSH keys only (%v %s). It keeps its image's setting\n",
			ip, err, strings.TrimSpace(out))
	}
	return h, h.Close, nil
}
