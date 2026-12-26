//go:build integration

package infra_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Rishikesh01/homeserver/hsctl/internal/docker"
	"github.com/Rishikesh01/homeserver/hsctl/internal/infra"
	"github.com/Rishikesh01/homeserver/hsctl/internal/itest"
	"github.com/Rishikesh01/homeserver/hsctl/internal/paths"
	"github.com/Rishikesh01/homeserver/hsctl/internal/provider"
)

func checkout(t *testing.T) paths.Repo {
	t.Helper()
	return itest.CheckoutFolders(t, infra.Folder)
}

func runner(t *testing.T, repo paths.Repo) *infra.Runner {
	t.Helper()
	itest.NeedDocker(t)
	var log bytes.Buffer
	r := infra.New(repo, docker.New(repo.Root))
	r.Out, r.Err = &log, &log
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("terraform's output:\n%s", log.String())
		}
	})
	return r
}

// The roots' own `terraform test` suites (mocked providers: no accounts needed) pass on the pinned
// Terraform, with exactly the locked provider versions, and Terraform writes as the repo's owner.
func TestModules(t *testing.T) {
	repo := checkout(t)
	r := runner(t, repo)
	roots := []infra.Root{infra.DNS, infra.NetBird}
	for _, p := range provider.List(provider.Dir(repo.Root)) {
		if p.Problem != "" || !p.Shipped || !p.Locked {
			t.Errorf("the provider %s that comes with the repo isn't ready to use: %+v", p.ID, p)
		}
		roots = append(roots, infra.Root(p.ID))
	}
	if len(roots) != 4 {
		t.Fatalf("roots = %v, want dns, netbird and the two providers the repo comes with", roots)
	}
	for _, root := range roots {
		t.Run(string(root), func(t *testing.T) {
			if err := r.Init(root); err != nil {
				t.Fatal(err)
			}
			if err := r.Terraform(root, "validate", "-no-color"); err != nil {
				t.Fatal(err)
			}
			if err := r.Terraform(root, "test", "-no-color"); err != nil {
				t.Fatal(err)
			}
			dir := r.StateDir(root)
			fi, err := os.Stat(dir)
			if err != nil {
				t.Fatal(err)
			}
			if fi.Mode().Perm() != 0700 {
				t.Errorf("%s is %v, want 0700: it holds the state's secrets", dir, fi.Mode().Perm())
			}
			want := itest.Owner(t, repo.Root)
			for _, p := range []string{dir, filepath.Join(dir, ".terraform")} {
				if got := itest.Owner(t, p); got != want {
					t.Errorf("%s is owned by %s, want the repo's owner %s", p, got, want)
				}
			}
		})
	}
}

// A stand-in dns root made of Terraform's built-in terraform_data, so a real plan, apply and
// destroy run end to end without a Cloudflare account. server stands for something a change can
// only make by replacing it.
const standIn = `
terraform {
  backend "local" {}
}

variable "name" { type = string }
variable "ipv4" { type = string }
variable "server" {
  type    = string
  default = "one"
}

resource "terraform_data" "record" {
  input = { name = var.name, content = var.ipv4 }
}

resource "terraform_data" "server" {
  triggers_replace = var.server
}

output "ipv4" { value = terraform_data.record.output.content }
`

func actions(p *infra.Plan) map[string]infra.Action {
	m := map[string]infra.Action{}
	for _, c := range p.Changes {
		m[c.Address] = c.Action
	}
	return m
}

