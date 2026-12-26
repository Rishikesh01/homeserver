package relocate

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/Rishikesh01/homeserver/hsctl/internal/backup"
	"github.com/Rishikesh01/homeserver/hsctl/internal/config"
	"github.com/Rishikesh01/homeserver/hsctl/internal/infra"
	"github.com/Rishikesh01/homeserver/hsctl/internal/interrupt"
	"github.com/Rishikesh01/homeserver/hsctl/internal/layout"
	"github.com/Rishikesh01/homeserver/hsctl/internal/paths"
)

// A move takes the apps, all of them together, from this box to one server or from a server back
// to this box. It is kept as plain as it can be:
//
//  1. Everything that can refuse does so before anything is touched.
//  2. The apps are stopped where they run and backed up once, as they are at that moment.
//  3. Each is restored at the new place from that snapshot and started there.
//  4. The record of where the apps run is written, once. That write is the move: before it the
//     apps are where they were, after it they are at the new place.
//  5. Things are made to match the record (settle): the names lead to where the apps run, and
//     what is left of them anywhere else is stopped and removed.
//
// A failure, or Ctrl-C, before step 4 removes what was made at the new place and starts the apps
// again where they were. Whatever goes wrong after it — the power included — is put right by
// running the same command again: with every app on record at the place asked for, it is step 5
// alone, which can be repeated as often as it takes. There are no old copies to keep or delete,
// no move to resume or give up, and no choice of snapshot.

// MoveOptions are `hsctl apps move`'s choices.
type MoveOptions struct {
	To string // "homeserver", "vps" or a server's name
	// SourceGone brings the apps home from a server that can't be reached any more: nothing is
	// stopped or backed up there, and they come back as the newest snapshot has them.
	SourceGone bool
	// Snapshot, with SourceGone, is the snapshot they come back as when it isn't to be the newest
	// (one that lacks an app's data, say). Any other move takes its own.
	Snapshot string
	// Confirm is what the operator typed for a move that gives data up (see Move).
	Confirm string
}

// diskHeadroom is what a destination needs free beyond the apps' data: their images.
const diskHeadroom = 2 << 30

// scratch is where an app's share of a snapshot is extracted for a move (under backups/, which
// git ignores). It holds plaintext copies of the app's data and is deleted when the move ends.
func (s *Service) scratch() string { return s.Repo.Path(paths.Backups, "move") }

// Group lists the apps that move: every app but the ones that stay at home (Pi-hole) and the
// ones switched off, in the stack's order. They move together or not at all.
func (s *Service) Group() []string { return group(s.Store.Loaded()) }

func group(cfg config.Settings) []string {
	var out []string
	for _, a := range layout.Apps() {
		if layout.HomeOnly[a] == "" && !cfg.IsDisabled(a) {
			out = append(out, a)
		}
	}
	return out
}

