package relocate

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/Rishikesh01/homeserver/hsctl/internal/backup"
	"github.com/Rishikesh01/homeserver/hsctl/internal/config"
	"github.com/Rishikesh01/homeserver/hsctl/internal/fsutil"
	"github.com/Rishikesh01/homeserver/hsctl/internal/infra"
	"github.com/Rishikesh01/homeserver/hsctl/internal/interrupt"
	"github.com/Rishikesh01/homeserver/hsctl/internal/layout"
	"github.com/Rishikesh01/homeserver/hsctl/internal/paths"
)

// MoveOptions are `hsctl apps move`'s choices.
type MoveOptions struct {
	App string // the app's compose folder
	To  string // "homeserver", "vps" or a server's name
	// Snapshot is the snapshot whose data is restored at the new place. "" is the one the move
	// takes itself, of the app as it is where it runs now.
	Snapshot string
	// Latest restores the newest snapshot there is when the app comes from a server, without
	// fetching what changed there since: saying so is the operator accepting that.
	Latest bool
	// SourceGone moves an app away from a server that can't be reached any more: nothing is
	// stopped or fetched there and no old copy is recorded. It needs Snapshot or Latest.
	SourceGone bool
	// Confirm is what the operator typed for a move that replaces an old copy holding data no
	// snapshot has: the app's name.
	Confirm string
}

// The phases of a move an interrupt can meet.
const (
	moveBefore   = iota // nothing is changed at the new place yet
	moveMaking          // the app is being made at the new place, up to the move being recorded
	moveRecorded        // the app is recorded at the new place
)

// diskHeadroom is what a destination needs free beyond the app's data: its images.
const diskHeadroom = 2 << 30

// scratch is where an app's share of a snapshot is extracted for a move (under backups/, which
// git ignores). It holds plaintext copies of the app's data and is deleted when the move ends.
func (s *Service) scratch() string { return s.Repo.Path(paths.Backups, "move") }

// movable lists the apps that can be moved, for messages.
func movable() string {
	var out []string
	for _, a := range layout.Apps() {
		if layout.HomeOnly[a] == "" {
			out = append(out, a)
		}
	}
	return strings.Join(out, ", ")
}

// refusal is what Move refuses before it changes anything or reaches a server, by this box's
// records alone: nil when the move goes ahead from there (giving up a broken-off move counts). A
// move of several apps (MoveMany) asks it of each one before the first is touched.
func (s *Service) refusal(cfg config.Settings, st State, o MoveOptions) error {
	app, to := strings.TrimSpace(o.App), strings.TrimSpace(o.To)
	switch {
	case !layout.IsApp(app):
		return fmt.Errorf("unknown app %q — the ones that can be moved: %s", app, movable())
	case layout.HomeOnly[app] != "":
		return fmt.Errorf("%s can't be moved: %s", app, layout.HomeOnly[app])
	case to == "":
		return errors.New("say where to: --to <server>, --to vps or --to homeserver (the servers: hsctl server list)")
	case cfg.IsDisabled(app):
		return fmt.Errorf("%s is switched off — switch it on first (hsctl apps enable %s): a move ends with the app running", app, app)
	}
	cur := st.Apps[app]
	from := cur.place()
	if p := cur.Pending; p != nil && p.Named && p.To != to && p.To != from && strings.TrimSpace(o.Confirm) != app {
		return &infra.ConfirmError{Want: app, Losses: []string{fmt.Sprintf(
			"Give up the move of %s to %s that was broken off. %s was started there and its name pointed at it before the move "+
				"was cut off: if it was used there since, what was written to it is in that copy alone, and this move does not bring "+
				"it along. To keep it, finish that move instead: sudo hsctl apps move %s --to %s",
			app, placeWords(p.To), app, app, p.To)}}
	}
	if p := cur.Pending; p != nil && p.Named && to == from && p.To != from {
		return nil // Move gives the broken-off move up
	}
	resume := cur.Pending != nil && cur.Pending.Named && cur.Pending.To == to && to != from
	switch {
	case to == from:
		return fmt.Errorf("%s already runs on %s", app, placeWords(to))
	case cur.Previous != "" && cur.Previous != to:
		// The one old copy that's kept is the place to go back to. Moving anywhere else would leave
		// it behind with data that is two moves old.
		return fmt.Errorf("the old copy of %s from its last move is still kept on %s. Delete it first, then move: "+
			"hsctl apps remove-old %s --confirm %s", app, placeWords(cur.Previous), app, app)
	case to != Home && !cfg.VPN:
		return fmt.Errorf("remote access isn't set up, so %s couldn't be reached anywhere but here — set it up first: hsctl controlplane setup", app)
	case resume:
	case o.Snapshot != "" && o.Latest:
		return errors.New("--snapshot names the snapshot to restore and --latest means the newest: give one of them")
	case o.Latest && from == Home:
		return fmt.Errorf("--latest brings an app back from another server as the newest snapshot has it; %s runs here, and a move "+
			"from here takes a backup of it as it is now. For older data name the snapshot: --snapshot <id> (hsctl backup list)", app)
	case o.SourceGone && from == Home:
		return errors.New("--source-gone is for an app on a server that can't be reached any more; this one runs here")
	case o.SourceGone && o.Snapshot == "" && !o.Latest:
		return fmt.Errorf("with --source-gone nothing can be fetched from %s: %s comes back as it is in a snapshot of this server's "+
			"backups, and whatever changed on %s after that snapshot is NOT in it. Say which one: --snapshot <id> (hsctl backup list), "+
			"or --latest for the newest", from, app, from)
	}
	return nil
}

