package install

import (
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"

	"github.com/Rishikesh01/homeserver/hsctl/internal/envfile"
	"github.com/Rishikesh01/homeserver/hsctl/internal/images"
	"github.com/Rishikesh01/homeserver/hsctl/internal/infra"
	"github.com/Rishikesh01/homeserver/hsctl/internal/layout"
	"github.com/Rishikesh01/homeserver/hsctl/internal/paths"
)

// The true uninstall: `sudo hsctl uninstall` removes everything hsctl and install.sh
// put on the box — apps, images, systemd units, sandbox leftovers, generated
// config/secrets, and the hsctl binary itself — but KEEPS every byte of user data by
// default: the app docker volumes, and the backup config + local restic snapshots.
//   --data  also deletes the app volumes (all app data)
//   --all   deletes the app volumes AND the backups
// Deleting data always demands a typed double confirmation on a terminal; --yes only
// skips the prompt for the data-keeping default. The repo checkout is never deleted —
// it may hold the backups, and for a source install it's the user's own clone — the
// final message prints the one command left to remove it. CLI-only on purpose: it
// tears down the dashboard service that Command Center cards run under.

// backupFiles is what the default tier keeps and --all deletes, relative to the repo.
var backupFiles = []string{paths.BackupConf, paths.ResticPassword, paths.BackupEnv, paths.Backups}

// Sandbox artifact names — keep in step with the root Makefile's SANDBOX_* vars.
const (
	sandboxName  = "hsctl-sandbox"
	sandboxImage = "hsctl-sandbox"
	sandboxVol   = "hsctl-sandbox-data"
)

func runQuiet(name string, args ...string) error {
	cmd := exec.Command(name, args...)
	cmd.Stdout, cmd.Stderr = io.Discard, io.Discard
	return cmd.Run()
}

// volumeInProjects reports whether a docker volume belongs to one of the compose
// projects (compose names volumes "<project>_<volume>").
func volumeInProjects(name string, projects []string) bool {
	for _, p := range projects {
		if strings.HasPrefix(name, p+"_") {
			return true
		}
	}
	return false
}

