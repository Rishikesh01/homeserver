//go:build integration

package provider_test

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Rishikesh01/homeserver/hsctl/internal/itest"
	"github.com/Rishikesh01/homeserver/hsctl/internal/provider"
)

// goodTF is Terraform code that keeps the contract: the five variables, the three outputs, a local
// backend, and the resource the manifest calls the server.
const goodTF = `terraform {
  backend "local" {}
}
variable "region" {}
variable "plan" {}
variable "name" {}
variable "ssh_public_key" {}
variable "ssh_from" {}
resource "x_server" "s" {}
output "ipv4" { value = "" }
output "ssh_user" { value = "" }
output "name" { value = "" }
`

const goodManifest = `{"name":"X","keys":[{"env":"X_TOKEN","label":"Token"}],"server":"x_server"}`

// TestValidID: a provider's name is its folder under infra/providers and under infra/state, so it
// has to be a plain word that isn't one of the folders hsctl keeps there itself.
func TestValidID(t *testing.T) {
	for _, c := range []struct{ id, want string }{
		{"hetzner", ""}, {"my-cloud-2", ""}, {"ab", ""}, {"a" + strings.Repeat("b", 30), ""},
		{"", "a provider's name is"}, {"a", "a provider's name is"}, {"a" + strings.Repeat("b", 31), "a provider's name is"},
		{"Hetzner", "a provider's name is"}, {"2cloud", "a provider's name is"}, {"-x", "a provider's name is"},
		{"my_cloud", "a provider's name is"}, {"my cloud", "a provider's name is"}, {"../aws", "a provider's name is"},
		{"a/b", "a provider's name is"}, {"aws\n", "a provider's name is"},
		// infra/state/<name> is taken.
		{"dns", "is taken"}, {"netbird", "is taken"}, {"plugins", "is taken"}, {"ssh", "is taken"}, {"none", "is taken"},
		{"servers", "is taken"}, // the app servers' states
	} {
		err := provider.ValidID(c.id)
		if (c.want == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), c.want)) {
			t.Errorf("ValidID(%q) = %v, want %q", c.id, err, c.want)
		}
	}
}

