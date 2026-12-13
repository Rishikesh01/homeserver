package backup

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/Rishikesh01/homeserver/hsctl/internal/envfile"
	"github.com/Rishikesh01/homeserver/hsctl/internal/fsutil"
	"github.com/Rishikesh01/homeserver/hsctl/internal/interrupt"
	"github.com/Rishikesh01/homeserver/hsctl/internal/layout"
	"github.com/Rishikesh01/homeserver/hsctl/internal/paths"
	"github.com/Rishikesh01/homeserver/hsctl/internal/restic"
)

// Volumes returns every Docker volume that belongs to one of the stack's services (a volume is
// named "<compose-project>_<name>", and the project is the service's folder), minus pure caches.
// Discovering volumes instead of hardcoding them means a newly added service's data is protected
// automatically — no list to keep in sync, so a service can't silently go missing from backups.
func (s *Service) Volumes() ([]string, error) {
	all, err := s.Docker.Volumes()
	if err != nil {
		return nil, fmt.Errorf("listing docker volumes (is docker up?): %w", err)
	}
	ours := map[string]bool{}
	for _, svc := range layout.Services {
		ours[svc] = true
	}
	for _, svc := range layout.Infra {
		ours[svc] = true
	}
	var vols []string
	for _, name := range all {
		if layout.CacheVolumes[name] {
			continue
		}
		project := name
		if i := strings.IndexByte(name, '_'); i >= 0 {
			project = name[:i]
		}
		if ours[project] {
			vols = append(vols, name)
		}
	}
	sort.Strings(vols)
	return vols, nil
}

// Init creates the encrypted repository (first time) and switches the nightly timer on.
func (s *Service) Init() error {
	cfg, err := s.preflight()
	if err != nil {
		return err
	}
	if err := s.refuseInitOnSystemDisk(cfg); err != nil {
		return err
	}
	passFile := s.Repo.Path(paths.ResticPassword)
	generated := !fsutil.Exists(passFile)
	if err := s.ensurePassword(cfg); err != nil {
		return err
	}
	// Record the restic version we're initialising with, so `backup verify` can later catch a
	// restic that drifted (e.g. after a system upgrade).
	if cfg.ResticVersion == "" {
		if v, err := s.Restic.Version(); err == nil {
			cfg.ResticVersion = v
			_ = s.SaveSettings(cfg)
			fmt.Fprintf(s.Out, "pinned restic version baseline: %s\n", v)
		}
	}
	defer s.handBackLocalRepo(cfg)
	if err := s.Restic.Run(cfg.Repo, "init"); err != nil {
		// A password generated just now must never outlive a failed init: for a repository that
		// already exists (only detectable for a remote one by trying), it would stand in for the
		// lost real password and make every later run fail with "wrong password".
		if generated {
			_ = os.Remove(passFile)
			fmt.Fprintln(s.Err, "removed the password generated for this init — nothing was created")
		}
		return err
	}
	// There's somewhere to back up to now, so the nightly timer can do its job.
	if !fsutil.Exists(s.Repo.Path(paths.BackupConf)) {
		if err := s.SaveSettings(cfg); err != nil {
			return err
		}
	}
	s.EnableTimer()
	return nil
}

// List prints the snapshots.
func (s *Service) List() error {
	cfg, err := s.preflight()
	if err != nil {
		return err
	}
	if err := s.RequirePassword(); err != nil {
		return err
	}
	out, err := s.Restic.Output(cfg.Repo, "snapshots")
	fmt.Fprint(s.Out, out)
	if err != nil {
		if restic.RepoMissing(out) {
			return fmt.Errorf("there's no backup repository at %s yet — create it with: sudo hsctl backup init", cfg.Repo)
		}
		return err
	}
	if !strings.Contains(out, "snapshot") || strings.TrimSpace(out) == "" {
		fmt.Fprintln(s.Out, "no snapshots yet — take one with: sudo hsctl backup run")
	}
	return nil
}

// Snapshots returns restic's snapshot listing for the dashboard (its combined output).
func (s *Service) Snapshots() (string, error) {
	return s.Restic.Output(s.Settings().Repo, "snapshots")
}

// Stats says how much room the repository takes, in one line for the dashboard.
func (s *Service) Stats() (string, error) {
	out, err := s.Restic.Output(s.Settings().Repo, "stats", "--mode", "raw-data", "--json")
	if err != nil {
		return "", err
	}
	var st struct {
		Size      float64 `json:"total_size"`
		Raw       float64 `json:"total_uncompressed_size"`
		Snapshots int     `json:"snapshots_count"`
	}
	// restic prints progress lines before the JSON on some versions, and a warning on stderr can
	// follow it: the answer is the last line that is a JSON object.
	line := ""
	lines := strings.Split(out, "\n")
	for i := len(lines) - 1; i >= 0 && line == ""; i-- {
		if l := strings.TrimSpace(lines[i]); strings.HasPrefix(l, "{") {
			line = l
		}
	}
	if err := json.Unmarshal([]byte(line), &st); err != nil {
		return "", fmt.Errorf("reading restic's stats: %w", err)
	}
	text := fmt.Sprintf("%s on disk, %d snapshot", humanSize(st.Size), st.Snapshots)
	if st.Snapshots != 1 {
		text += "s"
	}
	if st.Raw > st.Size {
		text += fmt.Sprintf(" (%s before compression)", humanSize(st.Raw))
	}
	return text, nil
}