// Move takes the apps to o.To (see the top of this file). With every app there already on
// record, it only makes things match the record.
//
// A move with SourceGone gives data up — whatever was written to the apps on the lost server
// after the snapshot they come back as — and asks for a typed word first (an *infra.ConfirmError).
func (s *Service) Move(o MoveOptions) error {
	to := strings.TrimSpace(o.To)
	cfg, st := s.Store.Loaded(), s.LoadState()
	if st.unreadable != nil {
		return Check(s.Repo)
	}
	if to == "" {
		return errors.New("say where to: --to <server>, --to vps or --to homeserver (the servers: hsctl server list)")
	}
	apps := group(cfg)
	if len(apps) == 0 {
		return errors.New("no app that can be moved is switched on")
	}
	var todo, froms []string
	for _, app := range apps {
		at := st.Apps[app].place()
		if at == to {
			continue
		}
		if at != Home && to != Home {
			return fmt.Errorf("%s runs on %s. The apps move between this server and one other machine: bring them home first "+
				"(sudo hsctl apps move --to homeserver), then move them to %s", app, at, to)
		}
		todo = append(todo, app)
		if !slices.Contains(froms, at) {
			froms = append(froms, at)
		}
	}
	if n := len(slices.DeleteFunc(slices.Clone(froms), func(p string) bool { return p == Home })); n > 1 || preview(s.Repo) {
		return errPreview(s.Repo)
	}
	switch {
	case to != Home && !cfg.VPN:
		return errors.New("remote access isn't set up, so the apps couldn't be reached anywhere but here — set it up first: hsctl controlplane setup")
	case o.Snapshot != "" && !o.SourceGone:
		return errors.New("a move takes its own backup of the apps as they are now, and restores that. --snapshot only goes with " +
			"--source-gone, when the apps' server can't be asked any more")
	case o.SourceGone && to != Home:
		return errors.New("--source-gone brings the apps home from a server that can't be reached any more: it goes with --to homeserver")
	case o.SourceGone && len(todo) == 0:
		return errors.New("--source-gone is for apps on a server that can't be reached any more; they run here")
	}
	// On a server the apps are backed up by that server, into the repository this box uses: it
	// has to be one both reach.
	if away := to != Home || slices.ContainsFunc(froms, func(p string) bool { return p != Home }); away && !o.SourceGone {
		if err := s.Backup.Shared(); err != nil {
			return err
		}
	}
	confirm := strings.TrimSpace(o.Confirm)
	// From a lost server the apps come back as a snapshot has them: which one is settled, and
	// said, before the operator agrees to it.
	var gone backup.Snapshot
	degraded := ""
	if o.SourceGone {
		snaps, err := s.Backup.SnapshotList()
		if err != nil {
			return err
		}
		if o.Snapshot != "" {
			gone, err = backup.FindSnapshot(snaps, o.Snapshot)
		} else if newest, ok := backup.NewestHolding(snaps, todo...); ok {
			// The newest that holds the apps: the last one their server took of them, or this
			// box's from when they still ran here. Not this box's of a later night, which leaves them out.
			gone = newest
		} else {
			gone, err = backup.FindSnapshot(snaps, "")
		}
		if err != nil {
			return err
		}
		// A snapshot the server saved with problems isn't taken unasked: a database in it — the
		// passwords' — may not open.
		if all, ok := backup.NewestOfApps(snaps); ok && all.Degraded() && all.Time.After(gone.Time) {
			degraded = fmt.Sprintf(". The newest backup %s took (%s, %s) is NOT the one used: it was saved with problems, and a database in it "+
				"may not open. To take it all the same, name it: --snapshot %s", all.Host, all.Short, when(all), all.Short)
		}
		if gone.Degraded() {
			degraded = fmt.Sprintf(". Snapshot %s was saved with problems: a database in it may have been copied while it was written to, "+
				"and may not open", gone.Short)
		}
	}
	if o.SourceGone && confirm != froms[0] {
		return &infra.ConfirmError{Want: froms[0], Losses: []string{fmt.Sprintf(
			"Bring %s home as snapshot %s has them, taken %s (another one: --snapshot <id>, from hsctl backup list), without %s. "+
				"Whatever was written to them on %s after that snapshot is NOT in it, and is given up. If %s can still be reached, "+
				"leave --source-gone out: the apps are then backed up as they are now%s",
			strings.Join(todo, ", "), gone.Short, when(gone), strings.Join(froms, " or "), strings.Join(froms, " and "), strings.Join(froms, " or "), degraded)}}
	}
	if len(todo) == 0 {
		s.say("The apps are on record as running on %s. Making sure that is how things are:", placeWords(to))
		err := s.settle(cfg, apps, true)
		if to == Home && !s.ownBackupHolds(apps) {
			// A move home that was cut off after its record never got to this.
			s.backUpHome(apps)
		}
		return err
	}

	// Both ends: where the apps are (they're stopped there, and say which volumes they have), and
	// where they go, which must be reachable and fit to run them.
	var closers []func()
	defer func() {
		for _, done := range closers {
			done()
		}
	}()
	srcs := map[string]*site{}
	if !o.SourceGone {
		for _, from := range froms {
			srv, err := s.lookup(st, from)
			if from != Home && err != nil {
				return err
			}
			x, done, err := s.open(from, srv, false)
			if err != nil {
				return fmt.Errorf("%w\n(if that server is gone for good, bring the apps home without it: sudo hsctl apps move --to homeserver --source-gone)", err)
			}
			closers = append(closers, done)
			srcs[from] = x
		}
	}
	// Where each app runs before the move: the record changes under it at the end.
	was := map[string]string{}
	for app, a := range st.Apps {
		was[app] = a.place()
	}
	from := func(app string) string {
		if p := was[app]; p != "" {
			return p
		}
		return Home
	}
	src := func(app string) *site { return srcs[from(app)] }
	var dstSrv Server
	if to != Home {
		var err error
		if dstSrv, err = s.destination(st, to); err != nil {
			return err
		}
	}
	dst, done, err := s.open(to, dstSrv, true)
	if err != nil {
		return err
	}
	closers = append(closers, done)
	// The names have to be able to follow the apps: a token or a place on the VPN that's missing
	// is said now, not after the apps have been stopped and copied.
	if s.Publish != nil {
		if err := s.Publish.Ready(to); err != nil {
			return err
		}
	}
	// What is at the new place under the apps' names already: someone else's is never written
	// over, and what an earlier move of hsctl's left there (its marker says so) is cleared first.
	leftover, want := map[string]bool{}, map[string][]string{}
	for _, app := range todo {
		if leftover[app], err = dst.claim(app); err != nil {
			return err
		}
		var all []string
		if x := src(app); x != nil {
			if all, err = x.allVolumes(app); err != nil {
				return err
			}
		} else {
			// Its server is gone, so it can't say which volumes the app has. The copy on this box
			// can, and so can the app's compose file: a snapshot that lacks them is refused, not
			// "restored" into an app that starts with nothing.
			all, _ = s.home().allVolumes(app)
			all = append(all, s.declaredVolumes(app)...)
		}
		want[app] = backup.AppVolumes(all, app)
	}

	// Told to stop (Ctrl-C, the terminal closing), the move isn't cut off inside a step: it
	// finishes the one under way and undoes itself the way it does after a failure. The handler
	// only waits for that, so that the process doesn't exit under it.
	var watch interrupt.Watch
	ended := make(chan struct{})
	defer close(ended)
	defer s.onInterrupt(func(sig os.Signal) {
		fmt.Fprintf(s.Err, "\nthe move was interrupted (%v): the step under way is finished first (copying a large app takes a while), "+
			"then the move is undone — unless it was through already…\n", sig)
		watch.Raise()
		interrupt.Settle(ended)
	})()
	s.moving = map[string]bool{}
	for _, app := range todo {
		s.moving[app] = true
	}
	defer func() { s.moving = nil }()

	// stopped are the apps the move has stopped where they run, made the ones it has begun to
	// make at the new place. A failure puts both back.
	var stopped, made []string
	jobMade := false
	fail := func(err error) error {
		_ = os.RemoveAll(s.scratch())
		var bad []string
		if jobMade {
			// The backup job put at the new place, and the key it was given for the repository.
			if uerr := dst.removeJob(); uerr != nil {
				bad = append(bad, fmt.Sprintf("the backup job made on %s couldn't be removed (%v)", to, uerr))
			}
			if uerr := s.Backup.KeepKeys(froms...); uerr != nil {
				bad = append(bad, fmt.Sprintf("the key %s was given for the backup repository couldn't be taken away (%v)", to, uerr))
			}
		}
		for i := len(made) - 1; i >= 0; i-- {
			app := made[i]
			// On this box the volumes stay, part old and part new: the app doesn't run on them, and
			// no backup takes them while it is on record elsewhere.
			undo := dst.down
			if dst.m != nil {
				undo = dst.remove
			}
			if uerr := undo(app); uerr != nil {
				bad = append(bad, fmt.Sprintf("what was made of %s on %s couldn't be removed (%v)", app, placeWords(to), uerr))
			}
		}
		// The nightly backups that waited for the move go on.
		dst.releaseJob()
		for _, x := range srcs {
			x.releaseJob()
		}
		for _, app := range stopped {
			if uerr := src(app).up(app); uerr != nil {
				at := from(app)
				bad = append(bad, fmt.Sprintf("%s was stopped on %s for the move and could NOT be started there again (%v) — start it: %s",
					app, placeWords(at), uerr, startHint(at, app)))
			}
		}
		if len(bad) == 0 {
			if to == Home {
				return fmt.Errorf("%w\n\nNothing was moved: the apps run where they did before. What this server holds of them is unfinished and unused; the same command again replaces it", err)
			}
			return fmt.Errorf("%w\n\nNothing was moved: the apps run where they did before, and what was made on %s is removed", err, placeWords(to))
		}
		return fmt.Errorf("%w\n\nNothing was moved, and the apps are still on record where they were. But:\n  - %s\n"+
			"Once what stopped it is fixed, the same command again starts over", err, strings.Join(bad, "\n  - "))
	}
	halted := func() error {
		if watch.Stopped() {
			return fail(interrupt.ErrStopped)
		}
		return nil
	}

	// What goes on a server says whose it is: this homeserver needs its name for that. It is made
	// here, with every refusal behind: a move that is refused leaves the record as it was.
	if st.ID == "" {
		if err := s.saveState(s.LoadState()); err != nil {
			return fail(err)
		}
		st.ID = s.LoadState().ID
	}
	// The new place backs the apps up itself from tonight on. Its job is put there before anything
	// is stopped: a server that can't open the repository is no place to move the apps to.
	// It is put there anew even when one is there: a job left from an earlier stay holds a key
	// that was taken away since.
	if dst.m != nil {
		s.say("== the apps' own nightly backup on %s ==", to)
		// (Undone on failure, unless an app is on record there already and needs it.)
		jobMade = !slices.ContainsFunc(apps, func(app string) bool { return st.Apps[app].place() == to })
		if err := dst.deployJob(); err != nil {
			return fail(err)
		}
		if err := dst.holdJob(); err != nil {
			return fail(err)
		}
		if err := halted(); err != nil {
			return err
		}
	}

	// rest: Nextcloud's database was left running for the backup to dump.
	rest := map[string]bool{}
	var snap backup.Snapshot
	if o.SourceGone {
		snap = gone
		s.say("No backup is taken: %s can't be asked. The apps come back as they were in snapshot %s (%s).",
			strings.Join(froms, ", "), snap.Short, when(snap))
	} else {
		// The apps' server takes the backup, as it does every night: this box has none of their
		// data. It is made ready before they are stopped, not while they are down.
		if from := srcs[froms[0]]; from.m != nil {
			if err := from.readyJob(); err != nil {
				return fail(fmt.Errorf("the backup before the move failed: %w", err))
			}
			if err := halted(); err != nil {
				return err
			}
		}
		for _, app := range todo {
			s.say("== stopping %s on %s, so that nothing is written to it while it moves ==", app, placeWords(st.Apps[app].place()))
			stopped = append(stopped, app) // also when the stop fails half-way: it's started again
			if rest[app], err = src(app).quiesce(app); err != nil {
				return fail(err)
			}
			if err := halted(); err != nil {
				return err
			}
		}
		s.say("\n== a backup of the apps as they are now ==")
		// The snapshot to restore is the one this backup writes: the one that wasn't there before.
		before, err := s.Backup.SnapshotList()
		if err != nil {
			return fail(fmt.Errorf("listing the snapshots before the backup: %w", err))
		}
		if from := srcs[froms[0]]; from.m != nil {
			err = from.backUpNow()
		} else {
			err = s.backUp(todo)
		}
		if err != nil {
			return fail(fmt.Errorf("the backup before the move failed: %w", err))
		}
		after, err := s.Backup.SnapshotList()
		if err == nil {
			// The one the source took: never one the new place's own job happened to take meanwhile.
			from := froms[0]
			snap, err = justTaken(before, slices.DeleteFunc(after, func(sn backup.Snapshot) bool {
				if from == Home {
					return sn.OfApps()
				}
				return !sn.OfApps() || sn.Host != from
			}))
		}
		if err != nil {
			return fail(fmt.Errorf("finding the snapshot just taken: %w", err))
		}
		if err := halted(); err != nil {
			return err
		}
	}

	free, err := dst.free()
	if err != nil {
		return fail(err)
	}
	// tellErr: Nextcloud's phones and computers couldn't be told it comes back older (said again at the end).
	var tellErr error
	for i, app := range todo {
		s.say("\n== %s (%d of %d) on %s, out of snapshot %s (%s) ==", app, i+1, len(todo), placeWords(to), snap.Short, when(snap))
		scratch := s.scratch()
		if err := s.Backup.ExtractApp(app, snap.ID, scratch); err != nil {
			return fail(fmt.Errorf("extracting %s from snapshot %s: %w", app, snap.Short, err))
		}
		plan, err := backup.PlanApp(app, scratch, want[app])
		if err != nil {
			if o.SourceGone {
				err = fmt.Errorf("%w\nThe newest snapshot isn't always one that holds every app: name an older one with --snapshot <id> (hsctl backup list)", err)
			}
			return fail(fmt.Errorf("snapshot %s can't be used for %s: %w", snap.Short, app, err))
		}
		// Nextcloud's database ran while the backup copied its volume, so that it could be dumped.
		// The dump is the copy to move; without it only that raw, live copy is left, and a
		// database restored from one of those may not open.
		if rest[app] && app == layout.NextcloudFolder && plan.NCDump == "" {
			return fail(errNoDump)
		}
		if o.SourceGone && app == layout.NextcloudFolder && plan.NCDump == "" && snap.OfApps() {
			fmt.Fprintf(s.Err, "!! Snapshot %s has no dump of Nextcloud's database (the dump failed that night on %s): the database comes back "+
				"as its files were copied while it ran. If Nextcloud doesn't start on it, bring the apps home as an older snapshot: --snapshot <id>\n",
				snap.Short, snap.Host)
		}
		size, err := plan.Size()
		if err != nil {
			return fail(err)
		}
		if dst.m == nil {
			// On this box the extracted copy took its room just now, and the apps before this one theirs.
			if free, err = dst.free(); err != nil {
				return fail(err)
			}
		}
		fits, even := free >= size+diskHeadroom, ""
		if !fits && dst.m == nil {
			// Brought home, the data replaces the copy that's here: what that copy takes is room too.
			fits = s.fitsAtHome(free, plan, size)
			even = ". The copy of it that is here makes room as it's replaced, one volume at a time, and that isn't enough either"
		}
		if !fits {
			return fail(fmt.Errorf("%s doesn't have the room: %s's data in the snapshot is %s and its images need about %s more, "+
				"but only %s is free there%s", placeWords(to), app, Bytes(size), Bytes(diskHeadroom), Bytes(free), even))
		}
		if dst.m != nil {
			free -= size
		}
		if leftover[app] {
			s.say("clearing what an earlier move left there")
			if err := dst.remove(app); err != nil {
				return fail(err)
			}
		}
		made = append(made, app)
		if dst.m != nil {
			if err := dst.deploy(app); err != nil {
				return fail(err)
			}
		}
		// Nothing may be using the volumes while they're filled.
		if err := dst.down(app); err != nil {
			return fail(err)
		}
		// Not a backup taken of the app stopped just now: its phones and computers may hold newer
		// files than the snapshot. Nextcloud tells them (NewDataFingerprint), or their next sync
		// would delete those files from them.
		if o.SourceGone && app == layout.NextcloudFolder {
			if told, err := plan.NewDataFingerprint(); err != nil {
				tellErr = err
				fmt.Fprintln(s.Err, backup.FingerprintAdvice(err))
			} else if told {
				s.say("%s", backup.FingerprintNote)
			}
		}
		if _, err := s.Backup.Put(plan, dst.place); err != nil {
			return fail(err)
		}
		_ = os.RemoveAll(scratch) // the plaintext copy goes before the next app's is made
		if err := halted(); err != nil {
			return err
		}
		if err := dst.up(app); err != nil {
			return fail(err)
		}
		s.say("waiting for %s to answer there...", app)
		if err := dst.wait(app); err != nil {
			return fail(err)
		}
		if dst.m != nil && app == layout.NextcloudFolder {
			if err := dst.plainHTTP(); err != nil {
				return fail(err)
			}
		}
		if err := halted(); err != nil {
			return err
		}
	}

	// The move itself: one write. Before it the apps are where they were; after it they are here.
	now := s.Now().Format(time.RFC3339)
	for _, app := range todo {
		st.put(app, App{On: to, MovedAt: now, Snapshot: snap.ID})
	}
	if to == VPS {
		st.Servers[VPS] = dstSrv // "vps" keeps meaning this server while the apps are on it
	}
	if err := s.saveState(st); err != nil {
		return fail(fmt.Errorf("recording the move: %w", err))
	}
	if to != Home {
		// What the apps left here is at rest, its databases inside their volumes. Ones staged by a
		// backup while they still ran here are older, and belong to no app that runs here now.
		for _, app := range todo {
			s.dropStaged(app)
		}
	}
	s.say("\n== the apps are on record as running on %s; their names follow, and what is left elsewhere goes ==", placeWords(to))
	if watch.Stopped() {
		fmt.Fprintf(s.Err, "(told to stop, but the move is written down already: it is finished, not undone)\n")
	}
	// The first backup where the apps now run is taken whatever settling left undone: the apps
	// are there, and the latest snapshot is what a restore takes.
	serr := s.settle(cfg, apps, false)
	if dst.m != nil {
		dst.firstBackup()
	} else {
		s.backUpHome(todo)
	}
	if serr != nil {
		return serr
	}
	s.say("\nThe apps now run on %s, with their data as of snapshot %s (%s): %s.", placeWords(to), snap.Short, when(snap), strings.Join(todo, ", "))
	if to != Home {
		if s.Publish != nil {
			s.say("They're reached at their VPN names (https://<app>.%s), also while this server is switched off.", cfg.AppDomain)
		}
		s.say("Each app's port also answers on that machine's loopback, for ssh -L (%s@%s).", dstSrv.User, dstSrv.Host)
		s.say("%s backs them up itself every night (%s), into the same repository as this server, also while this one is off.", to, jobTime())
		s.say("What the apps left on this server stays here, unused, and no backup takes it. It is replaced when they come back; " +
			"to free the room before that, delete it yourself: docs/moving-apps.md, \"The data left on the homeserver\".")
	}
	if o.SourceGone {
		s.say("Nothing was stopped or deleted on %s: if that machine ever comes back, what is left there is removed by: sudo hsctl apps move --to homeserver",
			strings.Join(froms, ", "))
	}
	if tellErr != nil {
		fmt.Fprintln(s.Err, "\n"+backup.FingerprintAdvice(tellErr))
	}
	return nil
}

