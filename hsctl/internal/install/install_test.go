//go:build integration

package install_test

import (
	"bufio"
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Rishikesh01/homeserver/hsctl/internal/config"
	"github.com/Rishikesh01/homeserver/hsctl/internal/controlplane"
	"github.com/Rishikesh01/homeserver/hsctl/internal/docker"
	"github.com/Rishikesh01/homeserver/hsctl/internal/envfile"
	"github.com/Rishikesh01/homeserver/hsctl/internal/install"
	"github.com/Rishikesh01/homeserver/hsctl/internal/itest"
	"github.com/Rishikesh01/homeserver/hsctl/internal/paths"
	"github.com/Rishikesh01/homeserver/hsctl/internal/priv"
	"github.com/Rishikesh01/homeserver/hsctl/internal/prompt"
	"github.com/Rishikesh01/homeserver/hsctl/internal/provision"
	"github.com/Rishikesh01/homeserver/hsctl/internal/secrets"
	"github.com/Rishikesh01/homeserver/hsctl/internal/stack"
)

// newInstall wires install for repo; input, when not nil, is what the person at the terminal types.
func newInstall(repo paths.Repo, input *string) (*install.Service, *bytes.Buffer) {
	var out bytes.Buffer
	dk := docker.New(repo.Root)
	dk.Stdout, dk.Stderr = &out, &out
	store := config.NewStore(repo, config.LocalHost{})
	prov := provision.New(repo, dk)
	st := stack.New(repo, dk, store, prov)
	st.Out, st.Err = &out, &out
	sec := secrets.New(repo, dk, priv.Root{})
	term := &prompt.Terminal{Out: &out, Interactive: func() bool { return false }}
	if input != nil {
		term = &prompt.Terminal{In: bufio.NewReader(strings.NewReader(*input)), Out: &out}
	}
	s := install.New(repo, dk, store, st, term, sec.UIPassword, prov.Configured)
	s.Out, s.Err = &out, &out
	return s, &out
}

func str(s string) *string { return &s }

// TestInstall runs from an installed binary, as root, against a real Docker (systemd is the one
// stand-in): the first install saves the settings, makes the dashboard password and starts Caddy;
// both runs write the units for this checkout and binary and enable the dashboard — and the
// backup timer once there's a backup destination.
func TestInstall(t *testing.T) {
	if !itest.Installed(t) {
		return
	}
	itest.NeedDocker(t)
	exe, _ := os.Executable()
	cases := []struct {
		name          string
		configured    bool
		backupConf    bool
		fromDashboard bool
		wantCalls     []string
		notCalls      []string
		wantOut       []string
	}{
		{"first install", false, false, false,
			[]string{"daemon-reload", "enable --now hsctl-ui.service", "try-restart hsctl-ui.service"},
			[]string{"enable --now hsctl-backup.timer"},
			[]string{"starting Caddy", "Finish setting up in your browser", "password  "}},
		{"re-run from the dashboard, backups set up", true, true, true,
			[]string{"daemon-reload", "enable --now hsctl-ui.service", "enable --now hsctl-backup.timer"},
			[]string{"try-restart hsctl-ui.service"},
			[]string{"Nightly backups: on", "restart the dashboard: sudo systemctl restart hsctl-ui"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sc := itest.FakeSystemctl(t)
			if err := os.MkdirAll(install.UnitDir, 0755); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				for _, u := range install.Units {
					os.Remove(filepath.Join(install.UnitDir, u))
				}
			})
			repo := itest.Checkout(t)
			s, out := newInstall(repo, nil)
			if tc.configured {
				c := config.NewStore(repo, config.LocalHost{}).Loaded()
				if _, err := provision.New(repo, docker.New(repo.Root)).Generate(c, false); err != nil {
					t.Fatal(err)
				}
			}
			if tc.backupConf {
				itest.WriteFile(t, repo.Root, paths.BackupConf, "RESTIC_REPO=/mnt/backup/restic\n")
			}
			if tc.fromDashboard {
				t.Setenv("HSCTL_FROM_DASHBOARD", "1")
			}
			if err := s.Install(); err != nil {
				t.Fatalf("%v\n%s", err, out.String())
			}
			for _, w := range tc.wantOut {
				if !strings.Contains(out.String(), w) {
					t.Errorf("output lacks %q:\n%s", w, out.String())
				}
			}
			calls := sc.Calls()
			for _, w := range tc.wantCalls {
				if !slices.Contains(calls, w) {
					t.Errorf("systemctl calls %v lack %q", calls, w)
				}
			}
			for _, n := range tc.notCalls {
				if slices.Contains(calls, n) {
					t.Errorf("systemctl was asked to %q", n)
				}
			}
			unit := itest.ReadFile(filepath.Join(install.UnitDir, "hsctl-ui.service"))
			if !strings.Contains(unit, repo.Root) || !strings.Contains(unit, exe) || strings.Contains(unit, "__") {
				t.Errorf("hsctl-ui.service isn't filled in:\n%s", unit)
			}
			for _, rel := range []string{paths.SetupConf, paths.UIPassword} {
				if o := itest.Owner(t, repo.Path(rel)); o != "1000:1000" {
					t.Errorf("%s owned by %s, want the admin", rel, o)
				}
			}
			if pw := strings.TrimSpace(itest.ReadFile(repo.Path(paths.UIPassword))); len(pw) < 16 || (!tc.configured && !strings.Contains(out.String(), pw)) {
				t.Errorf("dashboard password %q not made or not shown", pw)
			}
			if !tc.configured && docker.New("").ContainerState("caddy") != "running" {
				t.Error("Caddy isn't running after a first install")
			}
		})
	}
}