// humanSize writes a byte count the way restic does: 323.0 MiB.
func humanSize(b float64) string {
	units := []string{"B", "KiB", "MiB", "GiB", "TiB"}
	i := 0
	for b >= 1024 && i < len(units)-1 {
		b, i = b/1024, i+1
	}
	if i == 0 {
		return fmt.Sprintf("%.0f B", b)
	}
	return fmt.Sprintf("%.1f %s", b, units[i])
}

// Forget applies the retention policy and prunes.
func (s *Service) Forget() error {
	cfg, err := s.preflight()
	if err != nil {
		return err
	}
	defer s.handBackLocalRepo(cfg)
	if err := s.RequirePassword(); err != nil {
		return err
	}
	// What the nightly backup holds back, a prune by hand holds back too.
	if why := s.pruneBlocked(); why != "" {
		return fmt.Errorf("old snapshots are NOT pruned: %s", why)
	}
	args, err := ForgetArgs(cfg.Retention)
	if err != nil {
		return fmt.Errorf("%w\nfix it with: hsctl backup config --retention '%s'", err, RetentionExample)
	}
	return s.Restic.Run(cfg.Repo, args...)
}

// Check checks the real repository: restic's structural check plus re-reading subset of the data.
func (s *Service) Check(subset string) error {
	cfg, err := s.preflight()
	if err != nil {
		return err
	}
	if err := s.RequirePassword(); err != nil {
		return err
	}
	fmt.Fprintf(s.Out, "checking %s (structure, plus re-reading %s of the stored data)...\n", cfg.Repo, subset)
	if err := s.Restic.Run(cfg.Repo, "check", "--read-data-subset="+subset); err != nil {
		return fmt.Errorf("the backup repository has problems — see restic's output above: %w", err)
	}
	fmt.Fprintln(s.Out, "\nthe backup repository is intact.")
	return nil
}

// Run takes a snapshot: a fresh Nextcloud database dump, Vaultwarden's database fileset, every data
// volume and the config, then applies the retention policy and copies to the off-site replica.
func (s *Service) Run() error { return s.run(true) }

// RunKeepingAll is Run without the retention policy, here and on the replica: every older
// snapshot stays. For a backup taken on the way to restoring one of them (an app's move).
func (s *Service) RunKeepingAll() error { return s.run(false) }

// ErrCopyBroken is in a Fetch error when the app's volumes on this box were being replaced and
// that failed part-way: they hold neither the old data nor the new.
var ErrCopyBroken = errors.New("the copy on this server is incomplete")

// IncompleteMark is the file that says an away app's volumes on this box are being replaced, or
// were when that broke off. Fetch makes it before it touches them and removes it when they are
// whole again. While it's there the backup leaves those volumes out of its snapshot: part old,
// part new, they'd pass for the app's last good data — also on a later night when the app's
// server can't even be reached.
func IncompleteMark(repo paths.Repo, app string) string {
	return repo.Path(paths.Backups, "incomplete-"+app)
}

// FetchWarning is a Fetch that brought the app's data whole but left something wrong behind it
// (the app not running again on its server): the snapshot is good, and the backup still ends
// with a problem, so that it is noticed.
//
// Err is what else went wrong, when the data did not come whole: the warning rides along with
// that failure and is never lost for it.
type FetchWarning struct {
	Msg string
	Err error
}

func (e *FetchWarning) Error() string {
	if e.Err != nil {
		return e.Err.Error() + "\n" + e.Msg
	}
	return e.Msg
}

func (e *FetchWarning) Unwrap() error { return e.Err }

