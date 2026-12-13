package backup

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/Rishikesh01/homeserver/hsctl/internal/config"
	"github.com/Rishikesh01/homeserver/hsctl/internal/docker"
	"github.com/Rishikesh01/homeserver/hsctl/internal/fsutil"
	"github.com/Rishikesh01/homeserver/hsctl/internal/layout"
	"github.com/Rishikesh01/homeserver/hsctl/internal/paths"
)

// RestoreOptions are `hsctl backup restore`'s choices.
type RestoreOptions struct {
	Snapshot    string // "" = latest
	Target      string // "" = backups/restore (emptied first, deleted after a put-back)
	IntoVolumes bool   // put it back into the live stack (disaster recovery)
	Yes         bool   // skip the confirmation for IntoVolumes
}

// Restore extracts a snapshot to a folder and, with IntoVolumes, puts it back into the stack.
// Without IntoVolumes it doesn't touch live data — putting volumes back is then the manual final
// step it prints.
func (s *Service) Restore(o RestoreOptions) error {
	if err := s.Restic.Require(); err != nil {
		return err
	}
	if o.IntoVolumes {
		if err := RequireRoot("backup restore --into-volumes", "it writes Docker's volume files"); err != nil {
			return err
		}
	}
	cfg, err := s.preflight()
	if err != nil {
		return err
	}
	userTarget := strings.TrimSpace(o.Target) != ""
	target := o.Target
	if !userTarget {
		target = s.Repo.Path(paths.RestoreDir)
	}
	// Putting back from a folder that already holds files would copy those leftovers into the live
	// volumes too (restic restore only adds files). Only the default scratch folder is ours to
	// empty; a --target you chose must start out empty.
	if userTarget && o.IntoVolumes {
		if entries, err := os.ReadDir(target); err == nil && len(entries) > 0 {
			return fmt.Errorf("--target %s isn't empty — with --into-volumes, anything already in it would be "+
				"copied into the live volumes too. Use an empty folder (or leave --target off)", target)
		}
	}
	snap := o.Snapshot
	if snap == "" {
		snap = "latest"
	}
	if err := s.RequirePassword(); err != nil {
		return err
	}
	// A user-supplied --target is the operator's own directory: extract INTO it without wiping
	// (restic overlays). Only the default reusable scratch dir gets emptied first, so a prior
	// extraction there can't contaminate an --into-volumes put-back.
	if userTarget {
		if err := fsutil.MkdirAllOwned(target, 0700); err != nil {
			return err
		}
	} else if err := PrepareTarget(target); err != nil {
		return err
	}
	// With an app on another server, the restore names the snapshot by its id: the command that
	// rolls such an app back too must mean this snapshot, also after tonight's backup made a
	// newer "latest".
	label := ""
	if o.IntoVolumes && len(s.Away()) > 0 {
		if snaps, err := s.SnapshotList(); err == nil {
			if sn, err := FindSnapshot(snaps, snap); err == nil {
				snap, label = sn.ID, sn.Short
			}
		}
	}
	if err := s.Restic.Run(cfg.Repo, "restore", snap, "--target", target); err != nil {
		return err
	}
	fmt.Fprintf(s.Out, "\nExtracted snapshot %q to %s (DB dump + volume data + config files).\n", snap, target)

	if o.IntoVolumes {
		// Said whether or not it asks (the dashboard never does): what this restore leaves alone.
		s.sayAway(label, false)
		if !o.Yes {
			fmt.Fprintln(s.Out, "\n--into-volumes will STOP the stack, WIPE each data volume of the apps that run on this server, and")
			fmt.Fprintln(s.Out, "overwrite it with the snapshot's contents (Vaultwarden from its staged copy), then start the stack.")
			if !s.Ask.CanAsk() || !s.Ask.YesNo("Proceed with this destructive restore?", false) {
				fmt.Fprintln(s.Out, "aborted — the snapshot is still extracted at", target)
				return nil
			}
		}
		err := s.IntoVolumes(target)
		if err == nil {
			s.sayAway(label, true)
		}
		// The extraction holds plaintext copies of every secret and database; whether the put-back
		// worked or not, the snapshot still has it all, so the copy goes. (A --target you chose is
		// yours to keep — and so is one a refusal just pointed into, for a file to copy out.)
		var keep *AppsStateError
		if !userTarget && !errors.As(err, &keep) {
			if rerr := os.RemoveAll(target); rerr == nil {
				fmt.Fprintln(s.Out, "\nremoved the extracted copy at", target)
			}
		}
		return err
	}

	// (Docker's volumes folder, here and in the snapshot: /var/lib/docker/volumes unless Docker keeps
	// its data elsewhere.)
	live, extracted := s.liveVolumesDir(), VolumesDir(target)
	if extracted == "" {
		extracted = filepath.Join(target, "var", "lib", "docker", "volumes")
	}
	fmt.Fprintln(s.Out, "It holds plaintext copies of your data and secrets — delete it when you're done.")
	fmt.Fprintln(s.Out, "To put it back into the stack (disaster recovery), or just run `sudo hsctl backup restore --into-volumes`:")
	fmt.Fprintln(s.Out, "  1. hsctl down")
	fmt.Fprintln(s.Out, "  2. for each volume, EMPTY it first (so deleted files don't come back), then copy the snapshot's files in:")
	fmt.Fprintf(s.Out, "       sudo find %s/<name>/_data -mindepth 1 -delete\n", live)
	fmt.Fprintf(s.Out, "       sudo cp -a %s/<name>/_data/. %s/<name>/_data/\n", extracted, live)
	fmt.Fprintln(s.Out, "     (this restores the Postgres DB volume too)")
	fmt.Fprintln(s.Out, "  3. hsctl up")
	fmt.Fprintln(s.Out, "  Vaultwarden: step 2 restores its volume (attachments/keys) but NOT its DB — the")
	fmt.Fprintln(s.Out, "  consistent SQLite fileset (copied during a brief stop) is in backups/staging/vaultwarden/.")
	fmt.Fprintln(s.Out, "  Overlay it (db.sqlite3 + any -wal/-shm) onto the restored volume before step 3:")
	fmt.Fprintln(s.Out, "       cp -a <target>/.../backups/staging/vaultwarden/db.sqlite3* \\")
	fmt.Fprintf(s.Out, "            %s/vaultwarden_vw-data/_data/\n", live)
	fmt.Fprintln(s.Out, "  (If staging was skipped at backup time, the volume already includes its DB — nothing to overlay.)")
	fmt.Fprintln(s.Out, "  Nextcloud: the database volume was copied while Postgres ran; the consistent copy is the")
	fmt.Fprintln(s.Out, "  SQL dump in backups/staging/nextcloud-db.sql (`--into-volumes` rebuilds the database from it).")
	fmt.Fprintln(s.Out, "  Then, once Nextcloud runs and before any phone or computer syncs with it, tell them its data was rolled")
	fmt.Fprintln(s.Out, "  back, or they delete what the backup doesn't have (`--into-volumes` does this by itself):")
	fmt.Fprintf(s.Out, "       docker exec -u www-data %s php occ maintenance:data-fingerprint\n", layout.NextcloudApp)
	return nil
}

