package install

import (
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/Rishikesh01/homeserver/hsctl/internal/config"
	"github.com/Rishikesh01/homeserver/hsctl/internal/envfile"
	"github.com/Rishikesh01/homeserver/hsctl/internal/fsutil"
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
// skips the prompt for the data-keeping default. Only what is this checkout's is removed: a
// container counts when its compose labels say its project's folder is inside this repo, a volume
// when it is one of this stack's and no project of the same name from elsewhere is on the
// machine. The repo checkout is never deleted —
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

// The labels compose puts on what it makes: the project on containers and volumes, the project's
// folder on containers only.
const (
	labelProject = "com.docker.compose.project"
	labelWorkDir = "com.docker.compose.project.working_dir"
)

// LeaveElsewhereFlag is the flag that lets an uninstall nobody can confirm go on while apps are on
// other servers.
const LeaveElsewhereFlag = "--leave-apps-elsewhere"

// volumeProject is the compose project a volume's name puts it in ("<project>_<volume>"), "" when
// that is none of projects.
func volumeProject(name string, projects []string) string {
	for _, p := range projects {
		if strings.HasPrefix(name, p+"_") {
			return p
		}
	}
	return ""
}

// within reports whether path is dir or inside it, with symlinks resolved where they can be.
func within(dir, path string) bool {
	if path == "" {
		return false
	}
	resolve := func(p string) string {
		if r, err := filepath.EvalSymlinks(p); err == nil {
			return r
		}
		return filepath.Clean(p)
	}
	rel, err := filepath.Rel(resolve(dir), resolve(path))
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// ours reports whether a container of the stack's, by its name, was made by compose from this
// checkout, going by the folder its labels name: one inside this repo — or one that is no longer
// there. A checkout that was moved or renamed leaves its containers labelled with the old path
// until they are made again, and no other project can be living in a folder that doesn't exist.
func (s *Service) ours(container, dir string) bool {
	if within(s.Repo.Root, dir) {
		return true
	}
	if dir == "" || !filepath.IsAbs(dir) || !slices.Contains(layout.Containers, container) {
		return false
	}
	_, err := os.Stat(dir)
	return os.IsNotExist(err)
}

// strangers lists where the containers of the compose project called project come from when that
// isn't this repo: another checkout, or somebody else's project in a folder of the same name,
// which is the same project to Docker. A container that doesn't say, or a Docker that can't be
// asked, counts as one: what can't be shown to be this repo's isn't removed.
func (s *Service) strangers(project string) []string {
	out, err := s.Docker.Output(s.Repo.Root, "ps", "-a", "--filter", "label="+labelProject+"="+project,
		"--format", `{{.Names}}|{{.Label "`+labelWorkDir+`"}}`)
	if err != nil {
		return []string{"which Docker couldn't be asked about"}
	}
	var from []string
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		name, dir, _ := strings.Cut(strings.TrimSpace(line), "|")
		if name == "" || s.ours(name, dir) {
			continue
		}
		if dir == "" {
			dir = "the container " + name + ", which doesn't say where it is from"
		}
		if !slices.Contains(from, dir) {
			from = append(from, dir)
		}
	}
	return from
}

var composeVolumeKey = regexp.MustCompile(`^  ([A-Za-z0-9][A-Za-z0-9_.-]*):`)

// declaredVolumes are the names of the volumes a compose file declares, as compose makes them for
// the file's folder: "<folder>_<key>" for every key under the top-level volumes.
func declaredVolumes(composeFile string) []string {
	b, err := os.ReadFile(composeFile)
	if err != nil {
		return nil
	}
	project := filepath.Base(filepath.Dir(composeFile))
	var out []string
	in := false
	for _, line := range strings.Split(string(b), "\n") {
		if line != "" && line[0] != ' ' && line[0] != '#' {
			in = strings.HasPrefix(line, "volumes:")
			continue
		}
		if m := composeVolumeKey.FindStringSubmatch(line); in && m != nil {
			out = append(out, project+"_"+m[1])
		}
	}
	return out
}

// Uninstall removes the stack (see the top of this file); data and all delete more.
// leaveElsewhere lets a run nobody can confirm go on while apps are on other servers.
func (s *Service) Uninstall(data, all, yes, leaveElsewhere bool) error {
	if os.Geteuid() != 0 {
		return fmt.Errorf("hsctl uninstall needs root — re-run as:\n  sudo hsctl uninstall")
	}
	if err := s.Repo.Require(); err != nil {
		return err
	}
	// Which apps are on other servers is said below, before anything is removed. Without the
	// record of it, the uninstall would take hsctl away from apps nobody was told about.
	if err := s.CheckElsewhere(); err != nil {
		return fmt.Errorf("%w.\nNothing was removed: the uninstall has to say which apps are on other servers before it takes hsctl away", err)
	}
	repo := s.Repo.Root
	data = data || all

	appDirs, _ := filepath.Glob(filepath.Join(repo, "*", "docker-compose.yml"))
	sort.Strings(appDirs)
	// infra/ is Terraform, run with `docker compose run --rm`: no service of it keeps running and
	// it declares no volume, so there is nothing of ours under its project name — a name any other
	// project on the machine may well have.
	appDirs = slices.DeleteFunc(appDirs, func(f string) bool { return filepath.Base(filepath.Dir(f)) == infra.Folder })

	// The NetBird volumes on this box: the control plane's database (or the copy of it kept from
	// before its last move), and this box's own identity on the VPN.
	var planeData, vpnIdentity bool
	dockerUp := s.Docker.Problem() == ""
	if dockerUp {
		vols, _ := s.Docker.Volumes()
		for _, v := range vols {
			planeData = planeData || strings.HasPrefix(v, layout.ControlPlane+"_")
			vpnIdentity = vpnIdentity || strings.HasPrefix(v, layout.NetBirdClient+"_")
		}
	}
	// The key the control plane's database is encrypted with is in controlplane/.env and nowhere
	// else: it stays for as long as the database does. (So it does when Docker can't say.)
	planeEnv := filepath.Join(repo, layout.ControlPlane, ".env")
	// (So it does while the database is on a VPS: there, and in the copy of it the backups keep
	// in backups/staging/, it is unreadable without this key.)
	planeAway := s.Settings.Loaded().ControlPlane == config.OnVPS || fsutil.Exists(s.Repo.Path(paths.Staging, "controlplane"))
	keepPlaneEnv := !data && (planeData || !dockerUp || planeAway)
	if _, err := os.Stat(planeEnv); err != nil {
		keepPlaneEnv = false
	}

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
		if keepPlaneEnv {
			fmt.Fprintln(s.Out, "Kept too: controlplane/.env — it holds the key the NetBird control plane's database is")
			if planeData || !planeAway {
				fmt.Fprintln(s.Out, "encrypted with, and that database is kept. (--data deletes both.)")
			} else {
				fmt.Fprintln(s.Out, "encrypted with, and that database is on its VPS and in the backups' copy of it. (--data deletes")
				fmt.Fprintln(s.Out, "the key here; every snapshot holds it.)")
			}
		}
	}
	// What hsctl made outside this machine isn't touched by any tier, and a VPS keeps costing money.
	if made := madeOutside(repo); len(made) > 0 {
		fmt.Fprintln(s.Out, "\nNOT removed: what remote access set up outside this machine — a VPS (it keeps costing")
		fmt.Fprintln(s.Out, "money) and the control plane's public DNS record. Tear those down FIRST, while hsctl and")
		fmt.Fprintln(s.Out, "its tokens are still here:  hsctl infra destroy "+strings.Join(made, " ; hsctl infra destroy "))
		fmt.Fprintln(s.Out, "(infra/state/, the only record of them, is kept either way.)")
	}
	// Servers for apps hsctl made at a provider: also standing with nothing of an app on them, and
	// costing money until they are deleted there.
	if servers := madeServers(repo); len(servers) > 0 {
		fmt.Fprintln(s.Out, "\nNOT removed: the servers for apps hsctl made at a VPS provider — "+strings.Join(servers, ", ")+". They keep")
		fmt.Fprintln(s.Out, "running and costing money. Delete them FIRST, while hsctl and the provider's keys are still here:")
		fmt.Fprintln(s.Out, "  hsctl server destroy "+strings.Join(servers, " ; hsctl server destroy "))
	}
	// Apps that were moved to another server: nothing there is touched by any tier, and the copy
	// of their data on this box — which the backups are taken from — is app data like the rest.
	there, here := s.Elsewhere()
	if len(there) > 0 {
		fmt.Fprintln(s.Out, "\nNOT removed: what is on other servers — "+strings.Join(there, "; ")+".")
		fmt.Fprintln(s.Out, "Bring those apps home first (sudo hsctl apps move <app> --to homeserver) and delete old copies")
		fmt.Fprintln(s.Out, "(hsctl apps remove-old <app>), while hsctl still knows where they are.")
	}
	// What --data deletes that "app data" doesn't bring to mind, by name, before DESTROY is asked for.
	if planeData {
		here = append(here, "the NetBird control plane's database, or the copy of it kept from before its last move "+
			"(the "+layout.ControlPlane+"_* volumes, and the key to them in controlplane/.env): every device's place on the VPN")
	}
	if vpnIdentity {
		here = append(here, "this server's own identity on the VPN (the "+layout.NetBirdClient+"_* volume): it has to join again")
	}
	if data && len(here) > 0 {
		fmt.Fprintln(s.Out, "\nDeleted with the app data: "+strings.Join(here, "; ")+".")
	}
	fmt.Fprintln(s.Out)

	// Apps on other servers: somebody has to have read the lines above. A run with nobody at a
	// terminal goes on only when told to in so many words, and --yes alone doesn't skip the question.
	if len(there) > 0 && !leaveElsewhere {
		if !s.Ask.CanAsk() {
			return fmt.Errorf("apps are on other servers (%s), and uninstalling leaves them there with no hsctl to bring them back. "+
				"Bring them home first (sudo hsctl apps move <app> --to homeserver), or re-run with %s to uninstall anyway",
				strings.Join(there, "; "), LeaveElsewhereFlag)
		}
		yes = false
	}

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
		// The compose projects of this stack, by name — and, per name, where a project of the same
		// name from outside this repo has containers. Asked before anything is removed.
		projects := append([]string{}, layout.ComposeProjects...)
		for _, f := range appDirs {
			if p := filepath.Base(filepath.Dir(f)); !slices.Contains(projects, p) {
				projects = append(projects, p)
			}
		}
		strangers := map[string][]string{}
		for _, p := range projects {
			if from := s.strangers(p); len(from) > 0 {
				strangers[p] = from
			}
		}
		for _, f := range appDirs {
			project := filepath.Base(filepath.Dir(f))
			fmt.Fprintf(s.Out, "-- %s\n", project)
			// `compose down` goes by the project's name alone: it would take a same-named project
			// from elsewhere on the machine down with ours, and delete its volumes with -v.
			if from := strangers[project]; len(from) > 0 {
				fmt.Fprintf(s.Out, "   NOT touched: another compose project called %q is on this machine (%s), and Docker can't tell\n"+
					"   it from this one. This checkout's own containers are removed below%s.\n", project, strings.Join(from, ", "),
					map[bool]string{true: "; its volumes are left — delete them by hand (docker volume ls)", false: ""}[data])
				continue
			}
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
		// So would Terraform's, whose folder isn't one of those runs.
		if pins, err := images.New(s.Repo, nil).Pins(); err == nil {
			for _, p := range pins {
				if (filepath.Base(p.File) != "docker-compose.yml" || filepath.Dir(p.File) == infra.Folder) && runQuiet("docker", "rmi", p.Image) == nil {
					fmt.Fprintf(s.Out, "   removed image %s\n", p.Image)
				}
			}
		}
		fmt.Fprintln(s.Out, "-- sweeping orphaned app containers (renamed/removed dirs)")
		for _, c := range layout.Containers {
			// Only a container compose made from a folder of this repo: the names are common ones
			// (caddy, netbird-server), and somebody else's container may carry one.
			dir, err := s.Docker.Output(repo, "container", "inspect", "--format", `{{index .Config.Labels "`+labelWorkDir+`"}}`, c)
			if err != nil {
				continue // no such container
			}
			if dir = strings.TrimSpace(dir); !s.ours(c, dir) {
				if dir == "" {
					dir = "compose didn't make it"
				}
				fmt.Fprintf(s.Out, "   left alone: the container %s isn't from this checkout (%s)\n", c, dir)
				continue
			}
			if runQuiet("docker", "rm", "-f", c) == nil {
				fmt.Fprintf(s.Out, "   removed container %s\n", c)
			}
		}
		if data {
			fmt.Fprintln(s.Out, "-- sweeping orphaned volumes from old compose projects")
			// The names this stack's volumes have or had. A volume compose made says whose it is
			// in its label; one made by name (a restore does that) only counts under these names.
			known := append([]string{}, layout.NextcloudDBVolumes...)
			for _, f := range appDirs {
				known = append(known, declaredVolumes(f)...)
			}
			out, err := s.Docker.Output(repo, "volume", "ls", "--format", `{{.Name}}|{{.Label "`+labelProject+`"}}`)
			if err != nil {
				fmt.Fprintf(s.Out, "   warning: couldn't list the volumes (%v): none swept\n", err)
			}
			for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
				v, label, _ := strings.Cut(strings.TrimSpace(line), "|")
				project := volumeProject(v, projects)
				switch {
				case v == "" || project == "":
					continue
				case len(strangers[project]) > 0:
					fmt.Fprintf(s.Out, "   left alone: the volume %s — a project called %q from elsewhere is on this machine\n", v, project)
					continue
				case label != project && !(label == "" && slices.Contains(known, v)):
					fmt.Fprintf(s.Out, "   left alone: the volume %s — nothing says it is this stack's (if it is: docker volume rm %s)\n", v, v)
					continue
				}
				if runQuiet("docker", "volume", "rm", v) == nil {
					fmt.Fprintf(s.Out, "   removed volume %s\n", v)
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
		if keepPlaneEnv && f == planeEnv {
			fmt.Fprintln(s.Out, "   kept controlplane/.env: the key to the control plane's database, which is kept")
			continue
		}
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

// madeServers lists, by name, the servers for apps hsctl made at a VPS provider that still stand
// (hsctl server create): their states are a level deeper than madeOutside looks.
func madeServers(repo string) []string {
	r := paths.Repo{Root: repo}
	var out []string
	for _, root := range infra.ServerRoots(r) {
		if infra.StandingAt(r, root) {
			out = append(out, root.Server())
		}
	}
	return out
}
