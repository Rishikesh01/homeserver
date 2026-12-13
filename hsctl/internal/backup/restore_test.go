//go:build integration

package backup_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/Rishikesh01/homeserver/hsctl/internal/backup"
	"github.com/Rishikesh01/homeserver/hsctl/internal/itest"
)

// TestPrepareTarget: the reused extraction folder is emptied before restic writes into it — restic
// only adds files, so leftovers would be copied into the live volumes — and a blank or system path
// is never wiped.
func TestPrepareTarget(t *testing.T) {
	cases := []struct {
		name    string
		target  func(t *testing.T) string
		wantErr bool
	}{
		{"leftovers wiped", func(t *testing.T) string {
			target := filepath.Join(t.TempDir(), "restore")
			itest.WriteFile(t, target, "var/lib/docker/volumes/old_vol/_data/stale.txt", "leftover")
			return target
		}, false},
		{"created", func(t *testing.T) string { return filepath.Join(t.TempDir(), "a", "restore") }, false},
		{"blank", func(*testing.T) string { return "" }, true},
		{"current folder", func(*testing.T) string { return "." }, true},
		{"root", func(*testing.T) string { return "/" }, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			target := tc.target(t)
			err := backup.PrepareTarget(target)
			if (err != nil) != tc.wantErr {
				t.Fatalf("PrepareTarget(%q) = %v", target, err)
			}
			if err != nil {
				return
			}
			entries, err := os.ReadDir(target)
			if err != nil || len(entries) != 0 {
				t.Errorf("target not an empty folder: %v %v", entries, err)
			}
		})
	}
}

// TestPlanRestore: an extracted snapshot is checked before the stack is touched, and its staged
// databases are found wherever the repo lived when the backup was taken.
func TestPlanRestore(t *testing.T) {
	type file struct{ path, body string }
	vol := func(name, f string) file { return file{"var/lib/docker/volumes/" + name + "/_data/" + f, "x"} }
	dump := "CREATE TABLE x();\n" + backup.PgDumpFooter + "\n"
	cases := []struct {
		name        string
		files       []file
		wantErr     string
		wantVols    []string
		wantStaging string // suffix, "" = none
		wantDump    bool
	}{
		{"empty snapshot", nil, "no volume data", nil, "", false},
		{"vault on a different machine's path",
			[]file{vol("vaultwarden_vw-data", "rsa_key.pem"), vol("nextcloud_nc-data", "a.txt"),
				{"home/olduser/homeserver/backups/staging/vaultwarden/db.sqlite3", "db"}},
			"", []string{"nextcloud_nc-data", "vaultwarden_vw-data"}, "home/olduser/homeserver/backups/staging/vaultwarden", false},
		{"vault files without their database", []file{vol("vaultwarden_vw-data", "rsa_key.pem")}, "not its database", nil, "", false},
		{"vault stopped at backup time (database in the volume)",
			[]file{vol("vaultwarden_vw-data", "db.sqlite3")}, "", []string{"vaultwarden_vw-data"}, "", false},
		{"the dump without Vaultwarden's staging",
			[]file{vol("nextcloud_db-data-v18", "PG_VERSION"), {"srv/hs/backups/staging/nextcloud-db.sql", dump}},
			"", []string{"nextcloud_db-data-v18"}, "", true},
		{"a truncated dump isn't trusted",
			[]file{vol("nextcloud_db-data-v18", "PG_VERSION"), {"srv/hs/backups/staging/nextcloud-db.sql", "CREATE TABLE x();\n"}},
			"", []string{"nextcloud_db-data-v18"}, "", false},
		{"database only in the pre-18 volume", []file{vol("nextcloud_db-data", "PG_VERSION")}, "old nextcloud_db-data volume", nil, "", false},
		{"legacy layout: the whole vault in staging",
			[]file{vol("caddy_caddy-data", "x"), {"opt/homeserver/backups/staging/vaultwarden/db.sqlite3", "db"}},
			"", []string{"caddy_caddy-data"}, "opt/homeserver/backups/staging/vaultwarden", false},
		{"Docker kept its data on another disk",
			[]file{{"mnt/ssd/docker/volumes/vaultwarden_vw-data/_data/rsa_key.pem", "x"}, {"mnt/ssd/docker/volumes/nextcloud_db-data-v18/_data/PG_VERSION", "18"},
				{"opt/homeserver/backups/staging/vaultwarden/db.sqlite3", "db"}, {"opt/homeserver/backups/staging/nextcloud-db.sql", dump}},
			"", []string{"nextcloud_db-data-v18", "vaultwarden_vw-data"}, "opt/homeserver/backups/staging/vaultwarden", true},
		{"a folder named volumes among an app's files isn't Docker's",
			[]file{{"srv/docker/volumes/nextcloud_nc-data/_data/admin/files/volumes/vaultwarden_vw-data/_data/db.sqlite3", "a user's file"},
				{"srv/docker/volumes/nextcloud_nc-data/_data/a.txt", "x"}},
			"", []string{"nextcloud_nc-data"}, "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			target := t.TempDir()
			for _, f := range tc.files {
				itest.WriteFile(t, target, f.path, f.body)
			}
			p, err := backup.PlanRestore(target)
			if (err == nil) != (tc.wantErr == "") || (err != nil && !strings.Contains(err.Error(), tc.wantErr)) {
				t.Fatalf("PlanRestore = %v, want %q", err, tc.wantErr)
			}
			if err != nil {
				if !strings.Contains(err.Error(), "nothing was changed") {
					t.Errorf("a refusal must say nothing was changed: %v", err)
				}
				return
			}
			if strings.Join(p.Volumes, ",") != strings.Join(tc.wantVols, ",") {
				t.Errorf("volumes = %v, want %v", p.Volumes, tc.wantVols)
			}
			if (tc.wantStaging == "" && p.VWStaging != "") || (tc.wantStaging != "" && !strings.HasSuffix(p.VWStaging, tc.wantStaging)) {
				t.Errorf("staging = %q, want suffix %q", p.VWStaging, tc.wantStaging)
			}
			if (p.NCDump != "") != tc.wantDump {
				t.Errorf("dump = %q, want one: %v", p.NCDump, tc.wantDump)
			}
		})
	}
}