// liveVolumesDir is where this box's Docker keeps its volumes: /var/lib/docker/volumes unless its
// data-root is elsewhere.
func (s *Service) liveVolumesDir() string {
	if out, err := s.Docker.Output("", "info", "-f", "{{.DockerRootDir}}"); err == nil && filepath.IsAbs(strings.TrimSpace(out)) {
		return filepath.Join(strings.TrimSpace(out), "volumes")
	}
	return "/var/lib/docker/volumes"
}

// PrepareTarget makes target an empty directory before `restic restore` writes into it. restic
// restore is ADDITIVE — it won't remove files already in the target that aren't in the snapshot —
// and the default target is reused across restores. Without wiping first, leftovers from an
// earlier extraction (individual files, or a whole volume dir) would be copied into the live
// volumes by a put-back, resurrecting deleted data or even a volume not in the requested snapshot.
// Guarded so a blank/mistyped target can't wipe a system path.
func PrepareTarget(target string) error {
	clean := filepath.Clean(target)
	if clean == "" || clean == "." || clean == "/" || clean == filepath.Dir(clean) {
		return fmt.Errorf("refusing to use unsafe restore target %q", target)
	}
	if err := os.RemoveAll(clean); err != nil {
		if errors.Is(err, fs.ErrPermission) {
			return fmt.Errorf("an earlier extraction run as root is still in %s and this user can't remove it — "+
				"it holds plaintext copies of your data: sudo rm -rf %s", clean, clean)
		}
		return fmt.Errorf("clearing restore target %s: %w", clean, err)
	}
	return fsutil.MkdirAllOwned(clean, 0700)
}

// VolumesDir is the folder of an extraction that holds the snapshot's Docker volumes: Docker's
// volumes folder on the machine the backup was taken on, under target. That is
// var/lib/docker/volumes, unless Docker kept its data somewhere else there (its data-root, often
// a bigger disk): then it is the folder named volumes that holds a volume of the stack
// ("<project>_<name>/_data"). "" when the extraction has none.
func VolumesDir(target string) string {
	if def := filepath.Join(target, "var", "lib", "docker", "volumes"); fsutil.Exists(def) {
		return def
	}
	found := ""
	_ = filepath.WalkDir(target, func(path string, d fs.DirEntry, err error) error {
		if err != nil || !d.IsDir() {
			return nil
		}
		if d.Name() == "_data" {
			return filepath.SkipDir // a volume's own files: no other volumes folder is in there
		}
		if d.Name() == "volumes" && holdsStackVolume(path) {
			found = path
			return fs.SkipAll
		}
		return nil
	})
	return found
}

// holdsStackVolume reports whether dir holds a volume of the stack, the way Docker lays one out.
func holdsStackVolume(dir string) bool {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, e := range entries {
		project, _, ok := strings.Cut(e.Name(), "_")
		if ok && e.IsDir() && slices.Contains(layout.ComposeProjects, project) && fsutil.Exists(filepath.Join(dir, e.Name(), "_data")) {
			return true
		}
	}
	return false
}

// Plan is what a snapshot extracted under a target holds, worked out before anything is stopped
// or wiped.
type Plan struct {
	VolsRoot  string   // the snapshot's Docker volumes under the target (VolumesDir)
	Volumes   []string // volume names with a _data dir to put back
	VWInLoop  bool     // the Vaultwarden volume is among them
	VWStaging string   // the staged Vaultwarden DB fileset, "" when the snapshot has none
	NBStaging string   // the staged databases of NetBird's control plane, "" when the snapshot has none
	NCDump    string   // a complete Nextcloud database dump, "" if the snapshot has none
	NCVolume  string   // which Nextcloud database volume the snapshot holds, "" if none
}