// TestInstallRefusals: only root installs, only from inside a checkout, and only a binary no normal
// user can replace — the root service would otherwise run their code.
func TestInstallRefusals(t *testing.T) {
	itest.NeedRoot(t)
	cases := []struct {
		name    string
		repo    func(t *testing.T) paths.Repo
		wantErr string
	}{
		{"binary a user can replace", func(t *testing.T) paths.Repo { return itest.Repo(t) }, "writable by a normal user"},
		{"not a checkout", func(t *testing.T) paths.Repo { return paths.Repo{Root: t.TempDir()} }, "not in the homeserver repo"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// The test binary lives in the harness's folder, which belongs to the host's user.
			if fi, err := os.Stat(os.Args[0]); err != nil || fi.Sys() == nil {
				t.Skip("can't inspect the test binary")
			}
			if itest.Owner(t, os.Args[0]) == "0:0" && tc.wantErr == "writable by a normal user" {
				t.Skip("the test binary is root's here")
			}
			s, _ := newInstall(tc.repo(t), nil)
			if err := s.Install(); err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("Install = %v, want %q", err, tc.wantErr)
			}
		})
	}
}

// TestNotRoot: install and uninstall say to use sudo.
func TestNotRoot(t *testing.T) {
	if !itest.Unprivileged(t) {
		return
	}
	cases := []struct {
		name string
		run  func(*install.Service) error
		want string
	}{
		{"install", (*install.Service).Install, "sudo hsctl install"},
		{"uninstall", func(s *install.Service) error { return s.Uninstall(false, false, true, false) }, "sudo hsctl uninstall"},
	}
	for _, tc := range cases {
		s, _ := newInstall(itest.Repo(t), nil)
		if err := tc.run(s); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v", tc.name, err)
		}
	}
}

// TestEnableBackupTimer switches the timer on once it's installed, and says what to run when that
// fails.
func TestEnableBackupTimer(t *testing.T) {
	itest.NeedRoot(t)
	cases := []struct {
		name      string
		installed bool
		fail      bool
		wantCall  bool
		wantOut   string
	}{
		{"not installed", false, false, false, ""},
		{"installed", true, false, true, "nightly backups: on"},
		{"systemctl fails", true, true, true, "run: sudo systemctl enable --now hsctl-backup.timer"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sc := itest.FakeSystemctl(t)
			if tc.fail {
				sc.FailOn("enable --now hsctl-backup.timer")
			}
			timer := filepath.Join(install.UnitDir, "hsctl-backup.timer")
			if tc.installed {
				itest.WriteFile(t, install.UnitDir, "hsctl-backup.timer", "[Timer]\n")
				t.Cleanup(func() { os.Remove(timer) })
			}
			s, out := newInstall(itest.Repo(t), nil)
			s.EnableBackupTimer()
			if got := slices.Contains(sc.Calls(), "enable --now hsctl-backup.timer"); got != tc.wantCall {
				t.Errorf("enabled = %v, want %v", got, tc.wantCall)
			}
			if !strings.Contains(out.String(), tc.wantOut) {
				t.Errorf("output %q lacks %q", out.String(), tc.wantOut)
			}
		})
	}
}

