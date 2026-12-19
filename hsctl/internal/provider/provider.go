// Package provider reads the VPS providers: the places hsctl can create the control plane's server
// at, and (for a provider that says so) servers for apps. A provider is a folder under infra/providers/ holding a Terraform root that makes the server
// and a manifest, provider.json, that says what the dashboard and hsctl need to know about it: its
// name, the keys it runs with, the regions and plans to offer, and which of its resources is the
// server itself. Nothing about any one provider is in hsctl's code, so adding one is adding a
// folder (infra/providers/README.md has the contract).
package provider

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/Rishikesh01/homeserver/hsctl/internal/fsutil"
)

// The files of a provider's folder.
const (
	Manifest = "provider.json"
	MainTF   = "main.tf"
	LockFile = ".terraform.lock.hcl"
)

// Key is one credential a provider's Terraform runs with, given to it as an environment variable.
type Key struct {
	Env   string `json:"env"`   // the variable's name, e.g. DIGITALOCEAN_TOKEN
	Label string `json:"label"` // what the dashboard calls it
	Hint  string `json:"hint,omitempty"`
	// Pattern is a regular expression the value must match, so a mistyped key is caught when it's
	// saved instead of in the middle of a setup. Empty: anything goes.
	Pattern string `json:"pattern,omitempty"`
	// Shown marks a value that isn't a secret (an access key's ID): typed in the clear.
	Shown bool `json:"shown,omitempty"`
}

// Option is one region or plan the dashboard offers.
type Option struct {
	ID   string `json:"id"`
	Name string `json:"name,omitempty"`
}

// Provider is one VPS provider.
type Provider struct {
	// ID is the folder's name: what VPS_PROVIDER holds and `--provider` takes.
	ID string `json:"-"`
	// Name is what people call it ("DigitalOcean"); Summary and Cost are a line each for the
	// dashboard's choice.
	Name    string `json:"name"`
	Summary string `json:"summary,omitempty"`
	Cost    string `json:"cost,omitempty"`
	// Keys are the credentials; KeysHelp says where to get them and how little they may be allowed.
	Keys     []Key  `json:"keys"`
	KeysHelp string `json:"keys_help,omitempty"`
	// Regions and Plans are what the dashboard offers until the provider itself has been asked
	// (Live), and whenever it can't be.
	Regions     []Option `json:"regions,omitempty"`
	Plans       []Option `json:"plans,omitempty"`
	DefaultPlan string   `json:"default_plan,omitempty"`
	// Live is how to ask the provider for its current regions and plans.
	Live Live `json:"live,omitempty"`
	// Server is the resource type that is the server itself: deleting or replacing one loses the
	// control plane on it, so that is only done once its name has been typed.
	Server string `json:"server"`
	// Resources names the provider's resource types in plain words ("firewall"), for the preview
	// of what a plan changes.
	Resources map[string]string `json:"resources,omitempty"`
	// AppServers says the provider can also make a server for apps (hsctl server create): its
	// Terraform takes the variable "role", and with role "apps" opens nothing to the internet but
	// SSH from the homeserver.
	AppServers bool `json:"app_servers,omitempty"`

	// Shipped is true for the providers that come with the repo.
	Shipped bool `json:"-"`
	// Locked reports whether the folder has a .terraform.lock.hcl.
	Locked bool `json:"-"`
	// Problem is why the provider can't be used, "" when it can.
	Problem string `json:"-"`
}

// shipped are the providers the repo comes with.
var shipped = map[string]bool{"aws": true, "digitalocean": true}

// reserved are names a provider can't have: infra/state/<name> is taken.
var reserved = map[string]bool{"dns": true, "netbird": true, "plugins": true, "ssh": true, "none": true, "servers": true}

var (
	idShape   = regexp.MustCompile(`^[a-z][a-z0-9-]{1,30}$`)
	envShape  = regexp.MustCompile(`^[A-Z][A-Za-z0-9_]{1,63}$`)
	typeShape = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)
	// OptionShape is what a region or plan looks like: one word, safe as an argument.
	OptionShape = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,62}$`)
	fileShape   = regexp.MustCompile(`^\.?[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
)

// ValidID reports whether id can name a provider.
func ValidID(id string) error {
	if !idShape.MatchString(id) {
		return fmt.Errorf("a provider's name is 2 to 31 lower-case letters, digits and dashes, starting with a letter — not %q", id)
	}
	if reserved[id] {
		return fmt.Errorf("%q is taken — pick another name for the provider", id)
	}
	return nil
}

// What every provider's Terraform has to declare: hsctl passes these variables and reads these
// outputs.
var (
	Variables = []string{"region", "plan", "name", "ssh_public_key", "ssh_from"}
	Outputs   = []string{"ipv4", "ssh_user", "name"}
)

// RoleVariable is the variable a provider with AppServers takes: RoleApps makes a server for apps.
const (
	RoleVariable = "role"
	RoleApps     = "apps"
)

// Dir is the providers folder of a repo.
func Dir(repoRoot string) string { return filepath.Join(repoRoot, "infra", "providers") }

