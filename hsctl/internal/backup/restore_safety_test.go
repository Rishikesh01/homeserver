//go:build integration

package backup_test

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/Rishikesh01/homeserver/hsctl/internal/backup"
	"github.com/Rishikesh01/homeserver/hsctl/internal/itest"
	"github.com/Rishikesh01/homeserver/hsctl/internal/paths"
	"github.com/Rishikesh01/homeserver/hsctl/internal/prompt"
)

// What a put-back must leave alone, and what a broken-off one leaves behind. These need neither
// Docker nor restic: the volumes are folders behind a stand-in Docker client, restic records what
// it's asked to do, and the stack only notes that it was stopped and started.

// folderDocker keeps each "volume" as a folder under root.
type folderDocker struct {
	root       string
	failCreate string          // the volume whose creation fails, "" for none
	commands   []string        // what was run through Command (the Nextcloud database rebuild)
	running    map[string]bool // the containers that run
	fail       map[string]bool // the commands that fail: "stop vaultwarden"
	dump       string          // what pg_dump prints
}

func (d *folderDocker) dir(name string) string { return filepath.Join(d.root, name) }
func (d *folderDocker) Command(_ string, args ...string) *exec.Cmd {
	d.commands = append(d.commands, strings.Join(args, " "))
	if slices.Contains(args, "pg_dump") && d.dump != "" {
		return exec.Command("printf", "%s", d.dump)
	}
	return exec.Command("true")
}
func (d *folderDocker) Run(string, ...string) error { return nil }
func (d *folderDocker) Output(_ string, args ...string) (string, error) {
	if len(args) == 3 && args[0] == "volume" && args[1] == "create" {
		if args[2] == d.failCreate {
			return "", errors.New("no space left on device")
		}
		return "", os.MkdirAll(d.dir(args[2]), 0755)
	}
	if d.fail[strings.Join(args, " ")] {
		return "", errors.New("the daemon said no")
	}
	return "", nil
}
func (d *folderDocker) Combined(string, ...string) (string, error) { return "", nil }
func (d *folderDocker) ContainerState(name string) string {
	if d.running[name] {
		return "running"
	}
	return ""
}
func (d *folderDocker) ContainerImage(string) string { return "" }
func (d *folderDocker) VolumeMountpoint(name string) (string, error) {
	if _, err := os.Stat(d.dir(name)); err != nil {
		return "", fmt.Errorf("no such volume %s", name)
	}
	return d.dir(name), nil
}
func (d *folderDocker) Volumes() ([]string, error) {
	entries, _ := os.ReadDir(d.root)
	var out []string
	for _, e := range entries {
		out = append(out, e.Name())
	}
	sort.Strings(out)
	return out, nil
}
func (d *folderDocker) FirstLocalImage() string    { return "" }
func (d *folderDocker) EnsureNetwork(string) error { return nil }
func (d *folderDocker) Require() error             { return nil }

// recordingRestic notes every command, with the repository it went to first.
type recordingRestic struct{ runs [][]string }

func (r *recordingRestic) Env(string) []string { return nil }
func (r *recordingRestic) Run(repository string, args ...string) error {
	r.runs = append(r.runs, append([]string{repository}, args...))
	return nil
}
func (r *recordingRestic) Output(string, ...string) (string, error) { return "", nil }
func (r *recordingRestic) Installed() bool                          { return true }
func (r *recordingRestic) Require() error                           { return nil }
func (r *recordingRestic) Version() (string, error)                 { return "0.16.4", nil }

// ran returns the commands of one kind (backup, forget, copy), each as one line.
func (r *recordingRestic) ran(verb string) []string {
	var out []string
	for _, a := range r.runs {
		if a[1] == verb {
			out = append(out, strings.Join(a, " "))
		}
	}
	return out
}

type notedStack struct {
	calls    []string
	downFail error
}

func (s *notedStack) Down(bool, bool) error { s.calls = append(s.calls, "down"); return s.downFail }
func (s *notedStack) Up() error             { s.calls = append(s.calls, "up"); return nil }
func (s *notedStack) StartProxy() error     { s.calls = append(s.calls, "proxy"); return nil }