// settle makes things match the record, for every app of the group: the app runs where it is on
// record, its name leads there, and nothing of it is left on this box (stopped; its data stays,
// for the backups) or on any other machine hsctl knows (removed, where hsctl's marker says hsctl
// put it there). It changes no record and deletes nothing at the place an app is on record, so it
// can be run again whenever something stopped it.
//
// A server the apps run on backs them up itself (job.go): its job is put there when it is missing
// — with refresh, anew, with the backup settings as they are now — and taken off every other
// server, together with that server's key for the repository.
func (s *Service) settle(cfg config.Settings, apps []string, refresh bool) error {
	st := s.LoadState()
	type opened struct {
		x   *site
		err error
	}
	sites := map[string]opened{}
	var closers []func()
	defer func() {
		for _, done := range closers {
			done()
		}
	}()
	servers := map[string]Server{}
	open := func(place string) (*site, error) {
		if o, ok := sites[place]; ok {
			return o.x, o.err
		}
		srv, err := s.lookup(st, place)
		if place == Home {
			err = nil
		}
		var x *site
		if err == nil {
			servers[place] = srv
			var done func()
			if x, done, err = s.open(place, srv, false); err == nil {
				closers = append(closers, done)
			}
		}
		sites[place] = opened{x, err}
		return x, err
	}
	var problems []string
	problem := func(format string, a ...any) {
		msg := fmt.Sprintf(format, a...)
		fmt.Fprintln(s.Err, msg)
		problems = append(problems, msg)
	}

	for _, app := range apps {
		at := st.Apps[app].place()
		x, err := open(at)
		if err != nil {
			problem("%s is on record as running on %s, which can't be reached: %v", app, at, firstLine(err.Error()))
			continue
		}
		if err := x.up(app); err != nil {
			problem("%s couldn't be started on %s: %v", app, placeWords(at), err)
			continue
		}
		if err := x.wait(app); err != nil {
			problem("%v", err)
			continue
		}
		if s.Publish != nil {
			if err := s.Publish.Publish(app, at); err != nil {
				problem("%s runs on %s, but its name couldn't be pointed there: %v", app, placeWords(at), err)
			}
		}
	}

	// The backup of the apps where they run, and nobody else's key in the repository.
	var keep []string
	for _, app := range apps {
		at := st.Apps[app].place()
		if at == Home || slices.Contains(keep, at) {
			continue
		}
		keep = append(keep, at)
		x, err := open(at)
		if err != nil {
			continue // (said above, for the app)
		}
		if !refresh && x.hasJob() {
			x.releaseJob() // it waited for the move
			continue
		}
		s.say("setting up the apps' own nightly backup on %s", at)
		if err := x.deployJob(); err != nil {
			problem("the apps run on %s, but that server does NOT back them up yet: %v. (If a backup job was there already, "+
				"its nightly run may wait up to six hours for this to be finished: the same command again does that)", at, err)
		}
	}
	if err := s.Backup.KeepKeys(keep...); err != nil {
		problem("the keys other servers hold for the backup repository couldn't be taken away: %v", firstLine(err.Error()))
	}

	places := []string{Home}
	for name := range st.Servers {
		places = append(places, name)
	}
	if _, ok := st.Servers[VPS]; !ok {
		if _, ok := s.VPS(); ok {
			places = append(places, VPS)
		}
	}
	sort.Strings(places[1:])
	for _, place := range places {
		// Reached first: a name that was never connected to has no host key on record yet, and
		// only that key says it is a second name for the machine the apps run on.
		x, err := open(place)
		var others []string // the apps that are on record somewhere else
		for _, app := range apps {
			at := st.Apps[app].place()
			if at == place {
				continue
			}
			// Two names for one machine: the app that runs there is the app, not a leftover.
			if a, aok := servers[at]; aok && at != Home && place != Home {
				if b, err := s.lookup(st, place); err == nil && s.sameMachine(a, b) {
					continue
				}
			}
			others = append(others, app)
		}
		if len(others) == 0 {
			continue
		}
		if err == nil && place != Home && !slices.Contains(keep, place) {
			if rerr := x.removeJob(); rerr != nil {
				problem("the backup job left on %s couldn't be removed: %v", place, rerr)
			}
		}
		for _, app := range others {
			switch {
			case err != nil:
			case place == Home:
				if derr := x.down(app); derr != nil {
					problem("%s is on record as running on %s, but couldn't be stopped on this server: %v", app, st.Apps[app].place(), derr)
				}
			case place != Home && !x.deployed(app) && x.exists(folder(app)+"/"+Marker):
				s.say("(%s on %s was put there by the hsctl of another homeserver: left alone)", app, place)
			case x.deployed(app):
				s.say("removing what is left of %s on %s", app, place)
				if rerr := x.remove(app); rerr != nil {
					problem("what is left of %s on %s couldn't be removed: %v", app, place, rerr)
				}
			}
			if s.Publish != nil && place != Home {
				// Also for a server that can't be reached: its place on the VPN goes, even if
				// nothing on the machine itself can be cleared.
				// (A machine that doesn't answer keeps what it has: said once below, and no
				// reason for the move to count as unfinished.)
				if uerr := s.Publish.Unpublish(app, place); uerr != nil && err == nil {
					problem("what served %s's name on %s couldn't all be cleared: %v", app, place, uerr)
				}
			}
		}
		if err != nil {
			s.say("(%s couldn't be reached, so it wasn't looked at for anything of the apps left there. If something is, the same command removes it once the machine answers.)", place)
		}
	}
	if len(problems) > 0 {
		at := st.Apps[apps[0]].place()
		return fmt.Errorf("the apps are on record as running on %s, and the record stays as it is. Not everything matches it yet:\n  - %s\n"+
			"Once that is fixed, this finishes it (it moves nothing again): sudo hsctl apps move --to %s",
			placeWords(at), strings.Join(problems, "\n  - "), at)
	}
	return nil
}

