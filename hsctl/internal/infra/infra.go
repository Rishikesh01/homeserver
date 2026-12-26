// Package infra runs the Terraform code in infra/: what VPN mode needs outside this box. That is
// the NetBird control plane's public DNS record (dns), the VPS it can run on (one root per
// provider, under infra/providers/) and NetBird's own network configuration (netbird). Each root
// runs as a service of infra/docker-compose.yml, so it runs on the pinned Terraform image, sees
// only its own token and keeps its own state (infra/state/<root>/).
//
// Nothing is applied blind: Plan saves a plan and describes it in plain sentences, and Apply
// carries out exactly that saved plan, so what runs is what was shown. A plan that deletes or
// replaces something (the old server, once the control plane has moved off it) is only carried out
// once the operator has typed its name.
//
// Neither infra/.env (the tokens) nor infra/state/ is in backups. After a restore the tokens are
// entered again; lost state is rebuilt by importing what still exists.
package infra

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/Rishikesh01/homeserver/hsctl/internal/envfile"
	"github.com/Rishikesh01/homeserver/hsctl/internal/fsutil"
	"github.com/Rishikesh01/homeserver/hsctl/internal/paths"
	"github.com/Rishikesh01/homeserver/hsctl/internal/provider"
)

// Folder is the repo folder that holds the Terraform roots and their compose file.
const Folder = "infra"

// Root is one Terraform root module under infra/, with its own provider, token and state.
type Root string

// The roots that are always there. Every other root is a VPS provider, named after its folder
// under infra/providers/ (see package provider).
const (
	DNS     Root = "dns"     // the control plane's public record, on Cloudflare
	NetBird Root = "netbird" // groups, policies, setup keys and the VPN-only zone
)

// IsProvider reports whether r is a VPS provider's root: the control plane's server there, or an
// app server (ServerRoot).
func (r Root) IsProvider() bool { return r != DNS && r != NetBird }

// ServerRoot is the root of the app server called name, made at provider: that provider's code,
// with a state of its own (infra/state/servers/<provider>/<name>), so it stands beside the control
// plane's server and any other.
func ServerRoot(provider, name string) Root { return Root(provider + "/" + name) }

// Provider is the provider a VPS root's code is from: the root itself, or an app server's provider.
func (r Root) Provider() string {
	p, _, _ := strings.Cut(string(r), "/")
	return p
}

// Server is the app server's name for a ServerRoot, "" for every other root.
func (r Root) Server() string {
	_, name, _ := strings.Cut(string(r), "/")
	return name
}

// stateName is r's folder under infra/state.
func (r Root) stateName() string {
	if name := r.Server(); name != "" {
		return "servers/" + r.Provider() + "/" + name
	}
	return string(r)
}

// Path is r's folder, for messages: infra/dns, infra/providers/aws.
func (r Root) Path() string {
	if r.IsProvider() {
		if name := r.Server(); name != "" {
			return Folder + "/providers/" + r.Provider() + " (the server " + name + ")"
		}
		return Folder + "/providers/" + string(r)
	}
	return Folder + "/" + string(r)
}

// The compose services a provider's root runs as, and the variable that tells them which
// provider's folder to mount (set in infra/.env before each run).
const (
	vpsService  = "vps"
	lockService = "lock"
	providerEnv = "HS_PROVIDER"
	stateEnv    = "HS_STATE" // the state folder the vps service mounts: the provider's, or an app server's
	// KeysFile is the file in a provider's state folder that holds its keys.
	KeysFile = "keys.env"
)

// Inside a root's container (see infra/docker-compose.yml), /state is infra/state/<root>.
const (
	stateMount = "/state"
	varsName   = "hsctl.tfvars.json"
	planName   = "plan.out"
	stateFile  = "terraform.tfstate"
)

// serverShape is what an app server can be called (relocate.ValidName says the same, in words).
var serverShape = regexp.MustCompile(`^[a-z][a-z0-9-]{1,30}$`)

// Docker runs the docker CLI (docker.Client).
type Docker interface {
	Command(dir string, args ...string) *exec.Cmd
}

// Runner runs the Terraform roots of one checkout.
type Runner struct {
	Repo     paths.Repo
	Docker   Docker
	Out, Err io.Writer
}

// New returns the runner for repo.
func New(repo paths.Repo, dk Docker) *Runner {
	return &Runner{Repo: repo, Docker: dk, Out: os.Stdout, Err: os.Stderr}
}