// Plan saves exactly what Apply carries out, reports each change and which ones lose something,
// and keeps the state (and the variables) in the root's private state folder.
func TestPlanApply(t *testing.T) {
	repo := checkout(t)
	dns := repo.Path(infra.Folder, "dns")
	for _, f := range []string{"main.tf", "dns.tftest.hcl", ".terraform.lock.hcl"} {
		if err := os.Remove(filepath.Join(dns, f)); err != nil {
			t.Fatal(err)
		}
	}
	itest.WriteFile(t, dns, "main.tf", standIn)
	if err := os.Chmod(filepath.Join(dns, "main.tf"), 0644); err != nil {
		t.Fatal(err)
	}
	r := runner(t, repo)
	state := r.StateDir(infra.DNS)
	vars := map[string]string{"name": "netbird.example.com", "ipv4": "203.0.113.7"}

	if err := r.Apply(infra.DNS, ""); err == nil || !strings.Contains(err.Error(), "preview the changes first") {
		t.Fatalf("Apply without a saved plan: %v, want a refusal", err)
	}

	p, err := r.Plan(infra.DNS, vars)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := actions(p), map[string]infra.Action{"terraform_data.record": infra.Create, "terraform_data.server": infra.Create}; !mapsEqual(got, want) {
		t.Fatalf("first plan = %v, want %v", got, want)
	}
	if len(p.Losses()) != 0 {
		t.Errorf("creating loses nothing, got losses %v", p.Losses())
	}
	if p.Confirmation() != "" {
		t.Errorf("creating needs no confirmation, got %q", p.Confirmation())
	}
	if fi, err := os.Stat(filepath.Join(state, "hsctl.tfvars.json")); err != nil || fi.Mode().Perm() != 0600 {
		t.Errorf("the variables file: %v, %v; want 0600", fi, err)
	}
	if err := r.Apply(infra.DNS, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(state, "terraform.tfstate")); err != nil {
		t.Errorf("the state must be in the root's state folder: %v", err)
	}
	if _, err := os.Stat(filepath.Join(state, "plan.out")); !os.IsNotExist(err) {
		t.Errorf("the applied plan must be deleted (it holds secrets): %v", err)
	}
	if err := r.Apply(infra.DNS, ""); err == nil {
		t.Error("a plan must apply once only")
	}
	out, err := r.Outputs(infra.DNS)
	if err != nil {
		t.Fatal(err)
	}
	if out["ipv4"] != "203.0.113.7" {
		t.Errorf("outputs = %v, want ipv4 203.0.113.7", out)
	}

	if p, err = r.Plan(infra.DNS, vars); err != nil {
		t.Fatal(err)
	}
	if !p.Empty() {
		t.Errorf("re-planning the same variables = %v, want no changes", actions(p))
	}

	moved := map[string]string{"name": "netbird.example.com", "ipv4": "198.51.100.4", "server": "two"}
	if p, err = r.Plan(infra.DNS, moved); err != nil {
		t.Fatal(err)
	}
	if got, want := actions(p), map[string]infra.Action{"terraform_data.record": infra.Update, "terraform_data.server": infra.Replace}; !mapsEqual(got, want) {
		t.Fatalf("moving plan = %v, want %v", got, want)
	}
	if l := p.Losses(); len(l) != 1 || l[0].Address != "terraform_data.server" {
		t.Errorf("losses = %v, want just the replaced server", l)
	}
	// Losing something needs the operator's typed confirmation; without it nothing changes and the
	// plan stays saved for a second try.
	for _, typed := range []string{"", "yes", "aws"} {
		var ce *infra.ConfirmError
		if err := r.Apply(infra.DNS, typed); !errors.As(err, &ce) || ce.Want != "dns" || len(ce.Losses) != 1 {
			t.Fatalf("Apply(%q) of a replacing plan = %v, want a ConfirmError asking for dns", typed, err)
		}
	}
	if out, err = r.Outputs(infra.DNS); err != nil || out["ipv4"] != "203.0.113.7" {
		t.Errorf("a refused plan changed something: outputs %v, %v", out, err)
	}
	if err := r.Apply(infra.DNS, "dns"); err != nil {
		t.Fatal(err)
	}
	if out, err = r.Outputs(infra.DNS); err != nil || out["ipv4"] != "198.51.100.4" {
		t.Errorf("outputs after the move = %v, %v", out, err)
	}

	// Tearing down after a move reuses the variables last planned with: by then the settings
	// describe the new place.
	if _, err := r.PlanDestroy(infra.NetBird); err == nil || !strings.Contains(err.Error(), "never applied") {
		t.Errorf("PlanDestroy of a root never used = %v, want a refusal", err)
	}
	if p, err = r.PlanDestroy(infra.DNS); err != nil {
		t.Fatal(err)
	}
	if got, want := actions(p), map[string]infra.Action{"terraform_data.record": infra.Delete, "terraform_data.server": infra.Delete}; !mapsEqual(got, want) {
		t.Fatalf("destroy plan = %v, want %v", got, want)
	}
	if len(p.Losses()) != 2 {
		t.Errorf("tearing down loses both, got %v", p.Losses())
	}
	if err := r.Apply(infra.DNS, ""); err == nil {
		t.Fatal("tearing down went ahead without a confirmation")
	}
	if !r.Applied(infra.DNS) || r.Applied(infra.NetBird) {
		t.Errorf("Applied before the teardown: dns %v (want true), netbird %v (want false)", r.Applied(infra.DNS), r.Applied(infra.NetBird))
	}
	if err := r.Apply(infra.DNS, " dns\n"); err != nil {
		t.Fatal(err)
	}
	// Terraform keeps the state file after a teardown, with nothing in it: nothing stands any more.
	if r.Applied(infra.DNS) {
		t.Error("Applied is still true after everything was torn down")
	}
	if out, err = r.Outputs(infra.DNS); err != nil || len(out) != 0 {
		t.Errorf("outputs after tearing down = %v, %v; want none", out, err)
	}
	if want, got := itest.Owner(t, repo.Root), itest.Owner(t, filepath.Join(state, "terraform.tfstate")); got != want {
		t.Errorf("the state is owned by %s, want the repo's owner %s", got, want)
	}
}