// putBack is a backup service on those stand-ins, with an extracted snapshot to put back.
type putBack struct {
	t      *testing.T
	repo   paths.Repo
	dk     *folderDocker
	rs     *recordingRestic
	st     *notedStack
	svc    *backup.Service
	out    *bytes.Buffer
	target string
}

func newPutBack(t *testing.T) *putBack {
	t.Helper()
	p := &putBack{t: t, repo: paths.Repo{Root: t.TempDir()}, dk: &folderDocker{root: t.TempDir()}, rs: &recordingRestic{},
		st: &notedStack{}, out: &bytes.Buffer{}, target: t.TempDir()}
	itest.WriteFile(t, p.repo.Root, paths.ResticPassword, "pw\n")
	p.svc = backup.New(p.repo, p.dk, p.rs, p.st, &prompt.Terminal{Out: p.out, Interactive: func() bool { return false }})
	p.svc.Out, p.svc.Err = p.out, p.out
	return p
}

// live writes a file into a volume as it is now; inSnapshot one into the snapshot's copy of it.
func (p *putBack) live(vol, file, body string) { itest.WriteFile(p.t, p.dk.dir(vol), file, body) }
func (p *putBack) inSnapshot(vol, file, body string) {
	itest.WriteFile(p.t, p.target, "var/lib/docker/volumes/"+vol+"/_data/"+file, body)
}

// read is a file in a volume, "" when it isn't there.
func (p *putBack) read(vol, file string) string {
	b, _ := os.ReadFile(filepath.Join(p.dk.dir(vol), file))
	return string(b)
}

func (p *putBack) exists(path string) bool { _, err := os.Stat(path); return err == nil }

const (
	ncDatabase = "nextcloud_db-data-v18"
	ncFiles    = "nextcloud_nc-data"
	vaultData  = "vaultwarden_vw-data"
	caddyData  = "caddy_caddy-data"
)

func sqlDump(what string) string { return "-- " + what + "\n" + backup.PgDumpFooter + "\n" }