// TestDumpComplete: only a pg_dump that ran to its completion footer is trusted.
func TestDumpComplete(t *testing.T) {
	cases := []struct {
		name, body string
		want       bool
	}{
		{"complete", "CREATE TABLE x();\n--\n" + backup.PgDumpFooter + "\n--\n\n", true},
		{"cut short", "CREATE TABLE x();\nCOPY x FROM stdin;\n1\n", false},
		{"empty", "", false},
		{"footer far from the end", backup.PgDumpFooter + "\n" + strings.Repeat("x", 4096), false},
	}
	for _, tc := range cases {
		p := itest.WriteFile(t, t.TempDir(), backup.NextcloudDumpFile, tc.body)
		if got := backup.DumpComplete(p); got != tc.want {
			t.Errorf("%s: DumpComplete = %v, want %v", tc.name, got, tc.want)
		}
	}
	if backup.DumpComplete(filepath.Join(t.TempDir(), "missing.sql")) {
		t.Error("a missing dump isn't complete")
	}
}

// TestNewDataFingerprint: the Nextcloud a restore puts back gets a new data fingerprint in its
// settings before it starts — the last entry, so it wins over an older one — and the file stays
// one PHP reads, however Nextcloud or a person left it.
func TestNewDataFingerprint(t *testing.T) {
	const exported = "<?php\n$CONFIG = array (\n  'instanceid' => 'oc1',\n  'data-fingerprint' => 'old',\n  'installed' => true,\n);\n"
	cases := []struct {
		name     string
		config   string // "" for none
		vols     []string
		wantTold bool
		wantErr  string
		wantHead string // what the file starts with afterwards
		wantEnd  string // and ends with
	}{
		{"as Nextcloud writes it", exported, nil, true, "", "<?php\n$CONFIG = array (\n  'instanceid' => 'oc1',\n  'data-fingerprint' => 'old',\n  'installed' => true,\n", ");\n"},
		{"no comma after the last entry", "<?php\n$CONFIG = array (\n  'installed' => true\n);", nil, true, "", "<?php\n$CONFIG = array (\n  'installed' => true,\n", ");\n"},
		{"short array syntax", "<?php\n$CONFIG = [\n  'installed' => true,\n];\n", nil, true, "", "<?php\n$CONFIG = [\n  'installed' => true,\n", "];\n"},
		{"not installed yet: no settings", "", nil, false, "", "", ""},
		{"a snapshot without Nextcloud", exported, []string{"vaultwarden_vw-data"}, false, "", exported, ""},
		{"a file it can't be sure of", "<?php\n$CONFIG = array ('installed' => true);\n?>\n", nil, false, "isn't laid out", "<?php", "?>\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			target := t.TempDir()
			vols := tc.vols
			if vols == nil {
				vols = []string{backup.NextcloudHTMLVolume}
			}
			path := filepath.Join(target, backup.NextcloudHTMLVolume, "_data", "config", "config.php")
			if tc.config != "" {
				itest.WriteFile(t, target, filepath.Join(backup.NextcloudHTMLVolume, "_data", "config", "config.php"), tc.config)
				if err := os.Chmod(path, 0640); err != nil {
					t.Fatal(err)
				}
			}
			told, err := backup.Plan{VolsRoot: target, Volumes: vols}.NewDataFingerprint()
			if told != tc.wantTold || (err == nil) != (tc.wantErr == "") || (err != nil && !strings.Contains(err.Error(), tc.wantErr)) {
				t.Fatalf("NewDataFingerprint = %v, %v; want %v, %q", told, err, tc.wantTold, tc.wantErr)
			}
			if tc.config == "" {
				return
			}
			got := itest.ReadFile(path)
			if !strings.HasPrefix(got, tc.wantHead) || !strings.HasSuffix(got, tc.wantEnd) {
				t.Errorf("config.php afterwards:\n%s", got)
			}
			if !told {
				if got != tc.config {
					t.Errorf("a file it didn't tell was changed:\n%s", got)
				}
				return
			}
			// The new fingerprint is the last entry: PHP takes the last of two equal keys.
			lines := strings.Split(strings.TrimSpace(got), "\n")
			last := lines[len(lines)-2]
			if !regexp.MustCompile(`^  'data-fingerprint' => '[0-9a-f]{32}',$`).MatchString(last) {
				t.Errorf("the last entry is %q", last)
			}
			if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != 0640 {
				t.Errorf("the file's mode changed: %v %v", fi, err)
			}
			if php, err := exec.LookPath("php"); err == nil {
				if out, err := exec.Command(php, "-l", path).CombinedOutput(); err != nil {
					t.Errorf("PHP can't read it: %v %s", err, out)
				}
			}
			// Twice is two different fingerprints.
			if _, err := (backup.Plan{VolsRoot: target, Volumes: vols}).NewDataFingerprint(); err != nil {
				t.Fatal(err)
			}
			again := strings.Split(strings.TrimSpace(itest.ReadFile(path)), "\n")
			if again[len(again)-2] == last {
				t.Error("the second fingerprint is the first one again")
			}
		})
	}
}