// TestParse: what a manifest and its Terraform code are refused for. Every fault is reported at
// once, so a provider is put right in one go.
func TestParse(t *testing.T) {
	without := func(line string) string {
		if !strings.Contains(goodTF, line) {
			t.Fatalf("goodTF has no line %q", line)
		}
		return strings.Replace(goodTF, line, "", 1)
	}
	key := func(k string) string { return `{"name":"X","keys":[` + k + `],"server":"x_server"}` }
	with := func(field string) string {
		return `{"name":"X","keys":[{"env":"X_TOKEN","label":"Token"}],"server":"x_server",` + field + `}`
	}
	for _, c := range []struct {
		name, manifest, tf string
		want               []string // none: it's usable
	}{
		{name: "the least a provider needs", manifest: goodManifest, tf: goodTF},
		{name: "a TF_VAR_ key is a variable, not a switch", manifest: key(`{"env":"TF_VAR_api_key","label":"Key"}`), tf: goodTF},
		{name: "indented and commented code", manifest: goodManifest,
			tf: strings.ReplaceAll(goodTF, "\nvariable", "\n  # a variable\n  variable")},

		{name: "not JSON", manifest: `{"name":`, tf: goodTF, want: []string{"provider.json isn't valid JSON"}},
		{name: "no name", manifest: `{"name":"  ","keys":[{"env":"X_TOKEN","label":"Token"}],"server":"x_server"}`, tf: goodTF, want: []string{`"name" is missing`}},
		{name: "no keys", manifest: `{"name":"X","server":"x_server"}`, tf: goodTF, want: []string{`"keys" is empty`}},
		{name: "a key that isn't a variable name", manifest: key(`{"env":"x-token","label":"Token"}`), tf: goodTF,
			want: []string{`key "x-token" isn't an environment variable name`}},
		{name: "a key with a space", manifest: key(`{"env":"X TOKEN","label":"Token"}`), tf: goodTF, want: []string{`key "X TOKEN" isn't an environment variable name`}},
		{name: "a key that sets an assignment", manifest: key(`{"env":"X=1","label":"Token"}`), tf: goodTF, want: []string{`isn't an environment variable name`}},
		{name: "a Terraform switch as a key", manifest: key(`{"env":"TF_CLI_ARGS","label":"Token"}`), tf: goodTF,
			want: []string{`key "TF_CLI_ARGS" would change how Terraform itself runs`}},
		{name: "Terraform's data folder as a key", manifest: key(`{"env":"TF_DATA_DIR","label":"Token"}`), tf: goodTF, want: []string{"would change how Terraform itself runs"}},
		{name: "HOME as a key", manifest: key(`{"env":"HOME","label":"Home"}`), tf: goodTF, want: []string{`key "HOME" would change how Terraform itself runs`}},
		{name: "PATH as a key", manifest: key(`{"env":"PATH","label":"Path"}`), tf: goodTF, want: []string{`key "PATH" would change how Terraform itself runs`}},
		{name: "the version check's switch as a key", manifest: key(`{"env":"CHECKPOINT_DISABLE","label":"x"}`), tf: goodTF, want: []string{"would change how Terraform itself runs"}},
		{name: "a key listed twice", manifest: key(`{"env":"X_TOKEN","label":"Token"},{"env":"X_TOKEN","label":"Again"}`), tf: goodTF,
			want: []string{`key "X_TOKEN" is listed twice`}},
		{name: "a key without a label", manifest: key(`{"env":"X_TOKEN","label":" "}`), tf: goodTF, want: []string{`key "X_TOKEN" has no label`}},
		{name: "a pattern that isn't one", manifest: key(`{"env":"X_TOKEN","label":"Token","pattern":"^(x"}`), tf: goodTF,
			want: []string{`key "X_TOKEN"'s pattern isn't a regular expression`}},
		{name: "a region of two words", manifest: with(`"regions":[{"id":"fra1"},{"id":"eu central"}]`), tf: goodTF, want: []string{`region "eu central" isn't one plain word`}},
		{name: "a region that reads as a flag", manifest: with(`"regions":[{"id":"-destroy"}]`), tf: goodTF, want: []string{`region "-destroy" isn't one plain word`}},
		{name: "a region without an id", manifest: with(`"regions":[{"name":"Frankfurt"}]`), tf: goodTF, want: []string{`region "" isn't one plain word`}},
		{name: "a plan with a slash", manifest: with(`"plans":[{"id":"cx/22"}]`), tf: goodTF, want: []string{`plan "cx/22" isn't one plain word`}},
		{name: "a default plan of two words", manifest: with(`"default_plan":"cx 22"`), tf: goodTF, want: []string{`default_plan "cx 22" isn't one plain word`}},
		{name: "no server", manifest: `{"name":"X","keys":[{"env":"X_TOKEN","label":"Token"}]}`, tf: goodTF,
			want: []string{`"server" must be the resource type that is the server itself`}},
		{name: "a server that isn't a resource type", manifest: `{"name":"X","keys":[{"env":"X_TOKEN","label":"Token"}],"server":"x_server.s"}`, tf: goodTF,
			want: []string{`"server" must be the resource type`}},
		{name: "a server the code doesn't make", manifest: `{"name":"X","keys":[{"env":"X_TOKEN","label":"Token"}],"server":"x_droplet"}`, tf: goodTF,
			want: []string{`main.tf declares no "x_droplet" resource, which the manifest says is the server`}},
		{name: "a server only named in a comment", manifest: goodManifest, tf: strings.Replace(goodTF, `resource "x_server" "s" {}`, `# resource "x_server" "s" {}`, 1),
			want: []string{`main.tf declares no "x_server" resource`}},
		{name: "a resource name that isn't a type", manifest: with(`"resources":{"x-firewall":"firewall"}`), tf: goodTF,
			want: []string{`resource type "x-firewall" isn't a Terraform resource type`}},
		{name: "no region variable", manifest: goodManifest, tf: without(`variable "region" {}`), want: []string{`main.tf declares no variable "region"`}},
		{name: "no plan variable", manifest: goodManifest, tf: without(`variable "plan" {}`), want: []string{`main.tf declares no variable "plan"`}},
		// The output of the same name doesn't stand in for it.
		{name: "no name variable", manifest: goodManifest, tf: without(`variable "name" {}`), want: []string{`main.tf declares no variable "name"`}},
		{name: "no key variable", manifest: goodManifest, tf: without(`variable "ssh_public_key" {}`), want: []string{`main.tf declares no variable "ssh_public_key"`}},
		{name: "no address output", manifest: goodManifest, tf: without(`output "ipv4" { value = "" }`), want: []string{`main.tf declares no output "ipv4"`}},
		{name: "no login output", manifest: goodManifest, tf: without(`output "ssh_user" { value = "" }`), want: []string{`main.tf declares no output "ssh_user"`}},
		{name: "no name output", manifest: goodManifest, tf: without(`output "name" { value = "" }`), want: []string{`main.tf declares no output "name"`}},
		{name: "app servers, with the role variable", manifest: with(`"app_servers":true`), tf: goodTF + "variable \"role\" {}\n"},
		{name: "app servers without the role variable", manifest: with(`"app_servers":true`), tf: goodTF,
			want: []string{`main.tf declares no variable "role", which "app_servers" needs`}},
		{name: "no backend", manifest: goodManifest, tf: without(`  backend "local" {}`), want: []string{`main.tf needs an empty backend "local" {} block`}},
		{name: "a remote backend", manifest: goodManifest, tf: strings.Replace(goodTF, `backend "local"`, `backend "s3"`, 1), want: []string{`needs an empty backend "local" {} block`}},
		{name: "everything wrong at once", manifest: `{"keys":[{"env":"x","label":""}],"regions":[{"id":"a b"}]}`, tf: "# nothing",
			want: []string{`"name" is missing`, `key "x" isn't an environment variable name`, `region "a b"`, `"server" must be`,
				`no variable "ssh_from"`, `no output "ipv4"`, `backend "local"`}},
	} {
		t.Run(c.name, func(t *testing.T) {
			p, err := provider.Parse("x", []byte(c.manifest), []byte(c.tf))
			if len(c.want) == 0 {
				if err != nil {
					t.Fatalf("Parse = %v, want a usable provider", err)
				}
				if p.ID != "x" || p.Shipped || p.Problem != "" {
					t.Errorf("Parse = %+v", p)
				}
				return
			}
			if err == nil {
				t.Fatalf("Parse accepted it, want it refused for %q", c.want)
			}
			for _, want := range c.want {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("Parse = %v\nwant it to say %q", err, want)
				}
			}
			if !strings.Contains(err.Error(), "isn't valid JSON") && !strings.HasPrefix(err.Error(), "x isn't a usable provider:\n  - ") {
				t.Errorf("the faults aren't listed under the provider's name: %v", err)
			}
		})
	}

	// The folder's name is the provider's, whatever its manifest claims.
	p, err := provider.Parse("mine", []byte(`{"name":"X","id":"aws","ID":"aws","Shipped":true,"keys":[{"env":"X_TOKEN","label":"Token"}],"server":"x_server"}`), []byte(goodTF))
	if err != nil || p.ID != "mine" || p.Shipped {
		t.Errorf("a manifest that calls itself aws: %+v, %v", p, err)
	}
}

