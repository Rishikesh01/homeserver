//go:build integration

package infra_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Rishikesh01/homeserver/hsctl/internal/docker"
	"github.com/Rishikesh01/homeserver/hsctl/internal/infra"
	"github.com/Rishikesh01/homeserver/hsctl/internal/itest"
	"github.com/Rishikesh01/homeserver/hsctl/internal/paths"
)

// checkout copies the real infra/ (code, lock files, tests; no state or .env) into a temp repo,
// owned by the stand-in admin when the test runs as root.
func checkout(t *testing.T) paths.Repo {
	t.Helper()
	src := filepath.Join(itest.SourceRoot(t), infra.Folder)
	root := filepath.Join(t.TempDir(), "homeserver")
	err := filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, p)
		if rel == "state" || rel == ".env" {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		dst := filepath.Join(root, infra.Folder, rel)
		if d.IsDir() {
			return os.MkdirAll(dst, 0755)
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		return os.WriteFile(dst, b, 0644)
	})
	if err != nil {
		t.Fatal(err)
	}
	if os.Geteuid() == 0 {
		itest.Chown(t, filepath.Dir(root), itest.AdminUID, itest.AdminGID)
	}
	return paths.Repo{Root: root}
}

func runner(t *testing.T, repo paths.Repo) (*infra.Runner, *bytes.Buffer) {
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
	return r, &log
}

// The roots' own `terraform test` suites (mocked providers: no accounts needed) pass on the pinned
// Terraform, with exactly the locked provider versions, and Terraform writes as the repo's owner.
func TestModules(t *testing.T) {
	repo := checkout(t)
	r, _ := runner(t, repo)
	for _, root := range infra.Roots {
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
	r, _ := runner(t, repo)
	state := r.StateDir(infra.DNS)
	vars := map[string]string{"name": "netbird.example.com", "ipv4": "203.0.113.7"}

	if err := r.Apply(infra.DNS, ""); err == nil || !strings.Contains(err.Error(), "preview the changes first") {
		t.Fatalf("Apply without a saved plan: %v, want a refusal", err)
	}

	p, err := r.Plan(infra.DNS, vars, false)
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

	if p, err = r.Plan(infra.DNS, vars, false); err != nil {
		t.Fatal(err)
	}
	if !p.Empty() {
		t.Errorf("re-planning the same variables = %v, want no changes", actions(p))
	}

	moved := map[string]string{"name": "netbird.example.com", "ipv4": "198.51.100.4", "server": "two"}
	if p, err = r.Plan(infra.DNS, moved, false); err != nil {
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
	if err := r.Apply(infra.DNS, " dns\n"); err != nil {
		t.Fatal(err)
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
// can't touch AWS and the like.
func TestTokensStayWithTheirRoot(t *testing.T) {
	itest.NeedDocker(t)
	repo := checkout(t)
	tokens := map[string][]string{
		"dns":     {"CLOUDFLARE_API_TOKEN"},
		"aws":     {"AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY"},
		"netbird": {"NB_MANAGEMENT_URL", "NB_PAT"},
	}
	var env strings.Builder
	for _, keys := range tokens {
		for _, k := range keys {
			fmt.Fprintf(&env, "%s=secret-%s\n", k, k)
		}
	}
	itest.WriteFile(t, repo.Path(infra.Folder), ".env", env.String())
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
	if len(cfg.Services) != len(infra.Roots) {
		t.Fatalf("services = %d, want one per root (%d)", len(cfg.Services), len(infra.Roots))
	}
	for _, root := range infra.Roots {
		svc, ok := cfg.Services[string(root)]
		if !ok {
			t.Errorf("no compose service for root %s", root)
			continue
		}
		for owner, keys := range tokens {
			for _, k := range keys {
				v := svc.Environment[k]
				switch {
				case owner == string(root) && (v == nil || *v != "secret-"+k):
					t.Errorf("%s doesn't get its token %s", root, k)
				case owner != string(root) && v != nil && *v != "":
					t.Errorf("%s gets %s's token %s", root, owner, k)
				}
			}
		}
		for _, v := range svc.Volumes {
			if v.Target == "/work" && (!v.ReadOnly || filepath.Base(v.Source) != string(root)) {
				t.Errorf("%s mounts %s at /work (read-only %v), want its own code, read-only", root, v.Source, v.ReadOnly)
			}
			if v.Target == "/state" && filepath.Base(v.Source) != string(root) {
				t.Errorf("%s mounts state %s, want its own", root, v.Source)
			}
			if strings.HasSuffix(v.Source, "/"+infra.Folder) {
				t.Errorf("%s mounts all of infra/ (and its .env): %s", root, v.Source)
			}
		}
	}
}

// Describe says what a change does in words someone can confirm, and Losses flags what can't be
// undone.
func TestDescribe(t *testing.T) {
	sshRule := map[string]any{"protocol": "tcp", "from_port": 22.0, "to_port": 22.0,
		"cidrs": []any{"198.51.100.4/32"}, "cidr_list_aliases": []any{"lightsail-connect"}}
	open := func(proto string, port float64) map[string]any {
		return map[string]any{"protocol": proto, "from_port": port, "to_port": port, "cidrs": []any{"0.0.0.0/0"}}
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
			After: map[string]any{"name": "homeserver-netbird", "bundle_id": "small_3_0", "blueprint_id": "debian_12", "availability_zone": "eu-central-1a"}},
			"Create the Lightsail server homeserver-netbird (plan small_3_0, debian_12) in eu-central-1a"},
		{"replaced server", infra.Change{Type: "aws_lightsail_instance", Action: infra.Replace,
			Before: map[string]any{"name": "homeserver-netbird"}, After: map[string]any{"name": "homeserver-netbird"}},
			"Replace the Lightsail server homeserver-netbird: everything on it is lost"},
		{"deleted server", infra.Change{Type: "aws_lightsail_instance", Action: infra.Delete,
			Before: map[string]any{"name": "homeserver-netbird"}},
			"Delete the Lightsail server homeserver-netbird and everything on it"},
		{"released IP", infra.Change{Type: "aws_lightsail_static_ip", Action: infra.Delete,
			Before: map[string]any{"name": "homeserver-netbird-ip", "ip_address": "203.0.113.7"}},
			"Release the static IP homeserver-netbird-ip (203.0.113.7): that address can't be had back"},
		{"firewall", infra.Change{Type: "aws_lightsail_instance_public_ports", Action: infra.Create,
			After: map[string]any{"instance_name": "homeserver-netbird", "port_info": []any{open("tcp", 443), open("udp", 3478), sshRule}}},
			"Set homeserver-netbird's firewall to open only 22/tcp from 198.51.100.4/32 and lightsail-connect, 3478/udp, 443/tcp"},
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
			if got := infra.Describe(c.c); got != c.want {
				t.Errorf("Describe = %q\nwant       %q", got, c.want)
			}
		})
	}

	p := &infra.Plan{Root: infra.AWS, Changes: []infra.Change{cases[0].c, cases[6].c, cases[4].c}}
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
	ip := &infra.Plan{Root: infra.AWS, Changes: []infra.Change{cases[6].c}}
	if got := ip.Confirmation(); got != "aws" {
		t.Errorf("Confirmation without a server = %q, want the root's name", got)
	}
	if got := (&infra.Plan{Root: infra.DNS, Changes: []infra.Change{cases[0].c}}).Confirmation(); got != "" {
		t.Errorf("Confirmation when nothing is lost = %q, want none", got)
	}
}