// TestRestoreLeavesAwayAppAlone: a put-back doesn't reach an app that runs on another server —
// not there, and not the copy of its data here, which the nightly fetch keeps. Rolled back, that
// copy would be saved by the next backup that can't reach the app as the app's last good data.
func TestRestoreLeavesAwayAppAlone(t *testing.T) {
	p := newPutBack(t)
	p.svc.Away = func() map[string]string { return map[string]string{"nextcloud": "nas"} }
	// The copy here, as last night's fetch left it — and marked incomplete, as a fetch that broke off would.
	p.live(ncDatabase, "PG_VERSION", "fetched last night")
	p.live(ncFiles, "photo.jpg", "fetched last night")
	staged := itest.WriteFile(t, p.repo.Root, paths.Staging+"/"+backup.NextcloudDumpFile, sqlDump("last night, from nas"))
	mark := backup.IncompleteMark(p.repo, "nextcloud")
	itest.WriteFile(t, p.repo.Root, "backups/incomplete-nextcloud", "x\n")
	p.live(vaultData, "db.sqlite3", "today")
	// The snapshot: a month old, from when Nextcloud still ran here.
	p.inSnapshot(ncDatabase, "PG_VERSION", "a month ago")
	p.inSnapshot(ncFiles, "old.txt", "a month ago")
	itest.WriteFile(t, p.target, "opt/homeserver/backups/staging/"+backup.NextcloudDumpFile, sqlDump("a month ago"))
	p.inSnapshot(vaultData, "db.sqlite3", "a month ago")

	if err := p.svc.IntoVolumes(p.target); err != nil {
		t.Fatalf("IntoVolumes: %v\n%s", err, p.out)
	}
	if got := p.read(vaultData, "db.sqlite3"); got != "a month ago" {
		t.Errorf("Vaultwarden, which runs here, wasn't put back: %q", got)
	}
	if p.read(ncDatabase, "PG_VERSION") != "fetched last night" || p.read(ncFiles, "photo.jpg") != "fetched last night" ||
		p.exists(filepath.Join(p.dk.dir(ncFiles), "old.txt")) {
		t.Errorf("the copy of Nextcloud's data here was touched: db=%q photo=%q", p.read(ncDatabase, "PG_VERSION"), p.read(ncFiles, "photo.jpg"))
	}
	if b, _ := os.ReadFile(staged); !strings.Contains(string(b), "last night") {
		t.Errorf("its staged dump was touched: %q", b)
	}
	if !p.exists(mark) {
		t.Error("the mark of its incomplete copy was removed, though nothing made the copy whole")
	}
	if len(p.dk.commands) != 0 {
		t.Errorf("its database was rebuilt here: %v", p.dk.commands)
	}
	if !strings.Contains(p.out.String(), "left as they are (nextcloud runs on nas): "+ncDatabase+" "+ncFiles) {
		t.Errorf("the output doesn't say what was left alone:\n%s", p.out)
	}
	if p.exists(backup.RestoreMark(p.repo)) {
		t.Error("a restore that went through left its mark")
	}

	// The next backup can't reach nas: what it saves as Nextcloud's is still last night's.
	p.svc.Fetch = func(string, string) error { return errors.New("nas: connection timed out") }
	var partial *backup.ProblemsError
	if err := p.svc.Run(); !errors.As(err, &partial) || partial.Unrestored {
		t.Fatalf("Run = %v", err)
	}
	if p.read(ncFiles, "photo.jpg") != "fetched last night" {
		t.Error("the copy isn't last night's any more")
	}

	t.Run("a vault kept whole in staging isn't put back for an away Vaultwarden", func(t *testing.T) {
		p := newPutBack(t)
		p.svc.Away = func() map[string]string { return map[string]string{"vaultwarden": "nas"} }
		p.live(vaultData, "db.sqlite3", "fetched last night")
		p.live(vaultData, "rsa_key.pem", "key")
		p.inSnapshot(caddyData, "ca.crt", "ca")
		itest.WriteFile(t, p.target, "opt/homeserver/backups/staging/vaultwarden/db.sqlite3", "a year ago")
		if err := p.svc.IntoVolumes(p.target); err != nil {
			t.Fatalf("IntoVolumes: %v\n%s", err, p.out)
		}
		if p.read(vaultData, "db.sqlite3") != "fetched last night" || p.read(vaultData, "rsa_key.pem") != "key" {
			t.Errorf("the copy of Vaultwarden's data here was replaced: %q", p.read(vaultData, "db.sqlite3"))
		}
	})

	t.Run("a snapshot with nothing for this server is refused", func(t *testing.T) {
		p := newPutBack(t)
		p.svc.Away = func() map[string]string { return map[string]string{"nextcloud": "nas"} }
		p.live(ncFiles, "photo.jpg", "fetched last night")
		p.inSnapshot(ncFiles, "old.txt", "a month ago")
		err := p.svc.IntoVolumes(p.target)
		if err == nil || !strings.Contains(err.Error(), "nothing was changed") {
			t.Fatalf("IntoVolumes = %v", err)
		}
		if len(p.st.calls) != 0 || p.exists(backup.RestoreMark(p.repo)) {
			t.Errorf("the stack was touched (%v), or the mark left", p.st.calls)
		}
	})
}