// List returns every provider under dir, shipped ones first, then by name. A folder that isn't a
// usable provider is listed with its Problem, so the dashboard can say what's wrong with it.
func List(dir string) []Provider {
	ents, _ := os.ReadDir(dir)
	var out []Provider
	for _, e := range ents {
		if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		p, err := Load(dir, e.Name())
		if err != nil {
			p.ID, p.Problem = e.Name(), err.Error()
			if p.Name == "" {
				p.Name = e.Name()
			}
		}
		out = append(out, p)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Shipped != out[j].Shipped {
			return out[i].Shipped
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// Load reads and checks the provider id under dir.
func Load(dir, id string) (Provider, error) {
	p := Provider{ID: id, Shipped: shipped[id]}
	if err := ValidID(id); err != nil {
		return p, err
	}
	folder := filepath.Join(dir, id)
	b, err := os.ReadFile(filepath.Join(folder, Manifest))
	if errors.Is(err, os.ErrNotExist) {
		if !fsutil.Exists(folder) {
			return p, fmt.Errorf("there's no VPS provider %q (infra/providers/%s is missing) — see: hsctl infra providers", id, id)
		}
		return p, fmt.Errorf("infra/providers/%s has no %s", id, Manifest)
	} else if err != nil {
		return p, err
	}
	tf, err := os.ReadFile(filepath.Join(folder, MainTF))
	if err != nil {
		return p, fmt.Errorf("infra/providers/%s has no %s", id, MainTF)
	}
	p, err = Parse(id, b, tf)
	p.Locked = fsutil.Exists(filepath.Join(folder, LockFile))
	return p, err
}

// Parse checks a provider's manifest and Terraform code.
func Parse(id string, manifest, mainTF []byte) (Provider, error) {
	p := Provider{ID: id, Shipped: shipped[id]}
	if err := json.Unmarshal(manifest, &p); err != nil {
		return p, fmt.Errorf("%s isn't valid JSON: %w", Manifest, err)
	}
	p.ID, p.Shipped = id, shipped[id]
	var bad []string
	if strings.TrimSpace(p.Name) == "" {
		bad = append(bad, `"name" is missing`)
	}
	if len(p.Keys) == 0 {
		bad = append(bad, `"keys" is empty: say which environment variables hold the provider's credentials`)
	}
	seen := map[string]bool{}
	for _, k := range p.Keys {
		switch {
		case !envShape.MatchString(k.Env):
			bad = append(bad, fmt.Sprintf("key %q isn't an environment variable name (letters, digits and _, starting with a capital)", k.Env))
		case strings.HasPrefix(k.Env, "TF_") && !strings.HasPrefix(k.Env, "TF_VAR_"), k.Env == "HOME", k.Env == "PATH", k.Env == "CHECKPOINT_DISABLE":
			bad = append(bad, fmt.Sprintf("key %q would change how Terraform itself runs", k.Env))
		case seen[k.Env]:
			bad = append(bad, fmt.Sprintf("key %q is listed twice", k.Env))
		case strings.TrimSpace(k.Label) == "":
			bad = append(bad, fmt.Sprintf("key %q has no label", k.Env))
		}
		seen[k.Env] = true
		if _, err := regexp.Compile(k.Pattern); err != nil {
			bad = append(bad, fmt.Sprintf("key %q's pattern isn't a regular expression: %v", k.Env, err))
		}
	}
	for what, l := range map[string]*Listing{"regions": p.Live.Regions, "plans": p.Live.Plans} {
		if l != nil {
			bad = append(bad, l.check(what, seen)...)
		}
	}
	for what, opts := range map[string][]Option{"region": p.Regions, "plan": p.Plans} {
		for _, o := range opts {
			if !OptionShape.MatchString(o.ID) {
				bad = append(bad, fmt.Sprintf("%s %q isn't one plain word", what, o.ID))
			}
		}
	}
	if p.DefaultPlan != "" && !OptionShape.MatchString(p.DefaultPlan) {
		bad = append(bad, fmt.Sprintf("default_plan %q isn't one plain word", p.DefaultPlan))
	}
	if !typeShape.MatchString(p.Server) {
		bad = append(bad, `"server" must be the resource type that is the server itself, e.g. "digitalocean_droplet"`)
	} else if !regexp.MustCompile(`(?m)^\s*resource\s+"` + regexp.QuoteMeta(p.Server) + `"`).Match(mainTF) {
		bad = append(bad, fmt.Sprintf("%s declares no %q resource, which the manifest says is the server", MainTF, p.Server))
	}
	for t := range p.Resources {
		if !typeShape.MatchString(t) {
			bad = append(bad, fmt.Sprintf("resource type %q isn't a Terraform resource type", t))
		}
	}
	for kind, names := range map[string][]string{"variable": Variables, "output": Outputs} {
		for _, n := range names {
			if !regexp.MustCompile(`(?m)^\s*` + kind + `\s+"` + n + `"\s*\{`).Match(mainTF) {
				bad = append(bad, fmt.Sprintf("%s declares no %s %q", MainTF, kind, n))
			}
		}
	}
	if p.AppServers && !regexp.MustCompile(`(?m)^\s*variable\s+"`+RoleVariable+`"\s*\{`).Match(mainTF) {
		bad = append(bad, fmt.Sprintf(`%s declares no variable %q, which "app_servers" needs`, MainTF, RoleVariable))
	}
	if !regexp.MustCompile(`(?m)^\s*backend\s+"local"`).Match(mainTF) {
		bad = append(bad, MainTF+` needs an empty backend "local" {} block: hsctl keeps the state on this server`)
	}
	if len(bad) > 0 {
		sort.Strings(bad)
		return p, fmt.Errorf("%s isn't a usable provider:\n  - %s", id, strings.Join(bad, "\n  - "))
	}
	return p, nil
}

// Noun is what the provider calls a resource type, or "" when it doesn't say.
func (p Provider) Noun(resourceType string) string {
	if n := p.Resources[resourceType]; n != "" {
		return n
	}
	if resourceType == p.Server {
		return "server"
	}
	return ""
}

// Plan is the plan to use when none was chosen.
func (p Provider) Plan() string {
	if p.DefaultPlan != "" {
		return p.DefaultPlan
	}
	if len(p.Plans) > 0 {
		return p.Plans[0].ID
	}
	return ""
}

// CheckKeys checks one value per key against its pattern and returns them by variable name.
func (p Provider) CheckKeys(vals map[string]string) (map[string]string, error) {
	out := map[string]string{}
	for _, k := range p.Keys {
		v := strings.TrimSpace(vals[k.Env])
		switch {
		case v == "":
			return nil, fmt.Errorf("%s's %s is missing", p.Name, strings.ToLower(k.Label))
		case strings.ContainsAny(v, "'\r\n\x00"):
			return nil, fmt.Errorf("%s's %s holds a quote or a line break", p.Name, strings.ToLower(k.Label))
		case k.Pattern != "" && !regexp.MustCompile(k.Pattern).MatchString(v):
			hint := ""
			if k.Hint != "" {
				hint = " (" + k.Hint + ")"
			}
			return nil, fmt.Errorf("that doesn't look like %s's %s%s", p.Name, strings.ToLower(k.Label), hint)
		}
		out[k.Env] = v
	}
	return out, nil
}

// maxFile is the largest file a provider's folder may hold.
const maxFile = 1 << 20

// Install puts a new provider's files into dir/id after checking them. It never replaces a
// provider that came with the repo, and replaces one of your own only with replace set.
func Install(dir, id string, files map[string][]byte, replace bool) (Provider, error) {
	if err := ValidID(id); err != nil {
		return Provider{}, err
	}
	if shipped[id] {
		return Provider{}, fmt.Errorf("%s comes with hsctl — give your provider another name", id)
	}
	dest := filepath.Join(dir, id)
	if fsutil.Exists(dest) && !replace {
		return Provider{}, fmt.Errorf("there's already a provider called %s — remove it first, or replace it", id)
	}
	if files[Manifest] == nil || files[MainTF] == nil {
		return Provider{}, fmt.Errorf("a provider needs at least %s and %s", Manifest, MainTF)
	}
	for name, b := range files {
		if !fileShape.MatchString(name) || name == "." || name == ".." {
			return Provider{}, fmt.Errorf("%q isn't a plain file name (a provider's folder is flat: no sub-folders)", name)
		}
		if len(b) > maxFile {
			return Provider{}, fmt.Errorf("%s is larger than 1 MB", name)
		}
	}
	p, err := Parse(id, files[Manifest], files[MainTF])
	if err != nil {
		return p, err
	}
	if err := fsutil.MkdirAllOwned(dir, 0755); err != nil {
		return p, err
	}
	tmp, err := os.MkdirTemp(dir, ".new-"+id+"-")
	if err != nil {
		return p, err
	}
	defer os.RemoveAll(tmp)
	for name, b := range files {
		mode := os.FileMode(0644)
		if strings.HasSuffix(name, ".sh") {
			mode = 0755
		}
		if err := os.WriteFile(filepath.Join(tmp, name), b, mode); err != nil {
			return p, err
		}
	}
	if err := os.Chmod(tmp, 0755); err != nil {
		return p, err
	}
	if err := os.RemoveAll(dest); err != nil {
		return p, err
	}
	if err := os.Rename(tmp, dest); err != nil {
		return p, err
	}
	fsutil.InheritOwner(dest)
	for name := range files {
		fsutil.InheritOwner(filepath.Join(dest, name))
	}
	_, p.Locked = files[LockFile]
	return p, nil
}

// Remove deletes a provider you added. The ones that come with the repo stay.
func Remove(dir, id string) error {
	if err := ValidID(id); err != nil {
		return err
	}
	if shipped[id] {
		return fmt.Errorf("%s comes with hsctl and can't be removed", id)
	}
	dest := filepath.Join(dir, id)
	if !fsutil.Exists(dest) {
		return fmt.Errorf("there's no provider called %s", id)
	}
	return os.RemoveAll(dest)
}