func (s *Service) run(prune bool) error {
	cfg, err := s.preflight()
	if err != nil {
		return err
	}
	defer s.handBackLocalRepo(cfg)
	if err := s.RequirePassword(); err != nil {
		return err
	}
	if err := s.Docker.Require(); err != nil {
		return err
	}
	if cur, err := s.Restic.Version(); err == nil && cfg.ResticVersion != "" && cur != cfg.ResticVersion {
		fmt.Fprintf(s.Err, "warning: restic %s differs from pinned %s — the `apt-mark hold restic` "+
			"pin may have been overridden by a system upgrade. Run `hsctl backup verify` to re-test.\n",
			cur, cfg.ResticVersion)
	}
	staging := s.Repo.Path(paths.Staging)
	if err := fsutil.MkdirAllOwned(staging, 0700); err != nil {
		return err
	}
	// An app that was moved to another server has no containers here to dump or stop: its
	// database steps are skipped (a container that merely happens to have that name is never
	// touched). Its data is fetched from where it runs into the volumes it has on this box, which
	// the snapshot then takes like any other.
	away := s.Away()
	var problems []string // things that went wrong but still left a usable snapshot
	stale, incomplete, here := s.fetchAway(away, staging, &problems)
	// unsafe are the apps whose database this snapshot holds only as copied while it was written to
	// (a step of the consistent copy failed): restored, it may not open. Older snapshots are kept.
	var unsafe []string
	notSafe := func(app, problem string) {
		if problem != "" {
			fmt.Fprintln(s.Err, problem)
			problems, unsafe = append(problems, problem), append(unsafe, app)
		}
	}
	// A database is dumped or copied here for an app that runs here — and for one whose copy on
	// this box couldn't be fetched over because it may be the app itself (HereCopyError).
	// (Away, Nextcloud's dump is the one fetched from its server — or none, when it's stopped there.)
	dbHere := func(app string) bool { return away[app] == "" || slices.Contains(here, app) }
	if dbHere(layout.NextcloudFolder) {
		if err := s.dumpNextcloudDB(staging); err != nil {
			notSafe(layout.NextcloudFolder, err.Error())
		}
	}
	// Stage ONLY Vaultwarden's SQLite DB (the one thing unsafe to copy live). Its attachments, keys
	// and config are static files backed up live with the volume below — so the stop stays ~1s no
	// matter how big attachments grow. exclude are the live DB files to skip (they'd be torn).
	// left are those a stop for the copy left down: said, as a problem of this run.
	var exclude []string
	left := func(down string) {
		if down != "" {
			fmt.Fprintln(s.Err, down)
			problems = append(problems, down)
		}
	}
	if dbHere(layout.Vaultwarden) {
		vw, problem, down := s.stageVaultwardenDB(staging)
		exclude = append(exclude, vw...)
		notSafe(layout.Vaultwarden, problem)
		left(down)
	}

	// The same for NetBird's databases, when the control plane runs on this box.
	nb, problem, down := s.stageNetBirdDB(staging)
	exclude = append(exclude, nb...)
	notSafe(layout.ControlPlane, problem)
	left(down)
	// On a VPS it is in no volume of this box: a copy of it is fetched into staging.
	s.fetchControlPlane(staging, &problems)

	vols, err := s.Volumes()
	if err != nil {
		return fmt.Errorf("discovering docker volumes: %w", err)
	}
	// Refuse to take an "empty" backup. A real stack always has data volumes; zero means docker
	// discovery came back blank (daemon hiccup, stack down) — and since we prune right after, an
	// empty snapshot would delete older, good snapshots. Fail loudly instead.
	if len(vols) == 0 {
		return fmt.Errorf("no stack data volumes found — is the stack up (hsctl status)? " +
			"refusing to take an empty backup that would then prune your good snapshots")
	}
	// An away app whose copy here is incomplete stays out of this snapshot.
	for _, app := range incomplete {
		skip := AppVolumes(vols, app)
		vols = slices.DeleteFunc(vols, func(v string) bool { return slices.Contains(skip, v) })
	}
	fmt.Fprintf(s.Out, "volumes to back up (%d): %s\n", len(vols), strings.Join(vols, " "))
	var targets []string
	for _, v := range vols {
		// A volume we just discovered must resolve. If it doesn't, abort rather than write a
		// snapshot that's silently missing a service's data (and then prune behind it).
		mp, err := s.Docker.VolumeMountpoint(v)
		if err != nil {
			return fmt.Errorf("aborting rather than writing an incomplete snapshot: %w", err)
		}
		targets = append(targets, mp)
	}
	targets = append(targets, staging)
	for _, svc := range layout.Services { // every app's .env: secrets, settings and any applied image update
		if p := s.Repo.Path(svc, ".env"); fsutil.Exists(p) {
			targets = append(targets, p)
		}
	}
	for _, rel := range append(slices.Clone(SnapshotConfigFiles), layout.InfraFiles...) {
		if p := s.Repo.Path(rel); fsutil.Exists(p) {
			targets = append(targets, p)
		}
	}

	args := []string{"backup", "--tag", "homeserver"}
	for _, glob := range exclude {
		// The live (torn) databases stay out of the volumes' backup; the consistent copies are in staging.
		args = append(args, "--exclude", glob)
	}
	if err := s.Restic.Run(cfg.Repo, append(args, targets...)...); err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) && ee.ExitCode() == 3 {
			// restic saved a snapshot, but some files couldn't be read. Don't prune behind an
			// incomplete snapshot, and say so plainly instead of "exit status 3".
			return fmt.Errorf("the snapshot is INCOMPLETE — restic couldn't read some files (see above); " +
				"old snapshots were not pruned")
		}
		return err
	}
	// The snapshot is safely written — record that now, so a later prune failure doesn't make the
	// dashboard claim the backup itself is overdue.
	s.stamp(paths.LastBackup)
	// A restore into the volumes that broke off: this snapshot may be of volumes that are wiped or
	// half put back, and the older ones are then the only good ones.
	unrestored := fsutil.Exists(RestoreMark(s.Repo))
	if unrestored {
		msg := "a restore into the volumes was begun and didn't go through, so this snapshot may hold volumes that are empty or " +
			"half restored; old snapshots were NOT pruned. " + restoreMarkAdvice(RestoreMark(s.Repo))
		fmt.Fprintln(s.Err, msg)
		problems = append(problems, msg)
	}
	if len(stale) > 0 {
		// Whatever older snapshot holds such an app's last good data must not be the one that goes.
		problems = append(problems, fmt.Sprintf("old snapshots were NOT pruned, so the last backup that reached %s stays", strings.Join(stale, ", ")))
	}
	if len(unsafe) > 0 {
		// Night after night of it, pruning would leave no snapshot with a database that opens.
		problems = append(problems, fmt.Sprintf("old snapshots were NOT pruned, so the last one with a consistent copy of %s's database stays",
			strings.Join(unsafe, ", ")))
	}
	keepAll := len(stale) > 0 || len(unsafe) > 0 || unrestored
	if !keepAll && prune && cfg.Retention != "" {
		args, err := ForgetArgs(cfg.Retention)
		if err != nil {
			return fmt.Errorf("the snapshot was saved, but old ones were NOT pruned: %w\n"+
				"fix it with: hsctl backup config --retention '%s'", err, RetentionExample)
		}
		if err := s.Restic.Run(cfg.Repo, args...); err != nil {
			return err
		}
	}
	// The off-site copy goes with every backup — nightly included — so it never quietly falls behind.
	if cfg.ReplicaRepo != "" {
		fmt.Fprintln(s.Out, "\n== off-site replica ==")
		if err := s.replicate(cfg, prune && !keepAll); err != nil {
			problems = append(problems, "copying it off-site failed: "+FirstLine(err.Error()))
		}
	}
	if len(problems) > 0 {
		return &ProblemsError{Problems: problems, Stale: stale, Unsafe: unsafe, Unrestored: unrestored}
	}
	return nil
}