// TestRestoreBrokenOffHoldsPrune: a put-back that breaks off leaves a mark. Until a restore goes
// through, a backup still takes its snapshot — of volumes that may be half put back — but says
// so and prunes nothing, here or on the replica; and nobody prunes by hand.
func TestRestoreBrokenOffHoldsPrune(t *testing.T) {
	p := newPutBack(t)
	itest.WriteFile(t, p.repo.Root, paths.BackupConf, "RESTIC_REPO=/mnt/repo\nREPLICA_REPO=/mnt/replica\n")
	p.live(caddyData, "ca.crt", "today")
	p.live(ncFiles, "a.txt", "today")
	p.live(vaultData, "db.sqlite3", "today")
	p.inSnapshot(caddyData, "ca.crt", "old")
	p.inSnapshot(ncFiles, "a.txt", "old")
	p.inSnapshot(vaultData, "db.sqlite3", "old")
	mark := backup.RestoreMark(p.repo)

	t.Run("a stack that won't stop leaves no mark", func(t *testing.T) {
		p.st.downFail = errors.New("compose down failed")
		defer func() { p.st.downFail = nil }()
		if err := p.svc.IntoVolumes(p.target); err == nil {
			t.Fatal("IntoVolumes went through")
		}
		if p.exists(mark) || p.read(caddyData, "ca.crt") != "today" {
			t.Error("nothing was wiped, and yet the mark is there (or a volume was touched)")
		}
	})

	p.dk.failCreate = ncFiles // the second of three
	err := p.svc.IntoVolumes(p.target)
	if err == nil || !strings.Contains(err.Error(), ncFiles) {
		t.Fatalf("IntoVolumes = %v", err)
	}
	if !p.exists(mark) {
		t.Fatal("the restore broke off and left no mark")
	}
	for _, want := range []string{"Restored: " + caddyData, "NOT restored: " + ncFiles + ", " + vaultData, "delete " + mark,
		"sudo hsctl backup restore <snapshot> --into-volumes"} {
		if !strings.Contains(p.out.String(), want) {
			t.Errorf("the output lacks %q:\n%s", want, p.out)
		}
	}

	var partial *backup.ProblemsError
	if err := p.svc.Run(); !errors.As(err, &partial) || !partial.Unrestored {
		t.Fatalf("Run after a restore that broke off = %v", err)
	}
	if !strings.Contains(partial.Error(), "NOT pruned") || !strings.Contains(partial.Error(), mark) {
		t.Errorf("the problem doesn't say what is held back and how to end it: %v", partial)
	}
	if len(p.rs.ran("backup")) != 1 || len(p.rs.ran("copy")) != 1 {
		t.Errorf("the snapshot must still be taken and copied off-site: %v", p.rs.runs)
	}
	if got := p.rs.ran("forget"); len(got) != 0 {
		t.Errorf("pruned behind a restore that broke off: %v", got)
	}
	if err := p.svc.Forget(); err == nil || !strings.Contains(err.Error(), mark) {
		t.Errorf("Forget = %v", err)
	}
	if err := p.svc.Replicate(); err != nil {
		t.Errorf("Replicate = %v", err)
	}
	if got := p.rs.ran("forget"); len(got) != 0 {
		t.Errorf("pruned by hand behind a restore that broke off: %v", got)
	}

	// The restore, run again, goes through: the mark goes, and backups prune again.
	p.dk.failCreate = ""
	if err := p.svc.IntoVolumes(p.target); err != nil {
		t.Fatalf("the second restore: %v\n%s", err, p.out)
	}
	if p.exists(mark) || p.read(vaultData, "db.sqlite3") != "old" {
		t.Errorf("after a restore that went through: mark there = %v, vault = %q", p.exists(mark), p.read(vaultData, "db.sqlite3"))
	}
	if err := p.svc.Run(); err != nil {
		t.Fatalf("Run = %v", err)
	}
	if got := p.rs.ran("forget"); len(got) != 2 || !strings.HasPrefix(got[0], "/mnt/repo ") || !strings.HasPrefix(got[1], "/mnt/replica ") {
		t.Errorf("the repository and the replica weren't pruned once each: %v", got)
	}
}

// TestPruneByHandWaitsForIncompleteCopy: while the copy of an away app here is marked incomplete
// the newest snapshots leave the app out, so the older ones aren't pruned by hand either.
func TestPruneByHandWaitsForIncompleteCopy(t *testing.T) {
	p := newPutBack(t)
	itest.WriteFile(t, p.repo.Root, paths.BackupConf, "RESTIC_REPO=/mnt/repo\nREPLICA_REPO=/mnt/replica\n")
	itest.WriteFile(t, p.repo.Root, "backups/incomplete-nextcloud", "x\n")
	if err := p.svc.Forget(); err == nil || !strings.Contains(err.Error(), "nextcloud") {
		t.Errorf("Forget = %v", err)
	}
	if err := p.svc.Replicate(); err != nil {
		t.Errorf("Replicate = %v", err)
	}
	if len(p.rs.ran("copy")) != 1 || len(p.rs.ran("forget")) != 0 {
		t.Errorf("the copy must go off-site, unpruned: %v", p.rs.runs)
	}
	if !strings.Contains(p.out.String(), "the replica was NOT pruned") {
		t.Errorf("Replicate didn't say it held the prune back:\n%s", p.out)
	}
	if err := os.Remove(backup.IncompleteMark(p.repo, "nextcloud")); err != nil {
		t.Fatal(err)
	}
	if err := p.svc.Forget(); err != nil || len(p.rs.ran("forget")) != 1 {
		t.Errorf("Forget with no mark = %v, %v", err, p.rs.runs)
	}
}