// backUp takes the backup a move starts with. A backup that saved its snapshot but had problems
// elsewhere (the off-site copy) doesn't stop the move, unless it is one of the moving apps whose
// data couldn't be fetched or whose database couldn't be copied safely.
func (s *Service) backUp(apps []string) error {
	err := s.Backup.RunKeepingAll()
	var partial *backup.ProblemsError
	if !errors.As(err, &partial) {
		return err
	}
	if partial.Unrestored {
		return err // a restore that broke off: the snapshot may hold an app half put back
	}
	for _, app := range apps {
		if slices.Contains(partial.Stale, app) || slices.Contains(partial.Unsafe, app) {
			return err
		}
	}
	fmt.Fprintf(s.Err, "(the snapshot has the apps; the backup's other problems are not this move's: %s)\n", strings.Join(partial.Problems, "; "))
	return nil
}

// backUpHome takes a backup of this box with the apps on it again: its snapshots left them out
// while they were away, and the latest one is what a restore takes.
func (s *Service) backUpHome(apps []string) {
	s.say("\n== a backup of this server, with the apps on it again ==")
	if err := s.backUp(apps); err != nil {
		fmt.Fprintf(s.Err, "The apps are home, but this server's backup of them failed (%s). Until one goes through, the latest "+
			"snapshot of this server doesn't hold them: sudo hsctl backup run\n", firstLine(err.Error()))
	}
}