func mapsEqual(a, b map[string]infra.Action) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

// Each root's container gets its own token and no other root's, so a run of the NetBird code
// can't touch the VPS provider's account and the like, and a provider someone added sees neither
// the Cloudflare token nor another provider's keys.
func TestTokensStayWithTheirRoot(t *testing.T) {
	itest.NeedDocker(t)
	repo := checkout(t)
	tokens := map[string][]string{
		"dns":     {"CLOUDFLARE_API_TOKEN"},
		"vps":     {"AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY"},
		"netbird": {"NB_MANAGEMENT_URL", "NB_PAT"},
		"other":   {"DIGITALOCEAN_TOKEN"}, // another provider's: nobody gets it while aws runs
	}
	var env strings.Builder
	for _, root := range []string{"dns", "netbird"} {
		for _, k := range tokens[root] {
			fmt.Fprintf(&env, "%s=secret-%s\n", k, k)
		}
	}
	env.WriteString("HS_PROVIDER=aws\n")
	itest.WriteFile(t, repo.Path(infra.Folder), ".env", env.String())
	itest.WriteFile(t, repo.Path(infra.Folder, "state", "aws"), infra.KeysFile,
		"AWS_ACCESS_KEY_ID='secret-AWS_ACCESS_KEY_ID'\nAWS_SECRET_ACCESS_KEY='secret-AWS_SECRET_ACCESS_KEY'\n")
	itest.WriteFile(t, repo.Path(infra.Folder, "state", "digitalocean"), infra.KeysFile, "DIGITALOCEAN_TOKEN='secret-DIGITALOCEAN_TOKEN'\n")
	out := itest.Docker(t, "compose", "--project-directory", repo.Path(infra.Folder), "config", "--format", "json")
	var cfg struct {
		Services map[string]struct {
			Environment map[string]*string `json:"environment"`
			Volumes     []struct {
				Source, Target string
				ReadOnly       bool `json:"read_only"`
			} `json:"volumes"`
		} `json:"services"`
	}
	if err := json.Unmarshal([]byte(out), &cfg); err != nil {
		t.Fatal(err)
	}
	// Where each service's code and state come from. lock is the one that may write to the code
	// folder (the lock file of a provider that was added without one), and it gets no token.
	folder := map[string]string{"dns": "dns", "netbird": "netbird", "vps": "aws", "lock": "aws"}
	if len(cfg.Services) != len(folder) {
		t.Fatalf("services = %d, want %d: dns, netbird, vps and lock", len(cfg.Services), len(folder))
	}
	for name, want := range folder {
		svc, ok := cfg.Services[name]
		if !ok {
			t.Errorf("no compose service %s", name)
			continue
		}
		for owner, keys := range tokens {
			for _, k := range keys {
				v := svc.Environment[k]
				switch {
				case owner == name && (v == nil || *v != "secret-"+k):
					t.Errorf("%s doesn't get its token %s", name, k)
				case owner != name && v != nil && *v != "":
					t.Errorf("%s gets %s's token %s", name, owner, k)
				}
			}
		}
		for _, v := range svc.Volumes {
			if v.Target == "/work" && (v.ReadOnly == (name == "lock") || filepath.Base(v.Source) != want) {
				t.Errorf("%s mounts %s at /work (read-only %v), want its own code, read-only for all but lock", name, v.Source, v.ReadOnly)
			}
			if v.Target == "/state" && filepath.Base(v.Source) != want {
				t.Errorf("%s mounts state %s, want its own", name, v.Source)
			}
			if strings.HasSuffix(v.Source, "/"+infra.Folder) {
				t.Errorf("%s mounts all of infra/ (and its .env): %s", name, v.Source)
			}
		}
	}
}