// TestRestoreNeedsAppsState: a snapshot that records an app on another server isn't put back on
// a box that has no record of it (a rebuilt machine) — it would start the app here, on the copy
// kept for the backups, and stop fetching the real one.
func TestRestoreNeedsAppsState(t *testing.T) {
	const recorded = `{"servers":{"nas":{"host":"10.0.0.9","user":"me"}},"apps":{"nextcloud":{"on":"nas","previous":"homeserver"}}}`
	cases := []struct {
		name    string
		here    string // this box's apps.json, "" for none
		volumes bool   // Nextcloud has data volumes on this box
		away    map[string]string
		refused bool
	}{
		{"a rebuilt box with no record", "", false, nil, true},
		{"a record that doesn't have the app", `{"servers":{"nas":{"host":"10.0.0.9","user":"me"}}}`, false, nil, true},
		{"the snapshot's record put in place", recorded, false, map[string]string{"nextcloud": "nas"}, false},
		{"the app was brought home since", `{"apps":{"nextcloud":{"on":"homeserver","previous":"nas"}}}`, true, nil, false},
		{"brought home and its old copy deleted", `{}`, true, nil, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := newPutBack(t)
			if tc.away != nil {
				p.svc.Away = func() map[string]string { return tc.away }
			}
			if tc.here != "" {
				itest.WriteFile(t, p.repo.Root, paths.AppsState, tc.here)
			}
			if tc.volumes {
				p.live(ncFiles, "a.txt", "today")
			}
			p.live(vaultData, "db.sqlite3", "today")
			p.inSnapshot(ncFiles, "a.txt", "the copy of nas")
			p.inSnapshot(vaultData, "db.sqlite3", "old")
			from := itest.WriteFile(t, p.target, "opt/homeserver/"+paths.AppsState, recorded)

			err := p.svc.IntoVolumes(p.target)
			var refusal *backup.AppsStateError
			if !tc.refused {
				if err != nil {
					t.Fatalf("IntoVolumes: %v\n%s", err, p.out)
				}
				if p.read(vaultData, "db.sqlite3") != "old" {
					t.Error("nothing was put back")
				}
				return
			}
			if !errors.As(err, &refusal) {
				t.Fatalf("IntoVolumes = %v, want a refusal", err)
			}
			for _, want := range []string{"nextcloud on nas", from, p.repo.Path(paths.AppsState), "Nothing was changed"} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("the refusal lacks %q: %v", want, err)
				}
			}
			if len(p.st.calls) != 0 || p.read(vaultData, "db.sqlite3") != "today" || p.exists(backup.RestoreMark(p.repo)) {
				t.Errorf("something was changed: stack %v, vault %q", p.st.calls, p.read(vaultData, "db.sqlite3"))
			}
		})
	}
}

// spoiling is this box as the place a snapshot is put back, with a disk that spoils what is
// written to it: after a volume is filled, spoil is run on its folder.
type spoiling struct {
	backup.Place
	dk    *folderDocker
	spoil func(dir string)
}

func (p spoiling) PutVolume(name, src string) error {
	if err := p.Place.PutVolume(name, src); err != nil {
		return err
	}
	p.spoil(p.dk.dir(name))
	return nil
}

func (p spoiling) Sums(volume string) (backup.Sums, error) {
	return p.Place.(backup.Summer).Sums(volume)
}

