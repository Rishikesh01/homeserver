//go:build integration

package backup_test

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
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
	"github.com/Rishikesh01/homeserver/hsctl/internal/prompt"
	"github.com/Rishikesh01/homeserver/hsctl/internal/provision"
	"github.com/Rishikesh01/homeserver/hsctl/internal/restic"
	"github.com/Rishikesh01/homeserver/hsctl/internal/stack"
)

// fixture is the real stack — its own compose files and images, the Nextcloud app swapped for a
// stand-in (see itest.LightNextcloud) — running in a fresh checkout, with a backup service on it.
type fixture struct {
	t        *testing.T
	repo     paths.Repo
	svc      *backup.Service
	out      *bytes.Buffer
	dk       *docker.Client
	timerOn  bool
	ncUser   string
	ncDB     string
	vwVolume string
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	itest.NeedRoot(t)
	itest.NeedDocker(t)
	itest.NeedRestic(t)
	repo := itest.Checkout(t)
	itest.LightNextcloud(t, repo)
	f := &fixture{t: t, repo: repo, out: &bytes.Buffer{}, ncUser: "nextcloud", ncDB: "nextcloud"}
	f.dk = docker.New(repo.Root)
	f.dk.Stdout, f.dk.Stderr = f.out, f.out
	store := config.NewStore(repo, config.LocalHost{})
	c := store.Loaded()
	c.DisabledApps = []string{"pihole", "stirling", "it-tools", "imagetools"}
	if err := store.Save(c); err != nil {
		t.Fatal(err)
	}
	prov := provision.New(repo, f.dk)
	prov.Out, prov.Err = f.out, f.out
	if _, err := prov.Generate(c, false); err != nil {
		t.Fatal(err)
	}
	st := stack.New(repo, f.dk, store, prov)
	st.Out, st.Err = f.out, f.out
	rs := restic.New(repo.Path(paths.ResticPassword), backup.CredentialsEnv(repo))
	rs.Stdout, rs.Stderr = f.out, f.out
	f.svc = backup.New(repo, f.dk, rs, st, &prompt.Terminal{Out: f.out, Interactive: func() bool { return false }})
	f.svc.Out, f.svc.Err = f.out, f.out
	f.svc.EnableTimer = func() { f.timerOn = true }
	if err := st.Up(); err != nil {
		t.Fatalf("up: %v\n%s", err, f.out.String())
	}
	f.waitReady()
	return f
}

// waitReady waits for Vaultwarden's database and a Postgres that answers queries.
func (f *fixture) waitReady() {
	f.t.Helper()
	ok := docker.Wait(2*time.Minute, func() bool {
		return f.dk.ContainerState(layout.Vaultwarden) == "running" && fileExists(f.volume(layout.VaultwardenVolume, "db.sqlite3")) &&
			f.dk.Quiet("", "exec", layout.NextcloudDB, "psql", "-U", f.ncUser, "-d", f.ncDB, "-tAc", "select 1") == nil
	})
	if !ok {
		f.t.Fatalf("the stack didn't come up:\n%s", f.out.String())
	}
}

// volume is a path inside a Docker volume.
func (f *fixture) volume(name string, elem ...string) string {
	mp, err := f.dk.VolumeMountpoint(name)
	if err != nil {
		f.t.Fatal(err)
	}
	return filepath.Join(append([]string{mp}, elem...)...)
}

// sqlite runs SQL on Vaultwarden's live database, the way another writer would.
func (f *fixture) sqlite(sql string) string {
	f.t.Helper()
	out, err := exec.Command("sqlite3", f.volume(layout.VaultwardenVolume, "db.sqlite3"), sql).CombinedOutput()
	if err != nil {
		f.t.Fatalf("sqlite3 %q: %v\n%s", sql, err, out)
	}
	return strings.TrimSpace(string(out))
}

// psql runs SQL on Nextcloud's database.
func (f *fixture) psql(sql string) string {
	f.t.Helper()
	out, err := f.dk.Combined("", "exec", layout.NextcloudDB, "psql", "-U", f.ncUser, "-d", f.ncDB, "-tAc", sql)
	if err != nil {
		f.t.Fatalf("psql %q: %v\n%s", sql, err, out)
	}
	return strings.TrimSpace(out)
}

func fileExists(p string) bool { _, err := os.Stat(p); return err == nil }

// ncConfig is Nextcloud's settings file as Nextcloud writes it, with the login it made for itself.
const ncConfig = "<?php\n$CONFIG = array (\n  'instanceid' => 'itest',\n  'dbtype' => 'pgsql',\n  'dbname' => 'nextcloud',\n" +
	"  'dbuser' => 'oc_admin',\n  'dbpassword' => 'it\\'s secret',\n  'installed' => true,\n);\n"