// PlanRestore checks an extracted snapshot BEFORE the stack is touched: a snapshot that can't be
// used must leave the running stack alone. It finds the staged databases wherever the backup was
// taken — the snapshot stores the repo's absolute path at backup time, which differs on a new
// machine or a moved repo — refuses a snapshot whose Vaultwarden volume came without its database
// (instead of restoring an empty password vault and calling it a success), and refuses one whose
// Nextcloud database only exists in the pre-Postgres-18 volume.
func PlanRestore(target string) (Plan, error) {
	p := Plan{VolsRoot: VolumesDir(target)}
	if p.VolsRoot == "" {
		return p, fmt.Errorf("no volume data found in the snapshot (looked under %s for Docker's volumes folder) — nothing was changed", target)
	}
	entries, err := os.ReadDir(p.VolsRoot)
	if err != nil {
		return p, fmt.Errorf("no volume data found in the snapshot (looked for %s): %w — nothing was changed", p.VolsRoot, err)
	}
	for _, e := range entries {
		if e.IsDir() && fsutil.Exists(filepath.Join(p.VolsRoot, e.Name(), "_data")) {
			p.Volumes = append(p.Volumes, e.Name())
		}
	}
	p.VWInLoop = slices.Contains(p.Volumes, layout.VaultwardenVolume)
	if staging := findStaging(target, p.VolsRoot); staging != "" {
		if d := filepath.Join(staging, "vaultwarden"); fsutil.Exists(d) {
			p.VWStaging = d
		}
		if d := filepath.Join(staging, NetBirdStaging); fsutil.Exists(d) {
			p.NBStaging = d
		}
		// An older hsctl could leave a truncated dump behind; only a complete one is trusted.
		if d := filepath.Join(staging, NextcloudDumpFile); DumpComplete(d) {
			p.NCDump = d
		}
	}
	for _, v := range layout.NextcloudDBVolumes {
		if slices.Contains(p.Volumes, v) {
			p.NCVolume = v
			break
		}
	}
	if p.NCVolume != "" && p.NCVolume != layout.NextcloudDBVolumes[0] {
		// A snapshot from before the move to Postgres 18: its database is in a volume this stack no
		// longer runs, in a format Postgres 18 can't open. Putting it back would report success
		// and leave Nextcloud on an empty database.
		return p, fmt.Errorf("the snapshot's Nextcloud database is in the old %s volume (Postgres before 18), "+
			"which this stack no longer uses — restore it by hand: see docs/restore.md "+
			"(Restore by hand); nothing was changed", p.NCVolume)
	}
	if len(p.Volumes) == 0 && p.VWStaging == "" {
		return p, fmt.Errorf("the snapshot holds no volume data under %s — nothing was changed", p.VolsRoot)
	}
	if p.VWInLoop && !fsutil.Exists(filepath.Join(p.VolsRoot, layout.VaultwardenVolume, "_data", "db.sqlite3")) &&
		(p.VWStaging == "" || !fsutil.Exists(filepath.Join(p.VWStaging, "db.sqlite3"))) {
		return p, fmt.Errorf("the snapshot has Vaultwarden's files but not its database (no db.sqlite3 in the " +
			"volume and no staged copy under backups/staging/vaultwarden) — refusing to restore an empty " +
			"password vault; nothing was changed")
	}
	return p, nil
}

// findStaging returns the directory under target that holds the backup's staged databases
// (…/backups/staging: Vaultwarden's SQLite fileset and Nextcloud's dump), wherever the repo lived
// when the backup was taken. The volume tree, volsRoot ("" when there is none), is skipped: it's
// big, and staging is never inside it.
func findStaging(target, volsRoot string) string {
	suffix := string(filepath.Separator) + filepath.Join("backups", "staging")
	found := ""
	_ = filepath.WalkDir(target, func(path string, d fs.DirEntry, err error) error {
		if err != nil || !d.IsDir() {
			return nil
		}
		if path == volsRoot {
			return filepath.SkipDir
		}
		if strings.HasSuffix(path, suffix) {
			found = path
			return fs.SkipAll
		}
		return nil
	})
	return found
}

// IntoVolumes is the automated disaster-recovery put-back: given an already-extracted snapshot
// under target, it writes every backed-up volume's data back into the live Docker volumes and
// brings the stack up. DESTRUCTIVE — it stops the stack and wipes each target volume before
// copying. This is the one-command form of the manual steps Restore prints, including the
// Vaultwarden special case (its database is in staging, not in its volume).
func (s *Service) IntoVolumes(target string) (err error) {
	plan, err := PlanRestore(target)
	if err != nil {
		return err
	}
	if err := s.checkAppsState(target, plan.VolsRoot); err != nil {
		return err
	}
	// An app that runs on another server isn't part of this: the copy of its data on this box is
	// the backups' own, kept in step with the app by the nightly fetch. Rolled back here it would
	// pass, in the next snapshot that can't reach the app's server, for the app's last good data.
	// Its volumes, its staged database and the mark of an incomplete copy stay as they are.
	away := s.Away()
	for _, app := range layout.Apps() {
		if away[app] == "" {
			continue
		}
		var left []string
		plan, left = plan.without(app)
		if len(left) > 0 {
			fmt.Fprintf(s.Out, "\nleft as they are (%s runs on %s): %s\n", app, away[app], strings.Join(left, " "))
		}
	}
	if len(plan.Volumes) == 0 && plan.VWStaging == "" {
		return fmt.Errorf("the snapshot holds nothing to put back on this server: what it has belongs to apps that run " +
			"on another one (hsctl apps where) — nothing was changed")
	}
	fmt.Fprintf(s.Out, "\nputting back %d volume(s): %s\n", len(plan.Volumes), strings.Join(plan.Volumes, " "))
	// Nextcloud's phones and computers must learn that its data was rolled back, before any of them
	// syncs with it (NewDataFingerprint): done to the extracted copy, so nothing live is touched yet.
	told, tellErr := plan.NewDataFingerprint()
	if tellErr != nil {
		fmt.Fprintln(s.Err, "\n"+FingerprintAdvice(tellErr))
	}

	// From the first volume wiped until every one is back, the volumes aren't the stack's data: the
	// mark keeps a backup from pruning older snapshots behind one taken of them (RestoreMark).
	mark := RestoreMark(s.Repo)
	if err := fsutil.MkdirAllOwned(s.Repo.Path(paths.Backups), 0755); err != nil {
		return fmt.Errorf("%w — nothing was changed", err)
	}
	if err := fsutil.WritePrivate(mark, "a restore into the volumes was under way: until one goes through, the volumes "+
		"on this server may be part old, part restored\n"); err != nil {
		return fmt.Errorf("%w — nothing was changed", err)
	}
	fmt.Fprintln(s.Out, "\n== stopping the stack ==")
	if err := s.Stack.Down(false, false); err != nil {
		_ = os.Remove(mark) // no volume was touched
		return fmt.Errorf("stack down: %w", err)
	}
	// From here on the stack is down. If anything fails, say exactly what was and wasn't put back,
	// and bring Caddy up so the dashboard — the only way in from the LAN — shows the failure.
	var done []string
	restoredAll := false
	defer func() {
		if err == nil {
			return
		}
		if restoredAll {
			fmt.Fprintln(s.Err, "\nEvery volume was restored, but the stack didn't fully start — see above.")
			return // Up always starts Caddy, even past a failed app
		}
		var left []string
		for _, v := range plan.Volumes {
			if !slices.Contains(done, v) {
				left = append(left, v)
			}
		}
		fmt.Fprintf(s.Err, "\nrestore failed part-way. Restored: %s. NOT restored: %s.\n", listOrNone(done), listOrNone(left))
		fmt.Fprintln(s.Err, restoreMarkAdvice(mark))
		fmt.Fprintln(s.Err, "The apps are stopped. Bringing Caddy back up so the dashboard is reachable...")
		_ = s.Stack.StartProxy()
	}()

	if done, err = s.Put(plan, s.Here()); err != nil {
		return err
	}
	restoredAll = true
	if rerr := os.Remove(mark); rerr != nil && !os.IsNotExist(rerr) {
		fmt.Fprintf(s.Err, "\nevery volume was restored, but %s couldn't be removed (%v): delete it, or the backups keep "+
			"every old snapshot and report a restore that broke off\n", mark, rerr)
	}
	if told {
		fmt.Fprintln(s.Out, "\n"+FingerprintNote)
	}
	fmt.Fprintf(s.Out, "\nrestored %d volume(s). starting the stack...\n\n== starting the stack ==\n", len(done))
	if err := s.Stack.Up(); err != nil {
		return err
	}
	if tellErr != nil {
		fmt.Fprintln(s.Err, "\n"+FingerprintAdvice(tellErr))
	}
	return nil
}