// TestPutBackAtHomeIsCompared: at home too, a volume is read back once it is filled and compared
// with the snapshot's data file by file. A file that changed, went missing or appeared on the way
// stops the put-back and is named; a sound copy says it was checked.
func TestPutBackAtHomeIsCompared(t *testing.T) {
	for _, c := range []struct {
		name  string
		spoil func(dir string)
		want  string // "" for a put-back that goes through
	}{
		{"a sound copy", func(string) {}, ""},
		{"a file is changed", func(dir string) { _ = os.WriteFile(filepath.Join(dir, "site", "index.html"), []byte("bit rot"), 0600) }, "./site/index.html differs"},
		{"a file is missing", func(dir string) { _ = os.Remove(filepath.Join(dir, "site", "index.html")) }, "./site/index.html is missing"},
		{"a file too many", func(dir string) { _ = os.WriteFile(filepath.Join(dir, "stray"), []byte("x"), 0600) }, "./stray isn't in the snapshot"},
		{"a link leads elsewhere", func(dir string) {
			_ = os.Remove(filepath.Join(dir, "current"))
			_ = os.Symlink("elsewhere", filepath.Join(dir, "current"))
		}, "./current differs"},
	} {
		t.Run(c.name, func(t *testing.T) {
			p := newPutBack(t)
			p.live(caddyData, "site/index.html", "what was there before")
			p.inSnapshot(caddyData, "site/index.html", "the snapshot's page")
			p.inSnapshot(caddyData, "cert.pem", "the snapshot's certificate")
			vols := filepath.Join(p.target, "var/lib/docker/volumes")
			if err := os.Symlink("site", filepath.Join(vols, caddyData, "_data", "current")); err != nil {
				t.Fatal(err)
			}
			if _, ok := p.svc.Here().(backup.Summer); !ok {
				t.Fatal("this box can't say what a volume holds: nothing put back here would be compared")
			}
			done, err := p.svc.Put(backup.Plan{VolsRoot: vols, Volumes: []string{caddyData}}, spoiling{p.svc.Here(), p.dk, c.spoil})
			if c.want == "" {
				if err != nil || !strings.Contains(p.out.String(), "checked: 1 volume(s) hold the snapshot's data, file by file (SHA-256)") {
					t.Fatalf("Put = %v, said %q", err, p.out.String())
				}
				if p.read(caddyData, "site/index.html") != "the snapshot's page" {
					t.Errorf("the page = %q", p.read(caddyData, "site/index.html"))
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), "is NOT the snapshot's") || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("Put = %v, want it refused, naming %q", err, c.want)
			}
			if strings.Contains(p.out.String(), "checked:") {
				t.Errorf("a spoiled copy was called checked: %q", p.out.String())
			}
			// The volume was emptied and filled: it counts as touched, so what follows knows.
			if !slices.Contains(done, caddyData) {
				t.Errorf("done = %v, want the volume named as touched", done)
			}
		})
	}
}

// TestConsistentCopyThatFails: when a database can't be copied the consistent way (Vaultwarden
// not stopped for its moment), the snapshot still takes it as it lies — and the backup says so
// and prunes nothing, night after night of it, rather than pass. A Vaultwarden left down after
// its stop is said too, but its copy is good: that backup prunes.
func TestConsistentCopyThatFails(t *testing.T) {
	cases := []struct {
		name       string
		fail       string
		wantUnsafe bool
		wantSaid   string
		wantStaged bool
	}{
		{"it can't be stopped", "stop vaultwarden", true, "vaultwarden: it couldn't be stopped for the copy", false},
		{"it can't be started again", "start vaultwarden", false, "vaultwarden is DOWN", true},
		{"all goes well", "", false, "", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := newPutBack(t)
			itest.WriteFile(t, p.repo.Root, paths.BackupConf, "RESTIC_REPO=/mnt/repo\n")
			p.live(vaultData, "db.sqlite3", "today")
			p.live(caddyData, "ca.crt", "x")
			p.dk.running = map[string]bool{"vaultwarden": true}
			p.dk.fail = map[string]bool{tc.fail: true}
			err := p.svc.Run()
			var partial *backup.ProblemsError
			switch {
			case tc.wantSaid == "" && err != nil:
				t.Fatalf("Run = %v", err)
			case tc.wantSaid != "" && (!errors.As(err, &partial) || !strings.Contains(err.Error(), tc.wantSaid)):
				t.Fatalf("Run = %v, want a problem saying %q", err, tc.wantSaid)
			}
			if got := partial != nil && slices.Contains(partial.Unsafe, "vaultwarden"); got != tc.wantUnsafe {
				t.Errorf("unsafe = %v, want %v", got, tc.wantUnsafe)
			}
			if pruned := len(p.rs.ran("forget")) > 0; pruned == tc.wantUnsafe {
				t.Errorf("pruned = %v with an unsafe copy = %v: %v", pruned, tc.wantUnsafe, p.rs.runs)
			}
			// The live database is left out of the snapshot exactly when the staged one is in it.
			staged := p.exists(p.repo.Path(paths.Staging, "vaultwarden", "db.sqlite3"))
			excluded := strings.Contains(strings.Join(p.rs.ran("backup"), "\n"), "--exclude "+p.dk.dir(vaultData)+"/db.sqlite3*")
			if staged != tc.wantStaged || excluded != tc.wantStaged {
				t.Errorf("staged = %v, live one excluded = %v, want %v: %v", staged, excluded, tc.wantStaged, p.rs.runs)
			}
		})
	}
}

