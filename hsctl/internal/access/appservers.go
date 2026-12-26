package access

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/Rishikesh01/homeserver/hsctl/internal/config"
	"github.com/Rishikesh01/homeserver/hsctl/internal/infra"
	"github.com/Rishikesh01/homeserver/hsctl/internal/provider"
)

// Servers for apps that hsctl makes at a VPS provider (hsctl server create): the provider's own
// Terraform with the variable role set to "apps", so nothing on the server is open to the internet
// but SSH from this line. Each has a Terraform state of its own (infra.ServerRoot), beside the
// control plane's server and any other, and none of it depends on where the control plane runs:
// with NetBird Cloud as much as with a control plane of your own. Once made, the server is one of
// the machines apps can be moved to (relocate records it), and it joins the VPN the way any such
// machine does when the first app moves there.

// AppServerOptions is a server for apps to make, or to bring up to date: the same name again
// changes its firewall to this line's current address, or its plan.
type AppServerOptions struct {
	Name     string // hsctl's name for it (relocate.ValidName)
	Provider string // a folder under infra/providers/ whose manifest says app_servers
	Region   string
	Plan     string // "" for the provider's default
	Confirm  string // what the operator typed, for a plan that would replace or delete something
	// Holds is what of the apps hsctl's records have on the server of that name ("" for a new
	// one): a plan that makes the server is then refused, since the record would lead to an empty machine.
	Holds []string
}

// MadeServer is a server for apps as it was made.
type MadeServer struct {
	IP, User string
	// Name is the server's name at the provider: what is typed to delete it.
	Name string
	// SSHFrom is this line's address as the server's firewall was told it.
	SSHFrom string
}

// AppServerName is what the server hsctl calls name is called at the provider.
func AppServerName(name string) string { return "homeserver-apps-" + name }

// appProvider is provider id when it can make a server for apps in region: it is usable, says so,
// has its keys stored, and offers the region.
func (s *Service) appProvider(id, region string) (provider.Provider, error) {
	prov, err := s.needProvider(config.Settings{VPSProvider: id, VPSRegion: region})
	if err != nil {
		return prov, err
	}
	if !prov.AppServers {
		return prov, fmt.Errorf("%s can't make a server for apps: its provider.json doesn't say \"app_servers\": true, "+
			"and its Terraform has to take the variable %q for that (infra/providers/README.md)", prov.Name, provider.RoleVariable)
	}
	if strings.TrimSpace(region) == "" {
		return prov, fmt.Errorf("say which of %s's regions to make the server in (hsctl infra providers lists them)", prov.Name)
	}
	return prov, nil
}

// CreateAppServer makes a server for apps at a provider, or brings one that was made before up
// to date, and waits until it answers over SSH with Docker ready. It refuses a plan that would
// delete or make the server anew while busy (an app is on it) says so.
// record is called as soon as the server stands, before the wait: a server that is made is on
// record, even when it never gets ready.
func (s *Service) CreateAppServer(o AppServerOptions, busy func(ip string) error, record func(MadeServer) error) (MadeServer, error) {
	var made MadeServer
	prov, err := s.appProvider(o.Provider, o.Region)
	if err != nil {
		return made, err
	}
	root := infra.ServerRoot(prov.ID, o.Name)
	plan := o.Plan
	if plan == "" {
		plan = prov.Plan()
	}
	vars := map[string]any{"region": o.Region, "name": AppServerName(o.Name), provider.RoleVariable: provider.RoleApps}
	if plan != "" {
		vars["plan"] = plan
	}
	s.say("== the server %s (%s, %s, plan %s) ==", o.Name, prov.Name, o.Region, orDefault(vars["plan"]))
	ip, err := s.PublicIP()
	if err != nil {
		return made, err
	}
	pub, err := s.keys().Public()
	if err != nil {
		return made, err
	}
	vars["ssh_public_key"], vars["ssh_from"] = pub, []string{ip + "/32"}
	before := ""
	if s.TF.Applied(root) {
		if out, err := s.TF.Outputs(root); err == nil {
			before, _ = out["ipv4"].(string)
		}
	}
	p, err := s.TF.Plan(root, vars)
	if err != nil {
		return made, err
	}
	// A plan that deletes the server or makes it anew takes everything on it along: refused while
	// anything of an app is there, whatever the operator typed.
	if slices.ContainsFunc(p.Losses(), func(ch infra.Change) bool { return ch.Type == p.Provider.Server }) {
		if err := busy(before); err != nil {
			return made, fmt.Errorf("Terraform would replace or delete the server %s, with everything on it, and that isn't done: %w", o.Name, err)
		}
	}
	remade := slices.ContainsFunc(p.Changes, func(ch infra.Change) bool {
		return ch.Type == p.Provider.Server && (ch.Action == infra.Create || ch.Action == infra.Replace)
	})
	// The server on record isn't the one this state would make (it was deleted at the provider,
	// or the state is another's): made anew, the name would lead to an empty machine while the
	// records still have apps on it.
	if remade && len(o.Holds) > 0 {
		return made, fmt.Errorf("Terraform would make the server %s anew: it finds none in %s at %s (it was deleted there, or it "+
			"stands in another region than the one asked for), while hsctl's records have on it: %s. That isn't done: the name "+
			"would then lead to an empty machine. If the server is gone, clear those first (hsctl server destroy %s says how), "+
			"then make it again", o.Name, o.Region, prov.Name, strings.Join(o.Holds, "; "), o.Name)
	}
	if err := s.apply(p, o.Confirm, nil); err != nil {
		// A remake that broke off may have put a new machine at the old address already (the
		// address is kept across one): the old machine's key would then lock hsctl out of it.
		var ce *infra.ConfirmError
		if remade && before != "" && !errors.As(err, &ce) {
			s.keys().Forget(before)
		}
		return made, err
	}
	out, err := s.TF.Outputs(root)
	if err != nil {
		return made, err
	}
	made = MadeServer{SSHFrom: ip}
	made.IP, _ = out["ipv4"].(string)
	made.User, _ = out["ssh_user"].(string)
	made.Name, _ = out["name"].(string)
	if made.User == "" {
		made.User = sshUser
	}
	if made.IP == "" {
		return made, errors.New("the server was created, but Terraform reports no address for it")
	}
	// A server made, or made anew, has a new SSH host key, at an address an old one may have had.
	if remade {
		if before != "" {
			s.keys().Forget(before)
		}
		s.keys().Forget(made.IP)
	}
	s.say("the server is at %s", made.IP)
	if err := record(made); err != nil {
		return made, err
	}
	// Ready once its first boot has installed Docker: the same wait as for the control plane's
	// server, which also takes passwords off its SSH.
	_, done, err := s.ConnectVPS(made.IP, made.User)
	if err != nil {
		return made, fmt.Errorf("the server %s was made at %s, but isn't ready yet: %w\nRun the same command again to wait for it: "+
			"that also tells its firewall this line's public address, the only one it lets SSH in from", o.Name, made.IP, err)
	}
	done()
	return made, nil
}