// Move takes one app from where it runs to another place: this box → a server, a server → this
// box, or one server → another. The app's data at the new place is what a snapshot holds.
//
// By default that is a snapshot the move takes itself, of the app as it is now: the app is
// stopped where it runs first, so nothing is written to it that the snapshot would miss, then
// backed up (from a server, the backup fetches its data), restored at the new place and started
// there. With a snapshot the operator names (or Latest, from a server) the app's data is what
// that older snapshot holds; the app then keeps running where it is until it answers at the new
// place, and whatever changed since that snapshot stays behind in the copy that's kept.
//
// Nothing is changed until every refusal has had its say. The place the app leaves keeps its
// containers' data, stopped, so the move can be undone (move it back) — until RemoveOld deletes
// that copy. Any failure before the app is recorded at its new place leaves it running where it
// was (started again, if the move had stopped it) with its name leading there, and what was
// half-made at the new place is removed.
//
// Told to stop (Ctrl-C, the terminal closing) once the new place is being written to, the move
// isn't cut off inside a step: it finishes the one under way and then undoes itself the same way.
func (s *Service) Move(o MoveOptions) error {
	app, to := strings.TrimSpace(o.App), strings.TrimSpace(o.To)
	asked := o // as the operator gave them: a move that starts over goes by these
	cfg := s.Store.Loaded()
	st := s.LoadState()
	if err := s.refusal(cfg, st, o); err != nil {
		return err
	}
	s.moving = app
	defer func() { s.moving = "" }()
	cur := st.Apps[app]
	from := cur.place()
	// resume: an earlier move to the same place was cut off (the power, a kill) after the app was
	// started there and its name pointed at it. That copy may have been in use since, so it is
	// neither cleared nor filled again: the move is finished from where it stopped.
	resume := cur.Pending != nil && cur.Pending.Named && cur.Pending.To == to && to != from
	if p := cur.Pending; p != nil && p.Named && to == from && p.To != from {
		// Until a move is recorded as finished the app is where it was: "moving" it there gives up
		// the move that was broken off (asked for by name, in refusal).
		return s.giveUp(st, app, cur)
	}
	// abandon: the broken-off move went somewhere else than this one, and the operator typed the
	// app's name to give it up (refusal). That is done first.
	abandon := cur.Pending != nil && cur.Pending.Named && cur.Pending.To != to && cur.Pending.To != from
	if resume {
		o.Snapshot, o.Latest, o.SourceGone = cur.Pending.Snapshot, false, o.SourceGone || cur.Pending.SourceGone
	}
	if abandon {
		// With the broken-off move on record the app's backup fetches nothing (Pull), and the copy at
		// that move's place would keep running under the app's name: it is given up as a move back to
		// where the app is on record gives it up — that copy stopped, the name led back — and the
		// move asked for starts from there. What it deletes or replaces is asked for anew: the name
		// typed was for giving that move up.
		if o.SourceGone {
			// (The app's server is gone: there is no place to start it again. The copy given up is
			// stopped, and what served its name there cleared.)
			p := cur.Pending
			s.say("== giving up the move of %s to %s that was broken off ==", app, placeWords(p.To))
			kept, err := s.stopGivenUp(st, app, p.To, from)
			if err != nil {
				return err
			}
			if s.Publish != nil && p.To != Home {
				if err := s.Publish.Unpublish(app, p.To); err != nil {
					fmt.Fprintf(s.Err, "what served %s's name on %s couldn't all be cleared: %v\n", app, p.To, err)
				}
			}
			cur.Pending = nil
			st.put(app, cur)
			if err := s.saveState(st); err != nil {
				return err
			}
			s.say(kept)
		} else if err := s.giveUp(st, app, cur); err != nil {
			return err
		}
		s.say("")
		asked.Confirm = ""
		return s.Move(asked)
	}
	// fresh: the move takes its own snapshot of the app as it is now, with the app stopped.
	fresh := !resume && o.Snapshot == "" && !o.SourceGone && !(o.Latest && from != Home)
	// A snapshot the operator chose has to exist before anything else happens. (The one a move
	// takes itself doesn't exist yet.)
	var snap backup.Snapshot
	if resume {
		// The snapshot it was made from there, for the record; gone from the repository, its id still says which.
		snap = backup.Snapshot{ID: o.Snapshot, Short: short(o.Snapshot)}
		if snaps, err := s.Backup.SnapshotList(); err == nil {
			if found, err := backup.FindSnapshot(snaps, o.Snapshot); err == nil && o.Snapshot != "" {
				snap = found
			}
		}
	} else if !fresh {
		snaps, err := s.Backup.SnapshotList()
		if err != nil {
			return err
		}
		if snap, err = backup.FindSnapshot(snaps, o.Snapshot); err != nil {
			return err
		}
	}

	// Both ends: where the app is (it's stopped there, and says which volumes it has), and where
	// it goes, which must be reachable and fit to run it.
	var src *site
	if !o.SourceGone {
		srv, err := s.lookup(st, from)
		if from != Home && err != nil {
			return err
		}
		var done func()
		if src, done, err = s.open(from, srv, false); err != nil {
			return fmt.Errorf("%w\n(if that server is gone for good, bring the app back without it: add --source-gone and --latest)", err)
		}
		defer done()
	}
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
	defer done()
	// Two names for one machine (it was added again, after its SSH port changed, say): the app
	// that runs there would look like what an interrupted move left, and be cleared away.
	if from != Home && to != Home {
		if fromSrv, lerr := s.lookup(st, from); lerr == nil && s.sameMachine(fromSrv, dstSrv) {
			return fmt.Errorf("%s and %s are the same machine (%s), and %s already runs on it: there's nothing to move. "+
				"To use the other name, remove one of the two: hsctl server remove <name>", from, to, dstSrv.Host, app)
		}
	}
	oldCopy := cur.Previous == to
	leftover, err := dst.claim(app, oldCopy)
	if err != nil {
		return err
	}
	if resume && dst.m != nil && !dst.deployed(app) {
		// Nothing of the app is on that server any more (claim found none of its containers or
		// volumes either): the copy the cut-off move made is gone, so there is nothing to finish and
		// nothing that could have been written to. The move is not on record any more, and starts
		// over as the operator asked for it now.
		s.say("The copy of %s that the broken-off move made on %s is no longer there: the move starts over.\n", app, placeWords(to))
		cur.Pending = nil
		st.put(app, cur)
		if err := s.saveState(st); err != nil {
			return err
		}
		return s.Move(asked)
	}
	// A copy hsctl put there that no record explains. A move that failed, or was cut off before the
	// app's name went there, leaves one behind that nobody used (it is on record as pending, and is
	// cleared). Any other may be the app as somebody used it: on a server that was out of reach when
	// the app was brought back without it (--source-gone) or its copy forgotten (remove-old
	// --unreachable), or one this box lost its record of. Clearing it is asked for, by name.
	if leftover && !resume && !(cur.Pending != nil && cur.Pending.To == to && !cur.Pending.Named) && strings.TrimSpace(o.Confirm) != app {
		state := "stopped"
		if cs, cerr := dst.containers(app); cerr == nil {
			for _, c := range cs {
				if on, _ := dst.running(c); on {
					state = "RUNNING"
				}
			}
		}
		return &infra.ConfirmError{Want: app, Losses: []string{fmt.Sprintf(
			"Delete the copy of %s that is on %s already (%s there now), with its data, and put a snapshot's data in its place. "+
				"hsctl has no record of that copy: it was left there by a move away without the server (--source-gone), forgotten "+
				"(remove-old --unreachable), or made by a move this server lost its record of. If %s was used there, what was "+
				"written to it may be in that copy alone, and is gone for good after this. If you need it, copy it off %s by hand "+
				"first (its Docker volumes there, %s_…)",
			app, placeWords(to), state, app, placeWords(to), app)}}
	}
	// The copy kept there is about to be replaced by a snapshot's data. When it holds what no
	// snapshot does, that is the last of it: asked for, by name, before anything is stopped.
	if !resume && oldCopy && cur.Unsaved && strings.TrimSpace(o.Confirm) != app {
		return &infra.ConfirmError{Want: app, Losses: []string{fmt.Sprintf(
			"Replace the copy of %s kept on %s with a snapshot's data. That copy holds what was written to %s on %s after the "+
				"snapshot it was last moved with (%s): the move left it behind, no backup has it, and it is gone for good after this. "+
				"hsctl can't bring it along; if you need it, copy it off %s by hand first (its Docker volumes there, %s_…)",
			app, placeWords(to), app, placeWords(to), short(cur.Snapshot), placeWords(to), app)}}
	}
	var want []string
	if src != nil {
		all, err := src.allVolumes(app)
		if err != nil {
			return err
		}
		want = backup.AppVolumes(all, app)
	} else {
		// Its server is gone, so it can't say which volumes it has. The copy on this box can,
		// wherever the app goes: a snapshot that lacks them — one taken while that copy was
		// incomplete leaves the app out — must be refused, not "restored" into an app that starts
		// with nothing.
		// And where no copy is left here either (it was deleted with remove-old), the app's
		// compose file names the volumes it keeps.
		all, _ := s.home().allVolumes(app)
		want = backup.AppVolumes(append(all, s.declaredVolumes(app)...), app)
	}
	// The app's name has to be able to follow it: a token or a place on the VPN that's missing
	// is said now, not after the app has been stopped and copied.
	if s.Publish != nil {
		if err := s.Publish.Ready(to); err != nil {
			return err
		}
	}

	// stopped: the move has stopped the app where it runs. Whatever fails from then on starts it
	// there again; where says where the app is after a failure.
	// rest: its database was left running for the backup to dump, and stops once the move is through.
	stopped, rest := false, false
	// (said once: whoever asks again is told the same, and the app isn't started twice.)
	said := ""
	if resume {
		// Nothing is started again where the app was: the copy at the new place may be the newer one.
		said = fmt.Sprintf("the move of %s to %s is still unfinished", app, placeWords(to))
	}
	// unsaved is what the finished move records for the copy the app leaves (App.Unsaved).
	unsaved := !fresh && from != Home
	if resume {
		unsaved = cur.Pending.Unsaved
	}
	where := func() string {
		if said != "" {
			return said
		}
		if !stopped {
			said = fmt.Sprintf("%s still runs on %s, as before", app, placeWords(from))
		} else if err := src.up(app); err != nil {
			said = fmt.Sprintf("%s was stopped on %s for the move and could NOT be started there again (%v) — start it: %s",
				app, placeWords(from), err, startHint(from, app))
		} else {
			stopped = false
			said = fmt.Sprintf("%s is running on %s again, as before", app, placeWords(from))
		}
		return said
	}
	// Told to stop (Ctrl-C, the terminal closing) the move doesn't just end where it is. Before the
	// new place is touched, the app it has stopped is started again where it runs, and the
	// plaintext copy of its data out of the snapshot goes. From then on the move itself undoes
	// what it has made, between two steps, the way it does after a failure (watch): the handler
	// only waits for that, so that the process doesn't exit under it.
	var down atomic.Bool
	var watch interrupt.Watch
	ended := make(chan struct{})
	defer close(ended)
	// handled is closed once the handler has seen to an interrupt that came before the new place
	// was touched: the move waits for it, so that the connection it works over isn't closed under it.
	handled := make(chan struct{})
	defer s.onInterrupt(func(sig os.Signal) {
		fmt.Fprintf(s.Err, "\nthe move of %s was interrupted (%v)\n", app, sig)
		phase := watch.Raise()
		if phase == moveBefore {
			defer close(handled)
		}
		switch phase {
		case moveMaking:
			fmt.Fprintf(s.Err, "%s is being made on %s: the step under way is finished first (copying a large app takes a while), "+
				"then the move is undone — unless it was through already…\n", app, placeWords(to))
			interrupt.Settle(ended)
			return
		case moveRecorded:
			fmt.Fprintf(s.Err, "The move itself is through: %s runs on %s.\n", app, placeWords(to))
			return
		}
		if src != nil && down.Load() {
			if err := src.up(app); err != nil {
				fmt.Fprintf(s.Err, "%s was stopped on %s for the move and could NOT be started there again (%v) — start it: %s\n",
					app, placeWords(from), err, startHint(from, app))
			} else {
				fmt.Fprintf(s.Err, "%s is running on %s again. Nothing was changed on %s.\n", app, placeWords(from), placeWords(to))
			}
		} else {
			fmt.Fprintf(s.Err, "%s still runs on %s, as before. Nothing was changed on %s.\n", app, placeWords(from), placeWords(to))
		}
		_ = os.RemoveAll(s.scratch())
	})()
	nothing := func(err error) error {
		return fmt.Errorf("%w\n\n%s; nothing was changed on %s", err, where(), placeWords(to))
	}
	var plan backup.Plan
	if resume {
		s.say("== finishing the move of %s to %s that was broken off ==", app, placeWords(to))
		s.say("%s was started there, with its data as of snapshot %s, before the move was cut off. That copy is kept as it is:", app, snap.Short)
		s.say("nothing is restored over it.")
	}
	switch {
	case resume:
	case fresh:
		s.say("== stopping %s on %s, so that nothing is written to it while it moves ==", app, placeWords(from))
		stopped = true // also when the stop fails half-way: it's started again
		down.Store(true)
		if rest, err = src.quiesce(app); err != nil {
			return nothing(err)
		}
		s.say("\n== a backup of %s as it is now ==", app)
		// The snapshot to restore is the one this backup writes: the one that wasn't there
		// before. (The newest by its time is the same one, unless the clock went back.)
		before, err := s.Backup.SnapshotList()
		if err != nil {
			return nothing(fmt.Errorf("listing the snapshots before the backup: %w", err))
		}
		if err := s.backUp(app); err != nil {
			return nothing(fmt.Errorf("the backup before the move failed, so nothing was moved: %w", err))
		}
		// Nextcloud's database ran while the backup copied its volume, so that it could be dumped.
		// The dump is the copy to move; without it only that raw, live copy is left, and a
		// database restored from one of those may not open. Said now, before anything is extracted.
		if rest && from == Home && app == layout.NextcloudFolder && !backup.DumpComplete(s.Repo.Path(paths.Staging, backup.NextcloudDumpFile)) {
			return nothing(errNoDump)
		}
		snaps, err := s.Backup.SnapshotList()
		if err == nil {
			snap, err = justTaken(before, snaps)
		}
		if err != nil {
			return nothing(fmt.Errorf("finding the snapshot just taken: %w", err))
		}
	case from == Home:
		// The data that moves is older than the app: what it holds now is at least in a backup.
		s.say("== a backup first ==")
		before, _ := s.Backup.SnapshotList()
		if err := s.backUp(app); err != nil {
			return nothing(fmt.Errorf("the backup before the move failed, so nothing was moved: %w", err))
		}
		s.say("%s moves as it was in snapshot %s (%s): anything written to it since then is NOT part of this move.", app, snap.Short, when(snap))
		kept := "the backup just taken"
		if snaps, err := s.Backup.SnapshotList(); err == nil {
			if last, err := justTaken(before, snaps); err == nil {
				kept = "the backup just taken, snapshot " + last.Short
			}
		}
		s.say("That is in %s, for as long as your retention keeps it. What is written to %s from now until it is", kept, app)
		s.say("stopped here goes into a second backup, taken of the copy it leaves on this server.")
	default:
		s.say("No backup is taken: %s comes from %s as it was in snapshot %s (%s);", app, from, snap.Short, when(snap))
		s.say("anything that changed on %s since then is NOT part of this move. It stays in the copy kept there.", from)
	}

	if !resume {
		s.say("\n== %s out of snapshot %s (%s) ==", app, snap.Short, when(snap))
		scratch := s.scratch()
		// Whatever happens, the plaintext copy of the app's data goes.
		defer os.RemoveAll(scratch)
		if err := s.Backup.ExtractApp(app, snap.ID, scratch); err != nil {
			return nothing(fmt.Errorf("extracting %s from snapshot %s: %w", app, snap.Short, err))
		}
		var err error
		if plan, err = backup.PlanApp(app, scratch, want); err != nil {
			if o.Latest {
				err = fmt.Errorf("%w\nThe newest snapshot isn't always one that holds the app: pick an older one with --snapshot <id> (hsctl backup list)", err)
			}
			return nothing(fmt.Errorf("snapshot %s can't be used for %s: %w", snap.Short, app, err))
		}
		// (Checked after the backup already, for a move from here; this is the snapshot itself.)
		if fresh && rest && app == layout.NextcloudFolder && plan.NCDump == "" {
			return nothing(errNoDump)
		}
		size, err := plan.Size()
		if err != nil {
			return nothing(err)
		}
		free, err := dst.free()
		if err != nil {
			return nothing(err)
		}
		fits, even := free >= size+diskHeadroom, ""
		if !fits && dst.m == nil {
			// Brought home, the data replaces the copy that's here: what that copy takes is room too.
			// (Only looked at when it matters: it means reading through every volume here.)
			fits = s.fitsAtHome(free, plan, size)
			even = ". The copy of it that is here makes room as it's replaced, one volume at a time, and that isn't enough either"
		}
		if !fits {
			return nothing(fmt.Errorf("%s doesn't have the room: %s's data in the snapshot is %s and its images need about %s more, "+
				"but only %s is free there%s", placeWords(to), app, Bytes(size), Bytes(diskHeadroom), Bytes(free), even))
		}
	}

	// tellErr: Nextcloud's phones and computers couldn't be told it comes back older (said again at the end).
	var tellErr error
	// From here the destination is written to. If anything fails, it's cleared again, and the app
	// runs where it was.
	// (Told to stop before this, the handler has seen to the app where it runs: nothing more is done.)
	if !watch.Enter(moveMaking) {
		<-handled
		return fmt.Errorf("%w before anything was changed on %s", interrupt.ErrStopped, placeWords(to))
	}
	// Written down before the new place is touched: cut off from here on (the power, a kill), the
	// next move knows what the copy there is.
	if !resume {
		cur.Pending = &Pending{To: to, Snapshot: snap.ID, Unsaved: unsaved, SourceGone: src == nil}
		st.Apps[app] = cur
		if to == VPS {
			// "vps" means this server from here, not only once the move is recorded: cut off, the
			// copy on it may be the app, and the server must not be deleted from under it (Busy).
			st.Servers[VPS] = dstSrv
		}
		if err := s.saveState(st); err != nil {
			return nothing(fmt.Errorf("recording that the move starts: %w", err))
		}
	}
	// forget takes the pending move out of the record again (kept, unnamed, when what it made
	// couldn't be removed: the next move there then clears it).
	forget := func(removed bool) string {
		if removed {
			cur.Pending = nil
		} else if cur.Pending != nil {
			cur.Pending.Named = false
		}
		st.put(app, cur)
		if serr := s.saveState(st); serr != nil {
			return fmt.Sprintf(" (recording that failed: %v)", serr)
		}
		return ""
	}
	written := false // the destination's volumes have been touched
	undo := func(cause error) error {
		if resume {
			// Nothing is undone: the copy there may hold what was written to the app since.
			return fmt.Errorf("%w\n\nThe move of %s to %s is still unfinished, and nothing of it was removed. Once what stopped it is "+
				"fixed, run it again: sudo hsctl apps move %s --to %s", cause, app, placeWords(to), app, to)
		}
		if !written && (oldCopy || dst.m == nil) {
			// What's there is the copy the app left (or, here, the repo's own folder): still whole.
			return fmt.Errorf("%w\n\n%s; its data on %s wasn't touched%s", cause, where(), placeWords(to), forget(true))
		}
		// (Brought home, the mark that the copy here is incomplete stays: there is no copy here
		// now, and a backup that can't reach the app's server says so instead of passing the
		// snapshot off as holding the app. The next fetch that goes through fills it and clears it.)
		msg := "What was half-made on " + placeWords(to) + " has been removed"
		removed := true
		if rerr := dst.remove(app); rerr != nil {
			removed = false
			msg = fmt.Sprintf("What was half-made on %s could NOT be removed (%v) — the next move there clears it", placeWords(to), rerr)
		}
		msg = where() + ". " + msg
		if oldCopy {
			// The copy kept there was being replaced by the snapshot's data: it's no longer what
			// the app left, so it isn't kept as that.
			cur.Previous, cur.Unsaved = "", false
		}
		msg += forget(removed)
		if oldCopy {
			msg += ". The old copy that was kept there went with it"
		}
		return fmt.Errorf("%w\n\n%s", cause, msg)
	}
	// back undoes a move whose name was (or may have been) pointed at the new place already.
	back := func(cause error) error {
		if resume {
			return undo(cause)
		}
		where()
		return undo(s.nameBack(cause, app, from, to))
	}
	if !resume {
		s.say("\n== %s on %s ==", app, placeWords(to))
		if leftover {
			s.say("clearing what an interrupted move left there")
			if err := dst.remove(app); err != nil {
				return undo(err)
			}
		}
		if oldCopy {
			s.say("the old copy kept there is replaced by the snapshot's data")
		}
		if watch.Stopped() {
			return undo(interrupt.ErrStopped)
		}
		if dst.m != nil {
			if err := dst.deploy(app); err != nil {
				return undo(err)
			}
		}
		// Nothing may be using the volumes while they're filled (a kept copy is stopped already).
		if err := dst.down(app); err != nil {
			return undo(err)
		}
		if watch.Stopped() {
			return undo(interrupt.ErrStopped)
		}
		if to == Home {
			// From here the volumes on this box are neither what was here nor the snapshot's data,
			// until the move is recorded: the mark keeps them out of a backup's snapshot if this breaks
			// off (also by Ctrl-C) while the app still counts as running on its server.
			if err := fsutil.WritePrivate(backup.IncompleteMark(s.Repo, app), "the copy of "+app+"'s data on this server was being replaced\n"); err != nil {
				return undo(err)
			}
		}
		// Not a backup taken of the app stopped just now: its phones and computers may hold newer
		// files than the snapshot. Nextcloud tells them (NewDataFingerprint), or their next sync
		// would delete those files from them.
		if !fresh && app == layout.NextcloudFolder {
			if told, err := plan.NewDataFingerprint(); err != nil {
				tellErr = err
				fmt.Fprintln(s.Err, backup.FingerprintAdvice(err))
			} else if told {
				s.say("%s", backup.FingerprintNote)
			}
		}
		written = true
		if _, err := s.Backup.Put(plan, dst.place); err != nil {
			return undo(err)
		}
		if watch.Stopped() {
			return undo(interrupt.ErrStopped)
		}
	}
	if err := dst.up(app); err != nil {
		return undo(err)
	}
	s.say("waiting for %s to answer there...", app)
	if err := dst.wait(app); err != nil {
		return undo(err)
	}
	if dst.m != nil && app == layout.NextcloudFolder {
		if err := dst.plainHTTP(); err != nil {
			return undo(err)
		}
	}
	if watch.Stopped() {
		return undo(interrupt.ErrStopped)
	}
	// From here the copy at the new place may be the one people use: said in the record first, so
	// that a move cut off after this is finished, never started over that copy.
	if !resume {
		cur.Pending.Named = true
		st.Apps[app] = cur
		if err := s.saveState(st); err != nil {
			cur.Pending.Named = false
			return undo(fmt.Errorf("recording the move before %s's name follows it: %w", app, err))
		}
	}
	if s.Publish != nil {
		s.say("\n== %s's name follows it to %s ==", app, placeWords(to))
		if err := s.Publish.Publish(app, to); err != nil {
			err = fmt.Errorf("pointing %s's name at %s: %w", app, placeWords(to), err)
			if src == nil {
				// There's no "where it was" to go back to: its server is gone. What was just
				// restored is the app, and stays: whole, so the backups take it.
				if to == Home {
					_ = os.Remove(backup.IncompleteMark(s.Repo, app))
				}
				return fmt.Errorf("%w\n\n%s was restored on %s from snapshot %s and runs there, with its data; only its name doesn't lead "+
					"there yet, and it is still recorded as on %s. Once what stopped the name is fixed, run the same move again: "+
					"it finishes from here, and restores nothing over what %s holds by then", err, app, placeWords(to), snap.Short, from, app)
			}
			// The app is started where it was before its name is pointed back there: for
			// Nextcloud that step talks to the running app.
			return back(err)
		}
	}

	// The last moment to stop: the app runs in both places, or where it was not at all, and its
	// name leads to the new one. Undone like a stop that fails below. (With its server gone there
	// is no place to go back to: the move goes through.)
	if src != nil && watch.Stopped() {
		return back(interrupt.ErrStopped)
	}
	// It answers at the new place, under its name: now, and only now, the old place is given up.
	if src != nil && (!stopped || rest) {
		if !stopped {
			s.say("\n== stopping %s on %s (its data there is kept) ==", app, placeWords(from))
		}
		stopped = true // a half-stopped app is started again: it stays where it was
		down.Store(true)
		if err := src.down(app); err != nil {
			return back(err)
		}
	}
	if from == Home {
		// The copy left here is at rest, its database inside its volume. One staged by a backup
		// while the app still ran is older than that: in the next snapshot beside the volume — the
		// app's server out of reach that night — a restore would lay it over the newer one.
		s.dropStaged(app)
	}
	if from == Home && !fresh {
		// The app kept running here while it was made at the new place: what was written to it
		// since the backup this move began with is in the copy it just left, and in no snapshot.
		// The next backup replaces that copy with the app's data from its new place — so it is
		// backed up now, at rest, before the move counts as done.
		s.say("\n== a backup of the copy %s leaves on this server, now that it is stopped ==", app)
		before, _ := s.Backup.SnapshotList()
		s.atRest = app
		err := s.backUp(app)
		s.atRest = ""
		if err != nil {
			return back(fmt.Errorf("the backup of what was written to %s on this server during the move failed, so the move is undone: %w", app, err))
		}
		kept := "that backup"
		if snaps, err := s.Backup.SnapshotList(); err == nil {
			if last, err := justTaken(before, snaps); err == nil {
				kept = "snapshot " + last.Short
			}
		}
		s.say("%s as it was on this server when it stopped is in %s — for as long as your retention keeps it: a policy that keeps", app, kept)
		s.say("one snapshot a day drops it at the next backup taken today. If you need that data, bring it back from that snapshot before then.")
	}
	moved := App{On: to, Previous: from, MovedAt: s.Now().Format(time.RFC3339), Snapshot: snap.ID}
	// Away from a server as an older snapshot has it, with no backup of it as it was there: what
	// was written to it there since is in the copy that server keeps, and nowhere else.
	moved.Unsaved = unsaved
	if src == nil {
		moved.Previous, moved.Unsaved = "", false // the server is gone, and the copy on it with it
	}
	st.Apps[app] = moved
	if to == Home && moved.Previous == "" {
		delete(st.Apps, app) // back to how a box is that no app ever left
	}
	if to == VPS {
		st.Servers[VPS] = dstSrv // "vps" keeps meaning this server while the app is on it
	}
	if to == Home {
		// The volumes on this box were just filled from the snapshot, and the app runs on them: the
		// mark made before they were filled goes, and with it whatever a broken-off fetch had left
		// marked incomplete here. (A move between two other servers doesn't touch the copy here,
		// and must leave its mark.)
		_ = os.Remove(backup.IncompleteMark(s.Repo, app))
	}
	if err := s.saveState(st); err != nil {
		return fmt.Errorf("%s now runs on %s and is stopped on %s, but recording that failed: %w\n\nThe move is on record as unfinished. "+
			"Once the record can be written, run it again: it finishes from here and restores nothing over %s (sudo hsctl apps move %s --to %s)",
			app, placeWords(to), placeWords(from), err, app, app, to)
	}
	watch.Enter(moveRecorded)
	if s.Publish != nil && from != Home {
		// Also for a server that's gone: its place on the VPN and its key go, even if nothing on
		// the machine itself can be cleared.
		if err := s.Publish.Unpublish(app, from); err != nil {
			fmt.Fprintf(s.Err, "what served %s's name on %s couldn't all be cleared: %v\n", app, from, err)
		}
	}

	s.say("\n%s now runs on %s, with its data as of snapshot %s (%s).", app, placeWords(to), snap.Short, when(snap))
	if to != Home {
		port := s.port(app)
		if s.Publish != nil {
			s.say("It's reached at https://%s.%s, over the VPN — also while this server is switched off.", layout.AppWeb[app].Host, cfg.AppDomain)
		} else {
			s.say("Its VPN name (%s.%s) doesn't lead there yet.", layout.AppWeb[app].Host, cfg.AppDomain)
		}
		s.say("Its port also answers on that machine's loopback. To reach it by hand:")
		s.say("  ssh -L %d:127.0.0.1:%d %s@%s   then open http://localhost:%d", port, port, dstSrv.User, dstSrv.Host, port)
		s.say("The nightly backup fetches its data from %s, so the snapshots keep holding it.", to)
	}
	switch {
	case src == nil:
	case moved.Unsaved:
		s.say("The copy on %s is stopped and kept. It holds what was written to %s there after snapshot %s, and nothing else does:",
			placeWords(from), app, snap.Short)
		s.say("moving %s back there replaces that copy with a snapshot's data, and `hsctl apps remove-old %s` deletes it. Both ask first.", app, app)
	default:
		s.say("The copy on %s is stopped, with its data, so this can be undone by moving it back.", placeWords(from))
		s.say("Once you're sure, delete it: hsctl apps remove-old %s", app)
	}
	if tellErr != nil {
		fmt.Fprintln(s.Err, "\n"+backup.FingerprintAdvice(tellErr))
	}
	return nil
}

