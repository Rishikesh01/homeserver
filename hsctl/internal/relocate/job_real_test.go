//go:build integration

package relocate_test

import (
	"bytes"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Rishikesh01/homeserver/hsctl/internal/backup"
	"github.com/Rishikesh01/homeserver/hsctl/internal/config"
	"github.com/Rishikesh01/homeserver/hsctl/internal/docker"
	"github.com/Rishikesh01/homeserver/hsctl/internal/itest"
	"github.com/Rishikesh01/homeserver/hsctl/internal/layout"
	"github.com/Rishikesh01/homeserver/hsctl/internal/paths"
	"github.com/Rishikesh01/homeserver/hsctl/internal/relocate"
	"github.com/Rishikesh01/homeserver/hsctl/internal/remote"
	"github.com/Rishikesh01/homeserver/hsctl/internal/restic"
)

// restServer is the repository server of TestServerBackupForReal: restic's own.
const restServer = "restic/rest-server:0.15.0"

// serverHere is a server whose home folder is a folder of the test's and whose Docker is the real
// one on this machine.
type serverHere struct {
	dockerHere
	root string
}

func (serverHere) Name() string { return "nas" }

func (m serverHere) Write(dir string, files map[string]string) error {
	for name, body := range files {
		path := filepath.Join(m.root, relocate.Base, dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			return err
		}
		if err := os.WriteFile(path, []byte(body), 0600); err != nil {
			return err
		}
	}
	return nil
}

func (m serverHere) Run(script string, stdin io.Reader, stdout, stderr io.Writer) error {
	c := exec.Command("sh", "-c", script)
	c.Dir, c.Stdin, c.Stdout, c.Stderr = m.root, stdin, stdout, stderr
	return c.Run()
}

func (m serverHere) Docker(dir string, stdin io.Reader, stdout, stderr io.Writer, args ...string) error {
	c := exec.Command("docker", args...)
	if dir != "" {
		c.Dir = filepath.Join(m.root, relocate.Base, dir)
	}
	c.Stdin, c.Stdout, c.Stderr = stdin, stdout, stderr
	return c.Run()
}

