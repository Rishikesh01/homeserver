package main

import (
	"os"
	"time"

	"github.com/Rishikesh01/homeserver/hsctl/internal/access"
	"github.com/Rishikesh01/homeserver/hsctl/internal/backup"
	"github.com/Rishikesh01/homeserver/hsctl/internal/config"
	"github.com/Rishikesh01/homeserver/hsctl/internal/devices"
	"github.com/Rishikesh01/homeserver/hsctl/internal/docker"
	"github.com/Rishikesh01/homeserver/hsctl/internal/images"
	"github.com/Rishikesh01/homeserver/hsctl/internal/infra"
	"github.com/Rishikesh01/homeserver/hsctl/internal/install"
	"github.com/Rishikesh01/homeserver/hsctl/internal/oplock"
	"github.com/Rishikesh01/homeserver/hsctl/internal/paths"
	"github.com/Rishikesh01/homeserver/hsctl/internal/priv"
	"github.com/Rishikesh01/homeserver/hsctl/internal/prompt"
	"github.com/Rishikesh01/homeserver/hsctl/internal/provision"
	"github.com/Rishikesh01/homeserver/hsctl/internal/registry"
	"github.com/Rishikesh01/homeserver/hsctl/internal/relocate"
	"github.com/Rishikesh01/homeserver/hsctl/internal/remote"
	"github.com/Rishikesh01/homeserver/hsctl/internal/restic"
	"github.com/Rishikesh01/homeserver/hsctl/internal/secrets"
	"github.com/Rishikesh01/homeserver/hsctl/internal/setup"
	"github.com/Rishikesh01/homeserver/hsctl/internal/stack"
	"github.com/Rishikesh01/homeserver/hsctl/internal/sysinfo"
	"github.com/Rishikesh01/homeserver/hsctl/internal/updates"
	"github.com/Rishikesh01/homeserver/hsctl/internal/vpn"
	"github.com/spf13/cobra"
)

// app is hsctl's services, wired once for the homeserver folder it works on. The commands only
// parse their flags and call these.
type app struct {
	repo    paths.Repo // paths.Guess's folder; repo.Require says when it isn't a checkout
	docker  *docker.Client
	restic  *restic.Client
	term    *prompt.Terminal
	lock    *oplock.Locker
	store   *config.Store
	prov    *provision.Service
	stack   *stack.Service
	setup   *setup.Service
	backup  *backup.Service
	secrets *secrets.Service
	install *install.Service
	devices *devices.Service
	sysinfo *sysinfo.Service
	updates *updates.Checker
	images  *images.Checker
	vpn     *vpn.Service
	infra   *infra.Runner
	access  *access.Service
	move    *relocate.Service
}