// An app server's runs mount its own state folder, with its provider's keys: no other server's
// state, so a teardown of one never sees another.
func TestAppServerState(t *testing.T) {
	itest.NeedDocker(t)
	repo := checkout(t)
	itest.WriteFile(t, repo.Path(infra.Folder), ".env", "HS_PROVIDER=aws\nHS_STATE=servers/aws/media\n")
	itest.WriteFile(t, repo.Path(infra.Folder, "state", "aws"), infra.KeysFile, "AWS_ACCESS_KEY_ID='secret-id'\n")
	out := itest.Docker(t, "compose", "--project-directory", repo.Path(infra.Folder), "config", "--format", "json")
	var cfg struct {
		Services map[string]struct {
			Environment map[string]*string                `json:"environment"`
			Volumes     []struct{ Source, Target string } `json:"volumes"`
		} `json:"services"`
	}
	if err := json.Unmarshal([]byte(out), &cfg); err != nil {
		t.Fatal(err)
	}
	vps := cfg.Services["vps"]
	if v := vps.Environment["AWS_ACCESS_KEY_ID"]; v == nil || *v != "secret-id" {
		t.Errorf("the app server's run doesn't get its provider's keys: %v", v)
	}
	for _, v := range vps.Volumes {
		switch v.Target {
		case "/state":
			if want := repo.Path(infra.Folder, "state", "servers", "aws", "media"); v.Source != want {
				t.Errorf("the app server's run mounts state %s, want %s", v.Source, want)
			}
		case "/work":
			if filepath.Base(v.Source) != "aws" {
				t.Errorf("the app server's run mounts code %s, want its provider's", v.Source)
			}
		}
	}
}

// A provider someone added, made of Terraform's built-in terraform_data so no account is needed:
// its code is planned, applied and torn down like the ones that come with the repo, it gets its
// keys and only its keys, and its lock file is written the first time it runs.
func TestAddedProvider(t *testing.T) {
	repo := checkout(t)
	r := runner(t, repo)
	const mainTF = `
terraform {
  backend "local" {}
}

variable "region" { type = string }
variable "plan" {
  type    = string
  default = "small"
}
variable "name" { type = string }
variable "ssh_public_key" { type = string }
variable "ssh_from" { type = list(string) }
variable "role" {
  type    = string
  default = "control-plane"
}

# The key reaches the code as the environment variable its manifest names.
variable "token" {
  type      = string
  sensitive = true
}

resource "terraform_data" "box" {
  input = { name = var.name, region = var.region, plan = var.plan, authed = nonsensitive(var.token) != "" }
}

output "ipv4" { value = "203.0.113.9" }
output "ssh_user" { value = "root" }
output "name" { value = terraform_data.box.output.name }
output "authed" { value = terraform_data.box.output.authed }
`
	const manifest = `{"name": "Mine", "keys": [{"env": "TF_VAR_token", "label": "Token"}],
  "regions": [{"id": "north"}], "plans": [{"id": "small"}], "server": "terraform_data",
  "resources": {"terraform_data": "box"}}`
	p, err := provider.Install(provider.Dir(repo.Root), "mine", map[string][]byte{
		provider.Manifest: []byte(manifest), provider.MainTF: []byte(mainTF)}, false)
	if err != nil || p.Locked {
		t.Fatalf("Install = %+v, %v", p, err)
	}
	itest.WriteFile(t, r.StateDir("mine"), infra.KeysFile, "TF_VAR_token='s3cret$HOME'\n")
	if os.Geteuid() == 0 {
		// As hsctl leaves it when it stores a provider's keys: the repo owner's.
		itest.Chown(t, repo.Path(infra.Folder, "state"), itest.AdminUID, itest.AdminGID)
	}
	vars := map[string]any{"region": "north", "name": "homeserver-netbird", "ssh_public_key": "ssh-ed25519 AAAA", "ssh_from": []string{"198.51.100.4/32"}}
	plan, err := r.Plan("mine", vars)
	if err != nil {
		t.Fatal(err)
	}
	if got := plan.Sentences(); !slices.Equal(got, []string{"Create the box at Mine"}) {
		t.Errorf("the plan reads %q", got)
	}
	if p, err := provider.Load(provider.Dir(repo.Root), "mine"); err != nil || !p.Locked {
		t.Errorf("after its first run the provider has no lock file: %+v, %v", p, err)
	}
	if err := r.Apply("mine", ""); err != nil {
		t.Fatal(err)
	}
	out, err := r.Outputs("mine")
	if err != nil || out["ipv4"] != "203.0.113.9" || out["name"] != "homeserver-netbird" || out["authed"] != true {
		t.Fatalf("outputs = %v, %v", out, err)
	}

	// A server for apps at the same provider has a state of its own beside the control plane's: made
	// and torn down without touching it, with the provider's keys all the same.
	var ce *infra.ConfirmError
	apps := infra.ServerRoot("mine", "media")
	if got, want := r.StateDir(apps), repo.Path(infra.Folder, "state", "servers", "mine", "media"); got != want {
		t.Errorf("the app server's state is in %s, want %s", got, want)
	}
	if r.Applied(apps) {
		t.Fatal("an app server that was never made counts as standing")
	}
	vars["name"], vars["role"] = "homeserver-apps-media", "apps"
	if plan, err = r.Plan(apps, vars); err != nil {
		t.Fatal(err)
	}
	if got := plan.Sentences(); !slices.Equal(got, []string{"Create the box at Mine"}) {
		t.Errorf("the app server's plan reads %q (the control plane's box must not be in it)", got)
	}
	if err := r.Apply(apps, ""); err != nil {
		t.Fatal(err)
	}
	if out, err := r.Outputs(apps); err != nil || out["name"] != "homeserver-apps-media" || out["authed"] != true {
		t.Fatalf("the app server's outputs = %v, %v", out, err)
	}
	if !r.Applied(apps) || !r.Applied("mine") {
		t.Fatalf("both servers stand: apps %v, control plane %v", r.Applied(apps), r.Applied("mine"))
	}
	if plan, err = r.PlanDestroy(apps); err != nil {
		t.Fatal(err)
	}
	if err := r.Apply(apps, "mine"); !errors.As(err, &ce) || ce.Want != "media" {
		t.Fatalf("tearing the app server down asks for its own name, got %v", err)
	}
	if err := r.Apply(apps, "media"); err != nil {
		t.Fatal(err)
	}
	if r.Applied(apps) || !r.Applied("mine") {
		t.Fatalf("after the app server's teardown: apps %v (want false), control plane %v (want true)", r.Applied(apps), r.Applied("mine"))
	}

	// Tearing it down deletes the server, so it has to be confirmed: by the server's name when the
	// resource has one, else (as here) by the provider's.
	if plan, err = r.PlanDestroy("mine"); err != nil {
		t.Fatal(err)
	}
	if got := plan.Sentences(); !slices.Equal(got, []string{"Delete the box at Mine and everything on it"}) {
		t.Errorf("the teardown reads %q", got)
	}
	if err := r.Apply("mine", "yes"); !errors.As(err, &ce) || ce.Want != "mine" {
		t.Fatalf("tearing down without the name = %v", err)
	}
	if err := r.Apply("mine", "mine"); err != nil {
		t.Fatal(err)
	}
	if r.Applied("mine") {
		t.Error("the provider's server still counts as standing after its teardown")
	}
}

