//go:build integration

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Rishikesh01/homeserver/hsctl/internal/envfile"
	"github.com/Rishikesh01/homeserver/hsctl/internal/itest"
	"github.com/Rishikesh01/homeserver/hsctl/internal/oplock"
	"github.com/Rishikesh01/homeserver/hsctl/internal/paths"
	"github.com/Rishikesh01/homeserver/hsctl/internal/provider"
)

// TestCLI runs the real hsctl: the commands are wired to their services, refuse to run outside a
// checkout, and catch the mistakes the services can't see (a bool flag's value after a space).
func TestCLI(t *testing.T) {
	bin := itest.Hsctl(t)
	repo := itest.Repo(t)
	cases := []struct {
		name    string
		dir     string // "" = the checkout
		args    []string
		wantErr bool
		want    string
	}{
		{"version", "", []string{"--version"}, false, "hsctl version"},
		{"every command is there", "", []string{"--help"}, false, "apps         List apps"},
		{"remote access commands", "", []string{"controlplane", "--help"}, false, "remove-old"},
		{"infra commands", "", []string{"infra", "--help"}, false, "token"},
		{"a move to nowhere", "", []string{"controlplane", "move", "--to", "cloud"}, true, "homeserver or vps"},
		{"backup commands", "", []string{"backup", "--help"}, false, "replicate   Copy all snapshots"},
		{"uninstalling with apps on other servers", "", []string{"uninstall", "--help"}, false, "--leave-apps-elsewhere"},
		{"outside a checkout", t.TempDir(), []string{"status"}, true, "not in the homeserver repo"},
		{"a bool flag's value after a space", "", []string{"setup", "--vw-signups", "false"}, true, "give a true/false flag its value with '='"},
		{"a stray argument", "", []string{"setup", "extra"}, true, `unexpected argument "extra"`},
		{"unknown app", "", []string{"apps", "enable", "nosuch"}, true, `unknown app "nosuch"`},
		{"moving an app", "", []string{"apps", "--help"}, false, "remove-old"},
		{"where the apps run", "", []string{"app", "where"}, false, "homeserver"},
		{"no old copy to delete", "", []string{"apps", "remove-old", "vaultwarden", "--confirm", "vaultwarden"}, true, "no old copy of vaultwarden"},
		{"moving several apps", "", []string{"apps", "move", "--help"}, false, "--all"},
		{"a move of no app", "", []string{"apps", "move", "--to", "nas"}, true, "or --all for every app that can go"},
		{"a move of some apps and all", "", []string{"apps", "move", "vaultwarden", "--all", "--to", "nas"}, true, "not both"},
		{"every app from a server that is gone", "", []string{"apps", "move", "--all", "--to", "homeserver", "--source-gone", "--latest"}, true,
			"isn't for every app at once"},
		{"every app home, with all of them there", "", []string{"apps", "move", "--all", "--to", "homeserver"}, false, "Every app that can move is on homeserver already"},
		{"several apps, checked before any moves", "", []string{"apps", "move", "vaultwarden", "stirling", "--to", "nas"}, true, "Nothing was moved"},
		{"no servers yet", "", []string{"server", "list"}, false, "hsctl server add <name> <user@host>"},
		{"a server called like the VPS", "", []string{"server", "add", "vps", "ops@example.net"}, true, "the control plane's VPS"},
		{"a server nobody registered", "", []string{"server", "check", "nas"}, true, "hsctl server add nas"},
		{"logins of a fresh checkout", "", []string{"secrets", "show"}, false, "No logins found"},
		{"from a subfolder of the checkout", filepath.Join(repo.Root, "caddy"), []string{"secrets", "show"}, false, "No logins found"},
		{"dashboard password", "", []string{"secrets", "set-ui-password", "short"}, true, "at least 8 characters"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cmd := exec.Command(bin, tc.args...)
			cmd.Dir = repo.Root
			cmd.Env = append(cmd.Environ(), "HOMESERVER_DIR=")
			if tc.dir != "" {
				cmd.Dir = tc.dir
			}
			out, err := cmd.CombinedOutput()
			if (err != nil) != tc.wantErr || !strings.Contains(string(out), tc.want) {
				t.Errorf("hsctl %s: %v\n%s", strings.Join(tc.args, " "), err, out)
			}
		})
	}
}

