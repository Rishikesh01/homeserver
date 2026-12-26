package backup

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/Rishikesh01/homeserver/hsctl/internal/fsutil"
	"github.com/Rishikesh01/homeserver/hsctl/internal/layout"
	"github.com/Rishikesh01/homeserver/hsctl/internal/paths"
)

// One app's share of a snapshot: what moving an app to another machine restores. A snapshot holds
// every app, so the app's own paths are picked out of it — its volumes, its staged database and
// its .env — and put back with the same code a whole restore uses (Put).

// Snapshot is one snapshot in the repository.
type Snapshot struct {
	ID    string    // the full id
	Short string    // the short id restic prints
	Time  time.Time // when it was taken
	Paths []string  // what it was taken of: the volumes' folders, staging, the settings files
	Tags  []string
	Host  string // the machine that took it
}

// OfApps reports whether a server took the snapshot, of the apps that run on it (AppsTag).
func (sn Snapshot) OfApps() bool { return slices.Contains(sn.Tags, AppsTag) }

// Holds reports whether the snapshot was taken of a volume of one of apps.
func (sn Snapshot) Holds(apps ...string) bool {
	for _, p := range sn.Paths {
		if filepath.Base(p) == "_data" {
			p = filepath.Dir(p)
		}
		for _, app := range apps {
			if strings.HasPrefix(filepath.Base(p), app+"_") {
				return true
			}
		}
	}
	return false
}

// NewestHolding is the newest snapshot that holds the apps whole: one their server took of them,
// or one of this box's from when they ran here. Not one a server took with problems
// (ProblemsTag): a database in it may not open. ok is false when there is none.
func NewestHolding(snaps []Snapshot, apps ...string) (newest Snapshot, ok bool) {
	for _, sn := range snaps {
		if sn.Degraded() {
			continue
		}
		if (sn.OfApps() || sn.Holds(apps...)) && (!ok || sn.Time.After(newest.Time)) {
			newest, ok = sn, true
		}
	}
	return newest, ok
}

// Degraded reports whether a server took the snapshot with problems: a database in it was copied
// while it was written to, or files couldn't be read.
func (sn Snapshot) Degraded() bool { return slices.Contains(sn.Tags, ProblemsTag) }

// snapshotID is what a snapshot can be called on the command line: restic's hex id (or the start
// of one), or "latest". Anything else never reaches restic's arguments.
var snapshotID = regexp.MustCompile(`^([0-9a-f]{4,64}|latest)$`)

// SnapshotList returns the stack's snapshots, oldest first.
func (s *Service) SnapshotList() ([]Snapshot, error) {
	cfg, err := s.preflight()
	if err != nil {
		return nil, err
	}
	if err := s.RequirePassword(); err != nil {
		return nil, err
	}
	args := []string{"snapshots", "--json", "--tag", "homeserver", "--tag", AppsTag}
	out, err := s.resticOut(cfg.Repo, args...)
	if err != nil {
		return nil, fmt.Errorf("listing the snapshots in %s: %s", cfg.Repo, FirstLine(out))
	}
	// The output is restic's stdout and stderr together: the list is the line that is a JSON array.
	var raw []struct {
		ID    string    `json:"id"`
		Short string    `json:"short_id"`
		Time  time.Time `json:"time"`
		Paths []string  `json:"paths"`
		Tags  []string  `json:"tags"`
		Host  string    `json:"hostname"`
	}
	for _, line := range strings.Split(out, "\n") {
		if line = strings.TrimSpace(line); strings.HasPrefix(line, "[") {
			if err := json.Unmarshal([]byte(line), &raw); err != nil {
				return nil, fmt.Errorf("reading restic's snapshot list: %w", err)
			}
			break
		}
	}
	var snaps []Snapshot
	for _, r := range raw {
		short := r.Short
		if short == "" && len(r.ID) >= 8 {
			short = r.ID[:8]
		}
		snaps = append(snaps, Snapshot{ID: r.ID, Short: short, Time: r.Time, Paths: r.Paths, Tags: r.Tags, Host: r.Host})
	}
	sort.SliceStable(snaps, func(i, j int) bool { return snaps[i].Time.Before(snaps[j].Time) })
	return snaps, nil
}