// TestCopyThatMayBeTheAppIsBackedUpAsHere: an app recorded on a server whose copy here may be the
// app itself (a move home cut off after it was started here) is backed up as an app at home is:
// its database dumped here, not the dump fetched from its server before the move, which a restore
// would lay over what was written here since. The mark left by the move that filled the copy
// doesn't keep it out; old snapshots are kept until the move is finished.
func TestCopyThatMayBeTheAppIsBackedUpAsHere(t *testing.T) {
	p := newPutBack(t)
	itest.WriteFile(t, p.repo.Root, paths.BackupConf, "RESTIC_REPO=/mnt/repo\n")
	p.live(ncDatabase, "PG_VERSION", "18")
	p.live(ncFiles, "a.txt", "written here since the move")
	p.live(caddyData, "ca.crt", "x")
	stagedDump := p.repo.Path(paths.Staging, backup.NextcloudDumpFile)
	itest.WriteFile(t, p.repo.Root, filepath.Join(paths.Staging, backup.NextcloudDumpFile), sqlDump("fetched from nas before the move"))
	itest.WriteFile(t, p.repo.Root, "backups/incomplete-nextcloud", "x\n")
	p.dk.running = map[string]bool{"nextcloud-db": true}
	p.dk.dump = sqlDump("dumped here tonight")
	p.svc.Away = func() map[string]string { return map[string]string{"nextcloud": "nas"} }
	whole := true
	p.svc.Fetch = func(string, string) error {
		return &backup.HereCopyError{Err: errors.New("a move of nextcloud to homeserver was broken off"), Whole: whole}
	}

	var partial *backup.ProblemsError
	if err := p.svc.Run(); !errors.As(err, &partial) || !slices.Contains(partial.Stale, "nextcloud") ||
		!strings.Contains(err.Error(), "has the copy of it on this server as it is now") {
		t.Fatalf("Run = %v", err)
	}
	if got := itest.ReadFile(stagedDump); got != sqlDump("dumped here tonight") {
		t.Errorf("the staged dump is %q", got)
	}
	if !strings.Contains(p.rs.ran("backup")[0], p.dk.dir(ncFiles)) {
		t.Errorf("the copy here was left out: %v", p.rs.runs)
	}
	if got := p.rs.ran("forget"); len(got) != 0 {
		t.Errorf("pruned while the move is unfinished: %v", got)
	}

	// A copy that may not be whole is left out, as ever.
	whole = false
	p.rs.runs = nil
	if err := p.svc.Run(); !errors.As(err, &partial) || !strings.Contains(err.Error(), "is NOT in this snapshot") {
		t.Fatalf("Run = %v", err)
	}
	if strings.Contains(p.rs.ran("backup")[0], p.dk.dir(ncFiles)) {
		t.Errorf("an incomplete copy went into the snapshot: %v", p.rs.runs)
	}
}