// ownBackupHolds reports whether this box's newest snapshot has the apps in it as they came
// home: it holds them, and no server took a snapshot of them since (the one before they left
// holds them too, as they were then). True also when that can't be told (no backups set up, none
// taken yet): there is nothing then to put right.
func (s *Service) ownBackupHolds(apps []string) bool {
	snaps, err := s.Backup.SnapshotList()
	if err != nil {
		return true
	}
	var own, server *backup.Snapshot
	for i := range snaps { // oldest first
		if snaps[i].OfApps() {
			server = &snaps[i]
		} else {
			own = &snaps[i]
		}
	}
	if own == nil {
		return true
	}
	return own.Holds(apps...) && (server == nil || own.Time.After(server.Time))
}

// dropStaged removes the databases a backup staged for app while it ran: beside a copy at rest,
// whose database is inside its volume, a restore would lay the older one over it.
func (s *Service) dropStaged(app string) {
	staging := s.Repo.Path(paths.Staging)
	switch app {
	case layout.Vaultwarden:
		_ = os.RemoveAll(filepath.Join(staging, layout.Vaultwarden))
	case layout.NextcloudFolder:
		_ = os.Remove(filepath.Join(staging, backup.NextcloudDumpFile))
	}
}

// sameMachine reports whether two servers are one: the same address and port, or the same SSH
// host key (no two machines share one).
func (s *Service) sameMachine(a, b Server) bool {
	if a.addr() == b.addr() {
		return true
	}
	fa, _ := s.Keys.Pinned(a.addr())
	fb, _ := s.Keys.Pinned(b.addr())
	return fa != "" && fa == fb
}