// TestLoadAndList: a folder under infra/providers is a provider when it holds a manifest and code
// that pass; one that doesn't is still listed, with what's wrong with it.
func TestLoadAndList(t *testing.T) {
	dir := t.TempDir()
	write := func(rel, content string) { itest.WriteFile(t, dir, rel, content) }
	write("zeta/provider.json", strings.Replace(goodManifest, `"X"`, `"Zeta"`, 1))
	write("zeta/main.tf", goodTF)
	write("zeta/.terraform.lock.hcl", "# locked\n")
	write("alpha/provider.json", goodManifest)
	write("alpha/main.tf", goodTF)
	write("digitalocean/provider.json", goodManifest)
	write("digitalocean/main.tf", goodTF)
	write("nocode/provider.json", goodManifest)
	write("nomanifest/main.tf", goodTF)
	write("broken/provider.json", `{"name":"Broken","keys":[],"server":"x_server"}`)
	write("broken/main.tf", goodTF)
	write("Not-A-Name/provider.json", goodManifest)
	write(".new-half-installed/provider.json", goodManifest) // what a crashed install leaves
	write("README.md", "not a provider")

	for _, c := range []struct {
		id, wantErr string
		locked      bool
	}{
		{id: "zeta", locked: true},
		{id: "alpha"},
		{id: "moon", wantErr: `there's no VPS provider "moon" (infra/providers/moon is missing)`},
		{id: "nocode", wantErr: "infra/providers/nocode has no main.tf"},
		{id: "nomanifest", wantErr: "infra/providers/nomanifest has no provider.json"},
		{id: "broken", wantErr: `"keys" is empty`},
		{id: "../zeta", wantErr: "a provider's name is"},
		{id: "netbird", wantErr: "is taken"},
	} {
		p, err := provider.Load(dir, c.id)
		if (c.wantErr == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), c.wantErr)) {
			t.Errorf("Load(%s) = %v, want %q", c.id, err, c.wantErr)
		}
		if p.ID != c.id || p.Locked != c.locked {
			t.Errorf("Load(%s) = id %q, locked %v; want locked %v", c.id, p.ID, p.Locked, c.locked)
		}
	}

	var got []string
	for _, p := range provider.List(dir) {
		line := p.ID + "=" + p.Name
		if p.Problem != "" {
			line += " (unusable)"
		}
		if p.Shipped {
			line += " (shipped)"
		}
		got = append(got, line)
	}
	// The ones hsctl comes with first, then by name; a folder that isn't usable keeps its place,
	// named after its folder unless its manifest got as far as a name.
	want := []string{"digitalocean=X (shipped)", "Not-A-Name=Not-A-Name (unusable)", "alpha=X", "broken=Broken (unusable)",
		"nocode=nocode (unusable)", "nomanifest=nomanifest (unusable)", "zeta=Zeta"}
	if !slices.Equal(got, want) {
		t.Errorf("List =\n  %s\nwant\n  %s", strings.Join(got, "\n  "), strings.Join(want, "\n  "))
	}
	if got := provider.List(filepath.Join(dir, "missing")); len(got) != 0 {
		t.Errorf("List of a folder that isn't there = %v", got)
	}
}