// NextcloudHTMLVolume is Nextcloud's own folder (its code, apps and settings: config/config.php).
const NextcloudHTMLVolume = "nextcloud_nc-html"

// FingerprintNote says what NewDataFingerprint did, once it is put back.
const FingerprintNote = "nextcloud: its phones and computers are told this is a restored backup (a new data fingerprint). At their " +
	"next sync, files they have that the backup doesn't are uploaded again instead of deleted from them, and a file that " +
	"differs asks which copy to keep."

// FingerprintAdvice is what to do when NewDataFingerprint couldn't be done: by hand, once Nextcloud
// runs, before its phones and computers sync.
func FingerprintAdvice(err error) string {
	return fmt.Sprintf("!! nextcloud: its phones and computers could NOT be told that its data is a restored backup (%v). Until they "+
		"are, their next sync deletes from them every file the backup doesn't have, and overwrites newer edits with the "+
		"backup's. As soon as Nextcloud runs, and before they sync, run this on the machine it runs on:\n"+
		"   docker exec -u www-data %s php occ maintenance:data-fingerprint", err, layout.NextcloudApp)
}

// NewDataFingerprint gives the Nextcloud in a plan a new data fingerprint, in the extracted copy
// of its settings (config.php) that is about to be put back: what `occ maintenance:data-fingerprint`
// does, done before Nextcloud starts, so that no client syncs in between. A client that sees a new
// fingerprint knows the server's data was rolled back: it uploads again what the server lacks and
// asks about what differs. Without it the server's older data wins — files made since the backup
// are deleted from every synced device, and newer edits overwritten — which is the one way a
// restore could lose more than what the backup missed.
//
// It reports whether the plan has a Nextcloud to tell; one not installed yet in the snapshot has
// no settings and no clients. The new entry goes last in the array, so it wins over an older one
// (Nextcloud tidies the file up the next time it writes it).
func (p Plan) NewDataFingerprint() (bool, error) {
	if !slices.Contains(p.Volumes, NextcloudHTMLVolume) {
		return false, nil
	}
	path := filepath.Join(p.VolsRoot, NextcloudHTMLVolume, "_data", "config", "config.php")
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	text := strings.TrimRight(string(b), " \t\r\n")
	end := ""
	for _, e := range []string{");", "];"} {
		if strings.HasSuffix(text, e) {
			end = e
		}
	}
	if end == "" || !strings.Contains(text, "$CONFIG") {
		return false, fmt.Errorf("its settings file isn't laid out the way Nextcloud writes it")
	}
	head := strings.TrimRight(strings.TrimSuffix(text, end), " \t\r\n")
	if !strings.HasSuffix(head, ",") && !strings.HasSuffix(head, "(") && !strings.HasSuffix(head, "[") {
		head += ","
	}
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		return false, err
	}
	// (Written in place: the file keeps its owner and mode, which Nextcloud checks.)
	out := fmt.Sprintf("%s\n  'data-fingerprint' => '%x',\n%s\n", head, id, end)
	if err := os.WriteFile(path, []byte(out), 0); err != nil {
		return false, err
	}
	return true, nil
}

// RestoreMark is the file that says a restore into the volumes was begun and didn't go through:
// some volume on this box may be wiped, or part old and part restored. IntoVolumes makes it before
// it stops the stack and removes it once every volume is back. While it's there a backup still
// takes its snapshot, but says so and prunes nothing — here or on the replica: the snapshot it just
// took may be of the wreck, and the older ones are then the only good ones.
func RestoreMark(repo paths.Repo) string { return repo.Path(paths.Backups, "restore-in-progress") }