// markers reads every piece of data the test puts in the stack.
func (f *fixture) markers() string {
	return strings.Join([]string{
		"vw-db=" + f.sqlite("SELECT group_concat(v) FROM itest"),
		"vw-file=" + itest.ReadFile(f.volume(layout.VaultwardenVolume, "attachments", "itest.txt")),
		"nc-db=" + f.psql("SELECT string_agg(v, ',') FROM itest"),
		"nc-file=" + itest.ReadFile(f.volume("nextcloud_nc-data", "itest.txt")),
		fmt.Sprintf("nc-extra=%v", fileExists(f.volume("nextcloud_nc-data", "extra.txt"))),
	}, " ")
}

// TestBackupAndRestore backs a real, running stack up, changes all of its data, and restores it into
// the volumes: every database and file comes back as it was — Vaultwarden's SQLite (written live, in
// WAL mode), Nextcloud's Postgres (rebuilt from its dump), plain volume files — and what was added
// since is gone. Along the way: the repository check and prune, the off-site replica, an extraction
// that leaves the stack alone, the self-test and a password change. The steps run in order.
func TestBackupAndRestore(t *testing.T) {
	f := newFixture(t)
	s := f.svc
	dest := filepath.Join(t.TempDir(), "restic")
	replica := filepath.Join(t.TempDir(), "replica")
	extract := filepath.Join(t.TempDir(), "extract")
	oneApp := filepath.Join(t.TempDir(), "one-app")
	const before = "vw-db=before vw-file=before nc-db=before nc-file=before nc-extra=false"
	steps := []struct {
		name    string
		run     func() error
		wantOut []string
		check   func() error
	}{
		{"seed the data", func() error {
			f.sqlite("CREATE TABLE itest(v TEXT); INSERT INTO itest VALUES('before');")
			itest.WriteFile(t, f.volume(layout.VaultwardenVolume), "attachments/itest.txt", "before")
			// As Nextcloud installs itself: a database login of its own, which owns its tables and
			// whose password only its settings hold.
			f.psql(`CREATE ROLE oc_admin LOGIN CREATEDB PASSWORD 'it''s secret'`)
			f.psql("CREATE TABLE itest(v text); INSERT INTO itest VALUES ('before'); ALTER TABLE itest OWNER TO oc_admin")
			itest.WriteFile(t, f.volume(backup.NextcloudHTMLVolume), "config/config.php", ncConfig)
			itest.WriteFile(t, f.volume("nextcloud_nc-data"), "itest.txt", "before")
			// The VPN's control plane on this box: a container of its name on its volume.
			t.Cleanup(func() {
				_ = exec.Command("docker", "rm", "-f", layout.NetBirdServer).Run()
				_ = exec.Command("docker", "volume", "rm", layout.NetBirdVolume).Run()
			})
			if out, err := exec.Command("docker", "run", "-d", "--name", layout.NetBirdServer, "-v", layout.NetBirdVolume+":/var/lib/netbird",
				itest.Busybox, "sleep", "86400").CombinedOutput(); err != nil {
				return fmt.Errorf("starting a stand-in for the control plane: %v\n%s", err, out)
			}
			itest.WriteFile(t, f.volume(layout.NetBirdVolume), "store.db", "devices before")
			itest.WriteFile(t, f.volume(layout.NetBirdVolume), "geo.mmdb", "reference data")
			return nil
		}, nil, func() error {
			if got := f.markers(); got != before {
				return fmt.Errorf("markers: %s", got)
			}
			return nil
		}},
		{"choose a destination", func() error { return s.Configure(backup.Options{Repo: &dest}) },
			[]string{"saved backup.conf (repo=" + dest + ")"}, nil},
		{"create the repository", s.Init, []string{"generated the backup password", "created restic repository"}, func() error {
			if !f.timerOn {
				return fmt.Errorf("the nightly timer wasn't switched on")
			}
			if itest.Owner(t, f.repo.Path(paths.ResticPassword)) != "1000:1000" {
				return fmt.Errorf("the password file isn't the admin's")
			}
			return nil
		}},
		{"the stack's volumes are found", nil, nil, func() error {
			vols, err := s.Volumes()
			if err != nil {
				return err
			}
			for _, v := range []string{"caddy_caddy-data", "nextcloud_db-data-v18", "nextcloud_nc-data", "vaultwarden_vw-data"} {
				if !slices.Contains(vols, v) {
					return fmt.Errorf("%s missing from %v", v, vols)
				}
			}
			if slices.Contains(vols, "nextcloud_redis-data") {
				return fmt.Errorf("the Redis cache is backed up: %v", vols)
			}
			return nil
		}},
		{"back up", s.Run, []string{"staged the SQLite fileset", "netbird: copied its 1 database file(s)", "volumes to back up"}, func() error {
			if f.dk.ContainerState(layout.Vaultwarden) != "running" {
				return fmt.Errorf("Vaultwarden was left stopped")
			}
			// The control plane's databases are copied while it's stopped, and it runs again.
			if f.dk.ContainerState(layout.NetBirdServer) != "running" {
				return fmt.Errorf("the control plane was left stopped")
			}
			if got := itest.ReadFile(f.repo.Path(paths.Staging, backup.NetBirdStaging, "store.db")); got != "devices before" {
				return fmt.Errorf("the control plane's staged database: %q", got)
			}
			if !backup.DumpComplete(f.repo.Path(paths.Staging, backup.NextcloudDumpFile)) {
				return fmt.Errorf("no complete Nextcloud dump in staging")
			}
			if fr := s.Freshness(); !fr.Known || fr.Stale || fr.Failed {
				return fmt.Errorf("freshness %+v", fr)
			}
			if snaps, err := s.Snapshots(); err != nil || !strings.Contains(snaps, "homeserver") {
				return fmt.Errorf("snapshots: %v\n%s", err, snaps)
			}
			if stats, err := s.Stats(); err != nil || !strings.Contains(stats, "on disk, ") || strings.Contains(stats, "\n") {
				return fmt.Errorf("stats: %v\n%s", err, stats)
			}
			return nil
		}},
		{"change everything", func() error {
			f.sqlite("UPDATE itest SET v='after'")
			if err := os.Remove(f.volume(layout.VaultwardenVolume, "attachments", "itest.txt")); err != nil {
				return err
			}
			f.psql("UPDATE itest SET v='after'")
			itest.WriteFile(t, f.volume("nextcloud_nc-data"), "itest.txt", "after")
			itest.WriteFile(t, f.volume("nextcloud_nc-data"), "extra.txt", "added since")
			itest.WriteFile(t, f.volume(layout.NetBirdVolume), "store.db", "devices after")
			itest.WriteFile(t, f.volume(layout.NetBirdVolume), "store.db-wal", "written since")
			return nil
		}, nil, func() error {
			if got := f.markers(); got != "vw-db=after vw-file= nc-db=after nc-file=after nc-extra=true" {
				return fmt.Errorf("markers: %s", got)
			}
			return nil
		}},
		{"a restore nobody confirmed changes nothing", func() error {
			return s.Restore(backup.RestoreOptions{IntoVolumes: true})
		}, []string{"aborted — the snapshot is still extracted"}, func() error {
			if got := f.markers(); !strings.HasPrefix(got, "vw-db=after") {
				return fmt.Errorf("markers: %s", got)
			}
			return nil
		}},
		{"restore into the volumes", func() error { return s.Restore(backup.RestoreOptions{IntoVolumes: true, Yes: true}) },
			[]string{"restored vaultwarden SQLite fileset", "rebuilt the nextcloud database from its consistent dump",
				"removed the extracted copy", backup.FingerprintNote}, func() error {
				f.waitReady()
				if got := f.markers(); got != before {
					return fmt.Errorf("markers after the restore: %s", got)
				}
				// Nextcloud's settings came back, with a new data fingerprint for its sync clients.
				config := itest.ReadFile(f.volume(backup.NextcloudHTMLVolume, "config", "config.php"))
				if !strings.HasPrefix(config, strings.TrimSuffix(ncConfig, ");\n")) || !regexp.MustCompile(`'data-fingerprint' => '[0-9a-f]{32}',\n\);\n$`).MatchString(config) {
					return fmt.Errorf("config.php after the restore:\n%s", config)
				}
				if fileExists(f.repo.Path(paths.RestoreDir)) {
					return fmt.Errorf("the plaintext extraction was left behind")
				}
				// The control plane's volume has the database as it was copied at rest, and
				// nothing of a newer one beside it.
				if got := itest.ReadFile(f.volume(layout.NetBirdVolume, "store.db")); got != "devices before" {
					return fmt.Errorf("the control plane's database after the restore: %q", got)
				}
				if fileExists(f.volume(layout.NetBirdVolume, "store.db-wal")) || itest.ReadFile(f.volume(layout.NetBirdVolume, "geo.mmdb")) != "reference data" {
					return fmt.Errorf("the control plane's volume wasn't put back as it was")
				}
				return nil
			}},
		{"check the repository", func() error { return s.Check("100%") }, []string{"the backup repository is intact"}, nil},
		{"prune", s.Forget, nil, nil},
		{"replicate off-site", func() error {
			if err := s.Configure(backup.Options{Replica: &replica}); err != nil {
				return err
			}
			return s.Replicate()
		}, []string{"replica repo not initialized yet — creating it", "copying snapshots to the replica"}, func() error {
			if s.ReplicaAge() == "" {
				return fmt.Errorf("no replica stamp")
			}
			return nil
		}},
		{"the next backup goes off-site too", s.Run, []string{"== off-site replica =="}, nil},
		{"the snapshots, oldest first", nil, nil, func() error {
			snaps, err := s.SnapshotList()
			if err != nil || len(snaps) != 2 || !snaps[0].Time.Before(snaps[1].Time) || len(snaps[1].ID) != 64 {
				return fmt.Errorf("snapshots: %+v %v", snaps, err)
			}
			if sn, err := backup.FindSnapshot(snaps, snaps[0].Short); err != nil || sn.ID != snaps[0].ID {
				return fmt.Errorf("by its short id: %+v %v", sn, err)
			}
			return nil
		}},
		{"one app's share of a snapshot", func() error {
			f.sqlite("UPDATE itest SET v='later'")
			itest.WriteFile(t, f.volume("nextcloud_nc-data"), "itest.txt", "later")
			return s.ExtractApp("vaultwarden", "latest", oneApp)
		}, nil, func() error {
			for path, want := range map[string]bool{
				filepath.Join(oneApp, "var/lib/docker/volumes", layout.VaultwardenVolume, "_data/attachments/itest.txt"): true,
				filepath.Join(oneApp, f.repo.Path(paths.Staging, "vaultwarden", "db.sqlite3")):                           true,
				filepath.Join(oneApp, f.repo.Path("vaultwarden", ".env")):                                                true,
				filepath.Join(oneApp, "var/lib/docker/volumes/nextcloud_nc-data"):                                        false,
				filepath.Join(oneApp, "var/lib/docker/volumes/caddy_caddy-data"):                                         false,
				filepath.Join(oneApp, f.repo.Path(paths.Staging, backup.NextcloudDumpFile)):                              false,
				filepath.Join(oneApp, f.repo.Path("nextcloud", ".env")):                                                  false,
				filepath.Join(oneApp, f.repo.Path(paths.SetupConf)):                                                      false,
			} {
				if fileExists(path) != want {
					return fmt.Errorf("%s extracted: %v, want %v", path, !want, want)
				}
			}
			if _, err := backup.PlanApp("vaultwarden", oneApp, []string{layout.VaultwardenVolume, "vaultwarden_nosuch"}); err == nil ||
				!strings.Contains(err.Error(), "doesn't hold vaultwarden's volume vaultwarden_nosuch") {
				return fmt.Errorf("a snapshot without one of the app's volumes was accepted: %v", err)
			}
			return nil
		}},
		{"that app put back on its own", func() error {
			plan, err := backup.PlanApp("vaultwarden", oneApp, []string{layout.VaultwardenVolume})
			if err != nil {
				return err
			}
			if size, err := plan.Size(); err != nil || size <= 0 {
				return fmt.Errorf("size %d %v", size, err)
			}
			if out, err := f.dk.Combined(f.repo.Path("vaultwarden"), "compose", "down"); err != nil {
				return fmt.Errorf("%v: %s", err, out)
			}
			if _, err := s.Put(plan, s.Here()); err != nil {
				return err
			}
			out, err := f.dk.Combined(f.repo.Path("vaultwarden"), "compose", "up", "-d")
			if err != nil {
				return fmt.Errorf("%v: %s", err, out)
			}
			return nil
		}, []string{"restored vaultwarden_vw-data", "restored vaultwarden SQLite fileset"}, func() error {
			f.waitReady()
			// Vaultwarden is back as the snapshot has it; Nextcloud, which wasn't asked for, is as it was left.
			if got := f.markers(); got != "vw-db=before vw-file=before nc-db=before nc-file=later nc-extra=false" {
				return fmt.Errorf("markers: %s", got)
			}
			return nil
		}},
		{"nextcloud's share has its dump", func() error { return s.ExtractApp("nextcloud", "latest", oneApp) }, nil, func() error {
			plan, err := backup.PlanApp("nextcloud", oneApp, []string{"nextcloud_db-data-v18", "nextcloud_nc-data", "nextcloud_nc-html"})
			if err != nil || plan.NCDump == "" || plan.VWStaging != "" || slices.Contains(plan.Volumes, layout.VaultwardenVolume) {
				return fmt.Errorf("plan %+v: %v", plan, err)
			}
			return nil
		}},
		{"a database copy too torn to start on: the dump goes into a new database", func() error {
			// The copy of Postgres's files taken while it ran can be torn so badly it won't start.
			plan, err := backup.PlanApp("nextcloud", oneApp, []string{"nextcloud_db-data-v18", "nextcloud_nc-data", "nextcloud_nc-html"})
			if err != nil {
				return err
			}
			control, _ := filepath.Glob(filepath.Join(plan.VolsRoot, plan.NCVolume, "_data", "*", "docker", "global", "pg_control"))
			if len(control) != 1 {
				return fmt.Errorf("no pg_control in the snapshot's database files: %v", control)
			}
			if err := os.Remove(control[0]); err != nil {
				return err
			}
			f.psql("UPDATE itest SET v='changed since'")
			if out, err := f.dk.Combined(f.repo.Path("nextcloud"), "compose", "down"); err != nil {
				return fmt.Errorf("%v: %s", err, out)
			}
			s.NextcloudDBWait = 45 * time.Second // the torn copy never takes queries
			defer func() { s.NextcloudDBWait = 2 * time.Minute }()
			if _, err := s.Put(plan, s.Here()); err != nil {
				return err
			}
			if out, err := f.dk.Combined(f.repo.Path("nextcloud"), "compose", "up", "-d"); err != nil {
				return fmt.Errorf("%v: %s", err, out)
			}
			return os.RemoveAll(oneApp)
		}, []string{"couldn't rebuild it on the snapshot's database files", "rebuilt the nextcloud database from its consistent dump, in a new database"},
			func() error {
				f.waitReady()
				if got := f.psql("SELECT string_agg(v, ',') FROM itest"); got != "before" {
					return fmt.Errorf("nextcloud's database holds %q", got)
				}
				// Nextcloud's own login is there again, with the password its settings hold, and owns its tables.
				if got := f.psql("SELECT tableowner FROM pg_tables WHERE tablename = 'itest'"); got != "oc_admin" {
					return fmt.Errorf("the table belongs to %q", got)
				}
				out, err := f.dk.Combined("", "exec", "-e", "PGPASSWORD=it's secret", layout.NextcloudDB, "psql", "-h", "127.0.0.1",
					"-U", "oc_admin", "-d", f.ncDB, "-tAc", "SELECT count(*) FROM itest")
				if err != nil || strings.TrimSpace(out) != "1" {
					return fmt.Errorf("nextcloud's login can't read its table: %v %s", err, out)
				}
				return nil
			}},
		{"extract without touching the stack", func() error {
			return s.Restore(backup.RestoreOptions{Target: extract})
		}, []string{"delete it when you're done"}, func() error {
			if !fileExists(filepath.Join(extract, "var/lib/docker/volumes/nextcloud_nc-data/_data/itest.txt")) {
				return fmt.Errorf("nothing extracted to %s", extract)
			}
			return nil
		}},
		{"a chosen target that isn't empty is refused for a put-back", func() error {
			err := s.Restore(backup.RestoreOptions{Target: extract, IntoVolumes: true, Yes: true})
			if err == nil || !strings.Contains(err.Error(), "isn't empty") {
				return fmt.Errorf("Restore = %v", err)
			}
			return nil
		}, nil, nil},
		{"self-test", func() error { return s.Verify("", false) }, []string{"0 failed, 0 skipped", "Backups verified end-to-end"}, nil},
		{"change the password", func() error {
			return s.SetPassword(s.Settings(), "a-brand-new-password-1", f.out)
		}, []string{"Changed the backup password"}, func() error {
			return s.List()
		}},
	}
	for _, st := range steps {
		f.out.Reset()
		if st.run != nil {
			if err := st.run(); err != nil {
				t.Fatalf("%s: %v\n%s", st.name, err, f.out.String())
			}
		}
		for _, w := range st.wantOut {
			if !strings.Contains(f.out.String(), w) {
				t.Fatalf("%s: output lacks %q:\n%s", st.name, w, f.out.String())
			}
		}
		if st.check != nil {
			if err := st.check(); err != nil {
				t.Fatalf("%s: %v\n%s", st.name, err, f.out.String())
			}
		}
	}
}