// TestExtractAppFromDockerElsewhere: on a machine whose Docker keeps its data on another disk, a
// snapshot has the volumes there. An app's share of it (what moving an app restores) is found
// there all the same, and planned like one from /var/lib/docker.
func TestExtractAppFromDockerElsewhere(t *testing.T) {
	itest.NeedRestic(t)
	repo := itest.Repo(t)
	s, out := newService(t, repo)
	initialized(true)(t, repo, s)
	vols := filepath.Join(t.TempDir(), "ssd", "docker", "volumes")
	itest.WriteFile(t, vols, "vaultwarden_vw-data/_data/db.sqlite3", "the vault")
	itest.WriteFile(t, vols, "vaultwarden_vw-data/_data/attachments/a.txt", "an attachment")
	itest.WriteFile(t, vols, "nextcloud_nc-data/_data/a.txt", "another app's file")
	if err := s.Restic.Run(s.Settings().Repo, "backup", "--tag", "homeserver",
		filepath.Join(vols, "vaultwarden_vw-data", "_data"), filepath.Join(vols, "nextcloud_nc-data", "_data")); err != nil {
		t.Fatalf("backup: %v\n%s", err, out)
	}
	target := filepath.Join(t.TempDir(), "one-app")
	if err := s.ExtractApp("vaultwarden", "latest", target); err != nil {
		t.Fatalf("ExtractApp: %v\n%s", err, out)
	}
	if got := itest.ReadFile(filepath.Join(target, vols, "vaultwarden_vw-data", "_data", "attachments", "a.txt")); got != "an attachment" {
		t.Errorf("the app's volume wasn't extracted: %q", got)
	}
	if _, err := os.Stat(filepath.Join(target, vols, "nextcloud_nc-data")); err == nil {
		t.Error("another app's volume was extracted too")
	}
	plan, err := backup.PlanApp("vaultwarden", target, []string{"vaultwarden_vw-data"})
	if err != nil || strings.Join(plan.Volumes, ",") != "vaultwarden_vw-data" || plan.VolsRoot != filepath.Join(target, vols) {
		t.Errorf("PlanApp = %+v, %v", plan, err)
	}
}