// StateDir is where root's state, installed providers, variables and saved plan live: secrets
// (setup keys, tokens in plans), so it's closed to everyone but the repo's owner.
func (r *Runner) StateDir(root Root) string { return stateDir(r.Repo, root) }

func stateDir(repo paths.Repo, root Root) string {
	return repo.Path(Folder, "state", filepath.FromSlash(root.stateName()))
}

// ServerRoots are the app servers this box keeps a Terraform state for: standing, made in part by
// a run that broke off, or torn down (Terraform keeps the emptied state). StandingAt says which
// still hold something.
func ServerRoots(repo paths.Repo) []Root {
	states, _ := filepath.Glob(repo.Path(Folder, "state", "servers", "*", "*", stateFile))
	var out []Root
	for _, st := range states {
		dir := filepath.Dir(st)
		root := ServerRoot(filepath.Base(filepath.Dir(dir)), filepath.Base(dir))
		if provider.ValidID(root.Provider()) == nil && serverShape.MatchString(root.Server()) {
			out = append(out, root)
		}
	}
	return out
}

// StandingAt is Runner.Applied for a checkout, without running anything: root's state there holds
// something.
func StandingAt(repo paths.Repo, root Root) bool {
	return Standing(filepath.Join(stateDir(repo, root), stateFile))
}

// Init installs root's providers, exactly the versions and hashes in its .terraform.lock.hcl,
// and sets up its state. Cheap once done, so every Plan runs it first.
func (r *Runner) Init(root Root) error {
	if root.IsProvider() {
		p, err := provider.Load(provider.Dir(r.Repo.Root), root.Provider())
		if err != nil {
			return err
		}
		if !p.Locked {
			if err := r.Lock(root); err != nil {
				return err
			}
		}
	}
	return r.Terraform(root, "init", "-no-color", "-input=false")
}

// Lock writes a provider's .terraform.lock.hcl: the plugin versions its code asks for, with their
// hashes, as the registry serves them now. Every later run installs exactly those. The providers
// that come with the repo bring their lock file; this is for one that was added without.
func (r *Runner) Lock(root Root) error {
	if !root.IsProvider() {
		return fmt.Errorf("%s comes with its lock file", root.Path())
	}
	fmt.Fprintf(r.Out, "Recording the plugin versions %s installs (it came without a lock file)…\n", root.Path())
	cmd, err := r.service(lockService, root, "providers", "lock", "-platform=linux_amd64", "-platform=linux_arm64")
	if err != nil {
		return err
	}
	cmd.Stdout, cmd.Stderr = r.Out, r.Err
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("terraform providers lock in %s: %w", root.Path(), err)
	}
	// Code that uses only Terraform's built-in provider has nothing to lock, and Terraform then
	// writes no file: leave an empty one, so this isn't run again.
	lock := filepath.Join(provider.Dir(r.Repo.Root), root.Provider(), provider.LockFile)
	if !fsutil.Exists(lock) {
		if err := fsutil.WritePublic(lock, "# No plugins to lock: this provider's code uses none.\n"); err != nil {
			return err
		}
	}
	return nil
}

// Terraform runs `terraform <args>` in root's container, streaming its output.
func (r *Runner) Terraform(root Root, args ...string) error {
	cmd, err := r.command(root, args...)
	if err != nil {
		return err
	}
	cmd.Stdout, cmd.Stderr = r.Out, r.Err
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("terraform %s in %s: %w", args[0], root.Path(), err)
	}
	return nil
}

// capture runs `terraform <args>` and returns its stdout; stderr still streams.
func (r *Runner) capture(root Root, args ...string) ([]byte, error) {
	cmd, err := r.command(root, args...)
	if err != nil {
		return nil, err
	}
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, r.Err
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("terraform %s in %s: %w", args[0], root.Path(), err)
	}
	return out.Bytes(), nil
}

// command is `docker compose run --rm -T <root> <args>` in infra/, once root's folders are ready.
func (r *Runner) command(root Root, args ...string) (*exec.Cmd, error) {
	svc := string(root)
	if root.IsProvider() {
		svc = vpsService
	}
	return r.service(svc, root, args...)
}

func (r *Runner) service(svc string, root Root, args ...string) (*exec.Cmd, error) {
	if err := r.prepare(root); err != nil {
		return nil, err
	}
	return r.Docker.Command(r.Repo.Path(Folder),
		append([]string{"compose", "run", "--rm", "-T", "--quiet-pull", svc}, args...)...), nil
}

