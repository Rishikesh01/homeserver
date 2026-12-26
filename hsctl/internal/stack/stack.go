// Package stack runs the homeserver's services: one docker compose project per folder, started
// apps first and the proxy (Caddy) last, stopped in reverse — and switches apps on and off.
package stack

import (
	"fmt"
	"io"
	"os"
	"slices"
	"strings"

	"github.com/Rishikesh01/homeserver/hsctl/internal/config"
	"github.com/Rishikesh01/homeserver/hsctl/internal/fsutil"
	"github.com/Rishikesh01/homeserver/hsctl/internal/layout"
	"github.com/Rishikesh01/homeserver/hsctl/internal/paths"
)

// Docker is what the stack needs from Docker.
type Docker interface {
	Run(dir string, args ...string) error
	Output(dir string, args ...string) (string, error)
	Combined(dir string, args ...string) (string, error)
	Require() error
	EnsureNetwork(name string) error
	ComposeUpArgs(extra ...string) []string
}

// Settings loads and saves the stack's settings.
type Settings interface {
	Loaded() config.Settings
	Save(config.Settings) error
}

// Provisioner keeps the generated configuration in step with the stack.
type Provisioner interface {
	MissingEnv(config.Settings) []string
	MigrateSharedNetworkEnv()
	EnsureNextcloudTrusts(ip string) (bool, error)
}

// Service starts, stops and reports on the stack.
type Service struct {
	Repo      paths.Repo
	Docker    Docker
	Settings  Settings
	Provision Provisioner
	// DashboardActive reports whether the dashboard runs as a service, for `up`'s reminder.
	DashboardActive func() bool
	// Away lists the apps that were moved to another server (app -> that server's name). They
	// are left alone here: not started, not stopped, not waited for.
	Away func() map[string]string

	Out, Err io.Writer
}

// New returns the stack service for repo.
func New(repo paths.Repo, dk Docker, settings Settings, prov Provisioner) *Service {
	return &Service{Repo: repo, Docker: dk, Settings: settings, Provision: prov,
		DashboardActive: func() bool { return false }, Away: func() map[string]string { return nil },
		Out: os.Stdout, Err: os.Stderr}
}

// UpEach runs start for each service in order, carrying on past a failure so one broken app (say
// Pi-hole unable to bind :53) can't keep the rest — and Caddy, the only way to the dashboard —
// down. It returns the services that failed.
func UpEach(order []string, start func(svc string) error) (failed []string) {
	for _, svc := range order {
		if err := start(svc); err != nil {
			failed = append(failed, svc)
		}
	}
	return failed
}

// StopOrder is the order services go down in — the reverse of the start order, so Caddy stops
// first — without Caddy when keepProxy is set. Every app is included, switched off or not, so a
// since-disabled app's leftovers stop too.
func StopOrder(keepProxy bool) []string {
	var out []string
	for i := len(layout.Services) - 1; i >= 0; i-- {
		if s := layout.Services[i]; !keepProxy || s != layout.Proxy {
			out = append(out, s)
		}
	}
	return out
}

// Up starts every enabled service (apps, then Caddy), carrying on past one that fails.
func (s *Service) Up() error {
	if err := fsutil.RequireReadable(s.Repo.Root, paths.EnvFiles...); err != nil {
		return err
	}
	if err := s.Docker.Require(); err != nil {
		return err
	}
	cfg := s.Settings.Loaded()
	if m := s.Provision.MissingEnv(cfg); len(m) > 0 {
		return fmt.Errorf("missing .env for %s — run: hsctl setup", strings.Join(m, ", "))
	}
	s.Provision.MigrateSharedNetworkEnv()
	if err := s.Docker.EnsureNetwork(layout.EdgeNetwork); err != nil {
		return err
	}
	if len(cfg.DisabledApps) > 0 {
		fmt.Fprintf(s.Out, "(skipping disabled apps: %s — `hsctl apps enable <name>` to turn one on)\n", strings.Join(cfg.DisabledApps, ", "))
	}
	// An app that was moved to another server runs there: starting it here too would bring up a
	// second copy on the data it left behind.
	away := s.Away()
	s.sayAway(away)
	here := slices.DeleteFunc(cfg.Enabled(), func(svc string) bool { return away[svc] != "" })
	// The NetBird projects first, where remote access is set up: Caddy's VPN sites answer on the
	// address the client brings up.
	failed := UpEach(append(s.Infra(cfg), here...), func(svc string) error {
		fmt.Fprintf(s.Out, "== up: %s ==\n", svc)
		err := s.Docker.Run(s.Repo.Path(svc), s.Docker.ComposeUpArgs()...)
		if err != nil {
			fmt.Fprintf(s.Err, "!! %s didn't start (%v) — carrying on with the rest\n", svc, err)
		}
		return err
	})
	// Nextcloud only reads NC_TRUSTED_DOMAINS on first install; keep its own list in step with the
	// server IP (and its VPN name) so a change doesn't lock it behind "untrusted domain".
	// Best-effort: a fresh Nextcloud may still be installing (and then takes the env value anyway).
	if !cfg.IsDisabled("nextcloud") && away["nextcloud"] == "" {
		hosts := []string{cfg.ServerIP}
		if cfg.VPN {
			hosts = append(hosts, "cloud."+cfg.AppDomain)
		}
		for _, h := range hosts {
			if added, err := s.Provision.EnsureNextcloudTrusts(h); err == nil && added {
				fmt.Fprintf(s.Out, "nextcloud: added %s to its trusted domains\n", h)
			}
		}
	}
	fmt.Fprintln(s.Out)
	if err := s.Status(); err != nil {
		return err
	}
	if len(failed) > 0 {
		if slices.Contains(failed, "pihole") {
			fmt.Fprintln(s.Out, "\nPi-hole needs port 53. If something else on this machine holds it, bind Pi-hole to the")
			fmt.Fprintln(s.Out, "LAN IP (hsctl setup --pihole-dns-bind <LAN IP>), or switch it off: hsctl apps disable pihole")
			fmt.Fprintln(s.Out, "(nothing else depends on Pi-hole — devices only use it if you point them at it).")
		}
		return fmt.Errorf("%s didn't start — see the output above", strings.Join(failed, ", "))
	}
	if !s.DashboardActive() {
		fmt.Fprintln(s.Out, "\nNote: the dashboard isn't running as a service yet — run `sudo hsctl install`")
		fmt.Fprintln(s.Out, "so it auto-starts on boot (or `hsctl ui` to just run it now).")
	}
	return nil
}