// restoreMarkAdvice is what to do about a restore that broke off.
func restoreMarkAdvice(mark string) string {
	return fmt.Sprintf("Until a restore goes through, the backups prune nothing. Run the restore again once what stopped it is "+
		"fixed: sudo hsctl backup restore <snapshot> --into-volumes. Or, if you've decided the volumes are right as they are "+
		"(you put them back by hand), delete %s", mark)
}

// pruneBlocked says why old snapshots mustn't be pruned right now, "" when they may: a restore
// that broke off, or an app on another server whose copy here a fetch left incomplete. Either way
// the newest snapshots may lack good data that only older ones hold.
func (s *Service) pruneBlocked() string {
	if mark := RestoreMark(s.Repo); fsutil.Exists(mark) {
		return "a restore into the volumes was begun and didn't go through. " + restoreMarkAdvice(mark)
	}
	for _, app := range layout.Apps() {
		if mark := IncompleteMark(s.Repo, app); fsutil.Exists(mark) {
			return fmt.Sprintf("the copy of %s's data on this server is incomplete (%s), so the newest snapshots don't hold %s: "+
				"the older ones are kept until a backup has fetched its data whole again (sudo hsctl backup run)", app, mark, app)
		}
	}
	return ""
}

// AppsStateError refuses a put-back on a box that doesn't know the snapshot's apps run elsewhere.
// The extraction is kept for it: the file to copy is in there.
type AppsStateError struct {
	Apps     []string // "<app> on <server>", as the snapshot records them
	From, To string   // the snapshot's apps.json in the extraction, and where it belongs here
}

func (e *AppsStateError) Error() string {
	return fmt.Sprintf("this snapshot was taken while %s ran on another server, and this server has no record of that: "+
		"restored like this, the stack would start a second copy of each on the data kept here, and the backups would stop "+
		"fetching the real one's. Put the snapshot's record in place first, then run the restore again:\n"+
		"  sudo mkdir -p %s && sudo cp -a %s %s\n"+
		"(the extraction is kept for that; it holds plaintext copies of your data, and the next restore replaces it). "+
		"Nothing was changed", strings.Join(e.Apps, ", "), filepath.Dir(e.To), e.From, e.To)
}

// checkAppsState refuses to put a snapshot back on a box that takes for its own an app the
// snapshot records as running on another server: a rebuilt machine whose infra/state/apps.json
// wasn't copied out of the snapshot first (docs/restore.md, Onto a new machine). Such an app is
// fine when this box records where it runs, wherever that is now — or when it isn't recorded but
// has data volumes here: it was brought home since, and its old copy deleted.
func (s *Service) checkAppsState(target, volsRoot string) error {
	from := findAppsState(target, volsRoot)
	if from == "" {
		return nil
	}
	recorded := func(path string) (map[string]string, bool) {
		var st struct {
			Apps map[string]struct {
				On string `json:"on"`
			} `json:"apps"`
		}
		b, err := os.ReadFile(path)
		if err != nil || json.Unmarshal(b, &st) != nil {
			return nil, false
		}
		out := map[string]string{}
		for app, a := range st.Apps {
			out[app] = a.On
		}
		return out, true
	}
	snap, ok := recorded(from)
	if !ok {
		return nil // nothing to learn from it
	}
	to := s.Repo.Path(paths.AppsState)
	here, haveFile := recorded(to)
	var all []string
	if haveFile {
		all, _ = s.Docker.Volumes()
	}
	var missing []string
	for _, app := range layout.Apps() {
		on := snap[app]
		if on == "" || on == config.OnHomeserver {
			continue
		}
		if _, known := here[app]; known {
			continue
		}
		if haveFile && len(AppVolumes(all, app)) > 0 {
			continue
		}
		missing = append(missing, app+" on "+on)
	}
	if len(missing) == 0 {
		return nil
	}
	return &AppsStateError{Apps: missing, From: from, To: to}
}

// findAppsState returns the snapshot's infra/state/apps.json under target, wherever the repo
// lived when the backup was taken; "" when the snapshot has none. volsRoot is skipped as in
// findStaging.
func findAppsState(target, volsRoot string) string {
	suffix := string(filepath.Separator) + filepath.FromSlash(paths.AppsState)
	found := ""
	_ = filepath.WalkDir(target, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if path == volsRoot {
				return filepath.SkipDir
			}
			return nil
		}
		if strings.HasSuffix(path, suffix) {
			found = path
			return fs.SkipAll
		}
		return nil
	})
	return found
}

// sayAway says what a put-back on this server leaves alone: the apps that run on another one, and
// the copies of their data here. snapshot is the short id of the one being restored ("" when it
// couldn't be told); done: the put-back is through.
func (s *Service) sayAway(snapshot string, done bool) {
	away := s.Away()
	if len(away) == 0 {
		return
	}
	apps := make([]string, 0, len(away))
	for app := range away {
		apps = append(apps, app)
	}
	sort.Strings(apps)
	which := "--snapshot " + snapshot
	if snapshot == "" {
		which = "--snapshot <id>   (this snapshot's id: hsctl backup list)"
	}
	verb := "is NOT rolled back by this"
	if done {
		verb = "was NOT rolled back"
	}
	fmt.Fprintln(s.Out)
	for _, app := range apps {
		fmt.Fprintf(s.Out, "!! %s runs on %s and %s: it keeps running there with the data it has, and the copy of that data on\n"+
			"   this server — the backups' own, kept in step with %s — is left as it is too.\n"+
			"   To roll %s back to this snapshot as well, bring it here from it: sudo hsctl apps move %s --to homeserver %s\n",
			app, away[app], verb, away[app], app, app, which)
	}
}