// prepare makes root's state folders and records, in infra/.env, the repo owner that the
// container runs as (Terraform then writes its files as that owner, even from a root run) and,
// for a provider's root, which provider the vps service is this time.
func (r *Runner) prepare(root Root) error {
	dirs := []string{r.Repo.Path(Folder, "state"), r.StateDir(root), r.Repo.Path(Folder, "state", "plugins")}
	if root.IsProvider() {
		if err := provider.ValidID(root.Provider()); err != nil {
			return err
		}
		if name := root.Server(); name != "" {
			if !serverShape.MatchString(name) {
				return fmt.Errorf("%q can't name a server", name)
			}
			dirs = []string{r.Repo.Path(Folder, "state"), r.Repo.Path(Folder, "state", "servers"),
				r.Repo.Path(Folder, "state", "servers", root.Provider()), r.StateDir(root), r.Repo.Path(Folder, "state", "plugins")}
		}
	}
	for _, d := range dirs {
		if err := fsutil.MkdirAllOwned(d, 0700); err != nil {
			return err
		}
		if err := os.Chmod(d, 0700); err != nil {
			return err
		}
	}
	uid, gid, ok := fsutil.OwnerOf(r.Repo.Root)
	if !ok {
		return fmt.Errorf("can't tell who owns %s", r.Repo.Root)
	}
	env := r.Repo.Path(Folder, ".env")
	kv, _ := envfile.Read(env)
	set := [][2]string{{"TF_UID", strconv.Itoa(uid)}, {"TF_GID", strconv.Itoa(gid)}}
	if root.IsProvider() {
		set = append(set, [2]string{providerEnv, root.Provider()}, [2]string{stateEnv, root.stateName()})
	}
	for _, s := range set {
		if kv[s[0]] != s[1] {
			if err := envfile.Upsert(env, s[0], s[1]); err != nil {
				return err
			}
		}
	}
	return nil
}

// Plan saves a plan for root with the given variables (anything JSON-encodable, matching the
// root's variable names) and returns what it would change. Apply then carries out exactly this
// plan.
func (r *Runner) Plan(root Root, vars any) (*Plan, error) {
	if err := r.writeVars(root, vars); err != nil {
		return nil, err
	}
	return r.plan(root, false)
}

// writeVars gets root ready to be planned with vars: its providers installed, and the variables
// in its state folder, where a later PlanDestroy finds them again.
func (r *Runner) writeVars(root Root, vars any) error {
	b, err := json.MarshalIndent(vars, "", "  ")
	if err != nil {
		return err
	}
	if err := r.Init(root); err != nil {
		return err
	}
	return fsutil.WritePrivate(filepath.Join(r.StateDir(root), varsName), string(b)+"\n")
}

// PlanReplacing is Plan that also makes the resources at addrs anew (a setup key that was used up,
// say). The plan reports them as replaced, so Apply wants them confirmed like any other loss.
func (r *Runner) PlanReplacing(root Root, vars any, addrs ...string) (*Plan, error) {
	if err := r.writeVars(root, vars); err != nil {
		return nil, err
	}
	var extra []string
	for _, a := range addrs {
		extra = append(extra, "-replace="+a)
	}
	return r.plan(root, false, extra...)
}

// Applied reports whether something root made still stands: its state on this box holds
// resources. (Terraform keeps the state file, empty, after everything in it is torn down.)
func (r *Runner) Applied(root Root) bool {
	return StandingAt(r.Repo, root)
}

// Standing reports whether the Terraform state file at path holds any resource.
func Standing(path string) bool {
	var st struct {
		Resources []json.RawMessage `json:"resources"`
	}
	b, err := os.ReadFile(path)
	return err == nil && json.Unmarshal(b, &st) == nil && len(st.Resources) > 0
}

// PlanDestroy saves a plan that tears down everything root made, with the variables it was last
// planned with: after a move the settings describe the new place, not the old server. Apply needs
// the operator's confirmation for it (see ConfirmError).
func (r *Runner) PlanDestroy(root Root) (*Plan, error) {
	if !fsutil.Exists(filepath.Join(r.StateDir(root), varsName)) {
		return nil, fmt.Errorf("%s was never applied on this box, so there's nothing to tear down", root.Path())
	}
	if err := r.Init(root); err != nil {
		return nil, err
	}
	return r.plan(root, true)
}