// Down stops the stack. keepProxy leaves Caddy running: the dashboard is only reachable through
// it, so a stop started FROM the dashboard must keep it up or the admin is locked out (Start all
// would be unreachable without SSH). With volumes, Caddy's data — the certificate authority every
// device trusts — is then kept too.
func (s *Service) Down(volumes, keepProxy bool) error {
	if err := fsutil.RequireReadable(s.Repo.Root, paths.EnvFiles...); err != nil {
		return err
	}
	if err := s.Docker.Require(); err != nil {
		return err
	}
	down := []string{"compose", "down"}
	if volumes {
		down = append(down, "-v")
		fmt.Fprintln(s.Out, "!! --volumes: data volumes will be DELETED")
	}
	// An app that was moved away has nothing running here. The data it left here is the owner's to
	// delete by hand — never deleted by --volumes on the way past.
	away := s.Away()
	s.sayAway(away)
	if volumes {
		for _, app := range layout.Apps() {
			if place := away[app]; place != "" {
				fmt.Fprintf(s.Out, "!! NOT deleted: the data %s left on this server (it runs on %s). It is as old as the move and no backup takes it: to free the room, delete it by hand (docs/moving-apps.md)\n", app, place)
			}
		}
	}
	for _, svc := range StopOrder(keepProxy) {
		if away[svc] != "" {
			// Nothing of it should run here — unless a move was cut off and left it running: then
			// it stops with the rest. Its data is never deleted on the way past.
			if up := s.runningHere(svc); len(up) > 0 {
				fmt.Fprintf(s.Out, "== down: %s (recorded on %s, but still running here: %s) ==\n", svc, away[svc], strings.Join(up, ", "))
				if err := s.Docker.Run(s.Repo.Path(svc), "compose", "down"); err != nil {
					return fmt.Errorf("%s: %w", svc, err)
				}
			}
			continue
		}
		fmt.Fprintf(s.Out, "== down: %s ==\n", svc)
		if err := s.Docker.Run(s.Repo.Path(svc), down...); err != nil {
			return fmt.Errorf("%s: %w", svc, err)
		}
	}
	// The NetBird projects are infrastructure like Caddy: they only stop when everything does, and
	// their data is never deleted here (the control plane's database is every device's membership).
	if !keepProxy {
		infra := s.Infra(s.Settings.Loaded())
		slices.Reverse(infra)
		for _, svc := range infra {
			fmt.Fprintf(s.Out, "== down: %s ==\n", svc)
			if err := s.Docker.Run(s.Repo.Path(svc), "compose", "down"); err != nil {
				return fmt.Errorf("%s: %w", svc, err)
			}
		}
	}
	if keepProxy {
		fmt.Fprintln(s.Out, "\nThe apps are stopped. Caddy (and so the dashboard) is still running — start them again")
		fmt.Fprintln(s.Out, "with Start all in the dashboard, or `hsctl up`. Stopped apps stay stopped after a reboot.")
	} else {
		fmt.Fprintln(s.Out, "\nEverything is stopped, Caddy included, so the dashboard is unreachable until `hsctl up`.")
		fmt.Fprintln(s.Out, "Stopped containers stay stopped after a reboot too.")
	}
	return nil
}