// TestProviderWords: the plan used when none was chosen, and what a resource type is called.
func TestProviderWords(t *testing.T) {
	plans := []provider.Option{{ID: "small"}, {ID: "big"}}
	for _, c := range []struct {
		name string
		p    provider.Provider
		want string
	}{
		{"the default it names", provider.Provider{Plans: plans, DefaultPlan: "big"}, "big"},
		{"a default that isn't in its list", provider.Provider{Plans: plans, DefaultPlan: "huge"}, "huge"},
		{"the first listed", provider.Provider{Plans: plans}, "small"},
		{"none at all", provider.Provider{}, ""},
	} {
		if got := c.p.Plan(); got != c.want {
			t.Errorf("%s: Plan = %q, want %q", c.name, got, c.want)
		}
	}
	p := provider.Provider{Server: "x_server", Resources: map[string]string{"x_firewall": "firewall"}}
	named := provider.Provider{Server: "x_server", Resources: map[string]string{"x_server": "Droplet"}}
	for _, c := range []struct {
		p        provider.Provider
		typ, why string
		want     string
	}{
		{p, "x_firewall", "the manifest names it", "firewall"},
		{p, "x_server", "the server, when the manifest doesn't name it", "server"},
		{named, "x_server", "the server, as the manifest names it", "Droplet"},
		{p, "x_volume", "a type the manifest doesn't know", ""},
	} {
		if got := c.p.Noun(c.typ); got != c.want {
			t.Errorf("%s: Noun(%s) = %q, want %q", c.why, c.typ, got, c.want)
		}
	}
}