// ProblemsError is a backup that saved its snapshot, but not everything went right.
type ProblemsError struct {
	Problems []string
	// Stale are the apps on another server whose data couldn't be fetched: the snapshot has them
	// as of the last backup that reached them, not as they are now.
	Stale []string
	// Unsafe are the apps (layout.ControlPlane for the VPN's control plane) whose database the
	// snapshot holds only as copied while it was written to: restored, it may not open.
	Unsafe []string
	// Unrestored: a restore into the volumes broke off before this backup (RestoreMark), so the
	// snapshot may be of volumes that are wiped or half put back.
	Unrestored bool
}

func (e *ProblemsError) Error() string {
	return "the snapshot was saved, but with problems:\n  " + strings.Join(e.Problems, "\n  ")
}

// HereCopyError is a Fetch that brought nothing because the copy of the app on this box isn't a
// mirror of it, but may be the app itself: a move between this box and the app's server was cut
// off after the app was started at its new place, or the app was started here by hand. That copy
// is backed up like an app that runs here — its database dumped, or copied while it is stopped
// for a moment, when it runs here — rather than as a mirror beside a database fetched on an
// earlier night, which a restore would lay over it. Every older snapshot is kept until it's
// settled.
//
// Whole: the copy here was complete when the app was started on it, whatever IncompleteMark says
// (the mark of a move that filled it and was cut off before it could take the mark away).
type HereCopyError struct {
	Err   error
	Whole bool
}

func (e *HereCopyError) Error() string { return e.Err.Error() }
func (e *HereCopyError) Unwrap() error { return e.Err }

// fetchAway brings in the data of every app that runs on another server (Fetch) and returns the
// apps it couldn't reach, each with a line in problems. Such an app is NOT freshly backed up: the
// snapshot still takes the volumes it has on this box — its data as of the last backup that
// reached it — and whatever of it is in staging from then stays there with them.
//
// incomplete are those of them whose volumes here were being replaced when a fetch broke off, now
// or on an earlier night (IncompleteMark): part old, part new, they are left out of the snapshot,
// which says so. The other apps are backed up as ever, and the next fetch that goes through
// fills the volumes again.
//
// here are those of them whose copy on this box is backed up like an app that runs here
// (HereCopyError); they are stale too.
func (s *Service) fetchAway(away map[string]string, staging string, problems *[]string) (stale, incomplete, here []string) {
	for _, app := range layout.Apps() {
		place := away[app]
		if place == "" {
			continue
		}
		if s.Fetch == nil {
			fmt.Fprintf(s.Out, "%s runs on %s: this snapshot doesn't have its data there — only the copy it left "+
				"on this server, while that's kept\n", app, place)
			// A database staged before the move would pass for a fresh one beside that copy.
			switch app {
			case layout.NextcloudFolder:
				_ = os.Remove(filepath.Join(staging, NextcloudDumpFile))
			case layout.Vaultwarden:
				_ = os.RemoveAll(filepath.Join(staging, layout.Vaultwarden))
			}
			continue
		}
		fmt.Fprintf(s.Out, "== %s runs on %s: fetching its data ==\n", app, place)
		err := s.Fetch(app, staging)
		if err == nil && fsutil.Exists(IncompleteMark(s.Repo, app)) {
			// Nothing was fetched (the app has no volumes left on its server), and the copy here
			// is still the one a fetch broke off in.
			err = fmt.Errorf("nothing of it was fetched from %s", place)
		}
		if err != nil {
			var warn *FetchWarning
			if errors.As(err, &warn) {
				// (Fetch has said it once already, when it happened.)
				*problems = append(*problems, warn.Msg)
				if err = warn.Err; err == nil {
					continue
				}
			}
			var hc *HereCopyError
			if errors.As(err, &hc) && (hc.Whole || !fsutil.Exists(IncompleteMark(s.Repo, app))) {
				msg := fmt.Sprintf("%s (recorded on %s) wasn't fetched: %s. This snapshot has the copy of it on this server as it is now, "+
					"taken the way a backup takes an app that runs here", app, place, FirstLine(err.Error()))
				fmt.Fprintln(s.Err, msg)
				*problems = append(*problems, msg)
				stale, here = append(stale, app), append(here, app)
				continue
			}
			if fsutil.Exists(IncompleteMark(s.Repo, app)) {
				msg := fmt.Sprintf("%s (on %s) is NOT in this snapshot: the copy of its data on this server is incomplete — replacing it "+
					"with the data from %s broke off part-way, now or in an earlier backup — and this time: %s. An incomplete copy is "+
					"left out rather than saved as the app's data; the earlier snapshots hold it. Fix what stopped it (a full disk?); "+
					"the next backup that fetches its data from %s whole fills the copy again", app, place, place, FirstLine(err.Error()), place)
				fmt.Fprintln(s.Err, msg)
				*problems = append(*problems, msg)
				stale, incomplete = append(stale, app), append(incomplete, app)
				continue
			}
			msg := fmt.Sprintf("%s (on %s) is NOT freshly backed up: its data couldn't be fetched (%s). This snapshot has it as of the "+
				"last backup that reached it. If %s is gone for good: sudo hsctl apps move %s --to homeserver --source-gone --latest",
				app, place, FirstLine(err.Error()), place, app)
			fmt.Fprintln(s.Err, msg)
			*problems = append(*problems, msg)
			stale = append(stale, app)
		}
	}
	return stale, incomplete, here
}