// PlanDestroyBut is PlanDestroy that leaves standing the resources keep picks by their address
// (and tears down nothing they need). For the NetBird root: the login Terraform itself works
// with can't be among what it deletes.
func (r *Runner) PlanDestroyBut(root Root, keep func(address string) bool) (*Plan, error) {
	if !fsutil.Exists(filepath.Join(r.StateDir(root), varsName)) {
		return nil, fmt.Errorf("%s was never applied on this box, so there's nothing to tear down", root.Path())
	}
	if err := r.Init(root); err != nil {
		return nil, err
	}
	out, err := r.capture(root, "state", "list")
	if err != nil {
		return nil, err
	}
	var targets []string
	kept := false
	for _, addr := range strings.Fields(string(out)) {
		switch {
		case strings.HasPrefix(addr, "data."):
		case keep(addr):
			kept = true
		default:
			targets = append(targets, "-target="+addr)
		}
	}
	switch {
	case !kept:
		return r.plan(root, true)
	case len(targets) == 0:
		return &Plan{Root: root}, nil // only what is kept still stands
	}
	return r.plan(root, true, targets...)
}

func (r *Runner) plan(root Root, destroy bool, extra ...string) (*Plan, error) {
	args := []string{"plan", "-no-color", "-input=false", "-var-file=" + stateMount + "/" + varsName,
		"-out=" + stateMount + "/" + planName}
	if destroy {
		args = append(args, "-destroy")
	}
	args = append(args, extra...)
	// The plan's own output goes to the log; what callers show is the description below.
	if err := r.Terraform(root, args...); err != nil {
		return nil, err
	}
	return r.saved(root)
}

// saved reads root's saved plan. The JSON holds sensitive values in the clear (state it compares
// against), so it is only ever parsed here, never written out.
func (r *Runner) saved(root Root) (*Plan, error) {
	out, err := r.capture(root, "show", "-json", stateMount+"/"+planName)
	if err != nil {
		return nil, err
	}
	p, err := parsePlan(out)
	if err != nil {
		return nil, fmt.Errorf("reading the plan for %s: %w", root.Path(), err)
	}
	p.Root = root
	if root.IsProvider() {
		// A provider that has since been removed still gets its plan read: tearing down what it
		// made must stay possible. Its resources are then named by their addresses.
		p.Provider, _ = provider.Load(provider.Dir(r.Repo.Root), root.Provider())
	}
	return p, nil
}

// ConfirmError is Apply refusing a plan that deletes or replaces something because the operator
// hasn't confirmed it. The plan stays saved, so Apply can be called again with Want.
type ConfirmError struct {
	Losses []string // what goes, in plain sentences
	Want   string   // what the operator has to type
}

func (e *ConfirmError) Error() string {
	return fmt.Sprintf("this can't be undone:\n  - %s\ntype %s to confirm",
		strings.Join(e.Losses, "\n  - "), e.Want)
}

// Apply carries out root's saved plan, then deletes it: a plan file holds secrets, and is only
// good for the state it was made against anyway. When the plan deletes or replaces something,
// confirm must be what the operator typed, and match the plan's Confirmation; otherwise Apply
// returns a *ConfirmError and changes nothing.
func (r *Runner) Apply(root Root, confirm string) error {
	plan := filepath.Join(r.StateDir(root), planName)
	if !fsutil.Exists(plan) {
		return fmt.Errorf("no saved plan for %s: preview the changes first", root.Path())
	}
	p, err := r.saved(root)
	if err != nil {
		return err
	}
	if want := p.Confirmation(); want != "" && strings.TrimSpace(confirm) != want {
		e := &ConfirmError{Want: want}
		for _, c := range p.Losses() {
			e.Losses = append(e.Losses, p.Describe(c))
		}
		return e
	}
	err = r.Terraform(root, "apply", "-no-color", "-input=false", stateMount+"/"+planName)
	if rmErr := os.Remove(plan); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) && err == nil {
		err = rmErr
	}
	return err
}

// Outputs returns root's outputs from its state (sensitive ones included: setup keys).
func (r *Runner) Outputs(root Root) (map[string]any, error) {
	if err := r.Init(root); err != nil {
		return nil, err
	}
	out, err := r.capture(root, "output", "-json", "-no-color")
	if err != nil {
		return nil, err
	}
	var raw map[string]struct {
		Value any `json:"value"`
	}
	if err := json.Unmarshal(out, &raw); err != nil {
		return nil, fmt.Errorf("reading %s's outputs: %w", root.Path(), err)
	}
	vals := make(map[string]any, len(raw))
	for k, v := range raw {
		vals[k] = v.Value
	}
	return vals, nil
}
