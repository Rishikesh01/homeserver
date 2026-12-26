package backup

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/Rishikesh01/homeserver/hsctl/internal/envfile"
	"github.com/Rishikesh01/homeserver/hsctl/internal/fsutil"
	"github.com/Rishikesh01/homeserver/hsctl/internal/paths"
	"github.com/Rishikesh01/homeserver/hsctl/internal/secret"
)

// The repository as the one place both this box and a server the apps were moved to back up to.
//
// While the apps run on another server, that server backs them up itself, every night, into the
// same repository: this box may be switched off, which is what the apps were moved for. So the
// repository has to be somewhere both can reach — S3 storage — and it is the one truth about what
// the apps' data was, wherever they ran that night.
//
// A server's snapshots carry the tag AppsTag in place of the stack's own: they are a series of
// their own, which the server prunes by the retention policy, and this box's prune leaves alone. And a server opens the repository with a key of its own, which is
// taken away when the apps leave it: a server that was lost and comes back can't read the backups
// or add to them any more. (It still holds the storage's own keys: those are the operator's to
// change at the provider when a server is lost to someone else.)

// AppsTag is the tag of a snapshot a server took of the apps that run on it.
const AppsTag = "apps"

// ProblemsTag is on a server's snapshot beside AppsTag when a database in it couldn't be copied safely.
const ProblemsTag = "problems"

// serverUser is the user name restic records for a server in the repository (not a credential); the host name is the server's.
const serverUser = "hsctl-apps"

// SharedSchemes are the kinds of repository a server can back the apps up to: S3 storage, which
// this box and any server reach alike. (The tests add the scheme of the repository server they run.)
var SharedSchemes = []string{"s3:"}

// Shared says why the repository can't be the one a server backs the apps up to, nil when it can:
// it is in S3 storage.
func (s *Service) Shared() error {
	cfg := s.Settings()
	if slices.ContainsFunc(SharedSchemes, func(scheme string) bool { return strings.HasPrefix(cfg.Repo, scheme) }) {
		return nil
	}
	return fmt.Errorf("the backups are kept in %s, which only this server can reach. On another server the apps back themselves up, "+
		"also while this one is off, so the backups have to be in S3 storage first (any S3-compatible provider):\n"+
		"  1. put the storage's keys in %s (AWS_ACCESS_KEY_ID=… and AWS_SECRET_ACCESS_KEY=…, one per line)\n"+
		"  2. hsctl backup config --repo s3:https://<endpoint>/<bucket>/homeserver\n"+
		"  3. sudo hsctl backup init, then sudo hsctl backup run\n"+
		"(or all of it on the dashboard's Backups page: Settings, S3 storage keys, Initialize repo, Back up now)\n"+
		"Snapshots in the old place stay there: keep it until you no longer need them", cfg.Repo, paths.BackupEnv)
}

// ServerJob is what a server needs to back the apps up by itself.
type ServerJob struct {
	// Env is restic's environment there: the repository, the server's own password for it, and
	// the storage's keys.
	Env map[string]string
	// Retention are restic's forget arguments for the server's own series of snapshots.
	Retention []string
	// NotifyURL gets a POST when a run fails there; "" for none.
	NotifyURL string
	// ResticVersion is the restic the repository is written with here; "" when it isn't pinned.
	ResticVersion string
	// Delivered takes away the keys the server had before this one. It is called once the
	// server opens the repository with the new one: until then the old one is what it has.
	Delivered func() error
}

// ServerJob makes host a key of its own for the repository and returns what the server's backup
// job runs with. The keys it had are taken away by the job's Delivered.
func (s *Service) ServerJob(host string) (ServerJob, error) {
	var job ServerJob
	if err := s.Shared(); err != nil {
		return job, err
	}
	cfg, err := s.preflight()
	if err != nil {
		return job, err
	}
	if err := s.RequirePassword(); err != nil {
		return job, err
	}
	// Everything that can refuse, before a key is touched.
	if cfg.Retention != "" {
		if job.Retention, err = ParseRetention(cfg.Retention); err != nil {
			return job, err
		}
	}
	// The storage's keys, and nothing else of that file: what is there for the off-site replica
	// stays here.
	storage := map[string]string{}
	if file := s.Repo.Path(paths.BackupEnv); fsutil.Exists(file) {
		kv, err := envfile.Read(file)
		if err != nil {
			return job, fmt.Errorf("reading the storage's keys from %s: %w", paths.BackupEnv, err)
		}
		for k, v := range kv {
			if strings.HasPrefix(k, "AWS_") {
				storage[k] = v
			}
		}
	}
	before, err := s.serverKeys(cfg)
	if err != nil {
		return job, err
	}
	if err := fsutil.MkdirAllOwned(s.Repo.Path(paths.Backups), 0755); err != nil {
		return job, err
	}
	// (What a run that was killed left behind.)
	if old, _ := filepath.Glob(s.Repo.Path(paths.Backups, ".key-*")); len(old) > 0 {
		for _, d := range old {
			_ = os.RemoveAll(d)
		}
	}
	pw := secret.Password(40)
	dir, err := os.MkdirTemp(s.Repo.Path(paths.Backups), ".key-")
	if err != nil {
		return job, err
	}
	defer os.RemoveAll(dir)
	file := filepath.Join(dir, "password")
	if err := fsutil.WritePrivate(file, pw+"\n"); err != nil {
		return job, err
	}
	if out, err := s.resticOut(cfg.Repo, "key", "add", "--host", host, "--user", serverUser, "--new-password-file", file); err != nil {
		return job, fmt.Errorf("making %s a key for the backup repository: %s", host, FirstLine(out))
	}
	job.Delivered = func() error {
		for _, k := range before {
			if k.Host == host {
				if out, err := s.resticOut(cfg.Repo, "key", "remove", k.ID); err != nil {
					return fmt.Errorf("taking %s's earlier key for the backup repository away: %s", host, FirstLine(out))
				}
			}
		}
		return nil
	}
	job.Env = storage
	job.Env["RESTIC_REPOSITORY"], job.Env["RESTIC_PASSWORD"] = cfg.Repo, pw
	job.NotifyURL, job.ResticVersion = cfg.NotifyURL, cfg.ResticVersion
	return job, nil
}