// ControlPlaneStaging is the folder in staging that holds the copy of a control plane that runs on
// a VPS (controlplane.Site.SaveTo), and ControlPlaneStamp the file beside it that says when that
// copy was made.
const (
	ControlPlaneStaging = "controlplane"
	ControlPlaneStamp   = "controlplane.fetched"
)

// CopiedAnyway is a FetchControlPlane error that doesn't mean the copy failed: the data came
// whole, and something else is wrong (the control plane isn't running).
type CopiedAnyway interface{ CopiedAnyway() }

// fetchControlPlane brings a copy of a control plane that runs on a VPS into staging, so that the
// snapshot holds it. A fetch that fails keeps the copy of the last backup that reached the
// server — the snapshot then has the control plane as of that night — and is a problem of this
// run. With the control plane on this box, or none, a copy left from when it was on a VPS goes:
// restored later, it would pass for the control plane's data.
func (s *Service) fetchControlPlane(staging string, problems *[]string) {
	dest, stamp := filepath.Join(staging, ControlPlaneStaging), filepath.Join(staging, ControlPlaneStamp)
	incoming := dest + ".incoming"
	_ = os.RemoveAll(incoming)
	if s.FetchControlPlane == nil {
		return
	}
	// Fetched into a folder beside the copy that is kept, which it replaces only when it is whole.
	where, err := s.FetchControlPlane(incoming)
	if where == "" && err == nil {
		_ = os.RemoveAll(dest)
		_ = os.Remove(stamp)
		return
	}
	var anyway CopiedAnyway
	if err != nil && errors.As(err, &anyway) {
		fmt.Fprintln(s.Err, err)
		*problems = append(*problems, err.Error())
		err = nil
	}
	if err == nil {
		if err = os.RemoveAll(dest); err == nil {
			err = os.Rename(incoming, dest)
		}
		if err == nil {
			err = fsutil.WritePrivate(stamp, time.Now().UTC().Format(time.RFC3339)+"\n")
		}
		if err == nil {
			fmt.Fprintf(s.Out, "control plane: copied its data from %s while it was stopped for a moment\n", where)
			return
		}
	}
	_ = os.RemoveAll(incoming)
	kept := "This snapshot holds NO copy of it"
	if b, rerr := os.ReadFile(stamp); rerr == nil && fsutil.Exists(dest) {
		kept = "This snapshot has it as of the last backup that reached it (" + strings.TrimSpace(string(b)) + ")"
	}
	msg := fmt.Sprintf("the VPN's control plane (on %s) is NOT freshly backed up: its data couldn't be fetched (%s). %s. "+
		"The apps' data is not affected", where, FirstLine(err.Error()), kept)
	if rest := strings.TrimSpace(strings.TrimPrefix(err.Error(), FirstLine(err.Error()))); rest != "" {
		msg += ". " + strings.ReplaceAll(rest, "\n", " ")
	}
	fmt.Fprintln(s.Err, msg)
	*problems = append(*problems, msg)
}

// NetBirdStaging is the folder in staging that holds the control plane's databases.
const NetBirdStaging = "netbird"