// Describe says what a change does in words someone can confirm, and Losses flags what can't be
// undone.
func TestDescribe(t *testing.T) {
	aws, err := provider.Load(provider.Dir(itest.SourceRoot(t)), "aws")
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name string
		c    infra.Change
		want string
	}{
		{"new record", infra.Change{Type: "cloudflare_dns_record", Action: infra.Create,
			After: map[string]any{"name": "netbird.example.com", "content": "203.0.113.7"}},
			"Create the public DNS record netbird.example.com → 203.0.113.7"},
		{"repointed record", infra.Change{Type: "cloudflare_dns_record", Action: infra.Update,
			Before: map[string]any{"name": "netbird.example.com", "content": "198.51.100.4"},
			After:  map[string]any{"name": "netbird.example.com", "content": "203.0.113.7"}},
			"Point netbird.example.com at 203.0.113.7 instead of 198.51.100.4"},
		{"removed record", infra.Change{Type: "cloudflare_dns_record", Action: infra.Delete,
			Before: map[string]any{"name": "netbird.example.com"}},
			"Remove the public DNS record netbird.example.com"},
		{"new server", infra.Change{Type: "aws_lightsail_instance", Action: infra.Create,
			After: map[string]any{"name": "homeserver-netbird", "bundle_id": "small_3_0"}},
			"Create the Lightsail server homeserver-netbird at AWS Lightsail"},
		{"replaced server", infra.Change{Type: "aws_lightsail_instance", Action: infra.Replace,
			Before: map[string]any{"name": "homeserver-netbird"}, After: map[string]any{"name": "homeserver-netbird"}},
			"Replace the Lightsail server homeserver-netbird at AWS Lightsail: everything on it is lost"},
		{"deleted server", infra.Change{Type: "aws_lightsail_instance", Action: infra.Delete,
			Before: map[string]any{"name": "homeserver-netbird"}},
			"Delete the Lightsail server homeserver-netbird at AWS Lightsail and everything on it"},
		{"released IP", infra.Change{Type: "aws_lightsail_static_ip", Action: infra.Delete,
			Before: map[string]any{"name": "homeserver-netbird-ip", "ip_address": "203.0.113.7"}},
			"Delete the static IP homeserver-netbird-ip at AWS Lightsail"},
		{"firewall", infra.Change{Type: "aws_lightsail_instance_public_ports", Action: infra.Create,
			After: map[string]any{"instance_name": "homeserver-netbird"}},
			"Create the firewall at AWS Lightsail"},
		{"policy", infra.Change{Type: "netbird_policy", Action: infra.Create,
			After: map[string]any{"name": "family to homeserver", "rule": []any{map[string]any{"protocol": "tcp", "ports": []any{"443"}}}}},
			`Create the NetBird access policy "family to homeserver" (tcp 443)`},
		{"zone", infra.Change{Type: "netbird_dns_zone", Action: infra.Create, After: map[string]any{"domain": "home.example.com"}},
			"Create the VPN-only DNS zone home.example.com"},
		{"VPN record", infra.Change{Type: "netbird_dns_record", Action: infra.Create,
			After: map[string]any{"name": "vault.home.example.com", "content": "100.92.0.10"}},
			"Point vault.home.example.com at 100.92.0.10 on the VPN"},
		{"anything else", infra.Change{Address: "terraform_data.x", Type: "terraform_data", Action: infra.Update},
			"Change terraform_data.x"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := (&infra.Plan{Root: "aws", Provider: aws}).Describe(c.c); got != c.want {
				t.Errorf("Describe = %q\nwant       %q", got, c.want)
			}
		})
	}

	p := &infra.Plan{Root: "aws", Provider: aws, Changes: []infra.Change{cases[0].c, cases[6].c, cases[4].c}}
	var lost []string
	for _, c := range p.Losses() {
		lost = append(lost, c.Type)
	}
	if want := []string{"aws_lightsail_static_ip", "aws_lightsail_instance"}; !slices.Equal(lost, want) {
		t.Errorf("Losses = %v, want %v", lost, want)
	}
	// Deleting a server is confirmed by typing its name, whatever else goes with it.
	if got := p.Confirmation(); got != "homeserver-netbird" {
		t.Errorf("Confirmation = %q, want the server's name", got)
	}
	ip := &infra.Plan{Root: "aws", Provider: aws, Changes: []infra.Change{cases[6].c}}
	if got := ip.Confirmation(); got != "aws" {
		t.Errorf("Confirmation without a server = %q, want the root's name", got)
	}
	if got := (&infra.Plan{Root: infra.DNS, Changes: []infra.Change{cases[0].c}}).Confirmation(); got != "" {
		t.Errorf("Confirmation when nothing is lost = %q, want none", got)
	}
}