// Put writes the data a plan describes into the volumes at to, and returns the volumes it
// finished. Whatever uses those volumes there must be stopped. It is the whole of a put-back but
// the stopping and starting around it: every volume wiped and filled from the snapshot,
// Vaultwarden's database laid over its volume, and Nextcloud's rebuilt from its dump (which
// leaves Nextcloud's Postgres running at to).
func (s *Service) Put(plan Plan, to Place) (done []string, err error) {
	// Every volume is read back once it is filled and compared with the snapshot's data by
	// checksum, file by file: a copy that went wrong without saying so is never taken for the
	// app's data (and a move whose copy went wrong is undone).
	want := map[string]Sums{}
	for _, name := range plan.Volumes {
		src := filepath.Join(plan.VolsRoot, name, "_data")
		if err := to.PutVolume(name, src); err != nil {
			return done, fmt.Errorf("restore volume %s: %w", name, err)
		}
		// (Counted as put back from here: it was emptied and filled, whatever the check says.)
		done = append(done, name)
		if _, ok := to.(Summer); ok {
			sums, err := SumsOf(src)
			if err != nil {
				return done, fmt.Errorf("restore volume %s: reading the snapshot's data: %w", name, err)
			}
			want[name] = sums
			if err := verify(to, name, sums); err != nil {
				return done, fmt.Errorf("restore volume %s: %w", name, err)
			}
		}
	}
	if len(want) > 0 {
		fmt.Fprintf(s.Out, "  checked: %d volume(s) hold the snapshot's data, file by file (SHA-256)\n", len(want))
	}
	// overlaid checks a volume again after files were laid over it.
	overlaid := func(volume string, files []string) error {
		sums, ok := want[volume]
		if !ok {
			return nil
		}
		for _, f := range files {
			one, err := SumsOf(f)
			if err != nil {
				return err
			}
			sums["./"+filepath.Base(f)] = one["./."]
		}
		return verify(to, volume, sums)
	}

	// Vaultwarden — handle both snapshot layouts:
	//   - NEW: the volume (attachments/keys, no DB) was restored by the loop above; overlay the
	//     consistent db.sqlite3 fileset from staging onto it.
	//   - OLD: the whole volume lives in staging (and isn't in the volume loop) — restore it whole.
	// With no staged copy, Vaultwarden was down at backup time and its DB is in the volume itself.
	switch {
	case plan.VWInLoop && plan.VWStaging != "" && fsutil.Exists(filepath.Join(plan.VWStaging, "db.sqlite3")):
		// Overlay the whole staged fileset (main + -wal + -shm) so SQLite replays any WAL.
		var files []string
		for _, suf := range dbFilesetSuffixes {
			if f := filepath.Join(plan.VWStaging, "db.sqlite3"+suf); fsutil.Exists(f) {
				files = append(files, f)
			}
		}
		if err := to.Overlay(layout.VaultwardenVolume, files); err != nil {
			return done, fmt.Errorf("cannot overlay the Vaultwarden DB: %w", err)
		}
		if err := overlaid(layout.VaultwardenVolume, files); err != nil {
			return done, fmt.Errorf("cannot overlay the Vaultwarden DB: %w", err)
		}
		fmt.Fprintln(s.Out, "  restored vaultwarden SQLite fileset (db.sqlite3 + WAL)")
	case !plan.VWInLoop && plan.VWStaging != "":
		// Older snapshot: staging holds the entire volume.
		if err := to.PutVolume(layout.VaultwardenVolume, plan.VWStaging); err != nil {
			return done, fmt.Errorf("restore vaultwarden (legacy staging layout): %w", err)
		}
		done = append(done, layout.VaultwardenVolume)
	}

	// NetBird's control plane: its databases were copied while it was stopped, and left out of the
	// volume in the snapshot.
	if plan.NBStaging != "" && slices.Contains(plan.Volumes, layout.NetBirdVolume) {
		files, _ := filepath.Glob(filepath.Join(plan.NBStaging, "*"))
		if err := to.Overlay(layout.NetBirdVolume, files); err != nil {
			return done, fmt.Errorf("cannot put back the control plane's databases: %w", err)
		}
		if err := overlaid(layout.NetBirdVolume, files); err != nil {
			return done, fmt.Errorf("cannot put back the control plane's databases: %w", err)
		}
		fmt.Fprintln(s.Out, "  restored the control plane's databases")
	}

	// Rebuild Nextcloud's database from the consistent dump (the raw volume was copied live) — only
	// into the volume the compose file actually runs on.
	if plan.NCDump != "" && plan.NCVolume == layout.NextcloudDBVolumes[0] {
		fmt.Fprintln(s.Out, "\n== nextcloud database ==")
		if err := s.restoreNextcloudDB(to, plan); err != nil {
			return done, err
		}
	}
	return done, nil
}

// Place is where a snapshot's data is put back: this box's Docker (Here), or another machine an
// app is moved to. The put-back itself (Put) is the same on both.
type Place interface {
	// Docker runs `docker <args>` in the compose folder dir there ("" for no folder in particular).
	Docker(dir string, stdin io.Reader, stdout, stderr io.Writer, args ...string) error
	// EnsureNetwork creates the Docker network there unless it exists.
	EnsureNetwork(name string) error
	// PutVolume makes sure the volume exists, empties it, and copies the contents of the folder
	// src (on this box) into it, owners and modes kept.
	PutVolume(name, src string) error
	// Overlay copies files (on this box) into the volume's top folder, owned like the volume.
	Overlay(volume string, files []string) error
}

// Here is this box as the place a snapshot is put back.
func (s *Service) Here() Place { return here{s} }

type here struct{ s *Service }

func (h here) Docker(dir string, stdin io.Reader, stdout, stderr io.Writer, args ...string) error {
	c := h.s.Docker.Command(h.s.Repo.Path(dir), args...)
	c.Stdin, c.Stdout, c.Stderr = stdin, stdout, stderr
	return c.Run()
}