// stageNetBirdDB copies the control plane's SQLite databases (the devices, the logins, the
// events) into staging/netbird/ while netbird-server is stopped for that moment, and returns the
// glob of the live ones to EXCLUDE from the volume backup. Read while the server writes them, a
// database and its journal can be torn, and the restore would bring back a control plane that
// doesn't open — every device joining again is what this backup is there to prevent. The files
// are small, so the stop is a second or two: devices that are connected to each other stay so,
// and the server's own connections come back by themselves.
//
// Like stageVaultwardenDB: with the control plane elsewhere or stopped (its volume is then at
// rest), nothing is staged and the backup takes the volume whole. When a step fails the backup
// takes the live volume whole too, and problem says so: the databases in this snapshot may not
// open. down says when the control plane couldn't be started again after its stop. Put lays the
// staged files over the volume.
func (s *Service) stageNetBirdDB(staging string) (exclude []string, problem, down string) {
	live := func(why string, err error) string {
		return fmt.Sprintf("the VPN's control plane: %s (%v), so its databases were copied while it ran — restored from this "+
			"snapshot they may not open, and every device would have to join again", why, err)
	}
	// Last run's copy goes first, whatever happens next: laid over a newer volume it would undo it.
	dest := filepath.Join(staging, NetBirdStaging)
	if err := os.RemoveAll(dest); err != nil {
		// What's left of it stays out of the snapshot, for the same reason.
		return []string{dest}, live("the last backup's copy of its databases couldn't be cleared", err), ""
	}
	svc := layout.NetBirdServer
	if s.Docker.ContainerState(svc) != "running" {
		return nil, "", ""
	}
	mp, err := s.Docker.VolumeMountpoint(layout.NetBirdVolume)
	if err != nil {
		return nil, "", "" // a container of that name that isn't the bundle's
	}
	if err := fsutil.MkdirAllOwned(dest, 0700); err != nil {
		return nil, live("its staging folder couldn't be made", err), ""
	}
	restart := func() error {
		_, err := s.Docker.Output(s.Repo.Root, "start", svc)
		return err
	}
	closeWindow := StopWindow(s.Err, svc, restart, func() bool { return s.Docker.ContainerState(svc) == "running" })
	if _, err := s.Docker.Output(s.Repo.Root, "stop", svc); err != nil {
		closeWindow()
		_ = os.RemoveAll(dest)
		return nil, live("it couldn't be stopped for the copy", err), ""
	}
	// Always, even if the copy fails: the VPN's control plane is never left down.
	defer func() {
		if err := restart(); err != nil {
			down = "the VPN's control plane could NOT be started again after the backup's brief stop — start it: docker start " + svc +
				" (" + err.Error() + ")"
		}
		closeWindow()
	}()
	var files []string
	for _, name := range netBirdDBs {
		glob := filepath.Join(mp, name+"*")
		found, _ := filepath.Glob(glob)
		files, exclude = append(files, found...), append(exclude, glob)
	}
	if len(files) == 0 {
		_ = os.RemoveAll(dest)
		return nil, "", ""
	}
	for _, f := range files {
		if err := fsutil.CopyFile(f, filepath.Join(dest, filepath.Base(f)), s.Err); err != nil {
			_ = os.RemoveAll(dest)
			return nil, live("copying its databases to staging failed", err), ""
		}
	}
	fmt.Fprintf(s.Out, "netbird: copied its %d database file(s) while the control plane was stopped for a moment\n", len(files))
	return exclude, "", ""
}

// netBirdDBs are the SQLite databases the control plane writes (each with its journals: store.db,
// store.db-wal, …): the devices and their keys, the logins, the event and access logs. What else
// is in its volume is reference data it downloads — the GeoNames database is tens of megabytes,
// and copying that too would stretch the stop.
var netBirdDBs = []string{"store.db", "idp.db", "events.db", "access_logs.db"}

// Replicate copies every snapshot the off-site replica doesn't have yet.
func (s *Service) Replicate() error {
	cfg, err := s.preflight()
	if err != nil {
		return err
	}
	return s.replicate(cfg, true)
}

// replicate copies every snapshot the off-site replica doesn't have yet from the primary repo
// (`restic copy` — incremental and deduplicated), creating the replica repo on first run, then
// applies the same retention there. Combined with the primary this gives 3-2-1 coverage: the
// replica survives fire/theft/disk death at home. Without prune the retention is left for another
// run (see Run: an app that couldn't be fetched keeps its last good snapshot there too).
func (s *Service) replicate(cfg Settings, prune bool) error {
	if cfg.ReplicaRepo == "" {
		return fmt.Errorf("no off-site replica configured. Set one first:\n"+
			"  hsctl backup config --replica sftp:user@nas:/backups   (or s3:host/bucket, or a local path)\n"+
			"Cloud credentials (e.g. AWS_ACCESS_KEY_ID / AWS_SECRET_ACCESS_KEY) go in %s, one KEY=VALUE per line.",
			paths.BackupEnv)
	}
	if err := s.RequirePassword(); err != nil {
		return err
	}
	// First run: create the replica repo. `cat config` is the cheap does-it-exist probe — but only
	// "no repository there" means create one; anything else (wrong password, host unreachable) is
	// the real problem to report, not a reason to try `init` over an existing repo.
	if out, err := s.Restic.Output(cfg.ReplicaRepo, "cat", "config"); err != nil {
		if !restic.RepoMissing(out) {
			return fmt.Errorf("can't open the replica %s: %s", cfg.ReplicaRepo, FirstLine(out))
		}
		fmt.Fprintln(s.Out, "replica repo not initialized yet — creating it...")
		if err := s.Restic.Run(cfg.ReplicaRepo, "init"); err != nil {
			return fmt.Errorf("initialize replica %s: %w", cfg.ReplicaRepo, err)
		}
	}
	fmt.Fprintf(s.Out, "copying snapshots to the replica: %s\n", cfg.ReplicaRepo)
	if err := s.Restic.Run(cfg.ReplicaRepo, "copy",
		"--from-repo", cfg.Repo, "--from-password-file", s.Repo.Path(paths.ResticPassword)); err != nil {
		return fmt.Errorf("copy to replica: %w", err)
	}
	s.stamp(paths.LastReplica)
	if prune && cfg.Retention != "" {
		// (A backup has looked already; this is for `backup replicate` by hand.)
		if why := s.pruneBlocked(); why != "" {
			fmt.Fprintf(s.Err, "copied, but the replica was NOT pruned: %s\n", why)
			return nil
		}
		args, err := ForgetArgs(cfg.Retention)
		if err != nil {
			return fmt.Errorf("copied, but the replica was NOT pruned: %w", err)
		}
		return s.Restic.Run(cfg.ReplicaRepo, args...)
	}
	return nil
}