// TestUninstall runs from an installed binary: each tier removes the stack, the units, the
// generated config and hsctl itself — keeping the app data and backups unless told otherwise, and
// deleting data only after DESTROY is typed twice.
func TestUninstall(t *testing.T) {
	if !itest.Installed(t) {
		return
	}
	itest.NeedDocker(t)
	itest.Pull(t, itest.Busybox)
	cases := []struct {
		name                 string
		data, all, yes       bool
		input                *string
		wantErr              string
		wantVolumes, wantBak bool
		// outside: remote access made a VPS and a public record, and an app runs on another server.
		// No uninstall removes those; with nobody at a terminal it goes on only when told to leave
		// the apps there (TestUninstallWithAppsElsewhere).
		outside bool
	}{
		{"needs a confirmation", false, false, false, nil, "re-run with --yes", true, true, false},
		{"needs to be told to leave the apps on other servers", false, false, true, nil, "re-run with --leave-apps-elsewhere", true, true, true},
		{"data needs a terminal", true, false, true, nil, "needs an interactive terminal", true, true, false},
		{"data needs DESTROY twice", true, false, false, str("DESTROY\nno\n"), "aborted", true, true, false},
		{"keeps data and backups", false, false, true, nil, "", true, true, true},
		{"deletes the data", true, false, false, str("DESTROY\nDESTROY\n"), "", false, true, false},
		{"deletes data and backups", false, true, false, str("DESTROY\nDESTROY\n"), "", false, false, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sc := itest.FakeSystemctl(t)
			exe, _ := os.Executable()
			bin, err := os.ReadFile(exe)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.WriteFile(exe, bin, 0755) }) // the uninstall removes it
			repo := itest.Checkout(t)
			c := config.NewStore(repo, config.LocalHost{}).Loaded()
			if _, err := provision.New(repo, docker.New(repo.Root)).Generate(c, false); err != nil {
				t.Fatal(err)
			}
			// The NetBird control plane's bundle, never set up on this box.
			for _, rel := range []string{"controlplane/docker-compose.yml", "controlplane/Caddyfile"} {
				itest.WriteFile(t, repo.Root, rel, itest.ReadFile(filepath.Join(itest.SourceRoot(t), rel)))
			}
			// The apps run busybox here: what matters is that they're the stack's compose projects.
			for _, svc := range []string{"caddy", "vaultwarden"} {
				itest.WriteFile(t, repo.Root, svc+"/docker-compose.override.yml",
					"services:\n  "+svc+":\n    image: "+itest.Busybox+"\n    command: [\"sleep\", \"3600\"]\n    "+itest.StopNow+"\n    healthcheck: {disable: true}\n")
			}
			// VPN mode's Caddy, switched off: no compose run includes its overlay any more, yet its image
			// is still on disk.
			vpnCaddy := "hs/caddy-dns:" + itest.Name("uninstall")
			itest.Pull(t, itest.Busybox) // an earlier case's uninstall removed it
			itest.Docker(t, "tag", itest.Busybox, vpnCaddy)
			t.Cleanup(func() { _ = exec.Command("docker", "rmi", vpnCaddy).Run() })
			if err := envfile.Set(repo.Path("caddy/.env"), "CADDY_DNS_IMAGE", vpnCaddy); err != nil {
				t.Fatal(err)
			}
			dk := docker.New(repo.Root)
			if err := dk.EnsureNetwork("homeserver-edge"); err != nil {
				t.Fatal(err)
			}
			for _, svc := range []string{"caddy", "vaultwarden"} {
				if o, err := dk.Combined(repo.Path(svc), "compose", "up", "-d"); err != nil {
					t.Fatalf("up %s: %v\n%s", svc, err, o)
				}
			}
			itest.Docker(t, "volume", "create", "nextcloud_db-data") // a volume an older compose file left
			itest.Docker(t, "volume", "create", "unrelated_volume")
			t.Cleanup(func() { _ = dk.Quiet("", "volume", "rm", "-f", "nextcloud_db-data", "unrelated_volume") })
			itest.WriteFile(t, repo.Root, paths.BackupConf, "RESTIC_REPO=/srv/restic\n")
			itest.WriteFile(t, repo.Root, "backups/restic/config", "x")
			itest.WriteFile(t, install.UnitDir, "hsctl-ui.service", "[Unit]\n")

			// Terraform's states: a server at AWS and the public record stand; DigitalOcean's server was
			// torn down (Terraform keeps the emptied file). NetBird's configuration always has a state,
			// and goes with the control plane itself. Without remote access only the torn-down one is there.
			const made, tornDown = `{"version":4,"resources":[{"mode":"managed","type":"x","name":"y","instances":[{}]}]}`, `{"version":4,"resources":[]}`
			itest.WriteFile(t, repo.Root, "infra/state/digitalocean/terraform.tfstate", tornDown)
			if tc.outside {
				for _, root := range []string{"aws", "dns", "netbird"} {
					itest.WriteFile(t, repo.Root, "infra/state/"+root+"/terraform.tfstate", made)
				}
				// Servers for apps (hsctl server create): one stands with no app on it, one was deleted.
				itest.WriteFile(t, repo.Root, "infra/state/servers/aws/media/terraform.tfstate", made)
				itest.WriteFile(t, repo.Root, "infra/state/servers/digitalocean/old/terraform.tfstate", tornDown)
				itest.WriteFile(t, repo.Root, "infra/.env", "CLOUDFLARE_API_TOKEN=x\n")
			}

			s, out := newInstall(repo, tc.input)
			// An app that was moved to another server, in the cases with something outside this machine.
			if tc.outside {
				s.Elsewhere = func() ([]string, []string) {
					return []string{"vaultwarden runs on nas"}, []string{"the copy of vaultwarden's data kept on this server"}
				}
			}
			// Told to leave the apps on other servers, in the case that goes through with nobody to ask.
			err = s.Uninstall(tc.data, tc.all, tc.yes, tc.outside && tc.wantErr == "")
			// Neither is an app on another server removed, and the copy of its data here isn't
			// deleted with the rest without a word.
			if said := strings.Contains(out.String(), "NOT removed: what is on other servers — vaultwarden runs on nas."); said != tc.outside {
				t.Errorf("said what stays on other servers: %v, want %v\n%s", said, tc.outside, out.String())
			}
			if said := strings.Contains(out.String(), "Deleted with the app data: the copy of vaultwarden's data kept on this server."); said != (tc.outside && (tc.data || tc.all)) {
				t.Errorf("said that an away app's copy here is deleted: %v\n%s", said, out.String())
			}
			// Said before anything is asked or removed, with the commands that tear it down, while
			// hsctl and its tokens are still there to run them.
			warned := strings.Contains(out.String(), "NOT removed: what remote access set up outside this machine")
			if warned != tc.outside {
				t.Errorf("warned about what's left outside this machine: %v, want %v\n%s", warned, tc.outside, out.String())
			}
			if tc.outside && (!strings.Contains(out.String(), "hsctl infra destroy aws ; hsctl infra destroy dns\n") ||
				strings.Contains(out.String(), "destroy netbird") || strings.Contains(out.String(), "destroy digitalocean")) {
				t.Errorf("the teardown commands should name the roots that still hold something (aws, dns) and no other:\n%s", out.String())
			}
			// A server for apps keeps costing money too, with or without an app on it: named with the
			// command that deletes it, and only the one that stands.
			if said := strings.Contains(out.String(), "NOT removed: the servers for apps hsctl made at a VPS provider — media."); said != tc.outside {
				t.Errorf("warned about the server for apps left standing: %v, want %v\n%s", said, tc.outside, out.String())
			}
			if tc.outside && (!strings.Contains(out.String(), "  hsctl server destroy media\n") || strings.Contains(out.String(), "destroy old") ||
				strings.Contains(out.String(), "infra destroy servers")) {
				t.Errorf("the server for apps should be deleted with hsctl server destroy media, and nothing else named:\n%s", out.String())
			}
			// Terraform's state is the only record of what stands outside: no tier deletes it.
			if tc.outside && !fileExists(repo.Path("infra/state/aws/terraform.tfstate")) {
				t.Error("the uninstall deleted Terraform's state: the VPS could then only be found and deleted by hand")
			}
			if (err == nil) != (tc.wantErr == "") || (err != nil && !strings.Contains(err.Error(), tc.wantErr)) {
				t.Fatalf("Uninstall = %v, want %q\n%s", err, tc.wantErr, out.String())
			}
			if tc.wantErr != "" {
				if dk.ContainerState("caddy") != "running" || !itest.DockerOK("volume", "inspect", "vaultwarden_vw-data") {
					t.Error("a refused uninstall touched the stack")
				}
				return
			}
			cases := []struct {
				what string
				got  bool
				want bool
			}{
				{"Caddy container", itest.DockerOK("inspect", "caddy"), false},
				{"switched-off VPN Caddy image", itest.DockerOK("image", "inspect", vpnCaddy), false},
				{"Vaultwarden container", itest.DockerOK("inspect", "vaultwarden"), false},
				{"edge network", itest.DockerOK("network", "inspect", "homeserver-edge"), false},
				{"unit file", fileExists(filepath.Join(install.UnitDir, "hsctl-ui.service")), false},
				{"generated .env", fileExists(repo.Path("vaultwarden/.env")), false},
				{"setup.conf", fileExists(repo.Path(paths.SetupConf)), false},
				{"hsctl binary", fileExists(exe), false},
				{"compose files", fileExists(repo.Path("caddy/docker-compose.yml")), true},
				{"Vaultwarden data", itest.DockerOK("volume", "inspect", "vaultwarden_vw-data"), tc.wantVolumes},
				{"old project's volume", itest.DockerOK("volume", "inspect", "nextcloud_db-data"), tc.wantVolumes},
				{"unrelated volume", itest.DockerOK("volume", "inspect", "unrelated_volume"), true},
				{"backups", fileExists(repo.Path("backups/restic/config")), tc.wantBak},
				{"backup settings", fileExists(repo.Path(paths.BackupConf)), tc.wantBak},
			}
			for _, c := range cases {
				if c.got != c.want {
					t.Errorf("%s present = %v, want %v\n%s", c.what, c.got, c.want, out.String())
				}
			}
			if strings.Contains(out.String(), "warning:") || !strings.Contains(out.String(), "-- controlplane\n   never set up here") {
				t.Errorf("a bundle never set up must be skipped quietly:\n%s", out.String())
			}
			if !slices.Contains(sc.Calls(), "disable --now hsctl-ui.service") {
				t.Errorf("systemctl calls: %v", sc.Calls())
			}
		})
	}
}