// giveUp ends a move that was cut off after the app's name was pointed at its new place, without
// finishing it: the app runs where it is on record, under its name, and the move is off the
// record. The copy at the place the move went to is stopped where it can be reached, never
// deleted: what was written to it since is in it alone. The operator typed the app's name for this.
func (s *Service) giveUp(st State, app string, cur App) error {
	p, from := cur.Pending, cur.place()
	srv, err := s.lookup(st, from)
	if from != Home && err != nil {
		return err
	}
	src, done, err := s.open(from, srv, false)
	if err != nil {
		return err
	}
	defer done()
	if s.Publish != nil {
		if err := s.Publish.Ready(from); err != nil {
			return err
		}
	}
	s.say("== giving up the move of %s to %s that was broken off ==", app, placeWords(p.To))
	kept, err := s.stopGivenUp(st, app, p.To, from)
	if err != nil {
		return err
	}
	if err := src.up(app); err != nil {
		return fmt.Errorf("starting %s on %s: %w\n\nThe move is still on record as unfinished", app, placeWords(from), err)
	}
	s.say("waiting for %s to answer on %s...", app, placeWords(from))
	if err := src.wait(app); err != nil {
		return fmt.Errorf("%w\n\nThe move is still on record as unfinished", err)
	}
	if s.Publish != nil {
		if err := s.Publish.Publish(app, from); err != nil {
			return fmt.Errorf("pointing %s's name back at %s: %w\n\n%s runs there, and the move is still on record as unfinished: "+
				"once what stopped the name is fixed, run this again", app, placeWords(from), err, app)
		}
		if p.To != Home {
			if err := s.Publish.Unpublish(app, p.To); err != nil {
				fmt.Fprintf(s.Err, "what served %s's name on %s couldn't all be cleared: %v\n", app, p.To, err)
			}
		}
	}
	cur.Pending = nil
	st.put(app, cur)
	if err := s.saveState(st); err != nil {
		return err
	}
	s.say("\n%s runs on %s, under its name; the move to %s is given up.", app, placeWords(from), placeWords(p.To))
	s.say(kept)
	return nil
}