// dbFilesetSuffixes are the SQLite WAL-mode fileset parts. db.sqlite3-wal can hold committed writes
// NOT yet checkpointed into the main file, and db.sqlite3-shm is its index — so all three must be
// copied/restored together or recent writes are lost (this exact bug shipped once).
var dbFilesetSuffixes = []string{"", "-wal", "-shm"}

// stageVaultwardenDB copies Vaultwarden's SQLite fileset (db.sqlite3 + -wal + -shm) into
// staging/vaultwarden/ and returns the live DB-glob to EXCLUDE from the volume backup. Only the DB
// fileset is unsafe to copy live (the three files read at different instants can be torn);
// everything else — attachments, rsa_key.pem, config.json — is static and backed up live with the
// volume. So the container is stopped only long enough to copy the (small) fileset, then
// restarted. The stop stays ~1s regardless of how large attachments grow, which is the whole point.
//
// ALL of -wal/-shm are copied too (not just db.sqlite3): docker stop does NOT reliably checkpoint
// the WAL, so recent writes can still be sitting in db.sqlite3-wal. Copying the fileset and
// restoring it lets SQLite replay the WAL on open — no committed write is left behind.
//
// If Vaultwarden isn't running (the at-rest volume is then already consistent) nothing is staged
// and the backup takes the whole volume, database included. When a step fails it does the same,
// and problem says so: copied while Vaultwarden ran, the database in this snapshot may not open.
// down says when Vaultwarden couldn't be started again after its stop. Mirror any change here in
// the self-test's verifyVaultwarden and in Put (which overlays the staged fileset).
func (s *Service) stageVaultwardenDB(staging string) (exclude []string, problem, down string) {
	svc := layout.Vaultwarden
	live := func(why string, err error) string {
		return fmt.Sprintf("vaultwarden: %s (%v), so its database was copied while it ran — restored from this snapshot your "+
			"passwords may not open", why, err)
	}
	// Clear the last run's copy FIRST, whatever happens next: a snapshot taken while Vaultwarden is
	// stopped carries its database in the volume, and a stale staged copy beside it would be laid
	// over that newer database on restore. Every path below that doesn't finish staging also leaves
	// the folder gone, never half-filled.
	dest := filepath.Join(staging, "vaultwarden")
	if err := os.RemoveAll(dest); err != nil {
		// What's left of it stays out of the snapshot, for the same reason.
		return []string{dest}, live("the last backup's copy of its database couldn't be cleared", err), ""
	}
	if s.Docker.ContainerState(svc) != "running" {
		return nil, "", "" // stack down: the volume (incl. DB) isn't being written, so the live backup is consistent
	}
	mp, err := s.Docker.VolumeMountpoint(layout.VaultwardenVolume)
	if err != nil {
		return nil, fmt.Sprintf("vaultwarden runs, but its data volume wasn't found (%v), so its database couldn't be copied "+
			"while it was stopped for a moment — this snapshot may hold no copy of your passwords that opens", err), ""
	}
	if err := fsutil.MkdirAllOwned(dest, 0700); err != nil {
		return nil, live("its staging folder couldn't be made", err), ""
	}
	// An interrupt (Ctrl-C, systemd stopping the timer's run, a reboot) during the stop window
	// would skip the deferred restart below and leave the password manager down — and stopped on
	// purpose, so `restart: unless-stopped` wouldn't even bring it back after a reboot. Catch it,
	// restart Vaultwarden, then exit.
	restart := func() error {
		_, err := s.Docker.Output(s.Repo.Root, "start", svc)
		return err
	}
	closeWindow := StopWindow(s.Err, svc, restart, func() bool { return s.Docker.ContainerState(svc) == "running" })
	if _, err := s.Docker.Output(s.Repo.Root, "stop", svc); err != nil {
		closeWindow()
		_ = os.RemoveAll(dest)
		return nil, live("it couldn't be stopped for the copy", err), ""
	}
	// Always restart, even if the copy fails — never leave the password manager down.
	defer func() {
		if err := restart(); err != nil {
			down = fmt.Sprintf("vaultwarden is DOWN: it could NOT be started again after the backup's brief stop — start it: "+
				"docker start %s (%v)", svc, err)
		}
		closeWindow()
	}()
	if !fsutil.Exists(filepath.Join(mp, "db.sqlite3")) {
		_ = os.RemoveAll(dest)
		return nil, "vaultwarden: its database (db.sqlite3) isn't in its volume, so this snapshot holds no password vault", ""
	}
	// Copy the whole fileset (main + -wal + -shm). -wal/-shm may be absent (already checkpointed);
	// copy whatever exists. Missing -wal would silently drop uncheckpointed writes.
	for _, suf := range dbFilesetSuffixes {
		f := filepath.Join(mp, "db.sqlite3"+suf)
		if !fsutil.Exists(f) {
			continue
		}
		staged := filepath.Join(dest, "db.sqlite3"+suf)
		if err := fsutil.CopyFile(f, staged, s.Err); err != nil {
			_ = os.RemoveAll(dest)
			return nil, live("copying its database to staging failed", err), ""
		}
		fsutil.InheritOwner(staged) // the admin's, like the rest of backups/ (restore re-owns it to match the volume)
	}
	fmt.Fprintln(s.Out, "vaultwarden: staged the SQLite fileset (db.sqlite3 + WAL; container stopped ~1s); attachments backed up live")
	// Exclude the live DB fileset from the volume backup — the consistent copy is in staging.
	// restic matches this glob against each file's absolute path.
	return []string{filepath.Join(mp, "db.sqlite3*")}, "", ""
}