func (h here) EnsureNetwork(name string) error { return h.s.Docker.EnsureNetwork(name) }

// PutVolume makes sure the named volume exists, wipes it, and copies src/. into it.
func (h here) PutVolume(name, src string) error {
	s := h.s
	if _, err := s.Docker.Output(s.Repo.Root, "volume", "create", name); err != nil { // no-op if it already exists
		return fmt.Errorf("create volume: %w", err)
	}
	mp, err := s.Docker.VolumeMountpoint(name)
	if err != nil {
		return err
	}
	if err := fsutil.WipeDirContents(mp); err != nil {
		return fmt.Errorf("wipe live volume: %w", err)
	}
	if err := fsutil.CopyContents(src, mp, s.Err); err != nil {
		return fmt.Errorf("copy restored data: %w", err)
	}
	fmt.Fprintf(s.Out, "  restored %s\n", name)
	return nil
}

// Sums reads back what the volume holds.
func (h here) Sums(volume string) (Sums, error) {
	mp, err := h.s.Docker.VolumeMountpoint(volume)
	if err != nil {
		return nil, err
	}
	return SumsOf(mp)
}

// Overlay copies files into the volume, owned like the volume they land in (a staged copy belongs
// to the admin, not the container).
func (h here) Overlay(volume string, files []string) error {
	mp, err := h.s.Docker.VolumeMountpoint(volume)
	if err != nil {
		return err
	}
	uid, gid, ok := fsutil.OwnerOf(mp)
	for _, f := range files {
		dst := filepath.Join(mp, filepath.Base(f))
		if err := fsutil.CopyFile(f, dst, h.s.Err); err != nil {
			return fmt.Errorf("overlay %s: %w", filepath.Base(f), err)
		}
		if ok {
			_ = os.Lchown(dst, uid, gid)
		}
	}
	return nil
}

// listOrNone joins names for a message, or says "none".
func listOrNone(names []string) string {
	if len(names) == 0 {
		return "none"
	}
	return strings.Join(names, ", ")
}

// restoreNextcloudDB rebuilds Nextcloud's database from the snapshot's consistent dump, on top of
// the just-restored raw volume (which supplies the roles and the password Nextcloud's config.php
// expects). The raw volume was copied while Postgres ran, so its tables aren't guaranteed
// consistent; the dump is. Postgres is started on its own, the database is dropped and re-created
// from the dump, and the rest of the stack starts afterwards.
//
// A raw copy may be too torn for Postgres to start on at all. The dump doesn't need it: then the
// database volume is emptied, Postgres sets up a new one, the login Nextcloud's settings use is
// made in it, and the dump goes in there. If that fails too, the raw volume is put back as it was
// in the snapshot and the restore carries on with that; only if that fails as well — the database
// volume left wiped or half-imported — is it an error.
func (s *Service) restoreNextcloudDB(to Place, plan Plan) error {
	volume, rawVolume := plan.NCVolume, filepath.Join(plan.VolsRoot, plan.NCVolume, "_data")
	why, cause := s.rebuildNextcloudDB(to, plan.NCDump, nil)
	if cause == nil {
		fmt.Fprintln(s.Out, "  rebuilt the nextcloud database from its consistent dump")
		return nil
	}
	fmt.Fprintf(s.Err, "  nextcloud db: couldn't rebuild it on the snapshot's database files (%s: %v) — trying again on a new, empty database\n", why, cause)
	why2, cause2 := s.rebuildOnEmptyNextcloudDB(to, plan)
	if cause2 == nil {
		fmt.Fprintln(s.Out, "  rebuilt the nextcloud database from its consistent dump, in a new database")
		return nil
	}
	fmt.Fprintf(s.Err, "  nextcloud db: couldn't rebuild it in a new database either (%s: %v) — using the raw volume copy instead\n", why2, cause2)
	_, _ = combined(to, layout.NextcloudFolder, "compose", "stop", layout.NextcloudDBSvc)
	if err := to.PutVolume(volume, rawVolume); err != nil {
		return fmt.Errorf("nextcloud database: rebuilding it from the dump failed (%s: %v; in a new database: %s: %v), and putting the "+
			"snapshot's raw database volume back failed too: %w", why, cause, why2, cause2, err)
	}
	fmt.Fprintln(s.Err, "  nextcloud db: restored from the raw volume copy (taken while Postgres ran — check Nextcloud once it's up)")
	return nil
}

// rebuildOnEmptyNextcloudDB empties Nextcloud's database volume, lets Postgres set up a new one,
// and rebuilds the database from the dump in there (rebuildNextcloudDB). On failure it says which
// step failed and why.
func (s *Service) rebuildOnEmptyNextcloudDB(to Place, plan Plan) (step string, err error) {
	login, err := nextcloudLogin(plan)
	if err != nil {
		return "read the database login from Nextcloud's settings", err
	}
	// An empty folder like the volume's own in the snapshot: putting it in gives the volume its
	// owner and mode too, and Postgres, which sets a new database up in a folder inside it, must be
	// let in (a temporary folder is root's alone).
	empty, err := os.MkdirTemp("", "hsctl-empty-")
	if err != nil {
		return "empty the database volume", err
	}
	defer os.RemoveAll(empty)
	if err := sameOwnerAndMode(empty, filepath.Join(plan.VolsRoot, plan.NCVolume, "_data")); err != nil {
		return "empty the database volume", err
	}
	_, _ = combined(to, layout.NextcloudFolder, "compose", "stop", layout.NextcloudDBSvc)
	if err := to.PutVolume(plan.NCVolume, empty); err != nil {
		return "empty the database volume", err
	}
	return s.rebuildNextcloudDB(to, plan.NCDump, &login)
}