// TestServerBackupForReal: the backup job hsctl puts on a server, run by the real Docker with the
// real restic against a real repository server. The server opens the repository with the key it
// was given; its snapshot is one hsctl restores the apps from like any of this box's own —
// Vaultwarden's database copied while it was stopped for a moment, Nextcloud's as a dump, a cache
// left out; and once its key is taken away it can't open the repository any more.
func TestServerBackupForReal(t *testing.T) {
	itest.NeedDocker(t)
	itest.NeedRestic(t)
	itest.NeedRoot(t)
	for _, image := range []string{restServer, itest.Busybox} {
		itest.Pull(t, image)
	}
	// The names are the apps' own: the job looks for them.
	containers := []string{itest.Name("rest"), layout.Vaultwarden, layout.NextcloudDB, relocate.JobContainer}
	volumes := []string{layout.VaultwardenVolume, "nextcloud_nc-data", "nextcloud_db-data-v18", "nextcloud_redis-data", "stirling_stirling-config",
		"homeserver-backup-staging", "homeserver-backup-cache"}
	clean := func() {
		_ = exec.Command("docker", append([]string{"rm", "-f"}, containers...)...).Run()
		_ = exec.Command("docker", append([]string{"volume", "rm", "-f"}, volumes...)...).Run()
	}
	clean()
	t.Cleanup(clean)

	// The repository server, reached by its address on Docker's bridge from here and from the job.
	itest.Docker(t, "run", "-d", "--name", containers[0], "-e", "DISABLE_AUTHENTICATION=1", restServer)
	ip := strings.TrimSpace(itest.Docker(t, "inspect", "-f", "{{.NetworkSettings.IPAddress}}", containers[0]))
	for i := 0; ; i++ {
		if c, err := net.DialTimeout("tcp", ip+":8000", time.Second); err == nil {
			c.Close()
			break
		} else if i > 60 {
			t.Fatalf("the repository server doesn't answer: %v", err)
		}
		time.Sleep(500 * time.Millisecond)
	}
	repoURL := "rest:http://" + ip + ":8000/"
	backup.SharedSchemes = append(backup.SharedSchemes, "rest:")
	t.Cleanup(func() { backup.SharedSchemes = backup.SharedSchemes[:1] })

	// The apps as they'd run on the server: their volumes, and containers by their names.
	fill := func(vol, script string) {
		t.Helper()
		itest.Docker(t, "run", "--rm", "-v", vol+":/data", itest.Busybox, "sh", "-c", script)
	}
	fill(layout.VaultwardenVolume, "echo vault > /data/db.sqlite3; echo wal > /data/db.sqlite3-wal; mkdir /data/attachments; echo att > /data/attachments/a.txt")
	fill("nextcloud_nc-data", "mkdir -p /data/admin/files; echo note > /data/admin/files/note.txt")
	fill("nextcloud_db-data-v18", "mkdir -p /data/18/docker; echo 18 > /data/18/docker/PG_VERSION")
	fill("nextcloud_redis-data", "echo cache > /data/dump.rdb")
	fill("stirling_stirling-config", "echo settings > /data/settings.yml")
	itest.Docker(t, "run", "-d", "--name", layout.Vaultwarden, "--stop-signal", "SIGKILL", "-v", layout.VaultwardenVolume+":/data", itest.Busybox, "sleep", "3600")
	itest.Docker(t, "run", "-d", "--name", layout.NextcloudDB, "--stop-signal", "SIGKILL", itest.Busybox, "sh", "-c",
		`printf '#!/bin/sh\necho "CREATE TABLE real_dump();"\necho "`+backup.PgDumpFooter+`"\n' > /bin/pg_dump; chmod +x /bin/pg_dump; sleep 3600`)
	for i := 0; exec.Command("docker", "exec", layout.NextcloudDB, "pg_dump").Run() != nil; i++ {
		if i > 40 {
			t.Fatal("the stand-in for Nextcloud's database never got its pg_dump")
		}
		time.Sleep(250 * time.Millisecond)
	}

	// This box: a checkout, with the real restic and a repository of its own password.
	repo := itest.CheckoutFolders(t, "caddy", "vaultwarden", "nextcloud", "stirling")
	itest.WriteFile(t, repo.Root, paths.BackupConf, "RESTIC_REPO="+repoURL+"\n")
	var out bytes.Buffer
	dk := docker.New(repo.Root)
	rs := restic.New(repo.Path(paths.ResticPassword), nil)
	rs.Stdout, rs.Stderr = &out, &out
	bk := backup.New(repo, dk, rs, nil, nil)
	bk.Out, bk.Err = &out, &out
	if err := bk.Init(); err != nil {
		t.Fatalf("init: %v\n%s", err, out.String())
	}
	svc := relocate.New(repo, config.NewStore(repo, config.LocalHost{}), bk, remote.Local{Root: repo.Root, CLI: dk}, remote.Keys{Dir: t.TempDir()})
	svc.Out, svc.Err = &out, &out
	nas := serverHere{root: t.TempDir()}

	if err := svc.DeployJob("nas", nas); err != nil {
		t.Fatalf("putting the job on the server: %v\n%s", err, out.String())
	}
	if err := svc.BackUpNow("nas", nas); err != nil {
		t.Fatalf("the server's backup: %v\n%s", err, out.String())
	}
	if got := strings.TrimSpace(itest.Docker(t, "inspect", "-f", "{{.State.Status}}", layout.Vaultwarden)); got != "running" {
		t.Errorf("Vaultwarden is %s after the backup, want it running again", got)
	}

	snaps, err := bk.SnapshotList()
	if err != nil {
		t.Fatalf("listing the snapshots: %v\n%s", err, out.String())
	}
	snap, ok := backup.NewestOfApps(snaps)
	if !ok || snap.Host != "nas" {
		t.Fatalf("the server's snapshot: %+v of %+v\n%s", snap, snaps, out.String())
	}
	// hsctl reads it the way a move home does.
	target := filepath.Join(t.TempDir(), "extracted")
	if err := bk.ExtractApp(layout.Vaultwarden, snap.ID, target); err != nil {
		t.Fatalf("extracting Vaultwarden: %v\n%s", err, out.String())
	}
	plan, err := backup.PlanApp(layout.Vaultwarden, target, []string{layout.VaultwardenVolume})
	if err != nil {
		t.Fatalf("planning Vaultwarden: %v", err)
	}
	if plan.VWStaging == "" || strings.TrimSpace(itest.ReadFile(filepath.Join(plan.VWStaging, "db.sqlite3"))) != "vault" ||
		strings.TrimSpace(itest.ReadFile(filepath.Join(plan.VWStaging, "db.sqlite3-wal"))) != "wal" {
		t.Errorf("Vaultwarden's database isn't staged beside its volume: %+v", plan)
	}
	vol := filepath.Join(plan.VolsRoot, layout.VaultwardenVolume, "_data")
	if _, err := os.Stat(filepath.Join(vol, "db.sqlite3")); err == nil {
		t.Error("the live database file is in the volume's backup too")
	}
	if strings.TrimSpace(itest.ReadFile(filepath.Join(vol, "attachments", "a.txt"))) != "att" {
		t.Error("Vaultwarden's attachments aren't in the snapshot")
	}
	target = filepath.Join(t.TempDir(), "extracted")
	if err := bk.ExtractApp(layout.NextcloudFolder, snap.ID, target); err != nil {
		t.Fatalf("extracting Nextcloud: %v\n%s", err, out.String())
	}
	plan, err = backup.PlanApp(layout.NextcloudFolder, target, []string{"nextcloud_db-data-v18", "nextcloud_nc-data"})
	if err != nil {
		t.Fatalf("planning Nextcloud: %v", err)
	}
	if plan.NCDump == "" || !strings.Contains(itest.ReadFile(plan.NCDump), "real_dump") {
		t.Errorf("Nextcloud's database dump isn't in the snapshot: %+v", plan)
	}
	if slices.Contains(plan.Volumes, "nextcloud_redis-data") {
		t.Errorf("the cache was backed up: %v", plan.Volumes)
	}

	// The fence: without its key the server can't open the repository.
	check := func() error {
		return nas.Docker("", nil, io.Discard, io.Discard, "exec", relocate.JobContainer, "sh", "/job/backup.sh", "check")
	}
	if err := check(); err != nil {
		t.Fatalf("the server can't open the repository with its key: %v", err)
	}
	if err := bk.KeepKeys(); err != nil {
		t.Fatalf("taking the server's key away: %v", err)
	}
	if check() == nil {
		t.Error("the server still opens the repository after its key was taken away")
	}
	if _, err := bk.SnapshotList(); err != nil {
		t.Errorf("this server's own key went with it: %v", err)
	}

	if err := svc.RemoveJob("nas", nas); err != nil {
		t.Fatalf("removing the job: %v", err)
	}
	if _, err := os.Stat(filepath.Join(nas.root, relocate.Base, relocate.JobFolder)); err == nil ||
		itest.DockerOK("inspect", relocate.JobContainer) || itest.DockerOK("volume", "inspect", "homeserver-backup-staging") {
		t.Error("the job left its folder, its container or its volumes behind")
	}
}