// TestStanding: a provider's server counts as standing only while its state file lists resources.
// Terraform keeps the file, empty, after a teardown; a file that can't be read says nothing stands.
func TestStanding(t *testing.T) {
	dir := t.TempDir()
	for _, c := range []struct {
		name    string
		content string // "-" for no file
		want    bool
	}{
		{"no file", "-", false},
		{"an empty file", "", false},
		{"not JSON", "<<<<<<< a merge gone wrong", false},
		{"cut short", `{"version":4,"resources":[{"type":"aws_lightsail_instance"`, false},
		{"JSON of another shape", `["resources"]`, false},
		{"resources that aren't a list", `{"version":4,"resources":{"aws_lightsail_instance":{}}}`, false},
		{"no resources field", `{"version":4,"serial":7,"outputs":{}}`, false},
		{"resources null", `{"version":4,"resources":null}`, false},
		{"after a teardown", `{"version":4,"serial":9,"outputs":{},"resources":[]}`, false},
		{"one resource", `{"version":4,"resources":[{"mode":"managed","type":"aws_lightsail_instance","name":"control_plane","instances":[{}]}]}`, true},
		{"only what a teardown left half-done", `{"version":4,"resources":[{"type":"aws_lightsail_static_ip","name":"ip"}]}`, true},
		// Outputs alone are no server: they outlive nothing.
		{"outputs but no resources", `{"version":4,"outputs":{"ipv4":{"value":"203.0.113.7"}},"resources":[]}`, false},
	} {
		path := filepath.Join(dir, strings.ReplaceAll(c.name, " ", "-"), "terraform.tfstate")
		if c.content != "-" {
			itest.WriteFile(t, filepath.Dir(path), "terraform.tfstate", c.content)
		}
		if got := infra.Standing(path); got != c.want {
			t.Errorf("%s: Standing = %v, want %v", c.name, got, c.want)
		}
	}
	// Applied is Standing for a root's own state file.
	repo := itest.Repo(t)
	r := infra.New(repo, nil)
	if r.Applied("aws") {
		t.Error("Applied(aws) in a checkout where nothing was ever planned")
	}
	itest.WriteFile(t, repo.Root, "infra/state/aws/terraform.tfstate", `{"resources":[{"type":"aws_lightsail_instance"}]}`)
	itest.WriteFile(t, repo.Root, "infra/state/dns/terraform.tfstate", `{"resources":[]}`)
	if !r.Applied("aws") || r.Applied(infra.DNS) || r.Applied("digitalocean") {
		t.Errorf("Applied: aws %v (want true), dns %v and digitalocean %v (want false)", r.Applied("aws"), r.Applied(infra.DNS), r.Applied("digitalocean"))
	}
	if got, want := r.StateDir("aws"), repo.Path("infra", "state", "aws"); got != want {
		t.Errorf("StateDir(aws) = %s, want %s", got, want)
	}
}