// Uninstall removes the stack (see the top of this file); data and all delete more.
func (s *Service) Uninstall(data, all, yes bool) error {
	if os.Geteuid() != 0 {
		return fmt.Errorf("hsctl uninstall needs root — re-run as:\n  sudo hsctl uninstall")
	}
	if err := s.Repo.Require(); err != nil {
		return err
	}
	repo := s.Repo.Root
	data = data || all

	appDirs, _ := filepath.Glob(filepath.Join(repo, "*", "docker-compose.yml"))
	sort.Strings(appDirs)

	fmt.Fprintln(s.Out, "This removes the homeserver stack from this machine: every app's containers")
	fmt.Fprintln(s.Out, "and images, the shared docker network, the dashboard service + backup timer,")
	fmt.Fprintln(s.Out, "the test sandbox, the generated config/secrets in the repo, and hsctl itself.")
	switch {
	case all:
		fmt.Fprintln(s.Out, "\n--all: the app data volumes AND the backups (backup.conf, .restic-password,")
		fmt.Fprintln(s.Out, ".backup-env, backups/ — every local restic snapshot) are PERMANENTLY deleted.")
		fmt.Fprintln(s.Out, "There is no undo.")
	case data:
		fmt.Fprintln(s.Out, "\n--data: the app data volumes (ALL APP DATA) are PERMANENTLY deleted too.")
		fmt.Fprintln(s.Out, "Kept: the backups (backup.conf, .restic-password, .backup-env, backups/).")
	default:
		fmt.Fprintln(s.Out, "\nKept: the app data volumes (your data) and the backups — restorable any time.")
		fmt.Fprintln(s.Out, "(--data also deletes the volumes; --all deletes volumes and backups.)")
	}
	// What hsctl made outside this machine isn't touched by any tier, and a VPS keeps costing money.
	if made := madeOutside(repo); len(made) > 0 {
		fmt.Fprintln(s.Out, "\nNOT removed: what remote access set up outside this machine — a VPS (it keeps costing")
		fmt.Fprintln(s.Out, "money) and the control plane's public DNS record. Tear those down FIRST, while hsctl and")
		fmt.Fprintln(s.Out, "its tokens are still here:  hsctl infra destroy "+strings.Join(made, " ; hsctl infra destroy "))
		fmt.Fprintln(s.Out, "(infra/state/, the only record of them, is kept either way.)")
	}
	// Apps that were moved to another server: nothing there is touched by any tier, and the copy
	// of their data on this box — which the backups are taken from — is app data like the rest.
	there, here := s.Elsewhere()
	if len(there) > 0 {
		fmt.Fprintln(s.Out, "\nNOT removed: what is on other servers — "+strings.Join(there, "; ")+".")
		fmt.Fprintln(s.Out, "Bring those apps home first (sudo hsctl apps move <app> --to homeserver) and delete old copies")
		fmt.Fprintln(s.Out, "(hsctl apps remove-old <app>), while hsctl still knows where they are.")
	}
	if data && len(here) > 0 {
		fmt.Fprintln(s.Out, "\nDeleted with the app data: "+strings.Join(here, "; ")+".")
	}
	fmt.Fprintln(s.Out)

	// Deleting data always demands a typed, interactive double confirmation — --yes
	// only covers the tier that keeps every byte of user data.
	if data {
		if !s.Ask.CanAsk() {
			return fmt.Errorf("deleting data needs an interactive terminal to confirm on — no flag skips this")
		}
		if !s.Ask.Typed("DESTROY", 2) {
			return fmt.Errorf("aborted")
		}
	} else if !yes {
		if !s.Ask.CanAsk() {
			return fmt.Errorf("no terminal to confirm on — re-run with --yes")
		}
		if !s.Ask.Typed("YES", 1) {
			return fmt.Errorf("aborted")
		}
	}

	fmt.Fprintln(s.Out, "\n== stopping + removing systemd units ==")
	for _, u := range Units {
		_ = runQuiet("systemctl", "disable", "--now", u)
		_ = os.Remove("/etc/systemd/system/" + u)
	}
	_ = runQuiet("systemctl", "daemon-reload")
	_ = runQuiet("systemctl", "reset-failed")

	if s.Docker.Problem() != "" {
		fmt.Fprintln(s.Out, "\nwarning: Docker isn't reachable — skipping container/volume/image cleanup.")
	} else {
		fmt.Fprintln(s.Out, "== removing app containers and images ==")
		downArgs := []string{"compose", "down", "--rmi", "all", "--remove-orphans"}
		if data {
			downArgs = append(downArgs, "-v")
		}
		for _, f := range appDirs {
			fmt.Fprintf(s.Out, "-- %s\n", filepath.Base(filepath.Dir(f)))
			// A bundle never set up on this box (the NetBird control plane, say) lacks the
			// settings its compose file requires, and has nothing to remove.
			if s.Docker.Quiet(filepath.Dir(f), "compose", "config", "--quiet") != nil {
				fmt.Fprintln(s.Out, "   never set up here: nothing to remove")
				continue
			}
			if err := s.Docker.Run(filepath.Dir(f), downArgs...); err != nil {
				fmt.Fprintf(s.Out, "   warning: %v (continuing)\n", err)
			}
		}
		// A switched-off overlay (VPN mode's Caddy, say) isn't part of the compose runs above, so
		// its image — kept on disk so switching the mode back on works offline — would outlive us.
		if pins, err := images.New(s.Repo, nil).Pins(); err == nil {
			for _, p := range pins {
				if filepath.Base(p.File) != "docker-compose.yml" && runQuiet("docker", "rmi", p.Image) == nil {
					fmt.Fprintf(s.Out, "   removed image %s\n", p.Image)
				}
			}
		}
		fmt.Fprintln(s.Out, "-- sweeping orphaned app containers (renamed/removed dirs)")
		for _, c := range layout.Containers {
			if runQuiet("docker", "rm", "-f", c) == nil {
				fmt.Fprintf(s.Out, "   removed container %s\n", c)
			}
		}
		if data {
			fmt.Fprintln(s.Out, "-- sweeping orphaned volumes from old compose projects")
			projects := append([]string{}, layout.ComposeProjects...)
			for _, f := range appDirs {
				projects = append(projects, filepath.Base(filepath.Dir(f)))
			}
			if out, err := s.Docker.Output(repo, "volume", "ls", "--format", "{{.Name}}"); err == nil {
				for _, v := range strings.Fields(out) {
					if volumeInProjects(v, projects) && runQuiet("docker", "volume", "rm", v) == nil {
						fmt.Fprintf(s.Out, "   removed volume %s\n", v)
					}
				}
			}
		}
		_ = runQuiet("docker", "network", "rm", layout.EdgeNetwork)

		fmt.Fprintln(s.Out, "== removing the test sandbox (container, image, cached data) ==")
		_ = runQuiet("docker", "stop", "-t", "8", sandboxName)
		// The sandbox's nested loop device outlives its container; the sweep needs the
		// sandbox image's own tooling, so it happens before the image is removed.
		_ = runQuiet("docker", "run", "--rm", "--privileged", "--entrypoint", "bash", sandboxImage,
			"-c", "losetup -a 2>/dev/null | grep -i sandboxdisk | cut -d: -f1 | xargs -r -n1 losetup -d")
		_ = runQuiet("docker", "rm", "-f", sandboxName)
		if runQuiet("docker", "volume", "rm", sandboxVol) == nil {
			fmt.Fprintf(s.Out, "   removed volume %s\n", sandboxVol)
		}
		if runQuiet("docker", "rmi", "-f", sandboxImage) == nil {
			fmt.Fprintf(s.Out, "   removed image %s\n", sandboxImage)
		}
		_ = runQuiet("docker", "image", "prune", "-f")
	}
	_ = os.RemoveAll(filepath.Join(repo, "sandbox", "_build"))

	fmt.Fprintln(s.Out, "== removing generated config/secrets in the repo ==")
	generated, _ := filepath.Glob(filepath.Join(repo, "*", ".env"))
	for _, rel := range []string{".ui-password", "setup.conf", "WELCOME.txt", "caddy-root-ca.crt", "pihole/custom.list", "hsctl/hsctl"} {
		generated = append(generated, filepath.Join(repo, rel))
	}
	for _, f := range generated {
		_ = os.Remove(f)
	}
	_ = filepath.WalkDir(repo, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() && d.Name() == ".git" {
			return filepath.SkipDir
		}
		if !d.IsDir() && strings.HasPrefix(d.Name(), ".hsctl-tmp-") {
			_ = os.Remove(path)
		}
		return nil
	})

	if all {
		fmt.Fprintln(s.Out, "== deleting backups ==")
		if kv, err := envfile.Read(s.Repo.Path(paths.BackupConf)); err == nil && kv["RESTIC_REPO"] != "" {
			fmt.Fprintf(s.Out, "   restic repo was: %s\n", kv["RESTIC_REPO"])
		}
		for _, rel := range backupFiles {
			_ = os.RemoveAll(filepath.Join(repo, rel))
		}
	}

	fmt.Fprintln(s.Out, "== removing hsctl itself ==")
	if exe, err := os.Executable(); err == nil {
		_ = os.Remove(exe)
	}
	_ = os.Remove("/usr/local/bin/hsctl")

	fmt.Fprintln(s.Out)
	switch {
	case all:
		fmt.Fprintln(s.Out, "Everything removed, including all backups and their config.")
		fmt.Fprintln(s.Out, "If the restic repo lived off-box (sftp:/b2:/s3:), delete it at that location too.")
	case data:
		fmt.Fprintln(s.Out, "Uninstalled, app data deleted. Kept: the backups in the repo — restorable after a reinstall.")
	default:
		fmt.Fprintln(s.Out, "Uninstalled. Kept: your app data (docker volumes) and the backups — a reinstall picks them straight up.")
	}
	fmt.Fprintln(s.Out, "Docker itself was not removed.")
	fmt.Fprintf(s.Out, "The repo checkout was kept%s; when you're sure, remove it with:  sudo rm -rf %s\n",
		map[bool]string{true: "", false: " (it may hold your backups)"}[all], repo)
	return nil
}

// madeOutside lists the Terraform roots that have made something outside this machine: the VPS
// providers with a server standing, and the public DNS record.
func madeOutside(repo string) []string {
	states, _ := filepath.Glob(filepath.Join(repo, "infra", "state", "*", "terraform.tfstate"))
	var out []string
	for _, st := range states {
		// NetBird's configuration lives on the control plane itself: it goes with the server.
		if root := filepath.Base(filepath.Dir(st)); root != "netbird" && infra.Standing(st) {
			out = append(out, root)
		}
	}
	return out
}