func fileExists(p string) bool { _, err := os.Stat(p); return err == nil }

// installedStack is a set-up checkout to uninstall, from an installed binary (which the uninstall
// removes: it is put back when the test ends) and with systemd stood in for.
func installedStack(t *testing.T) paths.Repo {
	t.Helper()
	itest.Pull(t, itest.Busybox) // an earlier uninstall removed it
	itest.FakeSystemctl(t)
	exe, _ := os.Executable()
	bin, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.WriteFile(exe, bin, 0755) })
	repo := itest.Checkout(t)
	c := config.NewStore(repo, config.LocalHost{}).Loaded()
	if _, err := provision.New(repo, docker.New(repo.Root)).Generate(c, false); err != nil {
		t.Fatal(err)
	}
	// The folders remote access brought, as the repo ships them.
	for _, rel := range []string{"infra/docker-compose.yml", "controlplane/docker-compose.yml", "controlplane/Caddyfile", "netbird-client/docker-compose.yml"} {
		itest.WriteFile(t, repo.Root, rel, itest.ReadFile(filepath.Join(itest.SourceRoot(t), rel)))
	}
	return repo
}

// TestUninstallLeavesOtherProjectsAlone: Docker tells compose projects apart by name alone, and
// this stack's are called after their folders (infra, vaultwarden, ...). Somebody else's project in
// a folder of the same name, its volumes, and a container that merely has one of the stack's
// container names are not this checkout's: no tier removes them, and the output says what was left.
func TestUninstallLeavesOtherProjectsAlone(t *testing.T) {
	if !itest.Installed(t) {
		return
	}
	itest.NeedDocker(t)
	for _, tc := range []struct {
		name  string
		data  bool
		input *string
	}{
		{"keeping the data", false, nil},
		{"deleting the data", true, str("DESTROY\nDESTROY\n")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := installedStack(t)
			dk := docker.New(repo.Root)
			// This checkout's own Caddy, running (busybox stands in).
			itest.WriteFile(t, repo.Root, "caddy/docker-compose.override.yml",
				"services:\n  caddy:\n    image: "+itest.Busybox+"\n    command: [\"sleep\", \"3600\"]\n    "+itest.StopNow+"\n    healthcheck: {disable: true}\n")
			if err := dk.EnsureNetwork("homeserver-edge"); err != nil {
				t.Fatal(err)
			}
			if o, err := dk.Combined(repo.Path("caddy"), "compose", "up", "-d"); err != nil {
				t.Fatalf("up caddy: %v\n%s", err, o)
			}
			// Somebody else's projects, in folders elsewhere on the machine that are called like two
			// of this repo's: infra (Terraform's, which runs nothing) and vaultwarden (an app's).
			elsewhere := t.TempDir()
			for folder, svc := range map[string]string{"infra": "their-db", "vaultwarden": "their-vault"} {
				itest.WriteFile(t, filepath.Join(elsewhere, folder), "docker-compose.yml", "services:\n  app:\n    image: "+itest.Busybox+
					"\n    container_name: "+svc+"\n    command: [\"sleep\", \"3600\"]\n    "+itest.StopNow+
					"\n    volumes:\n      - data:/data\nvolumes:\n  data:\n")
				if o, err := dk.Combined(filepath.Join(elsewhere, folder), "compose", "up", "-d"); err != nil {
					t.Fatalf("up their %s: %v\n%s", folder, err, o)
				}
			}
			// A container somebody started by hand under a name the stack uses too, and volumes whose
			// names start like the stack's: one made by hand, one compose made for a project of the stack's.
			itest.Docker(t, "run", "-d", "--name", "netbird-server", "--stop-signal", "SIGKILL", itest.Busybox, "sleep", "3600")
			itest.Docker(t, "volume", "create", "pihole_made-by-hand")
			itest.Docker(t, "volume", "create", "--label", "com.docker.compose.project=nextcloud", "nextcloud_from-an-old-compose-file")
			t.Cleanup(func() {
				_ = dk.Quiet("", "rm", "-f", "their-db", "their-vault", "netbird-server")
				_ = dk.Quiet("", "volume", "rm", "-f", "infra_data", "vaultwarden_data", "pihole_made-by-hand", "nextcloud_from-an-old-compose-file")
			})

			s, out := newInstall(repo, tc.input)
			if err := s.Uninstall(tc.data, false, !tc.data, false); err != nil {
				t.Fatalf("Uninstall: %v\n%s", err, out.String())
			}
			for _, c := range []struct {
				what string
				got  bool
				want bool
			}{
				{"this checkout's Caddy", itest.DockerOK("container", "inspect", "caddy"), false},
				{"this checkout's Caddy volume", itest.DockerOK("volume", "inspect", "caddy_caddy-data"), !tc.data},
				{"another project called infra: its container", dk.ContainerState("their-db") == "running", true},
				{"another project called infra: its volume", itest.DockerOK("volume", "inspect", "infra_data"), true},
				{"another project called vaultwarden: its container", dk.ContainerState("their-vault") == "running", true},
				{"another project called vaultwarden: its volume", itest.DockerOK("volume", "inspect", "vaultwarden_data"), true},
				{"a hand-started container called netbird-server", dk.ContainerState("netbird-server") == "running", true},
				{"a hand-made volume called pihole_…", itest.DockerOK("volume", "inspect", "pihole_made-by-hand"), true},
				{"a volume an old compose file of the stack's left", itest.DockerOK("volume", "inspect", "nextcloud_from-an-old-compose-file"), !tc.data},
			} {
				if c.got != c.want {
					t.Errorf("%s: there = %v, want %v\n%s", c.what, c.got, c.want, out.String())
				}
			}
			said := []string{`NOT touched: another compose project called "vaultwarden" is on this machine (` + filepath.Join(elsewhere, "vaultwarden") + ")",
				"left alone: the container netbird-server isn't from this checkout"}
			if tc.data {
				said = append(said, "left alone: the volume vaultwarden_data", "left alone: the volume pihole_made-by-hand")
			}
			for _, w := range said {
				if !strings.Contains(out.String(), w) {
					t.Errorf("output lacks %q:\n%s", w, out.String())
				}
			}
			if strings.Contains(out.String(), "-- infra") || strings.Contains(out.String(), "their-db") {
				t.Errorf("the uninstall went into Terraform's folder, whose project name anybody may have:\n%s", out.String())
			}
		})
	}
}