// TestRoots: every root but dns and netbird is a VPS provider's, and lives under infra/providers.
func TestRoots(t *testing.T) {
	for _, c := range []struct {
		root     infra.Root
		provider bool
		path     string
	}{
		{infra.DNS, false, "infra/dns"},
		{infra.NetBird, false, "infra/netbird"},
		{"aws", true, "infra/providers/aws"},
		{"my-cloud", true, "infra/providers/my-cloud"},
		{infra.ServerRoot("aws", "media"), true, "infra/providers/aws (the server media)"},
	} {
		if c.root.IsProvider() != c.provider || c.root.Path() != c.path {
			t.Errorf("%s: IsProvider %v, Path %q; want %v, %q", c.root, c.root.IsProvider(), c.root.Path(), c.provider, c.path)
		}
	}
	if r := infra.ServerRoot("aws", "media"); r.Provider() != "aws" || r.Server() != "media" {
		t.Errorf("ServerRoot: provider %q, server %q", r.Provider(), r.Server())
	}
	if r := infra.Root("aws"); r.Provider() != "aws" || r.Server() != "" {
		t.Errorf("a control plane's root: provider %q, server %q", r.Provider(), r.Server())
	}
}

// TestDescribeNetBird: the changes to NetBird's own configuration, and to a provider hsctl knows
// nothing about, in words: what TestDescribe's cases leave out.
func TestDescribeNetBird(t *testing.T) {
	mine := provider.Provider{ID: "mine", Server: "mine_server"} // no name, no words for its resources
	for _, c := range []struct {
		name string
		p    infra.Plan
		c    infra.Change
		want string
	}{
		{"new group", infra.Plan{}, infra.Change{Type: "netbird_group", Action: infra.Create, After: map[string]any{"name": "family"}},
			"Create the NetBird group family"},
		{"deleted group, named from what it was", infra.Plan{}, infra.Change{Type: "netbird_group", Action: infra.Delete, Before: map[string]any{"name": "controlplane"}},
			"Delete the NetBird group controlplane"},
		{"replaced setup key", infra.Plan{}, infra.Change{Type: "netbird_setup_key", Action: infra.Replace,
			Before: map[string]any{"name": "homeserver"}, After: map[string]any{"name": "homeserver"}}, "Replace the NetBird setup key homeserver"},
		{"changed policy without rules", infra.Plan{}, infra.Change{Type: "netbird_policy", Action: infra.Update, After: map[string]any{"name": "all"}},
			`Change the NetBird access policy "all"`},
		{"policy with two rules", infra.Plan{}, infra.Change{Type: "netbird_policy", Action: infra.Create, After: map[string]any{"name": "admin",
			"rule": []any{map[string]any{"protocol": "tcp", "ports": []any{"443", "8450"}}, map[string]any{"protocol": "icmp"}}}},
			`Create the NetBird access policy "admin" (tcp 443,8450; icmp)`},
		{"deleted zone", infra.Plan{}, infra.Change{Type: "netbird_dns_zone", Action: infra.Delete, Before: map[string]any{"domain": "home.example.com"}},
			"Delete the VPN-only DNS zone home.example.com"},
		{"repointed VPN record", infra.Plan{}, infra.Change{Type: "netbird_dns_record", Action: infra.Update,
			Before: map[string]any{"name": "vault.home.example.com", "content": "100.92.0.10"}, After: map[string]any{"name": "vault.home.example.com", "content": "100.92.0.11"}},
			"Point vault.home.example.com at 100.92.0.11 on the VPN instead of 100.92.0.10"},
		{"removed VPN record", infra.Plan{}, infra.Change{Type: "netbird_dns_record", Action: infra.Delete, Before: map[string]any{"name": "pdf.home.example.com"}},
			"Remove pdf.home.example.com from the VPN's DNS"},
		{"a record whose name isn't known yet", infra.Plan{}, infra.Change{Type: "cloudflare_dns_record", Action: infra.Create, After: map[string]any{"ttl": float64(60)}},
			"Create the public DNS record ? → ?"},
		{"replaced record", infra.Plan{}, infra.Change{Type: "cloudflare_dns_record", Action: infra.Replace,
			Before: map[string]any{"name": "netbird.example.com", "content": "198.51.100.4"}, After: map[string]any{"name": "netbird.example.com", "content": "203.0.113.7"}},
			"Point netbird.example.com at 203.0.113.7 instead of 198.51.100.4"},
		{"a nameless provider's server", infra.Plan{Provider: mine}, infra.Change{Type: "mine_server", Action: infra.Delete, Before: map[string]any{"name": "homeserver-netbird"}},
			"Delete the server homeserver-netbird and everything on it"},
		{"a server changed in place keeps its name", infra.Plan{Provider: mine}, infra.Change{Type: "mine_server", Action: infra.Update,
			Before: map[string]any{"name": "homeserver-netbird"}, After: map[string]any{"plan": "big"}}, "Change the server homeserver-netbird"},
		{"what such a provider has no word for", infra.Plan{Provider: mine}, infra.Change{Address: "mine_firewall.fw", Type: "mine_firewall", Action: infra.Replace},
			"Replace mine_firewall.fw"},
		// A provider that was removed since: its plan is still read, by address.
		{"a provider that's gone", infra.Plan{Root: "gone"}, infra.Change{Address: "gone_server.s", Type: "gone_server", Action: infra.Delete,
			Before: map[string]any{"name": "homeserver-netbird"}}, "Delete gone_server.s"},
	} {
		if got := c.p.Describe(c.c); got != c.want {
			t.Errorf("%s: Describe = %q\nwant %q", c.name, got, c.want)
		}
	}

	// What the operator types: the server's name when one goes, else the root's; and the refusal
	// lists what goes above it.
	gone := infra.Plan{Root: "gone", Changes: []infra.Change{{Address: "gone_server.s", Type: "gone_server", Action: infra.Delete, Before: map[string]any{"name": "homeserver-netbird"}}}}
	if got := gone.Confirmation(); got != "gone" {
		t.Errorf("Confirmation for a provider whose manifest is gone = %q, want the root's name", got)
	}
	unnamed := infra.Plan{Root: "mine", Provider: mine, Changes: []infra.Change{{Type: "mine_server", Action: infra.Replace, Before: map[string]any{}}}}
	if got := unnamed.Confirmation(); got != "mine" {
		t.Errorf("Confirmation for a server without a name = %q, want the root's name", got)
	}
	quiet := infra.Plan{Root: infra.NetBird, Changes: []infra.Change{{Type: "netbird_group", Action: infra.Update}, {Type: "netbird_group", Action: infra.Create}}}
	if quiet.Empty() || len(quiet.Losses()) != 0 || quiet.Confirmation() != "" || len(quiet.Sentences()) != 2 {
		t.Errorf("a plan that only creates and changes: empty %v, losses %v, confirmation %q, sentences %v",
			quiet.Empty(), quiet.Losses(), quiet.Confirmation(), quiet.Sentences())
	}
	if !(&infra.Plan{}).Empty() {
		t.Error("a plan without changes isn't Empty")
	}
	ce := &infra.ConfirmError{Losses: []string{"Delete the server x and everything on it", "Delete the static IP y"}, Want: "x"}
	if want := "this can't be undone:\n  - Delete the server x and everything on it\n  - Delete the static IP y\ntype x to confirm"; ce.Error() != want {
		t.Errorf("ConfirmError =\n%s\nwant\n%s", ce.Error(), want)
	}
}