// FindSnapshot returns the snapshot id names: an id or the start of one, or "latest" (or "") for
// the newest. It refuses a name no snapshot has, or that more than one starts with.
func FindSnapshot(snaps []Snapshot, id string) (Snapshot, error) {
	id = strings.TrimSpace(id)
	if len(snaps) == 0 {
		return Snapshot{}, fmt.Errorf("there are no snapshots yet — take one with: sudo hsctl backup run")
	}
	if id == "" || id == "latest" {
		// The newest one this box took: a snapshot a server took of the apps on it (AppsTag)
		// holds those apps alone, not the stack.
		for i := len(snaps) - 1; i >= 0; i-- {
			if !snaps[i].OfApps() {
				return snaps[i], nil
			}
		}
		return snaps[len(snaps)-1], nil
	}
	if !snapshotID.MatchString(id) {
		return Snapshot{}, fmt.Errorf("%q isn't a snapshot id — the ids are listed by: hsctl backup list", id)
	}
	var found []Snapshot
	for _, sn := range snaps {
		if strings.HasPrefix(sn.ID, id) {
			found = append(found, sn)
		}
	}
	switch len(found) {
	case 1:
		return found[0], nil
	case 0:
		return Snapshot{}, fmt.Errorf("there's no snapshot %s — the ids are listed by: hsctl backup list", id)
	}
	return Snapshot{}, fmt.Errorf("more than one snapshot starts with %s — give more of the id (hsctl backup list)", id)
}

// AppVolumes picks an app's data volumes out of a list of volume names: the ones compose names
// after its project ("<app>_<name>"), minus the caches a backup skips.
func AppVolumes(all []string, app string) []string {
	var out []string
	for _, v := range all {
		if strings.HasPrefix(v, app+"_") && !layout.CacheVolumes[v] {
			out = append(out, v)
		}
	}
	sort.Strings(out)
	return out
}

// appIncludes are the paths of one app in a snapshot, as restic patterns: its volumes (a snapshot
// stores them under Docker's volume folder), its .env, and its staged database. The last two sit
// under the repo, wherever that was when the backup was taken, so they aren't anchored.
//
// Docker's volume folder is /var/lib/docker/volumes unless Docker kept its data elsewhere on the
// machine the backup was taken on: snapPaths, the folders the snapshot was taken of, say where
// the app's volumes were then.
func appIncludes(app string, snapPaths []string) []string {
	inc := []string{"/var/lib/docker/volumes/" + app + "_*", app + "/.env"}
	for _, p := range snapPaths {
		vol := filepath.Dir(p)
		if filepath.Base(p) == "_data" && len(AppVolumes([]string{filepath.Base(vol)}, app)) == 1 && !strings.HasPrefix(p, "/var/lib/docker/volumes/") {
			inc = append(inc, vol)
		}
	}
	switch app {
	case layout.Vaultwarden:
		inc = append(inc, paths.Staging+"/"+layout.Vaultwarden)
	case layout.NextcloudFolder:
		inc = append(inc, paths.Staging+"/"+NextcloudDumpFile)
	}
	return inc
}

// ExtractApp extracts one app's share of a snapshot into target, which is emptied first (see
// PrepareTarget). The extraction holds plaintext copies of the app's data and secrets: the caller
// deletes it when it's done.
func (s *Service) ExtractApp(app, snapshot, target string) error {
	if !layout.IsApp(app) {
		return fmt.Errorf("unknown app %q", app)
	}
	if !snapshotID.MatchString(snapshot) {
		return fmt.Errorf("%q isn't a snapshot id", snapshot)
	}
	cfg, err := s.preflight()
	if err != nil {
		return err
	}
	if err := s.RequirePassword(); err != nil {
		return err
	}
	s.clearDeadLocks(cfg.Repo) // of a server lost in the middle of a prune: nothing could be read past it
	// Where the snapshot has the app's volumes (appIncludes).
	var snapPaths []string
	if snaps, err := s.SnapshotList(); err == nil {
		if sn, err := FindSnapshot(snaps, snapshot); err == nil {
			snapPaths = sn.Paths
		}
	}
	if err := PrepareTarget(target); err != nil {
		return err
	}
	args := []string{"restore", snapshot, "--target", target}
	for _, inc := range appIncludes(app, snapPaths) {
		args = append(args, "--include", inc)
	}
	return s.restic(cfg.Repo, args...)
}