// sameOwnerAndMode gives dir the owner and mode of like.
func sameOwnerAndMode(dir, like string) error {
	fi, err := os.Stat(like)
	if err != nil {
		return err
	}
	if uid, gid, ok := fsutil.OwnerOf(like); ok {
		if err := os.Chown(dir, uid, gid); err != nil {
			return err
		}
	}
	return os.Chmod(dir, fi.Mode()&(fs.ModePerm|fs.ModeSticky|fs.ModeSetgid|fs.ModeSetuid))
}

// dbLogin is a Postgres login: a user and its password.
type dbLogin struct{ User, Password string }

// nextcloudLogin reads the login Nextcloud connects to its database with out of its settings
// (config.php) in a plan. Nextcloud usually makes a login of its own when it's installed
// (oc_<admin>), with a password only its settings hold — and the dump doesn't carry logins, so a
// new database needs it made again, or Nextcloud can't get in and the dump's tables have no owner.
func nextcloudLogin(plan Plan) (dbLogin, error) {
	path := filepath.Join(plan.VolsRoot, NextcloudHTMLVolume, "_data", "config", "config.php")
	b, err := os.ReadFile(path)
	if err != nil {
		return dbLogin{}, err
	}
	get := func(key string) (string, bool) {
		m := regexp.MustCompile(`'`+key+`'\s*=>\s*'((?:[^'\\]|\\.)*)'`).FindAllStringSubmatch(string(b), -1)
		if len(m) == 0 {
			return "", false
		}
		// The last one counts, as in PHP; a single-quoted string only escapes ' and \.
		return strings.NewReplacer(`\'`, `'`, `\\`, `\`).Replace(m[len(m)-1][1]), true
	}
	user, ok1 := get("dbuser")
	pass, ok2 := get("dbpassword")
	if !ok1 || !ok2 || user == "" {
		return dbLogin{}, fmt.Errorf("no dbuser and dbpassword in %s", path)
	}
	return dbLogin{User: user, Password: pass}, nil
}

// combined runs a docker command at a place and returns everything it printed.
func combined(to Place, dir string, args ...string) (string, error) {
	var out bytes.Buffer
	err := to.Docker(dir, nil, &out, &out, args...)
	return out.String(), err
}

// rebuildNextcloudDB starts Postgres alone, drops Nextcloud's database and imports the dump. On
// a new database, login is the one Nextcloud's settings use: it is made (or given that password)
// first. On failure it says which step failed and why.
func (s *Service) rebuildNextcloudDB(to Place, dump string, login *dbLogin) (step string, err error) {
	user, db := s.nextcloudDBNames()
	if err := to.EnsureNetwork(layout.EdgeNetwork); err != nil {
		return "network", err
	}
	if out, err := combined(to, layout.NextcloudFolder, "compose", "up", "-d", layout.NextcloudDBSvc); err != nil {
		return "start postgres", fmt.Errorf("%v: %s", err, strings.TrimSpace(out))
	}
	// NOT pg_isready, nor any query alone: setting up a new database, Postgres first runs a
	// temporary server that answers on its socket too, and stops it again. That one listens on no
	// address; the real one on every address.
	ready := func() bool {
		var out bytes.Buffer
		err := to.Docker("", nil, &out, io.Discard, "exec", layout.NextcloudDB, "psql", "-U", user, "-d", "postgres", "-tAc",
			"select current_setting('listen_addresses')")
		return err == nil && strings.TrimSpace(out.String()) != ""
	}
	if !docker.Wait(s.NextcloudDBWait, ready) {
		return "postgres didn't become ready", fmt.Errorf("timed out after %s", s.NextcloudDBWait)
	}
	// sql runs SQL as Postgres's own user, given on stdin: a password in it stays out of every
	// process list.
	sql := func(text string) error {
		var errOut strings.Builder
		if err := to.Docker("", strings.NewReader(text), io.Discard, &errOut, "exec", "-i", layout.NextcloudDB, "psql", "-q",
			"-U", user, "-d", "postgres", "-v", "ON_ERROR_STOP=1"); err != nil {
			return fmt.Errorf("%v: %s", err, strings.TrimSpace(errOut.String()))
		}
		return nil
	}
	if login != nil {
		ident := `"` + strings.ReplaceAll(login.User, `"`, `""`) + `"`
		pass := `'` + strings.ReplaceAll(login.Password, `'`, `''`) + `'`
		verb := "CREATE ROLE " + ident + " LOGIN CREATEDB"
		if login.User == user {
			verb = "ALTER ROLE " + ident // Postgres's own user, made with the new database
		}
		if err := sql(verb + " PASSWORD " + pass + ";"); err != nil {
			return "make Nextcloud's database login", err
		}
	}
	psql := func(text string) error {
		out, err := combined(to, "", "exec", layout.NextcloudDB, "psql", "-U", user, "-d", "postgres",
			"-v", "ON_ERROR_STOP=1", "-c", text)
		if err != nil {
			return fmt.Errorf("%v: %s", err, strings.TrimSpace(out))
		}
		return nil
	}
	if err := psql(fmt.Sprintf(`DROP DATABASE IF EXISTS "%s" WITH (FORCE)`, db)); err != nil {
		return "drop the copied database", err
	}
	if err := psql(fmt.Sprintf(`CREATE DATABASE "%s" OWNER "%s"`, db, user)); err != nil {
		return "create the database", err
	}
	f, err := os.Open(dump)
	if err != nil {
		return "open the dump", err
	}
	defer f.Close()
	var errOut strings.Builder
	if err := to.Docker("", f, io.Discard, &errOut, "exec", "-i", layout.NextcloudDB, "psql", "-q", "-U", user, "-d", db, "-v", "ON_ERROR_STOP=1"); err != nil {
		return "import the dump", fmt.Errorf("%v: %s", err, strings.TrimSpace(errOut.String()))
	}
	return "", nil
}