// TestBackupRunRecordsARefusal runs the real `hsctl backup run`, as the nightly timer does, on a
// checkout whose records of what is outside this box can't be read. Every refused run is recorded
// (backups/.last-run, which the dashboard shows and the notification goes out for) — a record of
// the moved apps that can't be read included: which apps are away decides what the backup holds.
// Remote access's own record is no reason not to back up at all.
func TestBackupRunRecordsARefusal(t *testing.T) {
	bin := itest.Hsctl(t)
	cases := []struct {
		name, file, content string
		wantRecorded        string // what the recorded error says
	}{
		{"nothing wrong with the records", "", "", ""},
		{"the moved apps' record can't be read", paths.AppsState, `{"apps": {"nextcloud": {"on": "na`, "apps.json, the record of which apps were moved to another server, can't be read"},
		{"remote access's record can't be read", "infra/state/access.json", `{"names": [`, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repo := itest.Repo(t)
			if tc.file != "" {
				itest.WriteFile(t, repo.Root, tc.file, tc.content)
			}
			cmd := exec.Command(bin, "backup", "run")
			cmd.Dir = repo.Root
			cmd.Env = append(cmd.Environ(), "HOMESERVER_DIR=")
			out, err := cmd.CombinedOutput()
			// No run succeeds here: there are no backup settings (and, off the harness, no root).
			if err == nil {
				t.Fatalf("backup run succeeded in a checkout without backup settings:\n%s", out)
			}
			recorded := itest.ReadFile(repo.Path(paths.LastRun))
			if !strings.Contains(recorded, `"ok":false`) || !strings.Contains(recorded, tc.wantRecorded) {
				t.Errorf("the refused run isn't recorded as %q: .last-run is %q\n%s", tc.wantRecorded, recorded, out)
			}
			// The backup got as far as it gets without that record: what stopped it is something else.
			if strings.Contains(recorded, "access.json") || (tc.wantRecorded == "" && strings.Contains(recorded, "apps.json")) {
				t.Errorf("the backup was refused over a record it doesn't need: %q", recorded)
			}
		})
	}
	// Every other command still waits for both records.
	for _, rel := range []string{paths.AppsState, "infra/state/access.json"} {
		repo := itest.Repo(t)
		itest.WriteFile(t, repo.Root, rel, "{")
		for _, args := range [][]string{{"status"}, {"backup", "list"}, {"apps"}} {
			cmd := exec.Command(bin, args...)
			cmd.Dir = repo.Root
			cmd.Env = append(cmd.Environ(), "HOMESERVER_DIR=")
			if out, err := cmd.CombinedOutput(); err == nil || !strings.Contains(string(out), "can't be read") {
				t.Errorf("hsctl %s with an unreadable %s: %v\n%s", strings.Join(args, " "), rel, err, out)
			}
		}
	}
}