// StopWindow guards the stretch during which a backup has an app stopped on purpose, here or on
// the server it runs on: an interrupt meanwhile restarts the app before the process exits (130) —
// and keeps it started, should the stop still have been under way (running says whether it runs).
// The caller stops the app after this and, when its copy is done, restarts it and calls the
// function StopWindow returned.
func StopWindow(errw io.Writer, what string, restart func() error, running func() bool) (closeWindow func()) {
	return interrupt.On(func(sig os.Signal) {
		fmt.Fprintf(errw, "\n%s: interrupted (%v) during the backup's brief stop — restarting it before exiting\n", what, sig)
		if err := interrupt.StartAgain(restart, running); err != nil {
			fmt.Fprintf(errw, "%s could NOT be started again (%v) — start it by hand\n", what, err)
		}
	})
}

// NextcloudDumpFile is the consistent Postgres dump inside the staging dir.
const NextcloudDumpFile = "nextcloud-db.sql"

// PgDumpFooter ends every complete plain-format pg_dump. A dump without it was cut short.
const PgDumpFooter = "-- PostgreSQL database dump complete"

// dumpNextcloudDB writes a consistent SQL dump of Nextcloud's database into staging — the copy a
// restore rebuilds the database from (the raw volume is read while Postgres runs, so it isn't
// guaranteed consistent). It writes to a temp file and only renames it into place once pg_dump
// succeeded, and on any failure removes the old dump: a snapshot carrying the PREVIOUS backup's
// dump would quietly restore stale data. With Nextcloud's database stopped there's nothing to
// dump (its volume is at rest, so the volume copy is consistent) and it returns nil.
func (s *Service) dumpNextcloudDB(staging string) error {
	dumpPath := filepath.Join(staging, NextcloudDumpFile)
	if s.Docker.ContainerState(layout.NextcloudDB) != "running" {
		_ = os.Remove(dumpPath)
		return nil
	}
	tmp := dumpPath + ".tmp"
	f, err := fsutil.CreateOwned(tmp, 0600)
	if err != nil {
		_ = os.Remove(dumpPath)
		return fmt.Errorf("nextcloud db dump: cannot create %s: %w", tmp, err)
	}
	user, db := s.nextcloudDBNames()
	// No -T: that's docker-compose syntax; plain `docker exec` rejects it. No TTY is needed —
	// pg_dump's stdout is redirected to the dump file below.
	c := s.Docker.Command(s.Repo.Root, "exec", layout.NextcloudDB, "pg_dump", "-U", user, db)
	c.Stdout, c.Stderr = f, s.Err
	runErr := c.Run()
	closeErr := f.Close()
	if runErr == nil && closeErr == nil && DumpComplete(tmp) {
		if err := os.Rename(tmp, dumpPath); err == nil {
			return nil
		}
	}
	_ = os.Remove(tmp)
	_ = os.Remove(dumpPath)
	if runErr == nil {
		runErr = fmt.Errorf("the dump came out incomplete")
	}
	return fmt.Errorf("nextcloud db dump failed (%v) — this snapshot has only the raw database volume", runErr)
}

// nextcloudDBNames returns the Postgres user and database from nextcloud/.env (with the defaults
// the compose file uses).
func (s *Service) nextcloudDBNames() (user, db string) {
	user, db = "nextcloud", "nextcloud"
	if kv, err := envfile.Read(s.Repo.Path(layout.NextcloudFolder, ".env")); err == nil {
		if v := kv["POSTGRES_USER"]; v != "" {
			user = v
		}
		if v := kv["POSTGRES_DB"]; v != "" {
			db = v
		}
	}
	return user, db
}

// DumpComplete reports whether a plain-format pg_dump file ends with pg_dump's completion footer.
func DumpComplete(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || fi.Size() == 0 {
		return false
	}
	tail := make([]byte, 512)
	off := fi.Size() - int64(len(tail))
	if off < 0 {
		off, tail = 0, tail[:fi.Size()]
	}
	n, _ := f.ReadAt(tail, off)
	return strings.Contains(string(tail[:n]), PgDumpFooter)
}