func newApp(repo paths.Repo) *app {
	root := priv.Root{}
	reg := registry.New()
	a := &app{repo: repo, docker: docker.New(repo.Root), term: prompt.Stdio(), lock: oplock.New(repo.Root),
		store: config.NewStore(repo, config.LocalHost{}), devices: devices.New(root),
		restic: restic.New(repo.Path(paths.ResticPassword), backup.CredentialsEnv(repo))}
	a.prov = provision.New(repo, a.docker)
	a.stack = stack.New(repo, a.docker, a.store, a.prov)
	a.stack.DashboardActive = install.DashboardActive
	a.setup = setup.New(repo, a.store, a.prov, a.term, a.docker, root)
	a.setup.DashboardActive = install.DashboardActive
	a.secrets = secrets.New(repo, a.docker, root)
	a.secrets.DashboardActive = install.DashboardActive
	a.install = install.New(repo, a.docker, a.store, a.stack, a.term, a.secrets.UIPassword, a.prov.Configured)
	a.backup = backup.New(repo, a.docker, a.restic, a.stack, a.term)
	a.backup.TimerState = backup.SystemdTimer
	a.backup.EnableTimer = a.install.EnableBackupTimer
	a.sysinfo = sysinfo.New(a.devices, root, a.backupDisk)
	a.updates = updates.New(repo, a.docker, reg, a.stack.ContainerNames, a.term)
	a.images = images.New(repo, reg)
	a.vpn = vpn.New(repo, a.store, a.prov, a.docker)
	a.infra = infra.New(repo, a.docker)
	a.access = access.New(repo, a.store, a.infra, a.docker, a.vpn)
	a.access.Backup = a.backup
	a.move = relocate.New(repo, a.store, a.backup, remote.Local{Root: repo.Root, CLI: a.docker}, access.Keys(repo))
	a.move.VPS = func() (relocate.Server, bool) {
		ip, user, ok := a.access.VPS()
		return relocate.Server{Host: ip, User: user}, ok
	}
	// A VPS isn't deleted from under an app that was moved onto it.
	a.access.ServerBusy = a.move.Busy
	a.access.AppServersAt = a.move.MadeAt
	// An app's VPN name follows it: remote access gives the server its front door and its place on
	// the VPN, over the connection a move has to that server anyway.
	a.move.Publish = a.access
	a.access.Servers = func(place string) (access.AppServer, func(), error) { return a.move.Open(place) }
	// A backup fetches the data of an app that runs elsewhere, so the snapshots keep holding it.
	a.backup.Fetch = a.move.Pull
	// And the data of a control plane that runs on a VPS.
	a.backup.FetchControlPlane = a.access.FetchControlPlane
	a.secrets.SSHKey = func() (string, string, error) { return access.Keys(repo).Private() }
	a.access.Saved = func(snapshot string) (string, string, func(), error) {
		target := repo.Path(paths.Backups, "controlplane-restore")
		dir, fetched, err := a.backup.ExtractControlPlane(snapshot, target)
		return dir, fetched, func() { _ = os.RemoveAll(target) }, err
	}
	a.install.Elsewhere = a.move.Elsewhere
	a.install.CheckElsewhere = func() error { return relocate.Check(repo) }
	// The stack and the backup leave an app alone that runs on another server.
	away := func() map[string]string { return relocate.Away(repo) }
	a.stack.Away, a.backup.Away, a.vpn.Away, a.updates.Away = away, away, away, away
	a.secrets.Away = away
	// Nor do the updates start the copy of the control plane kept here after it moved to a VPS.
	a.updates.PlaneHere = func() bool { return a.store.Loaded().ControlPlane == config.OnHomeserver }
	return a
}

// backupDisk is the backup disk's mountpoint (the REQUIRE_MOUNT path) and whether it's mounted,
// for the admin page's disk cards.
func (a *app) backupDisk() (string, bool) {
	cfg := a.backup.Settings()
	if cfg.RequireMount == "" {
		return "", false
	}
	return cfg.RequireMount, a.backup.RequireMount(cfg) == nil
}

// inRepo wraps a command that works on the stack so it refuses to run outside the homeserver repo
// (instead of quietly treating the current directory as the repo and writing a stray setup.conf,
// or installing a service that points at your home directory).
func (a *app) inRepo(run func(*cobra.Command, []string) error) func(*cobra.Command, []string) error {
	return func(cmd *cobra.Command, args []string) error {
		if err := a.repo.Require(); err != nil {
			return err
		}
		if err := relocate.Check(a.repo); err != nil {
			return err
		}
		if err := access.Check(a.repo); err != nil {
			return err
		}
		// A move of the control plane killed while it recorded its new place is recorded to the
		// end before anything reads where it runs.
		// (Under the operation lock: while another hsctl holds it, the half-written record is that
		// operation's own — a move that is still running — and is left to it.)
		if a.access.SwitchPending() {
			if l, err := a.lock.Acquire("finishing the record of a control plane move", 0); err == nil {
				err = a.access.FinishSwitch()
				l.Release()
				if err != nil {
					return err
				}
			}
		}
		return run(cmd, args)
	}
}

// inCheckout is inRepo without the checks of the records of what was moved and set up outside this
// box: for the one command that has to answer for those itself (`backup run`, which records every
// refusal).
func (a *app) inCheckout(run func(*cobra.Command, []string) error) func(*cobra.Command, []string) error {
	return func(cmd *cobra.Command, args []string) error {
		if err := a.repo.Require(); err != nil {
			return err
		}
		return run(cmd, args)
	}
}

// locked wraps a command's RunE so it holds the operation lock while it runs. Commands outside the
// repo run unlocked — they fail on their own "not in the homeserver repo" check.
func (a *app) locked(what string, wait time.Duration, run func(*cobra.Command, []string) error) func(*cobra.Command, []string) error {
	return func(cmd *cobra.Command, args []string) error {
		if !paths.IsRepo(a.repo.Root) {
			return run(cmd, args)
		}
		l, err := a.lock.Acquire(what, wait)
		if err != nil {
			return err
		}
		defer l.Release()
		return run(cmd, args)
	}
}