// TestRemoteAccessCLI runs the real hsctl's remote access commands in a checkout where nothing is
// set up: tokens and keys only come from a file or stdin and are stored without being echoed, a
// provider of one's own is added from a folder and removed again, and every command that needs a
// control plane says what to do first. The steps run in order, on one checkout.
func TestRemoteAccessCLI(t *testing.T) {
	bin := itest.Hsctl(t)
	itest.NeedDocker(t)
	repo := itest.Repo(t)
	if err := os.CopyFS(provider.Dir(repo.Root), os.DirFS(provider.Dir(itest.SourceRoot(t)))); err != nil {
		t.Fatal(err)
	}
	// A provider of one's own, in a folder whose name becomes the provider's.
	src := filepath.Join(t.TempDir(), "mine")
	itest.WriteFile(t, src, "provider.json", `{"name":"Mine","keys":[{"env":"MINE_TOKEN","label":"API token","pattern":"^tok-[a-z]+$"}],"server":"mine_server"}`)
	itest.WriteFile(t, src, "main.tf", `terraform {
  backend "local" {}
}
variable "region" {}
variable "plan" {}
variable "name" {}
variable "ssh_public_key" {}
variable "ssh_from" {}
resource "mine_server" "control_plane" {}
output "ipv4" { value = "203.0.113.9" }
output "ssh_user" { value = "root" }
output "name" { value = var.name }
`)
	itest.WriteFile(t, src, "launch.sh", "#!/bin/sh\n")
	itest.WriteFile(t, src, "modules/ignored.tf", "# a sub-folder isn't part of a provider\n")
	tokenFile := itest.WriteFile(t, t.TempDir(), "cf", "0123456789abcdefghijABCDEFGHIJ0123456789\n")
	const secret = "tok-verysecret"

	for _, tc := range []struct {
		name    string
		args    []string
		stdin   string
		wantErr bool
		want    []string
		check   func() string // "" when what's on disk is right
	}{
		{name: "status before anything", args: []string{"controlplane", "status"},
			want: []string{"Remote access isn't set up", "hsctl controlplane setup --on homeserver|vps|cloud"}},
		{name: "remote is another name for it", args: []string{"remote"}, want: []string{"Remote access isn't set up"}},
		{name: "the providers that come with hsctl", args: []string{"infra", "providers"},
			want: []string{"aws — AWS Lightsail (comes with hsctl)", "digitalocean — DigitalOcean (comes with hsctl)", "keys (missing): access key id, secret access key",
				"(default small_3_0)", "Add one of your own: hsctl infra provider add <folder>"}},

		{name: "a token as an argument is refused", args: []string{"infra", "token", "cloudflare", "0123456789abcdefghijABCDEFGHIJ0123456789"}, wantErr: true,
			want: []string{"accepts 1 arg"}},
		{name: "a token needs a file", args: []string{"infra", "token", "cloudflare"}, wantErr: true,
			want: []string{"give the token in a file with --file <path>, or --file - to read it from stdin"}},
		{name: "a token file that isn't there", args: []string{"infra", "token", "cloudflare", "--file", filepath.Join(src, "nope")}, wantErr: true,
			want: []string{"--file:", "no such file"}},
		{name: "a token of the wrong shape", args: []string{"infra", "token", "cloudflare", "--file", "-"}, stdin: "short", wantErr: true, want: []string{"Cloudflare"}},
		{name: "a token nobody knows", args: []string{"infra", "token", "github", "--file", "-"}, stdin: "x", wantErr: true,
			want: []string{`unknown token "github" — cloudflare, cloudflare-servers, netbird, or a VPS provider`}},
		{name: "the Cloudflare token from a file", args: []string{"infra", "token", "cloudflare", "--file", tokenFile},
			want: []string{"Stored the cloudflare token. It isn't shown again."}, check: func() string {
				kv, _ := envfile.Read(repo.Path("infra", ".env"))
				if fi, err := os.Stat(repo.Path("infra", ".env")); err != nil || fi.Mode().Perm() != 0600 || kv["CLOUDFLARE_API_TOKEN"] != "0123456789abcdefghijABCDEFGHIJ0123456789" {
					return "infra/.env should hold the token, readable by its owner only"
				}
				return ""
			}},
		{name: "a NetBird token from stdin", args: []string{"infra", "token", "netbird", "--file", "-"}, stdin: "nbp_0123456789abcdefghijABCDEFGHIJ\n",
			want: []string{"Stored the netbird token"}},

		{name: "a provider from a folder that isn't there", args: []string{"infra", "provider", "add", filepath.Join(src, "nope")}, wantErr: true, want: []string{"no such file"}},
		{name: "a provider under a name hsctl comes with", args: []string{"infra", "provider", "add", src, "--name", "aws"}, wantErr: true, want: []string{"aws comes with hsctl"}},
		{name: "a provider named after its folder", args: []string{"infra", "provider", "add", src},
			want: []string{"Added Mine (mine). Give it its keys: hsctl infra token mine --file <file>", "hsctl controlplane setup --on vps --provider mine --region <region>"},
			check: func() string {
				fi, err := os.Stat(repo.Path("infra", "providers", "mine", "launch.sh"))
				if err != nil || fi.Mode().Perm() != 0755 || itest.ReadFile(repo.Path("infra", "providers", "mine", "ignored.tf")) != "" {
					return "the folder's own files should be installed, and nothing from below it"
				}
				return ""
			}},
		{name: "the same provider again", args: []string{"infra", "provider", "add", src}, wantErr: true, want: []string{"already a provider called mine"}},
		{name: "the same provider, replaced", args: []string{"infra", "provider", "add", src, "--replace"}, want: []string{"Added Mine (mine)"}},
		{name: "its key, of the wrong shape", args: []string{"infra", "token", "mine", "--file", "-"}, stdin: "nope", wantErr: true,
			want: []string{"that doesn't look like Mine's api token"}},
		{name: "its key", args: []string{"infra", "token", "mine", "--file", "-"}, stdin: secret + "\n", want: []string{"Stored the mine token"}, check: func() string {
			kv, _ := envfile.Read(repo.Path("infra", "state", "mine", "keys.env"))
			if fi, err := os.Stat(repo.Path("infra", "state", "mine", "keys.env")); err != nil || fi.Mode().Perm() != 0600 || kv["MINE_TOKEN"] != secret {
				return "infra/state/mine/keys.env should hold the key, readable by its owner only"
			}
			return ""
		}},
		{name: "it is listed with its key stored", args: []string{"infra", "providers"},
			want: []string{"mine — Mine (yours)", "keys (stored): api token", "regions: any (none listed)", "plans:   any (none listed) (default )", "keys (missing): personal access token"}},
		{name: "a second copy under another name", args: []string{"infra", "provider", "add", src, "--name", "other-cloud"}, want: []string{"Added Mine (other-cloud)"}},

		{name: "tearing down a root that isn't one", args: []string{"infra", "destroy", "No/Such"}, wantErr: true,
			want: []string{`unknown root "No/Such" — dns, netbird, or a VPS provider`}},
		{name: "tearing down what was never made", args: []string{"infra", "destroy", "mine"}, wantErr: true,
			want: []string{"infra/providers/mine was never applied on this box, so there's nothing to tear down"}},
		{name: "tearing down a record that was never made", args: []string{"infra", "destroy", "dns"}, wantErr: true, want: []string{"infra/dns was never applied on this box"}},
		{name: "destroy needs a root", args: []string{"infra", "destroy"}, wantErr: true, want: []string{"accepts 1 arg"}},
		{name: "a preview before a setup", args: []string{"infra", "plan"}, wantErr: true, want: []string{"remote access isn't set up yet: choose where the control plane runs first"}},

		{name: "a setup before the stack's own", args: []string{"controlplane", "setup", "--on", "cloud", "--app-domain", "home.example.com"}, wantErr: true,
			want: []string{"the stack isn't set up yet"}},
		{name: "a move before a setup", args: []string{"controlplane", "move", "--to", "vps", "--provider", "mine", "--region", "here1"}, wantErr: true,
			want: []string{"remote access isn't set up yet — set it up first: hsctl controlplane setup"}},
		{name: "a move with an argument", args: []string{"controlplane", "move", "vps"}, wantErr: true, want: []string{`unknown command "vps" for "hsctl controlplane move"`}},
		{name: "undoing a move that never was", args: []string{"controlplane", "rollback"}, wantErr: true, want: []string{"there's nothing to go back to"}},
		{name: "deleting an old place that never was", args: []string{"controlplane", "remove-old", "--confirm", "homeserver"}, wantErr: true,
			want: []string{"there's no old control plane left to delete"}},
		{name: "starting a control plane that isn't there", args: []string{"controlplane", "up"}, wantErr: true, want: []string{"there's no control plane of your own to start or stop"}},
		{name: "stopping one", args: []string{"controlplane", "down"}, wantErr: true, want: []string{"there's no control plane of your own to start or stop"}},
		{name: "rejoining a VPN that isn't set up", args: []string{"vpn", "join"}, wantErr: true, want: []string{"remote access isn't set up yet"}},

		{name: "removing a provider hsctl comes with", args: []string{"infra", "provider", "remove", "digitalocean"}, wantErr: true,
			want: []string{"digitalocean comes with hsctl and can't be removed"}},
		{name: "removing one that isn't there", args: []string{"infra", "provider", "remove", "ghost"}, wantErr: true, want: []string{"there's no provider called ghost"}},
		{name: "removing one's own, keys and all", args: []string{"infra", "provider", "remove", "mine"}, want: []string{"Removed mine."}, check: func() string {
			if itest.ReadFile(repo.Path("infra", "providers", "mine", "main.tf")) != "" || itest.ReadFile(repo.Path("infra", "state", "mine", "keys.env")) != "" {
				return "the provider's code or its key is still there"
			}
			if itest.ReadFile(repo.Path("infra", "providers", "other-cloud", "main.tf")) == "" || itest.ReadFile(repo.Path("infra", "providers", "aws", "main.tf")) == "" {
				return "another provider went with it"
			}
			return ""
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := exec.Command(bin, tc.args...)
			cmd.Dir = repo.Root
			cmd.Env = append(cmd.Environ(), "HOMESERVER_DIR=")
			cmd.Stdin = strings.NewReader(tc.stdin)
			out, err := cmd.CombinedOutput()
			if (err != nil) != tc.wantErr {
				t.Fatalf("hsctl %s: %v, want an error: %v\n%s", strings.Join(tc.args, " "), err, tc.wantErr, out)
			}
			for _, want := range tc.want {
				if !strings.Contains(string(out), want) {
					t.Errorf("hsctl %s doesn't say %q:\n%s", strings.Join(tc.args, " "), want, out)
				}
			}
			// A token is never repeated, whether it was taken or refused.
			if strings.Contains(string(out), secret) || strings.Contains(string(out), "0123456789abcdefghij") {
				t.Errorf("hsctl %s printed a token:\n%s", strings.Join(tc.args, " "), out)
			}
			if tc.check != nil {
				if msg := tc.check(); msg != "" {
					t.Errorf("after hsctl %s: %s", strings.Join(tc.args, " "), msg)
				}
			}
		})
	}
}

// TestCutOffSwitchIsNotFinishedUnderARunningOperation: the record of a control plane move is
// written under the operation lock. A second hsctl started meanwhile must not take the half-written
// record for one a kill left, and "finish" it beside the move that is still writing it.
func TestCutOffSwitchIsNotFinishedUnderARunningOperation(t *testing.T) {
	bin := itest.Hsctl(t)
	repo := itest.Repo(t)
	state := `{"switching":{"from":"homeserver","to":"vps","provider":"aws","at":"2026-12-11T10:00:00Z"}}` + "\n"
	itest.WriteFile(t, repo.Root, "infra/state/access.json", state)
	held, err := oplock.New(repo.Root).Acquire("controlplane move", 0)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Release()
	cmd := exec.Command(bin, "apps", "where")
	cmd.Dir = repo.Root
	cmd.Env = append(cmd.Environ(), "HOMESERVER_DIR=")
	out, _ := cmd.CombinedOutput()
	if strings.Contains(string(out), "cut off while it was being recorded") {
		t.Errorf("a second hsctl finished the record of a move that is still running:\n%s", out)
	}
	if got := itest.ReadFile(repo.Path("infra/state/access.json")); got != state {
		t.Errorf("the record was changed under the running move:\n%s", got)
	}
}