// TestUninstallAfterTheCheckoutMoved: a container keeps the folder it was made from in its labels
// until it is made again. After the checkout was moved or renamed that folder is gone, and the
// container is still this stack's: it is removed with the rest, not left as another project's.
func TestUninstallAfterTheCheckoutMoved(t *testing.T) {
	if !itest.Installed(t) {
		return
	}
	itest.NeedDocker(t)
	repo := installedStack(t)
	dk := docker.New(repo.Root)
	gone := filepath.Join(t.TempDir(), "where-the-checkout-was", "vaultwarden")
	itest.Docker(t, "run", "-d", "--name", "vaultwarden", "--stop-signal", "SIGKILL",
		"--label", "com.docker.compose.project=vaultwarden", "--label", "com.docker.compose.project.working_dir="+gone,
		itest.Busybox, "sleep", "3600")
	t.Cleanup(func() { _ = dk.Quiet("", "rm", "-f", "vaultwarden") })
	s, out := newInstall(repo, nil)
	if err := s.Uninstall(false, false, true, false); err != nil {
		t.Fatalf("Uninstall: %v\n%s", err, out.String())
	}
	if itest.DockerOK("container", "inspect", "vaultwarden") {
		t.Errorf("the container from the checkout's old place is still there:\n%s", out.String())
	}
	if strings.Contains(out.String(), "NOT touched") {
		t.Errorf("it was taken for another project:\n%s", out.String())
	}
}