// PlanDestroyAppServer saves the plan that deletes the app server name made at provider id, and
// says what it deletes and what has to be typed for it. ok is false when nothing of it stands.
func (s *Service) PlanDestroyAppServer(id, name string) (lines []string, want string, ok bool, err error) {
	root := infra.ServerRoot(id, name)
	if !s.TF.Applied(root) {
		return nil, "", false, nil
	}
	p, err := s.TF.PlanDestroy(root)
	if err != nil {
		return nil, "", false, err
	}
	if p.Empty() {
		return nil, "", false, nil
	}
	return p.Sentences(), p.Confirmation(), true, nil
}

// DestroyAppServer carries out the plan PlanDestroyAppServer saved: confirm is what the operator
// typed, and has to be what it asked for.
func (s *Service) DestroyAppServer(id, name, confirm string) error {
	return s.TF.Apply(infra.ServerRoot(id, name), confirm)
}

// appServersAt lists the servers for apps that stand at provider id: those on record, and any
// whose making broke off before it was recorded but whose Terraform state holds something. While
// there is one, the provider's code is needed to delete it.
func (s *Service) appServersAt(id string) []string {
	out := slices.Clone(s.AppServersAt(id))
	for _, root := range infra.ServerRoots(s.Repo) {
		if root.Provider() == id && !slices.Contains(out, root.Server()) && s.TF.Applied(root) {
			out = append(out, root.Server())
		}
	}
	return out
}

// AppServerState says whether this box still has the Terraform state of the server for apps
// called name at provider id, emptied or not. Without it (infra/state/ lost, say on a rebuilt
// homeserver) hsctl can't tell whether the server still stands there.
func (s *Service) AppServerState(id, name string) bool {
	return slices.Contains(infra.ServerRoots(s.Repo), infra.ServerRoot(id, name))
}

// AppServerIP is the address of the server for apps called name at provider id, by its Terraform
// state: "" when the state doesn't say.
func (s *Service) AppServerIP(id, name string) string {
	root := infra.ServerRoot(id, name)
	if !s.TF.Applied(root) {
		return ""
	}
	out, err := s.TF.Outputs(root)
	if err != nil {
		return ""
	}
	ip, _ := out["ipv4"].(string)
	return ip
}

// AppServerProvider is the provider where a server for apps called name stands, by the Terraform
// state on this box: "" when there is none. It finds a server whose making broke off before
// hsctl recorded it.
func (s *Service) AppServerProvider(name string) string {
	for _, p := range provider.List(s.providersDir()) {
		if s.TF.Applied(infra.ServerRoot(p.ID, name)) {
			return p.ID
		}
	}
	return ""
}