// runningHere lists the containers of an app that run on this box.
func (s *Service) runningHere(app string) []string {
	var up []string
	for _, c := range layout.AppContainers(app) {
		// (Combined: a container that isn't there is the usual answer, and no error to show.)
		if out, err := s.Docker.Combined(s.Repo.Root, "inspect", "-f", "{{.State.Status}}", c); err == nil && strings.TrimSpace(out) == "running" {
			up = append(up, c)
		}
	}
	return up
}

// sayAway names the apps that run on another server, so their absence here isn't a surprise.
func (s *Service) sayAway(away map[string]string) {
	for _, app := range layout.Apps() {
		if place := away[app]; place != "" {
			fmt.Fprintf(s.Out, "(%s runs on %s, not here — `hsctl apps where`)\n", app, place)
		}
	}
}

// Infra lists the NetBird projects set up on this box, in start order: the control plane when it
// runs here, and this box's own VPN client once it has its settings.
func (s *Service) Infra(c config.Settings) []string {
	var out []string
	if c.ControlPlane == config.OnHomeserver && fsutil.Exists(s.Repo.Path(layout.ControlPlane, ".env")) {
		out = append(out, layout.ControlPlane)
	}
	if c.ControlPlane != "" && fsutil.Exists(s.Repo.Path(layout.NetBirdClient, ".env")) {
		out = append(out, layout.NetBirdClient)
	}
	return out
}

// Restart stops the apps and starts the stack again. Caddy keeps running throughout (up leaves a
// running container alone), so the dashboard stays reachable.
func (s *Service) Restart() error {
	if err := s.Down(false, true); err != nil {
		return err
	}
	fmt.Fprintln(s.Out)
	return s.Up()
}

// StartProxy starts Caddy on its own — the first install's front door, and the way back in after
// a failed restore.
func (s *Service) StartProxy() error {
	if err := s.Docker.EnsureNetwork(layout.EdgeNetwork); err != nil {
		return err
	}
	return s.Docker.Run(s.Repo.Path(layout.Proxy), s.Docker.ComposeUpArgs()...)
}

// Container is one stack container's state, for the dashboard.
type Container struct {
	Name    string
	State   string
	Status  string
	Running bool
}

// Containers lists the stack's containers, stopped ones included.
func (s *Service) Containers() ([]Container, error) {
	args := []string{"ps", "-a", "--format", "{{.Names}}|{{.State}}|{{.Status}}"}
	for _, n := range layout.ContainerFilters {
		args = append(args, "--filter", "name="+n)
	}
	out, err := s.Docker.Output(s.Repo.Root, args...)
	if err != nil {
		return nil, err
	}
	var res []Container
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		p := strings.SplitN(line, "|", 3)
		if len(p) < 3 {
			continue
		}
		res = append(res, Container{p[0], p[1], p[2], p[1] == "running"})
	}
	return res, nil
}

// ContainerNames lists the stack's real container names (stopped ones included).
func (s *Service) ContainerNames() ([]string, error) {
	cs, err := s.Containers()
	if err != nil {
		return nil, fmt.Errorf("listing containers (is docker up?): %w", err)
	}
	var names []string
	for _, c := range cs {
		names = append(names, c.Name)
	}
	return names, nil
}

// Status prints each stack container and its state.
func (s *Service) Status() error {
	if err := s.Docker.Require(); err != nil {
		return err
	}
	// -a: a container that failed to start (Exited, Created) is exactly what status must show.
	args := []string{"ps", "-a", "--format", "table {{.Names}}\t{{.Status}}"}
	for _, n := range layout.ContainerFilters {
		args = append(args, "--filter", "name="+n)
	}
	out, err := s.Docker.Output(s.Repo.Root, args...)
	if err != nil {
		return err
	}
	if len(strings.Split(strings.TrimSpace(out), "\n")) <= 1 { // just the header
		fmt.Fprintln(s.Out, "no stack containers yet — start the stack with: hsctl up")
		s.sayAway(s.Away())
		return nil
	}
	fmt.Fprintln(s.Out, out)
	s.sayAway(s.Away())
	return nil
}

// CA returns Caddy's root certificate (PEM), read from the running Caddy container.
func (s *Service) CA() ([]byte, error) {
	out, err := s.Docker.Output(s.Repo.Root, "exec", layout.Proxy, "cat", layout.CaddyCA)
	if err != nil {
		return nil, fmt.Errorf("reading CA from caddy (is it up?): %w", err)
	}
	return []byte(out + "\n"), nil
}

// GetCA writes caddy-root-ca.crt for installing on devices.
func (s *Service) GetCA() error {
	if err := s.Docker.Require(); err != nil {
		return err
	}
	ca, err := s.CA()
	if err != nil {
		return err
	}
	dst := s.Repo.Path(paths.CACert)
	if err := fsutil.WritePublic(dst, string(ca)); err != nil {
		return err
	}
	fmt.Fprintln(s.Out, "wrote", dst)
	fmt.Fprintln(s.Out, "install it as a trusted CA on each device (see ONBOARDING.md)")
	return nil
}