// TestUninstallKeepsTheControlPlanesKey: the control plane's database is encrypted with a key that
// is only in controlplane/.env. The tier that keeps the data keeps that file for as long as the
// database's volume is there — a reinstall would otherwise make a new key for a database it can't
// read — and says so; --data deletes both, and names them before it asks.
func TestUninstallKeepsTheControlPlanesKey(t *testing.T) {
	if !itest.Installed(t) {
		return
	}
	itest.NeedDocker(t)
	plane := controlplane.Options{Domain: "netbird.example.com", AdminURL: "https://netbird-admin.home.example.com",
		Email: "a@example.com", HTTPSPort: 8449, AdminBind: "172.17.0.1", AdminFrom: []string{"100.64.0.0/10"}}
	const key = "NB_STORE_ENCRYPTION_KEY"
	for _, tc := range []struct {
		name     string
		database bool // the control plane's volume exists
		data     bool
		input    *string
		wantKey  bool
		wantSaid string
	}{
		{"data kept, a database there", true, false, nil, true, "Kept too: controlplane/.env"},
		{"data kept, no database", false, false, nil, false, ""},
		{"data deleted", true, true, str("DESTROY\nDESTROY\n"), false, "Deleted with the app data: the NetBird control plane's database"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := installedStack(t)
			dk := docker.New(repo.Root)
			if err := controlplane.Write(repo.Path("controlplane"), plane); err != nil {
				t.Fatal(err)
			}
			kv, _ := envfile.Read(repo.Path("controlplane/.env"))
			before := kv[key]
			if tc.database {
				itest.Docker(t, "volume", "create", "controlplane_netbird-data")
				t.Cleanup(func() { _ = dk.Quiet("", "volume", "rm", "-f", "controlplane_netbird-data") })
			}
			s, out := newInstall(repo, tc.input)
			if err := s.Uninstall(tc.data, false, !tc.data, false); err != nil {
				t.Fatalf("Uninstall: %v\n%s", err, out.String())
			}
			if got := itest.DockerOK("volume", "inspect", "controlplane_netbird-data"); got != (tc.database && !tc.data) {
				t.Errorf("the database's volume is there = %v\n%s", got, out.String())
			}
			if got := fileExists(repo.Path("controlplane/.env")); got != tc.wantKey {
				t.Errorf("controlplane/.env kept = %v, want %v\n%s", got, tc.wantKey, out.String())
			}
			if !strings.Contains(out.String(), tc.wantSaid) || (tc.wantSaid == "" && strings.Contains(out.String(), "controlplane/.env")) {
				t.Errorf("output should say %q about the key:\n%s", tc.wantSaid, out.String())
			}
			// Every other generated .env goes, as before.
			if fileExists(repo.Path("vaultwarden/.env")) {
				t.Error("vaultwarden/.env was kept")
			}
			// What setting the control plane up again then writes: the same key for a database that
			// was kept, a new one when there is none.
			if err := controlplane.Write(repo.Path("controlplane"), plane); err != nil {
				t.Fatal(err)
			}
			kv, _ = envfile.Read(repo.Path("controlplane/.env"))
			if same := kv[key] == before; same != tc.wantKey {
				t.Errorf("after setting up again the key is the same = %v, want %v", same, tc.wantKey)
			}
		})
	}
}