// declaredVolumes are the volumes an app's compose file on this box names, as Docker calls them
// (<app>_<name>); none when the file can't be read.
func (s *Service) declaredVolumes(app string) []string {
	out, err := s.home().docker(app, "compose", "config", "--volumes")
	if err != nil {
		return nil
	}
	var vols []string
	for _, name := range strings.Fields(out) {
		vols = append(vols, app+"_"+name)
	}
	return vols
}

// errNoDump refuses to move Nextcloud on the raw copy of a database that was running.
var errNoDump = errors.New("the backup has no dump of Nextcloud's database (see its output above for why the dump failed), " +
	"and the database isn't moved as a copy of its files taken while it ran")

// justTaken is the snapshot that is in after and wasn't in before.
func justTaken(before, after []backup.Snapshot) (backup.Snapshot, error) {
	var fresh []backup.Snapshot
	for _, sn := range after {
		if !slices.ContainsFunc(before, func(b backup.Snapshot) bool { return b.ID == sn.ID }) {
			fresh = append(fresh, sn)
		}
	}
	if len(fresh) == 0 {
		return backup.Snapshot{}, errors.New("the backup left no new snapshot")
	}
	return fresh[len(fresh)-1], nil
}

// fitsAtHome reports whether a plan's data fits on this box, where it replaces the copy that is
// here volume by volume: each is emptied, then filled. So the room is checked along that order —
// what a volume takes now is only free once it's that volume's turn — and has to stay above the
// headroom throughout. What a volume takes is its blocks on disk, a hard-linked file counted once.
func (s *Service) fitsAtHome(free int64, plan backup.Plan, total int64) bool {
	avail, rest := free, total
	for _, v := range plan.Volumes {
		if out, err := s.home().docker("", "volume", "inspect", "-f", "{{.Mountpoint}}", v); err == nil {
			avail += onDisk(strings.TrimSpace(out))
		}
		var need int64
		_ = filepath.Walk(filepath.Join(plan.VolsRoot, v), func(_ string, fi os.FileInfo, err error) error {
			if err == nil && fi.Mode().IsRegular() {
				need += fi.Size()
			}
			return nil
		})
		avail, rest = avail-need, rest-need
		if avail < diskHeadroom {
			return false
		}
	}
	// What isn't in a volume: the staged databases.
	return avail-max(rest, 0) >= diskHeadroom
}

// onDisk is how many bytes the files under dir take on disk, 0 for what can't be read.
func onDisk(dir string) int64 {
	var total int64
	seen := map[[2]uint64]bool{}
	_ = filepath.Walk(dir, func(_ string, fi os.FileInfo, err error) error {
		if err != nil || !fi.Mode().IsRegular() {
			return nil
		}
		st, ok := fi.Sys().(*syscall.Stat_t)
		if !ok {
			return nil
		}
		id := [2]uint64{uint64(st.Dev), uint64(st.Ino)}
		if !seen[id] {
			seen[id] = true
			total += st.Blocks * 512
		}
		return nil
	})
	return total
}

// startHint says how to start an app by hand at a place.
func startHint(place, app string) string {
	if place == Home {
		return "hsctl up"
	}
	return fmt.Sprintf("docker compose up -d, in ~/%s on %s", folder(app), place)
}

// placeWords names a place in a sentence.
func placeWords(place string) string {
	if place == Home {
		return "this server"
	}
	return place
}

// when is a snapshot's time for a message.
func when(sn backup.Snapshot) string { return sn.Time.Local().Format("2006-01-02 15:04") }
