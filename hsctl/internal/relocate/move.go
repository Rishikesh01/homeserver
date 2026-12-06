package relocate

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/Rishikesh01/homeserver/hsctl/internal/backup"
	"github.com/Rishikesh01/homeserver/hsctl/internal/infra"
	"github.com/Rishikesh01/homeserver/hsctl/internal/layout"
	"github.com/Rishikesh01/homeserver/hsctl/internal/paths"
)

// MoveOptions are `hsctl apps move`'s choices.
type MoveOptions struct {
	App string // the app's compose folder
	To  string // "homeserver", "vps" or a server's name
	// Snapshot is the snapshot whose data is restored at the new place. "" is the one the move
	// takes itself when the app runs here; from a server one must be named, or Latest set.
	Snapshot string
	// Latest restores the newest snapshot when the app comes from a server, where no fresh one can
	// be taken: saying so is the operator accepting that what changed there since isn't in it.
	Latest bool
	// SourceGone moves an app away from a server that can't be reached any more: nothing is
	// stopped there and no old copy is recorded.
	SourceGone bool
}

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

// Move takes one app from where it runs to another place: this box → a server, a server → this
// box, or one server → another. The app's data at the new place is what a snapshot holds: the one
// taken as the move starts when the app runs here, or the one the operator names.
//
// Nothing is changed until every refusal has had its say, and the app keeps running where it is
// until it answers at the new place. Only then is it stopped at the old one, which keeps its
// containers' data so the move can be undone (move it back) — until RemoveOld deletes that copy.
// Any failure before that leaves the app running where it was, and what was half-made at the new
// place is removed.
func (s *Service) Move(o MoveOptions) error {
	app, to := strings.TrimSpace(o.App), strings.TrimSpace(o.To)
	cfg := s.Store.Loaded()
	st := s.LoadState()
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
	case o.Snapshot != "" && o.Latest:
		return errors.New("--snapshot names the snapshot to restore and --latest means the newest: give one of them")
	case from != Home && o.Snapshot == "" && !o.Latest:
		return fmt.Errorf("%s runs on %s, where hsctl can't take a backup yet: the move restores a snapshot from this server's backups, "+
			"and whatever changed on %s after that snapshot is NOT in it. Say which one: --snapshot <id> (hsctl backup list), "+
			"or --latest for the newest", app, from, from)
	case o.SourceGone && from == Home:
		return errors.New("--source-gone is for an app on a server that can't be reached any more; this one runs here")
	}
	// A snapshot the operator named has to exist before anything else happens. (The one a move
	// takes itself doesn't exist yet.)
	var snap backup.Snapshot
	if o.Snapshot != "" || from != Home {
		snaps, err := s.Backup.SnapshotList()
		if err != nil {
			return err
		}
		if snap, err = backup.FindSnapshot(snaps, o.Snapshot); err != nil {
			return err
		}
	}

	// Both ends: where the app is (it's stopped there at the end, and says which volumes it has),
	// and where it goes, which must be reachable and fit to run it.
	var src *site
	if !o.SourceGone {
		srv, err := s.lookup(st, from)
		if from != Home && err != nil {
			return err
		}
		var done func()
		if src, done, err = s.open(from, srv, false); err != nil {
			return fmt.Errorf("%w\n(if that server is gone for good, bring the app back without it: add --source-gone)", err)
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
	oldCopy := cur.Previous == to
	leftover, err := dst.claim(app, oldCopy)
	if err != nil {
		return err
	}
	var want []string
	if src != nil {
		all, err := src.allVolumes(app)
		if err != nil {
			return err
		}
		want = backup.AppVolumes(all, app)
	}

	nothing := func(err error) error {
		return fmt.Errorf("%w\n\n%s still runs on %s, as before; nothing was changed on %s", err, app, placeWords(from), placeWords(to))
	}
	if from == Home {
		s.say("== a backup first ==")
		if err := s.Backup.Run(); err != nil {
			return nothing(fmt.Errorf("the backup before the move failed, so nothing was moved: %w", err))
		}
		if o.Snapshot == "" {
			snaps, err := s.Backup.SnapshotList()
			if err == nil {
				snap, err = backup.FindSnapshot(snaps, "")
			}
			if err != nil {
				return nothing(fmt.Errorf("finding the snapshot just taken: %w", err))
			}
		}
	} else {
		s.say("No backup is taken: %s runs on %s. It comes back as it was in snapshot %s (%s);", app, from, snap.Short, when(snap))
		s.say("anything that changed on %s since then is NOT part of this move. It stays in the copy kept there.", from)
	}

	s.say("\n== %s out of snapshot %s (%s) ==", app, snap.Short, when(snap))
	scratch := s.scratch()
	// Whatever happens, the plaintext copy of the app's data goes.
	defer os.RemoveAll(scratch)
	if err := s.Backup.ExtractApp(app, snap.ID, scratch); err != nil {
		return nothing(fmt.Errorf("extracting %s from snapshot %s: %w", app, snap.Short, err))
	}
	plan, err := backup.PlanApp(app, scratch, want)
	if err != nil {
		return nothing(fmt.Errorf("snapshot %s can't be used for %s: %w", snap.Short, app, err))
	}
	size, err := plan.Size()
	if err != nil {
		return nothing(err)
	}
	free, err := dst.free()
	if err != nil {
		return nothing(err)
	}
	if free < size+diskHeadroom {
		return nothing(fmt.Errorf("%s doesn't have the room: %s's data in the snapshot is %s and its images need about %s more, "+
			"but only %s is free there", placeWords(to), app, Bytes(size), Bytes(diskHeadroom), Bytes(free)))
	}

	// From here the destination is written to. If anything fails, it's cleared again; the app
	// hasn't been touched where it runs.
	written := false // the destination's volumes have been touched
	undo := func(cause error) error {
		if !written && (oldCopy || dst.m == nil) {
			// What's there is the copy the app left (or, here, the repo's own folder): still whole.
			return fmt.Errorf("%w\n\n%s still runs on %s, as before; its data on %s wasn't touched", cause, app, placeWords(from), placeWords(to))
		}
		msg := fmt.Sprintf("%s still runs on %s, as before. What was half-made on %s has been removed", app, placeWords(from), placeWords(to))
		if rerr := dst.remove(app); rerr != nil {
			msg = fmt.Sprintf("%s still runs on %s, as before. What was half-made on %s could NOT be removed (%v) — "+
				"the next move there clears it", app, placeWords(from), placeWords(to), rerr)
		}
		if oldCopy {
			// The copy kept there was being replaced by the snapshot's data: it's no longer what
			// the app left, so it isn't kept as that.
			cur.Previous = ""
			st.Apps[app] = cur
			if serr := s.saveState(st); serr != nil {
				msg += fmt.Sprintf(" (recording that failed: %v)", serr)
			}
			msg += ". The old copy that was kept there went with it"
		}
		return fmt.Errorf("%w\n\n%s", cause, msg)
	}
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
	if dst.m != nil {
		if err := dst.deploy(app); err != nil {
			return undo(err)
		}
	}
	// Nothing may be using the volumes while they're filled (a kept copy is stopped already).
	if err := dst.down(app); err != nil {
		return undo(err)
	}
	written = true
	if _, err := s.Backup.Put(plan, dst.place); err != nil {
		return undo(err)
	}
	if err := dst.up(app); err != nil {
		return undo(err)
	}
	s.say("waiting for %s to answer there...", app)
	if err := dst.wait(app); err != nil {
		return undo(err)
	}
	if s.Publish != nil {
		if err := s.Publish.Publish(app, to); err != nil {
			return undo(fmt.Errorf("pointing %s's name at %s: %w", app, placeWords(to), err))
		}
	}

	// It answers at the new place: now, and only now, the old one stops.
	if src != nil {
		s.say("\n== stopping %s on %s (its data there is kept) ==", app, placeWords(from))
		if err := src.down(app); err != nil {
			_ = src.up(app) // a half-stopped app is started again: it stays where it was
			if s.Publish != nil {
				_ = s.Publish.Publish(app, from)
			}
			return undo(err)
		}
	}
	moved := App{On: to, Previous: from, MovedAt: s.Now().Format(time.RFC3339), Snapshot: snap.ID}
	if src == nil {
		moved.Previous = "" // the server is gone, and the copy on it with it
	}
	st.Apps[app] = moved
	if to == Home && moved.Previous == "" {
		delete(st.Apps, app) // back to how a box is that no app ever left
	}
	if to == VPS {
		st.Servers[VPS] = dstSrv // "vps" keeps meaning this server while the app is on it
	}
	if err := s.saveState(st); err != nil {
		return fmt.Errorf("%s now runs on %s and is stopped on %s, but recording that failed: %w", app, placeWords(to), placeWords(from), err)
	}
	if s.Publish != nil && src != nil {
		if err := s.Publish.Unpublish(app, from); err != nil {
			fmt.Fprintf(s.Err, "%s's name still has its old settings on %s: %v\n", app, placeWords(from), err)
		}
	}

	s.say("\n%s now runs on %s, with its data as of snapshot %s (%s).", app, placeWords(to), snap.Short, when(snap))
	if from == Home {
		s.say("Anything written to it here after that backup started is only in the copy kept on this server.")
	}
	if to != Home {
		port := s.port(app)
		s.say("Its port answers on that machine's loopback only. To reach it by hand:")
		s.say("  ssh -L %d:127.0.0.1:%d %s@%s   then open http://localhost:%d", port, port, dstSrv.User, dstSrv.Host, port)
		if s.Publish == nil {
			s.say("Its VPN name (%s.%s) doesn't lead there yet.", layout.AppWeb[app].Host, cfg.AppDomain)
		}
		s.say("Backups taken here don't include what it writes there.")
	}
	if src != nil {
		s.say("The copy on %s is stopped, with its data, so this can be undone by moving it back.", placeWords(from))
		s.say("Once you're sure, delete it: hsctl apps remove-old %s", app)
	}
	return nil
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
func (s *Service) RemoveOld(app, confirm string) error {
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
	what := "its containers and its data there (Docker volumes)"
	if a.Previous != Home {
		what += ", and its folder"
	}
	lines := []string{fmt.Sprintf("Delete the stopped copy of %s on %s: %s. %s itself keeps running on %s",
		app, placeWords(a.Previous), what, app, placeWords(a.place()))}
	if strings.TrimSpace(confirm) != app {
		return &infra.ConfirmError{Losses: lines, Want: app}
	}
	srv, err := s.lookup(st, a.Previous)
	if a.Previous != Home && err != nil {
		return err
	}
	old, done, err := s.open(a.Previous, srv, false)
	if err != nil {
		return err
	}
	defer done()
	for _, l := range lines {
		s.say("  - %s", l)
	}
	if err := old.remove(app); err != nil {
		return err
	}
	a.Previous = ""
	st.Apps[app] = a
	if a.place() == Home {
		delete(st.Apps, app) // back to how a box is that no app ever left
	}
	if err := s.saveState(st); err != nil {
		return err
	}
	s.say("\nDeleted. %s runs on %s; its last move can no longer be undone.", app, placeWords(a.place()))
	return nil
}