// TestUninstallNamesWhatDataDeletes: before DESTROY is asked for, --data names what goes beyond the
// apps' own data — the old copy of a moved app that holds what no backup has, the control plane's
// database and this box's identity on the VPN — and a refusal there deletes none of it.
func TestUninstallNamesWhatDataDeletes(t *testing.T) {
	if !itest.Installed(t) {
		return
	}
	itest.NeedDocker(t)
	const unsaved = "the old copy of nextcloud kept on this server, which holds data NO backup has"
	for _, tc := range []struct {
		name    string
		netbird bool // the control plane's and the client's volumes exist
		moved   bool // an app is away, its old copy here unsaved
		want    []string
		not     []string
	}{
		{"only the apps", false, false, nil, []string{"Deleted with the app data"}},
		{"remote access set up, an app's unsaved copy", true, true,
			[]string{"Deleted with the app data: " + unsaved, "the NetBird control plane's database, or the copy of it kept from before its last move (the controlplane_* volumes",
				"this server's own identity on the VPN (the netbird-client_* volume)"}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := installedStack(t)
			dk := docker.New(repo.Root)
			vols := []string{"controlplane_netbird-data", "netbird-client_netbird-client"}
			if tc.netbird {
				for _, v := range vols {
					itest.Docker(t, "volume", "create", v)
				}
				t.Cleanup(func() { _ = dk.Quiet("", append([]string{"volume", "rm", "-f"}, vols...)...) })
			}
			s, out := newInstall(repo, str("DESTROY\nno\n"))
			if tc.moved {
				s.Elsewhere = func() ([]string, []string) { return []string{"nextcloud runs on nas"}, []string{unsaved} }
			}
			if err := s.Uninstall(true, false, false, false); err == nil || !strings.Contains(err.Error(), "aborted") {
				t.Fatalf("Uninstall = %v, want aborted\n%s", err, out.String())
			}
			asked := strings.Index(out.String(), "Confirm 1/2")
			if asked < 0 {
				t.Fatalf("DESTROY wasn't asked for:\n%s", out.String())
			}
			for _, w := range tc.want {
				if i := strings.Index(out.String(), w); i < 0 || i > asked {
					t.Errorf("not said before DESTROY is asked for: %q\n%s", w, out.String())
				}
			}
			for _, n := range tc.not {
				if strings.Contains(out.String(), n) {
					t.Errorf("said without cause: %q\n%s", n, out.String())
				}
			}
			if tc.netbird && !(itest.DockerOK("volume", "inspect", vols[0]) && itest.DockerOK("volume", "inspect", vols[1])) {
				t.Error("a refused uninstall deleted the NetBird volumes")
			}
		})
	}
}