// ExtractControlPlane extracts the copy of a control plane on a VPS that a snapshot holds
// (fetchControlPlane) into target, which is emptied first, and returns the folder the copy is in
// and when it was fetched. The extraction holds the control plane's database in plain: the caller
// deletes target when it's done.
func (s *Service) ExtractControlPlane(snapshot, target string) (dir, fetched string, err error) {
	if !snapshotID.MatchString(snapshot) {
		return "", "", fmt.Errorf("%q isn't a snapshot id", snapshot)
	}
	cfg, err := s.preflight()
	if err != nil {
		return "", "", err
	}
	if err := s.RequirePassword(); err != nil {
		return "", "", err
	}
	// restic's own "latest" may be a snapshot a server took of the apps on it, which holds no
	// control plane: the newest this box took is meant.
	if snapshot == "" || snapshot == "latest" {
		if snaps, err := s.SnapshotList(); err == nil {
			if sn, err := FindSnapshot(snaps, ""); err == nil {
				snapshot = sn.ID
			}
		}
	}
	if err := PrepareTarget(target); err != nil {
		return "", "", err
	}
	if err := s.restic(cfg.Repo, "restore", snapshot, "--target", target,
		"--include", paths.Staging+"/"+ControlPlaneStaging, "--include", paths.Staging+"/"+ControlPlaneStamp); err != nil {
		return "", "", err
	}
	staging := findStaging(target, "")
	dir = filepath.Join(staging, ControlPlaneStaging)
	if staging == "" || !fsutil.Exists(dir) {
		return "", "", fmt.Errorf("snapshot %s holds no copy of a control plane on a VPS: it was taken while the control plane ran "+
			"on this server (its data is then in the snapshot's volumes: hsctl backup restore), before hsctl kept such a copy, "+
			"or on a night its server couldn't be reached at all", snapshot)
	}
	if b, err := os.ReadFile(filepath.Join(staging, ControlPlaneStamp)); err == nil {
		fetched = strings.TrimSpace(string(b))
	}
	return dir, fetched, nil
}

// PlanApp checks one app's extraction (ExtractApp's target) before anything is stopped or
// written, the way PlanRestore checks a whole one, and returns what Put would put back. want are
// the volumes the app has where it runs now: a snapshot without one of them (taken before the app
// had it, or in the old layout that kept the whole vault in staging) is refused instead of moving
// the app without that data. An app that keeps no data has an empty plan.
func PlanApp(app, target string, want []string) (Plan, error) {
	var plan Plan
	if VolumesDir(target) != "" {
		whole, err := PlanRestore(target)
		if err != nil {
			return plan, err
		}
		plan = whole.only(app)
	}
	for _, v := range want {
		if !slices.Contains(plan.Volumes, v) {
			return plan, fmt.Errorf("the snapshot doesn't hold %s's volume %s — nothing was changed", app, v)
		}
	}
	return plan, nil
}

// only narrows a plan to one app: its volumes, and the staged database when it's that app's.
func (p Plan) only(app string) Plan {
	out := Plan{VolsRoot: p.VolsRoot, Volumes: AppVolumes(p.Volumes, app)}
	switch app {
	case layout.Vaultwarden:
		out.VWInLoop, out.VWStaging = p.VWInLoop, p.VWStaging
	case layout.NextcloudFolder:
		out.NCDump, out.NCVolume = p.NCDump, p.NCVolume
	}
	return out
}

// without takes one app out of a plan — its volumes and its staged database — and returns the
// volumes that were taken out.
func (p Plan) without(app string) (Plan, []string) {
	var keep, left []string
	for _, v := range p.Volumes {
		if strings.HasPrefix(v, app+"_") {
			left = append(left, v)
		} else {
			keep = append(keep, v)
		}
	}
	p.Volumes = keep
	switch app {
	case layout.Vaultwarden:
		p.VWInLoop, p.VWStaging = false, ""
	case layout.NextcloudFolder:
		p.NCDump, p.NCVolume = "", ""
	}
	return p, left
}

// Size is how many bytes the files of a plan's volumes take, for checking they fit where they go.
func (p Plan) Size() (int64, error) {
	var total int64
	dirs := []string{}
	for _, v := range p.Volumes {
		dirs = append(dirs, filepath.Join(p.VolsRoot, v))
	}
	if p.VWStaging != "" {
		dirs = append(dirs, p.VWStaging)
	}
	if p.NCDump != "" {
		dirs = append(dirs, p.NCDump)
	}
	for _, d := range dirs {
		err := filepath.Walk(d, func(_ string, fi os.FileInfo, err error) error {
			if err != nil {
				return err
			}
			if fi.Mode().IsRegular() {
				total += fi.Size()
			}
			return nil
		})
		if err != nil {
			return 0, err
		}
	}
	return total, nil
}
