// Package backup is the backup service: encrypted restic snapshots of the stack (a consistent
// Postgres dump, a consistent Vaultwarden SQLite fileset, every data volume and the config), the
// restore that puts one back, an off-site replica, and the self-test that proves it all works.
//
// Backups use restic: encrypted, deduplicated, snapshotted, many backends (local path, USB, SFTP to
// another host, S3-compatible storage). Volume files live under /var/lib/docker/volumes, so a
// backup needs root (run via sudo, the dashboard, or the root-owned systemd timer).
package backup

import (
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"time"

	"github.com/Rishikesh01/homeserver/hsctl/internal/envfile"
	"github.com/Rishikesh01/homeserver/hsctl/internal/fsutil"
	"github.com/Rishikesh01/homeserver/hsctl/internal/paths"
)

// Docker is what backups need from Docker.
type Docker interface {
	Command(dir string, args ...string) *exec.Cmd
	Run(dir string, args ...string) error
	Output(dir string, args ...string) (string, error)
	Combined(dir string, args ...string) (string, error)
	ContainerState(name string) string
	ContainerImage(name string) string
	VolumeMountpoint(name string) (string, error)
	Volumes() ([]string, error)
	FirstLocalImage() string
	EnsureNetwork(name string) error
	Require() error
}

// Restic runs restic against a repository.
type Restic interface {
	Env(repository string) []string
	Run(repository string, args ...string) error
	Output(repository string, args ...string) (string, error)
	Installed() bool
	Require() error
	Version() (string, error)
}

// Stack is stopped and started around a restore; its services own the volumes.
type Stack interface {
	Down(volumes, keepProxy bool) error
	Up() error
	StartProxy() error
}

// Asker confirms a destructive restore with the person at the terminal.
type Asker interface {
	CanAsk() bool
	YesNo(prompt string, def bool) bool
}

// Service backs up and restores one repo's stack.
type Service struct {
	Repo   paths.Repo
	Docker Docker
	Restic Restic
	Stack  Stack
	Ask    Asker
	HTTP   *http.Client // for the failure notification
	// TimerState reports the nightly timer's state; EnableTimer switches it on once there's a
	// repository to back up to.
	TimerState  func() Timer
	EnableTimer func()
	// Away lists the apps that run on another server (app -> that server's name), which a backup
	// neither dumps nor stops here.
	Away func() map[string]string
	// Fetch brings the current data of an app that runs on another server into this box's own
	// volumes for it, and its database dump (if it has one) into staging, so that the snapshot
	// holds the app as it is today in the layout it has when it runs here
	// (relocate.Service.Pull). nil: nothing is fetched, and such an app is backed up as the copy
	// it left on this box.
	Fetch func(app, staging string) error
	// FetchControlPlane copies the data of a control plane that runs on a VPS into dir, and
	// returns where that is ("" when there is nothing to fetch: it runs on this box, or there is
	// none of the operator's own). An error that says the copy came whole all the same
	// (CopiedAnyway) is a problem to report, not a failed fetch. nil: nothing is fetched.
	FetchControlPlane func(dir string) (where string, err error)
	// NextcloudDBWait is how long a restore waits for Nextcloud's Postgres to take queries.
	NextcloudDBWait time.Duration

	Out, Err io.Writer
}

// New returns the backup service for repo.
func New(repo paths.Repo, dk Docker, rs Restic, st Stack, ask Asker) *Service {
	return &Service{Repo: repo, Docker: dk, Restic: rs, Stack: st, Ask: ask,
		HTTP: &http.Client{Timeout: 15 * time.Second}, TimerState: func() Timer { return Timer{} }, EnableTimer: func() {},
		Away: func() map[string]string { return nil }, NextcloudDBWait: 2 * time.Minute,
		Out: os.Stdout, Err: os.Stderr}
}

// CredentialsEnv reads the cloud credentials in .backup-env as KEY=VALUE pairs for restic (for an
// S3 repo or replica). Local and SFTP destinations don't need any.
func CredentialsEnv(repo paths.Repo) func() []string {
	return func() []string {
		var env []string
		if kv, err := envfile.Read(repo.Path(paths.BackupEnv)); err == nil {
			for k, v := range kv {
				env = append(env, k+"="+v)
			}
		}
		return env
	}
}

// preflight is what every repository operation checks first: restic is installed, the backup
// settings are readable, and the backup disk (if guarded) is mounted.
func (s *Service) preflight() (Settings, error) {
	if err := s.Restic.Require(); err != nil {
		return Settings{}, err
	}
	if err := fsutil.RequireReadable(s.Repo.Root, ConfigFiles...); err != nil {
		return Settings{}, err
	}
	cfg := s.Settings()
	if err := s.RequireMount(cfg); err != nil {
		return cfg, err
	}
	return cfg, nil
}

// RequireRoot refuses an operation that only works as root. Without this, a non-root
// `backup run` didn't fail cleanly: restic saved a snapshot missing every file it couldn't read,
// and that partial snapshot became "latest" — the default for a restore.
func RequireRoot(what, why string) error {
	if os.Geteuid() == 0 {
		return nil
	}
	return fmt.Errorf("%s needs root (%s) — run it with sudo:\n  sudo hsctl %s", what, why, what)
}