// TestCheckKeys: a provider's keys are complete, fit its patterns, and can be written between
// single quotes: a mistyped key is caught when it's saved, not in the middle of a setup.
func TestCheckKeys(t *testing.T) {
	p := provider.Provider{Name: "X", Keys: []provider.Key{
		{Env: "X_ID", Label: "Key ID", Pattern: "^id-[0-9]+$", Hint: "id-…"},
		{Env: "X_SECRET", Label: "Secret"},
	}}
	for _, c := range []struct {
		name    string
		vals    map[string]string
		want    string // the checked secret
		wantErr string
	}{
		{name: "both, trimmed", vals: map[string]string{"X_ID": " id-42\n", "X_SECRET": "\ts3cr=t$ \"x\" "}, want: `s3cr=t$ "x"`},
		{name: "one more than it has", vals: map[string]string{"X_ID": "id-1", "X_SECRET": "s", "OTHER": "o"}, want: "s"},
		{name: "one missing", vals: map[string]string{"X_ID": "id-1"}, wantErr: "X's secret is missing"},
		{name: "one blank", vals: map[string]string{"X_ID": "  ", "X_SECRET": "s"}, wantErr: "X's key id is missing"},
		{name: "none", vals: nil, wantErr: "X's key id is missing"},
		{name: "against its pattern", vals: map[string]string{"X_ID": "42", "X_SECRET": "s"}, wantErr: "that doesn't look like X's key id (id-…)"},
		{name: "a single quote", vals: map[string]string{"X_ID": "id-1", "X_SECRET": "a'b"}, wantErr: "X's secret holds a quote or a line break"},
		{name: "a line break inside", vals: map[string]string{"X_ID": "id-1", "X_SECRET": "a\nOTHER=b"}, wantErr: "holds a quote or a line break"},
		{name: "a carriage return inside", vals: map[string]string{"X_ID": "id-1", "X_SECRET": "a\rb"}, wantErr: "holds a quote or a line break"},
		{name: "a zero byte", vals: map[string]string{"X_ID": "id-1", "X_SECRET": "a\x00b"}, wantErr: "holds a quote or a line break"},
	} {
		got, err := p.CheckKeys(c.vals)
		switch {
		case c.wantErr != "":
			if err == nil || !strings.Contains(err.Error(), c.wantErr) || got != nil {
				t.Errorf("%s: CheckKeys = %v, %v; want an error with %q", c.name, got, err, c.wantErr)
			}
		case err != nil || len(got) != 2 || got["X_SECRET"] != c.want || !strings.HasPrefix(got["X_ID"], "id-"):
			t.Errorf("%s: CheckKeys = %q, %v; want the two keys, the secret %q", c.name, got, err, c.want)
		}
	}
}