// stopGivenUp stops the copy of app at the place a broken-off move went to, where it can be
// reached: the app must not take writes in two places. Nothing is deleted. It returns what to say
// of that copy; an error means the move stays on record.
func (s *Service) stopGivenUp(st State, app, at, from string) (string, error) {
	if at == Home {
		// The copy on this box is the one the backups fetch the app's data into: with the move off
		// the record, the next backup replaces it with the app's data from its server. What was
		// written to it since the move was cut off is backed up first, at rest, as a move away
		// from here does it.
		return s.saveGivenUp(app, from)
	}
	kept := fmt.Sprintf("The copy on %s could not be reached: if %s still runs there, stop it there by hand.", at, app)
	if dstSrv, lerr := s.lookup(st, at); lerr == nil {
		if dst, ddone, oerr := s.open(at, dstSrv, false); oerr == nil {
			if derr := dst.down(app); derr != nil {
				kept = fmt.Sprintf("The copy on %s could NOT be stopped (%s): stop it there by hand.", at, firstLine(derr.Error()))
			} else {
				kept = fmt.Sprintf("The copy on %s is stopped and its data is still there, off hsctl's record: nothing was deleted.", at)
			}
			ddone()
		}
	}
	return kept, nil
}

// saveGivenUp stops the copy of app on this box that a broken-off move here is giving up, and takes
// a backup of it as it lies: the next backup's fetch from from, where the app is on record,
// replaces it. It returns what to say of that copy. When it can't be backed up it is started
// again, and the move stays on record.
func (s *Service) saveGivenUp(app, from string) (string, error) {
	home := s.home()
	if err := home.down(app); err != nil {
		return "", fmt.Errorf("stopping %s on this server: %w\n\nThe move is still on record as unfinished", app, err)
	}
	// The copy is whole: the move had filled it and started the app on it. (The mark that it was
	// being replaced is only taken away when a move is recorded.) Its database is inside its
	// volume, newer than one a backup staged from the app's server.
	_ = os.Remove(backup.IncompleteMark(s.Repo, app))
	s.dropStaged(app)
	s.say("\n== a backup of the copy of %s on this server, now that it is stopped ==", app)
	before, _ := s.Backup.SnapshotList()
	s.atRest = app
	err := s.backUp(app)
	s.atRest = ""
	if err != nil {
		again := fmt.Sprintf("%s was started on this server again", app)
		if uerr := home.up(app); uerr != nil {
			again = fmt.Sprintf("%s is stopped on this server and could NOT be started again (%v) — start it: %s", app, uerr, startHint(Home, app))
		}
		return "", fmt.Errorf("the copy of %s on this server couldn't be backed up, and giving the move up would let the next backup "+
			"replace it with the app's data from %s: %w\n\n%s. The move is still on record as unfinished", app, from, err, again)
	}
	in := "that backup"
	if snaps, err := s.Backup.SnapshotList(); err == nil {
		if last, err := justTaken(before, snaps); err == nil {
			in = "snapshot " + last.Short
		}
	}
	return fmt.Sprintf("The copy on this server is stopped. The next backup REPLACES it with %s's data from %s: what was written to it "+
		"here is in %s — for as long as your retention keeps it — and nowhere else after that. If you need it, bring it back from "+
		"that snapshot before then.", app, from, in), nil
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

// short is a snapshot's id as it's shown.
func short(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	if id == "" {
		return "unknown"
	}
	return id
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

// backUp takes the backup a move starts with. A backup that saved its snapshot but had problems
// elsewhere (the off-site copy, another app's server out of reach) doesn't stop the move, unless
// it is this app's data that couldn't be fetched.
func (s *Service) backUp(app string) error {
	err := s.Backup.RunKeepingAll()
	var partial *backup.ProblemsError
	if !errors.As(err, &partial) {
		return err
	}
	if slices.Contains(partial.Stale, app) || slices.Contains(partial.Unsafe, app) || partial.Unrestored {
		// (A restore that broke off: the snapshot may hold this app half put back. Unsafe: its
		// database was copied while it was written to, and may not open.)
		return err
	}
	fmt.Fprintf(s.Err, "(the snapshot has %s; the backup's other problems are not this move's: %s)\n", app, strings.Join(partial.Problems, "; "))
	return nil
}

// nameBack points an app's name at the place it still runs once pointing it at the new one
// failed, or once the app couldn't be stopped where it was, and clears what was made for the name
// at the new place. It returns cause, with what of that didn't work.
func (s *Service) nameBack(cause error, app, from, to string) error {
	if s.Publish == nil {
		return cause
	}
	if err := s.Publish.Publish(app, from); err != nil {
		cause = fmt.Errorf("%w\n%s's name could NOT be pointed back at %s (%v) — do it by moving the app again", cause, app, placeWords(from), err)
	}
	if err := s.Publish.Unpublish(app, to); err != nil {
		cause = fmt.Errorf("%w\nwhat was made for %s's name on %s couldn't all be cleared: %v", cause, app, placeWords(to), err)
	}
	return cause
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

// RemoveOld deletes the copy an app left at its last move: its containers and volumes, and on a
// server its folder. It needs confirm to be the app's name, typed by the operator; after it, the
// move can only be undone from a backup.
//
// With unreachable, a copy on a server that can't be reached any more is dropped from the records
// instead: nothing is deleted on that machine, and hsctl no longer knows of the copy.
func (s *Service) RemoveOld(app, confirm string, unreachable bool) error {
	app = strings.TrimSpace(app)
	if !layout.IsApp(app) {
		return fmt.Errorf("unknown app %q — where the apps run and what's kept: hsctl apps where", app)
	}
	st := s.LoadState()
	a := st.Apps[app]
	if a.Previous == "" {
		return fmt.Errorf("there's no old copy of %s to delete: it was never moved, or the copy was already deleted", app)
	}
	if a.Previous == a.place() {
		return fmt.Errorf("%s runs on %s right now — that isn't an old copy", app, placeWords(a.Previous))
	}
	// An app counts as moved once the move is recorded as finished. One that was cut off after the
	// app was started at the kept copy's place under its name has left that copy as the one that
	// may be in use: it is no old copy until the move is finished.
	if p := a.Pending; p != nil && p.Named && p.To == a.Previous {
		return fmt.Errorf("a move of %s to %s was broken off after the app was started there under its name: the copy on %s "+
			"may be the one in use, and is not deleted. Finish the move first (sudo hsctl apps move %s --to %s); the old copy is "+
			"then the one it leaves", app, placeWords(p.To), placeWords(p.To), app, p.To)
	}
	what := "its containers and its data there (Docker volumes)"
	if a.Previous != Home {
		what += ", and its folder"
	}
	if unreachable && a.Previous == Home {
		return errors.New("--unreachable is for an old copy on a server that can't be reached any more; this one is on this server")
	}
	lines := []string{fmt.Sprintf("Delete the stopped copy of %s on %s: %s. %s itself keeps running on %s",
		app, placeWords(a.Previous), what, app, placeWords(a.place()))}
	if unreachable {
		lines = append(lines, fmt.Sprintf("If %s can't be reached, forget that copy instead: nothing is deleted on that machine, "+
			"and hsctl no longer knows the copy is there", a.Previous))
	}
	if a.Unsaved {
		lines = append(lines, fmt.Sprintf("That copy holds what was written to %s on %s after the snapshot it was moved away with (%s). "+
			"No backup has it and %s as it runs now doesn't either: it is gone for good with the copy",
			app, placeWords(a.Previous), short(a.Snapshot), app))
	}
	if a.Previous == Home && a.place() != Home {
		lines = append(lines, fmt.Sprintf("The next backup fetches %s's data from %s into new volumes here: that is how an app on "+
			"another server is backed up", app, a.place()))
	}
	if strings.TrimSpace(confirm) != app {
		return &infra.ConfirmError{Losses: lines, Want: app}
	}
	srv, err := s.lookup(st, a.Previous)
	if a.Previous != Home && err != nil {
		return err
	}
	forgotten := false
	old, done, err := s.open(a.Previous, srv, false)
	switch {
	case err != nil && unreachable:
		forgotten = true
		s.say("%s can't be reached (%s): its copy of %s is forgotten, not deleted.", a.Previous, firstLine(err.Error()), app)
	case err != nil:
		return fmt.Errorf("%w\n(if that server is gone for good, forget the copy on it: hsctl apps remove-old %s --unreachable)", err, app)
	default:
		defer done()
		s.say("  - %s", lines[0])
		if err := old.remove(app); err != nil {
			return err
		}
	}
	was := a.Previous
	a.Previous, a.Unsaved = "", false
	st.Apps[app] = a
	if a.place() == Home {
		delete(st.Apps, app) // back to how a box is that no app ever left
	}
	if err := s.saveState(st); err != nil {
		return err
	}
	if forgotten {
		s.say("\n%s runs on %s; its last move can no longer be undone. If %s ever comes back, what's left of %s on it is in ~/%s there.",
			app, placeWords(a.place()), was, app, folder(app))
		return nil
	}
	s.say("\nDeleted. %s runs on %s; its last move can no longer be undone.", app, placeWords(a.place()))
	return nil
}