// KeepKeys takes away every key a server was given for the repository, but those of the servers
// named: from then on the others can't read or write the backups, whatever they still have on
// their disks. With no name, no server keeps one.
func (s *Service) KeepKeys(hosts ...string) error {
	return s.removeKeys(func(host string) bool { return !slices.Contains(hosts, host) })
}

func (s *Service) removeKeys(gone func(host string) bool) error {
	if s.Shared() != nil {
		return nil // no server was ever given a key for a repository only this box reaches
	}
	cfg, err := s.preflight()
	if err != nil {
		return err
	}
	if err := s.RequirePassword(); err != nil {
		return err
	}
	keys, err := s.serverKeys(cfg)
	if err != nil {
		return err
	}
	for _, k := range keys {
		if !gone(k.Host) {
			continue
		}
		if out, err := s.resticOut(cfg.Repo, "key", "remove", k.ID); err != nil {
			return fmt.Errorf("taking %s's key for the backup repository away: %s", k.Host, FirstLine(out))
		}
	}
	return nil
}

// repoKey is a key of the repository, as restic lists it.
type repoKey struct {
	ID      string `json:"id"`
	User    string `json:"userName"`
	Host    string `json:"hostName"`
	Current bool   `json:"current"`
}

// serverKeys lists the keys servers were given for the repository: never the one this box opens
// it with, nor one made by hand.
func (s *Service) serverKeys(cfg Settings) ([]repoKey, error) {
	// A server that died in its backup left a lock that would keep its key in for good; and a
	// list is only read, so it doesn't wait for a server that is pruning.
	s.clearDeadLocks(cfg.Repo)
	out, err := s.resticOut(cfg.Repo, "key", "list", "--json")
	if err != nil {
		return nil, fmt.Errorf("listing the keys of %s: %s", cfg.Repo, FirstLine(out))
	}
	var keys []repoKey
	found := false
	for _, line := range strings.Split(out, "\n") {
		if line = strings.TrimSpace(line); strings.HasPrefix(line, "[") {
			if err := json.Unmarshal([]byte(line), &keys); err != nil {
				return nil, fmt.Errorf("reading restic's key list: %w", err)
			}
			found = true
			break
		}
	}
	if !found {
		return nil, fmt.Errorf("restic didn't list the keys of %s: %s", cfg.Repo, FirstLine(out))
	}
	return slices.DeleteFunc(keys, func(k repoKey) bool { return k.User != serverUser || k.Current }), nil
}

// NewestOfApps is the newest snapshot a server took of the apps (AppsTag), ok false when there is
// none.
func NewestOfApps(snaps []Snapshot) (Snapshot, bool) {
	var of []Snapshot
	for _, sn := range snaps {
		if sn.OfApps() {
			of = append(of, sn)
		}
	}
	if len(of) == 0 {
		return Snapshot{}, false
	}
	sort.SliceStable(of, func(i, j int) bool { return of[i].Time.Before(of[j].Time) })
	return of[len(of)-1], true
}

// awayProblem is what this box's backup has to say about apps that run on another server: they
// aren't in its snapshot, and the newest one their server took is missing or old.
func (s *Service) awayProblem(away map[string]string, now time.Time) string {
	var names []string
	place := ""
	for app, at := range away {
		names = append(names, app)
		place = at
	}
	if len(names) == 0 {
		return ""
	}
	sort.Strings(names)
	// Just moved: the snapshot the move took holds them, and their server's first may not be in yet.
	// (One that is in and was saved with problems is said all the same.)
	fresh := false
	var since time.Time
	if s.AwaySince != nil {
		since = s.AwaySince()
		fresh = !since.IsZero() && now.Sub(since) <= StaleAfter
	}
	snaps, err := s.SnapshotList()
	if err != nil {
		return fmt.Sprintf("%s run on %s, and whether that server's backups of them arrive couldn't be checked: %s",
			strings.Join(names, ", "), place, FirstLine(err.Error()))
	}
	newest, ok := NewestOfApps(snaps)
	switch {
	case fresh && (!ok || !slices.Contains(newest.Tags, ProblemsTag) || newest.Time.Before(since)):
		return ""
	case !ok:
		return fmt.Sprintf("%s run on %s, and no backup that server took of them is in the repository. Its own nightly backup isn't "+
			"working: sudo hsctl apps move --to %s sets it up again", strings.Join(names, ", "), place, place)
	case slices.Contains(newest.Tags, ProblemsTag):
		return fmt.Sprintf("%s run on %s, and the newest backup that server took of them (%s) had problems: a database of theirs "+
			"couldn't be copied safely. Look at it there: docker logs homeserver-backup",
			strings.Join(names, ", "), place, newest.Time.Local().Format("2006-01-02 15:04"))
	case now.Sub(newest.Time) > StaleAfter:
		return fmt.Sprintf("%s run on %s, and the newest backup that server took of them is from %s. Its own nightly backup isn't "+
			"working: look at it there (docker logs homeserver-backup), or set it up again: sudo hsctl apps move --to %s",
			strings.Join(names, ", "), place, newest.Time.Local().Format("2006-01-02 15:04"), place)
	}
	return ""
}