// TestInstall: a provider of the operator's own is installed whole or not at all, into a flat
// folder, never over one that comes with hsctl, and over one of their own only when they say so.
func TestInstall(t *testing.T) {
	good := func() map[string][]byte {
		return map[string][]byte{"provider.json": []byte(goodManifest), "main.tf": []byte(goodTF)}
	}
	and := func(name string, content []byte) map[string][]byte {
		f := good()
		f[name] = content
		return f
	}
	big := make([]byte, 1<<20+1)
	for _, c := range []struct {
		name, id string
		files    map[string][]byte
		exists   bool // a provider of that name is already installed
		replace  bool
		wantErr  string
	}{
		{name: "new", id: "mine", files: good()},
		{name: "with a first-boot script, a lock file and a hidden file", id: "mine",
			files: map[string][]byte{"provider.json": []byte(goodManifest), "main.tf": []byte(goodTF), "launch.sh": []byte("#!/bin/sh\n"),
				".terraform.lock.hcl": []byte("# lock\n"), ".gitignore": []byte("*.tfstate\n"), "cloud-init_v2.yaml": []byte("#cloud-config\n")}},
		{name: "a file of exactly 1 MB", id: "mine", files: and("blob.bin", big[:1<<20])},
		{name: "over one of your own, asked for", id: "mine", files: good(), exists: true, replace: true},
		{name: "asked to replace what isn't there", id: "mine", files: good(), replace: true},

		{name: "over one of your own, not asked for", id: "mine", files: good(), exists: true, wantErr: "there's already a provider called mine — remove it first, or replace it"},
		{name: "over one that comes with hsctl", id: "aws", files: good(), wantErr: "aws comes with hsctl"},
		{name: "over one that comes with hsctl, asked for", id: "digitalocean", files: good(), replace: true, wantErr: "digitalocean comes with hsctl"},
		{name: "a name that's a path", id: "../mine", files: good(), wantErr: "a provider's name is"},
		{name: "a name hsctl's state uses", id: "plugins", files: good(), wantErr: `"plugins" is taken`},
		{name: "no code", id: "mine", files: map[string][]byte{"provider.json": []byte(goodManifest)}, wantErr: "a provider needs at least provider.json and main.tf"},
		{name: "no manifest", id: "mine", files: map[string][]byte{"main.tf": []byte(goodTF)}, wantErr: "a provider needs at least provider.json and main.tf"},
		{name: "no files", id: "mine", files: nil, wantErr: "a provider needs at least"},
		{name: "a file over 1 MB", id: "mine", files: and("blob.bin", big), wantErr: "blob.bin is larger than 1 MB"},
		{name: "code over 1 MB", id: "mine", files: map[string][]byte{"provider.json": []byte(goodManifest), "main.tf": append([]byte(goodTF), big...)},
			wantErr: "main.tf is larger than 1 MB"},
		{name: "a file in a sub-folder", id: "mine", files: and("modules/net.tf", []byte("x")), wantErr: `"modules/net.tf" isn't a plain file name`},
		{name: "a file above the folder", id: "mine", files: and("../../caddy/Caddyfile", []byte("x")), wantErr: "isn't a plain file name"},
		{name: "a file called ..", id: "mine", files: and("..", []byte("x")), wantErr: `".." isn't a plain file name`},
		{name: "a file called .", id: "mine", files: and(".", []byte("x")), wantErr: `"." isn't a plain file name`},
		{name: "a file with a space", id: "mine", files: and("my file.tf", []byte("x")), wantErr: "isn't a plain file name"},
		{name: "a file with a backslash path", id: "mine", files: and(`a\b.tf`, []byte("x")), wantErr: "isn't a plain file name"},
		{name: "a file without a name", id: "mine", files: and("", []byte("x")), wantErr: "isn't a plain file name"},
		{name: "a file name of 66 characters", id: "mine", files: and(strings.Repeat("a", 66), []byte("x")), wantErr: "isn't a plain file name"},
		{name: "code without the contract", id: "mine", files: map[string][]byte{"provider.json": []byte(goodManifest), "main.tf": []byte("# empty")},
			wantErr: `declares no variable "region"`},
		{name: "a broken one over one of your own, asked for", id: "mine", files: map[string][]byte{"provider.json": []byte("{"), "main.tf": []byte(goodTF)},
			exists: true, replace: true, wantErr: "provider.json isn't valid JSON"},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "infra", "providers") // made by the first install
			const oldManifest = `{"name":"Old","keys":[{"env":"OLD_TOKEN","label":"Token"}],"server":"x_server"}`
			if c.exists {
				if _, err := provider.Install(dir, c.id, map[string][]byte{"provider.json": []byte(oldManifest), "main.tf": []byte(goodTF),
					"old-only.sh": []byte("#!/bin/sh\n")}, false); err != nil {
					t.Fatal(err)
				}
			}
			p, err := provider.Install(dir, c.id, c.files, c.replace)
			dest := filepath.Join(dir, c.id)
			if c.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), c.wantErr) {
					t.Fatalf("Install = %v, want an error with %q", err, c.wantErr)
				}
				// Nothing of the refused one is on disk, and what was there is as it was.
				switch old := itest.ReadFile(filepath.Join(dest, "provider.json")); {
				case c.exists && (old != oldManifest || itest.ReadFile(filepath.Join(dest, "old-only.sh")) == ""):
					t.Errorf("the refused install changed the provider that was there: %q", old)
				case !c.exists && old != "":
					t.Errorf("the refused install left files in %s", dest)
				}
				if left, _ := filepath.Glob(filepath.Join(dir, ".new-*")); len(left) != 0 {
					t.Errorf("the refused install left its work folder behind: %v", left)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if p.ID != c.id || p.Name != "X" || p.Locked != (c.files[".terraform.lock.hcl"] != nil) {
				t.Errorf("Install = %+v", p)
			}
			ents, _ := os.ReadDir(dest)
			var names []string
			for _, e := range ents {
				names = append(names, e.Name())
				fi, _ := e.Info()
				want := os.FileMode(0644)
				if strings.HasSuffix(e.Name(), ".sh") {
					want = 0755 // a first-boot script runs
				}
				if fi.Mode().Perm() != want || string(c.files[e.Name()]) != itest.ReadFile(filepath.Join(dest, e.Name())) {
					t.Errorf("%s: mode %v (want %v), or not the content that was given", e.Name(), fi.Mode().Perm(), want)
				}
			}
			if len(names) != len(c.files) {
				t.Errorf("the folder holds %v, want exactly the %d files given (nothing of an older version)", names, len(c.files))
			}
			if fi, err := os.Stat(dest); err != nil || fi.Mode().Perm() != 0755 {
				t.Errorf("the provider's folder: %v %v, want it readable (Terraform's container reads it as the repo's owner)", fi, err)
			}
			// What was installed is what Load then finds.
			if got, err := provider.Load(dir, c.id); err != nil || got.Name != "X" || got.Locked != p.Locked {
				t.Errorf("Load after Install = %+v, %v", got, err)
			}
			if left, _ := filepath.Glob(filepath.Join(dir, ".new-*")); len(left) != 0 {
				t.Errorf("the install left its work folder behind: %v", left)
			}
		})
	}
}

// TestRemove: only a provider of the operator's own can be removed, and only its own folder goes.
func TestRemove(t *testing.T) {
	dir := t.TempDir()
	for _, id := range []string{"mine", "other", "aws"} {
		itest.WriteFile(t, dir, id+"/provider.json", goodManifest)
		itest.WriteFile(t, dir, id+"/main.tf", goodTF)
	}
	for _, c := range []struct{ id, want string }{
		{"aws", "aws comes with hsctl and can't be removed"},
		{"digitalocean", "comes with hsctl"},
		{"ghost", "there's no provider called ghost"},
		{"../other", "a provider's name is"},
		{"", "a provider's name is"},
		{"mine", ""},
		{"mine", "there's no provider called mine"},
	} {
		err := provider.Remove(dir, c.id)
		if (c.want == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), c.want)) {
			t.Errorf("Remove(%q) = %v, want %q", c.id, err, c.want)
		}
	}
	var left []string
	for _, p := range provider.List(dir) {
		left = append(left, p.ID)
	}
	if !slices.Equal(left, []string{"aws", "other"}) {
		t.Errorf("after removing mine, the providers are %v", left)
	}
}
