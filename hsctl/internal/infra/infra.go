// Package infra runs the Terraform code in infra/: what VPN mode needs outside this box. That is
// the NetBird control plane's public DNS record (dns), the VPS it can run on (aws) and NetBird's
// own network configuration (netbird). Each root is a service in infra/docker-compose.yml, so it
// runs on the pinned Terraform image, sees only its own token (infra/.env) and keeps its own state
// (infra/state/<root>/).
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
	"strconv"
	"strings"

	"github.com/Rishikesh01/homeserver/hsctl/internal/envfile"
	"github.com/Rishikesh01/homeserver/hsctl/internal/fsutil"
	"github.com/Rishikesh01/homeserver/hsctl/internal/paths"
)

// Folder is the repo folder that holds the Terraform roots and their compose file.
const Folder = "infra"

// Root is one Terraform root module under infra/, with its own provider, token and state.
type Root string

// The roots.
const (
	DNS     Root = "dns"     // the control plane's public record, on Cloudflare
	AWS     Root = "aws"     // the VPS, on AWS Lightsail
	NetBird Root = "netbird" // groups, policies, setup keys and the VPN-only zone
)

// Roots are every root, in the order a fresh VPS setup applies them: the server first (its IP is
// the record's), then the record, then NetBird's configuration on the control plane they make.
var Roots = []Root{AWS, DNS, NetBird}

// Inside a root's container (see infra/docker-compose.yml), /state is infra/state/<root>.
const (
	stateMount = "/state"
	varsName   = "hsctl.tfvars.json"
	planName   = "plan.out"
)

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
func (r *Runner) StateDir(root Root) string {
	return r.Repo.Path(Folder, "state", string(root))
}

// Init installs root's providers, exactly the versions and hashes in its .terraform.lock.hcl,
// and sets up its state. Cheap once done, so every Plan runs it first.
func (r *Runner) Init(root Root) error {
	return r.Terraform(root, "init", "-no-color", "-input=false")
}

// Terraform runs `terraform <args>` in root's container, streaming its output.
func (r *Runner) Terraform(root Root, args ...string) error {
	cmd, err := r.command(root, args...)
	if err != nil {
		return err
	}
	cmd.Stdout, cmd.Stderr = r.Out, r.Err
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("terraform %s in infra/%s: %w", args[0], root, err)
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
		return nil, fmt.Errorf("terraform %s in infra/%s: %w", args[0], root, err)
	}
	return out.Bytes(), nil
}

// command is `docker compose run --rm -T <root> <args>` in infra/, once root's folders are ready.
func (r *Runner) command(root Root, args ...string) (*exec.Cmd, error) {
	if err := r.prepare(root); err != nil {
		return nil, err
	}
	return r.Docker.Command(r.Repo.Path(Folder),
		append([]string{"compose", "run", "--rm", "-T", "--quiet-pull", string(root)}, args...)...), nil
}

// prepare makes root's state folders and records, in infra/.env, the repo owner that the
// container runs as. Terraform then writes its files as that owner, even from a root run.
func (r *Runner) prepare(root Root) error {
	for _, d := range []string{r.Repo.Path(Folder, "state"), r.StateDir(root), r.Repo.Path(Folder, "state", "plugins")} {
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
	for _, s := range [][2]string{{"TF_UID", strconv.Itoa(uid)}, {"TF_GID", strconv.Itoa(gid)}} {
		if kv[s[0]] != s[1] {
			if err := envfile.Upsert(env, s[0], s[1]); err != nil {
				return err
			}
		}
	}
	return nil
}

// Plan saves a plan for root with the given variables (anything JSON-encodable, matching the
// root's variable names), or for tearing everything down when destroy is set, and returns what
// it would change. Apply then carries out exactly this plan.
func (r *Runner) Plan(root Root, vars any, destroy bool) (*Plan, error) {
	b, err := json.MarshalIndent(vars, "", "  ")
	if err != nil {
		return nil, err
	}
	if err := r.Init(root); err != nil {
		return nil, err
	}
	if err := fsutil.WritePrivate(filepath.Join(r.StateDir(root), varsName), string(b)+"\n"); err != nil {
		return nil, err
	}
	return r.plan(root, destroy)
}

// PlanDestroy saves a plan that tears down everything root made, with the variables it was last
// planned with: after a move the settings describe the new place, not the old server. Apply needs
// the operator's confirmation for it (see ConfirmError).
func (r *Runner) PlanDestroy(root Root) (*Plan, error) {
	if !fsutil.Exists(filepath.Join(r.StateDir(root), varsName)) {
		return nil, fmt.Errorf("infra/%s was never applied on this box, so there's nothing to tear down", root)
	}
	if err := r.Init(root); err != nil {
		return nil, err
	}
	return r.plan(root, true)
}

func (r *Runner) plan(root Root, destroy bool) (*Plan, error) {
	args := []string{"plan", "-no-color", "-input=false", "-var-file=" + stateMount + "/" + varsName,
		"-out=" + stateMount + "/" + planName}
	if destroy {
		args = append(args, "-destroy")
	}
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
		return nil, fmt.Errorf("reading the plan for infra/%s: %w", root, err)
	}
	p.Root = root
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
		return fmt.Errorf("no saved plan for infra/%s: preview the changes first", root)
	}
	p, err := r.saved(root)
	if err != nil {
		return err
	}
	if want := p.Confirmation(); want != "" && strings.TrimSpace(confirm) != want {
		e := &ConfirmError{Want: want}
		for _, c := range p.Losses() {
			e.Losses = append(e.Losses, Describe(c))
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
		return nil, fmt.Errorf("reading infra/%s's outputs: %w", root, err)
	}
	vals := make(map[string]any, len(raw))
	for k, v := range raw {
		vals[k] = v.Value
	}
	return vals, nil
}