// TestUninstallWithAppsElsewhere: apps on other servers stay there, with no hsctl left to bring
// them back. An uninstall names them and wants an answer even with --yes; with nobody to ask it
// refuses unless told to leave them; and when the record of them can't be read, it removes nothing.
func TestUninstallWithAppsElsewhere(t *testing.T) {
	if !itest.Installed(t) {
		return
	}
	itest.NeedDocker(t)
	unreadable := errors.New("infra/state/apps.json, the record of which apps were moved to another server, can't be read (unexpected end of JSON input)")
	for _, tc := range []struct {
		name       string
		yes, leave bool
		input      *string // nil: nobody at a terminal
		record     error
		wantErr    string
		wantOut    string
	}{
		{"nobody to ask: refused", true, false, nil, nil, "re-run with --leave-apps-elsewhere", "NOT removed: what is on other servers — vaultwarden runs on nas."},
		{"nobody to ask, told to leave them", true, true, nil, nil, "", "NOT removed: what is on other servers — vaultwarden runs on nas."},
		{"--yes at a terminal still asks: no", true, false, str("no\n"), nil, "aborted", "Type YES to continue"},
		{"--yes at a terminal still asks: YES", true, false, str("YES\n"), nil, "", "Type YES to continue"},
		{"the record can't be read", true, true, nil, unreadable, "Nothing was removed", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := installedStack(t)
			itest.WriteFile(t, install.UnitDir, "hsctl-ui.service", "[Unit]\n")
			t.Cleanup(func() { os.Remove(filepath.Join(install.UnitDir, "hsctl-ui.service")) })
			s, out := newInstall(repo, tc.input)
			s.Elsewhere = func() ([]string, []string) {
				return []string{"vaultwarden runs on nas"}, []string{"the copy of vaultwarden's data kept on this server"}
			}
			s.CheckElsewhere = func() error { return tc.record }
			err := s.Uninstall(false, false, tc.yes, tc.leave)
			if (err == nil) != (tc.wantErr == "") || (err != nil && !strings.Contains(err.Error(), tc.wantErr)) {
				t.Fatalf("Uninstall = %v, want %q\n%s", err, tc.wantErr, out.String())
			}
			if !strings.Contains(out.String(), tc.wantOut) {
				t.Errorf("output lacks %q:\n%s", tc.wantOut, out.String())
			}
			if tc.record != nil && (!strings.Contains(err.Error(), "apps.json") || out.Len() > 0) {
				t.Errorf("an unreadable record is the first and only thing said: %v\n%s", err, out.String())
			}
			// A refused uninstall leaves everything; one that went on removed the stack.
			left := fileExists(filepath.Join(install.UnitDir, "hsctl-ui.service")) && fileExists(repo.Path("vaultwarden/.env"))
			gone := !fileExists(filepath.Join(install.UnitDir, "hsctl-ui.service")) && !fileExists(repo.Path("vaultwarden/.env"))
			if (tc.wantErr != "" && !left) || (tc.wantErr == "" && !gone) {
				t.Errorf("refused = %v, yet the stack is untouched = %v, removed = %v\n%s", tc.wantErr != "", left, gone, out.String())
			}
		})
	}
}

// TestInstallableBinary refuses a binary a normal user could replace, and takes an installed one.
func TestInstallableBinary(t *testing.T) {
	if !itest.Installed(t) {
		return
	}
	cases := []struct {
		name    string
		perm    os.FileMode
		wantErr bool
	}{
		{"installed", 0755, false},
		{"group-writable", 0775, true},
	}
	exe, _ := os.Executable()
	for _, tc := range cases {
		if err := os.Chmod(exe, tc.perm); err != nil {
			t.Fatal(err)
		}
		got, err := install.InstallableBinary()
		if (err != nil) != tc.wantErr || (err == nil && got != exe) {
			t.Errorf("%s: InstallableBinary = %q, %v", tc.name, got, err)
		}
	}
	_ = os.Chmod(exe, 0755)
}
