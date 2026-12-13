package access

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Rishikesh01/homeserver/hsctl/internal/backup"
	"github.com/Rishikesh01/homeserver/hsctl/internal/config"
	"github.com/Rishikesh01/homeserver/hsctl/internal/controlplane"
	"github.com/Rishikesh01/homeserver/hsctl/internal/infra"
	"github.com/Rishikesh01/homeserver/hsctl/internal/interrupt"
	"github.com/Rishikesh01/homeserver/hsctl/internal/layout"
	"github.com/Rishikesh01/homeserver/hsctl/internal/provider"
)

// MoveOptions are `hsctl controlplane move`'s choices.
type MoveOptions struct {
	To       string // config.OnHomeserver or config.OnVPS
	Provider string // the VPS's provider, when moving to a new VPS
	Region   string // the VPS's region, when moving to one for the first time
	Plan     string
	Confirm  string
}

// Move takes the control plane from where it runs to another place: this box → a VPS, a VPS →
// this box, or a VPS → a VPS at another provider. Its database, encryption key and public
// certificate move with it and its public name stays the same, so no device has to do anything:
// users, devices and their VPN addresses, policies and the DNS zone all carry over. The control
// plane is down from the copy until DNS has caught up (the record's TTL is a minute); direct
// tunnels that are already up keep working throughout, relayed ones drop until it is back.
//
// The old place is left stopped, with its data, so Rollback can undo the move. RemoveOld deletes
// it, and only once the operator has typed its name. Only one old place is kept: a move to
// anywhere but back to it waits until it's deleted.
func (s *Service) Move(o MoveOptions) error {
	if err := s.Docker.Require(); err != nil {
		return err
	}
	c := s.settings()
	st := s.LoadState()
	from := c.ControlPlane
	next := c
	next.ControlPlane = o.To
	switch {
	case o.To != config.OnHomeserver && o.To != config.OnVPS:
		return fmt.Errorf("move the control plane to: %s or %s", config.OnHomeserver, config.OnVPS)
	case from == "":
		return errors.New("remote access isn't set up yet — set it up first: hsctl controlplane setup")
	case from == config.OnCloud:
		return errors.New("NetBird Cloud has no export, so leaving it is a rebuild, not a move: " +
			"hsctl controlplane setup --on " + o.To + " --rebuild (every device signs in again)")
	}
	if st.Unfinished {
		return errors.New("remote access was never set up to the end (the last setup stopped half-way, or its server was deleted), " +
			"so there is no control plane to move. Finish the setup, or choose another place for it: hsctl controlplane setup --on " +
			strings.Join(config.ControlPlanes, "|"))
	}
	id := strings.TrimSpace(o.Provider)
	switch {
	case o.To == config.OnHomeserver && id != "":
		return errors.New("--provider chooses where a VPS is made: it only goes with --to vps")
	case o.To == config.OnHomeserver:
	case id == "" && from == config.OnHomeserver && st.Previous == config.OnVPS:
		id = st.PreviousProvider // back to the server it came from
	case id == "":
		id = c.VPSProvider
	}
	if o.To == config.OnVPS {
		// A server that already stands is used as it was made; a new one takes the saved choices
		// when they're this provider's, and what the operator says now either way.
		if srv, ok := st.Servers[id]; ok {
			next.VPSRegion, next.VPSPlan = srv.Region, srv.Plan
		} else if id != c.VPSProvider {
			next.VPSRegion, next.VPSPlan = "", ""
		}
		next.VPSProvider = id
		if o.Region != "" {
			next.VPSRegion = strings.TrimSpace(o.Region)
		}
		if o.Plan != "" {
			next.VPSPlan = strings.TrimSpace(o.Plan)
		}
	}
	if from == o.To && (from == config.OnHomeserver || next.VPSProvider == c.VPSProvider) {
		if from == config.OnVPS {
			return fmt.Errorf("the control plane already runs on a VPS at %s — to have it somewhere else, name another provider: "+
				"hsctl controlplane move --to vps --provider <name> (the choices: hsctl infra providers)", c.VPSProvider)
		}
		return fmt.Errorf("the control plane already runs on the %s", from)
	}
	// The one old place that's kept is the place to go back to. Moving anywhere else would leave
	// it behind with data that is two moves old.
	if st.leftAlready(c) {
		return errBrokenRebuild(c)
	}
	back := st.Previous == o.To && (o.To == config.OnHomeserver || st.PreviousProvider == next.VPSProvider)
	if st.Previous != "" && !back {
		return fmt.Errorf("the control plane's old copy from the last move is still kept (%s). Delete it first, then move: "+
			"hsctl controlplane remove-old --confirm %s", s.oldWords(st), s.OldName())
	}
	check := next
	check.VPN = true
	if err := config.Validate(check); err != nil {
		return err
	}
	if err := s.stands(c); err != nil {
		return err
	}
	if err := s.hostsApps(from); err != nil {
		return err
	}
	// Either way a VPS is involved: the one to create, or the one to copy from.
	if err := s.needTokens(Cloudflare, NetBird); err != nil {
		return err
	}
	if err := s.needProviders(c, next); err != nil {
		return err
	}
	if o.To == config.OnVPS {
		// A server that already stands there (the old place, to go back to) is used as it was
		// made: another region or plan would have Terraform make it anew, with all that's on it gone.
		if prov, err := provider.Load(s.providersDir(), next.VPSProvider); err == nil {
			if err := s.asMade(prov, next.VPSRegion, next.VPSPlan); err != nil {
				return err
			}
		}
		// The server the control plane runs on is in use; one the settings merely name isn't.
		var inUse []string
		if from == config.OnVPS {
			inUse = append(inUse, c.VPSProvider)
		}
		if err := s.noStray(next.VPSProvider, inUse...); err != nil {
			return err
		}
	}
	if s.Backup != nil {
		s.say("== a backup first ==")
		err := s.Backup.Run()
		// A snapshot that was saved, with problems elsewhere (the off-site copy, an app on another
		// server that couldn't be fetched), has what this move needs: the control plane's data.
		// Unless the control plane's own databases were copied while it ran: those may not open.
		var partial *backup.ProblemsError
		if errors.As(err, &partial) && !slices.Contains(partial.Unsafe, layout.ControlPlane) {
			fmt.Fprintf(s.Err, "(the snapshot was saved; its problems are not this move's: %s)\n", strings.Join(partial.Problems, "; "))
			err = nil
		}
		if err != nil {
			return fmt.Errorf("the backup before the move failed, so nothing was moved: %w", err)
		}
	}
	return s.relocate(c, next, true, false, o.Confirm)
}

// stands refuses to move the control plane away from a VPS that isn't there: bringing its
// firewall up to date would make the server anew — one that costs money, with nothing on it to move.
func (s *Service) stands(c config.Settings) error {
	if c.ControlPlane != config.OnVPS || s.TF.Applied(infra.Root(c.VPSProvider)) {
		return nil
	}
	return fmt.Errorf("the settings put the control plane on a VPS at %s, but no server stands there: there's nothing to move "+
		"or go back from. To make one: hsctl controlplane setup", c.VPSProvider)
}

// oldWords says where the kept old copy is.
func (s *Service) oldWords(st State) string {
	if st.Previous == config.OnVPS {
		return "the VPS at " + st.PreviousProvider
	}
	return "on this server"
}

// Rollback undoes the last move: the control plane goes back to where it was, as it was when it
// left. Anything that changed since (a device that joined, a policy edited) is lost with it.
//
// With unreachable, the place the control plane runs on now — a VPS — is taken as out of reach:
// nothing is stopped or changed there. For a server that is gone or hangs, when the kept copy is
// the only control plane left to have.
func (s *Service) Rollback(confirm string, unreachable bool) error {
	if err := s.Docker.Require(); err != nil {
		return err
	}
	c := s.settings()
	st := s.LoadState()
	if st.Previous == "" {
		return errors.New("there's nothing to go back to: no move has been made, or the old place was already deleted")
	}
	if unreachable && c.ControlPlane != config.OnVPS {
		return errors.New("--unreachable is for a control plane on a VPS that can't be reached any more; this one doesn't run on a VPS")
	}
	if !c.SelfHosted() {
		return fmt.Errorf("the control plane is NetBird Cloud's now, and a rebuild isn't undone by a move: the old copy (%s) can't "+
			"be taken up again. To have your own again, delete it and set one up anew: hsctl controlplane remove-old, then "+
			"hsctl controlplane setup --on %s --rebuild", s.oldWords(st), st.Previous)
	}
	if st.leftAlready(c) {
		return errBrokenRebuild(c)
	}
	next := c
	next.ControlPlane = st.Previous
	if st.Previous == config.OnVPS {
		// A rollback uses the old server as it stands: one that is gone would be made anew, empty,
		// and the control plane that works stopped for it.
		if !s.TF.Applied(infra.Root(st.PreviousProvider)) {
			return fmt.Errorf("the old server at %s no longer stands, so there's nothing to go back to. "+
				"Have hsctl forget it: hsctl infra destroy %s", st.PreviousProvider, st.PreviousProvider)
		}
		old := st.Old()
		next.VPSProvider, next.VPSRegion, next.VPSPlan = st.PreviousProvider, old.Region, old.Plan
	}
	// (Out of reach, the server isn't asked for anything: whether it still stands, or its
	// provider's keys, don't matter.)
	sides := []config.Settings{next}
	if !unreachable {
		if err := s.stands(c); err != nil {
			return err
		}
		sides = append(sides, c)
	}
	if err := s.hostsApps(c.ControlPlane); err != nil {
		return err
	}
	if err := s.needTokens(Cloudflare, NetBird); err != nil {
		return err
	}
	if err := s.needProviders(sides...); err != nil {
		return err
	}
	s.say("Going back to %s. Changes made to the VPN since %s are lost.", s.oldWords(st), st.MovedAt)
	return s.relocate(c, next, false, unreachable, confirm)
}

// goneHint says what is left to do when the VPS the control plane runs on can't be reached: go
// back to the copy its last move kept, or, without one, give the server up.
func (s *Service) goneHint(c config.Settings, st State) string {
	if c.ControlPlane != config.OnVPS {
		return ""
	}
	if st.Previous != "" && !st.leftAlready(c) {
		return fmt.Sprintf("\nIf that server is gone or stays out of reach, go back to the copy the last move kept (%s), as it was then: "+
			"hsctl controlplane rollback --unreachable", s.oldWords(st))
	}
	return fmt.Sprintf("\nIf that server is gone for good, give it up and set remote access up anew (every device signs in again): "+
		"hsctl infra destroy %s, then hsctl controlplane setup", c.VPSProvider)
}

// The phases of a move an interrupt can meet (relocate).
const (
	moveBefore    = iota // nothing is stopped yet
	moveSwitching        // stopped at the old place, not yet recorded at the new one
	moveFinishing        // recorded at the new place: DNS, NetBird's configuration and Caddy follow
)

// placeWords names the place c has the control plane at, without asking it anything.
func placeWords(c config.Settings) string {
	if c.ControlPlane == config.OnVPS {
		return "the VPS at " + c.VPSProvider
	}
	return "this server"
}

// relocate switches the control plane from where c has it to where next puts it. With copyData
// it takes the data along (a move); without, the destination's own data is used as it is (a
// rollback). gone is a rollback away from a VPS that can't be reached: nothing is asked of it,
// and nothing stopped there.
//
// Told to stop (Ctrl-C, the terminal closing) while the control plane is stopped at the old place
// and not yet recorded at the new one, it finishes the step under way and then gives up the way
// it does after a failure there: the new place is stopped again, and it says how to start the old.
func (s *Service) relocate(c, next config.Settings, copyData, gone bool, confirm string) (err error) {
	from, to := c.ControlPlane, next.ControlPlane
	gone = gone && !copyData && from == config.OnVPS
	st := s.LoadState()
	token := s.token()
	if !gone {
		if err := s.stands(c); err != nil {
			return err
		}
	}
	// Asked before anything stops: NetBird's configuration is applied again at the end, and the
	// names that lead here need this box's address then.
	homeIP, err := s.homeAddr()
	if err != nil {
		return err
	}

	// ended is closed when this returns, whatever way: an interrupt handler that waits for the
	// switch to be unwound goes on then. (First deferred, so last to run.)
	ended := make(chan struct{})
	defer close(ended)
	// A server made for this move costs money from then on, also when the move doesn't get to it.
	newAt, switched := "", false
	if to == config.OnVPS && !s.TF.Applied(infra.Root(next.VPSProvider)) {
		newAt = next.VPSProvider
	}
	serverNote := func() string {
		if newAt == "" || switched || !s.TF.Applied(infra.Root(newAt)) {
			return ""
		}
		return fmt.Sprintf("A server was made at %s for this move, and costs money while it stands. "+
			"Run the move again to use it, or delete it: hsctl infra destroy %s", newAt, newAt)
	}
	defer func() {
		var ce *infra.ConfirmError
		if err == nil || errors.As(err, &ce) {
			return
		}
		if note := serverNote(); note != "" {
			err = fmt.Errorf("%w\n\n%s", err, note)
		}
	}()
	var watch interrupt.Watch
	defer s.onInterrupt(func(sig os.Signal) {
		fmt.Fprintf(s.Err, "\nthe control plane's move was interrupted (%v)\n", sig)
		switch watch.Raise() {
		case moveSwitching:
			fmt.Fprintln(s.Err, "It is stopped at the old place and not yet running at the new one: the step under way is finished first, "+
				"then the switch is given up where it is…")
			interrupt.Settle(ended)
		case moveFinishing:
			fmt.Fprintf(s.Err, "The control plane already runs on %s. What was left to do (its public DNS record, NetBird's configuration, "+
				"Caddy's route) is finished by: hsctl controlplane setup\n", placeWords(next))
		default:
			fmt.Fprintf(s.Err, "Nothing was stopped: the control plane runs on %s as before.\n", placeWords(c))
			if note := serverNote(); note != "" {
				fmt.Fprintln(s.Err, note)
			}
		}
	})()

	if from == config.OnVPS && !gone {
		// This line's address may have changed since the VPS's firewall was told who may SSH in.
		if st, err = s.ensureVPS(c, confirm); err != nil {
			return err
		}
	}

	// old is the control plane where it runs now; nil when that place is out of reach (gone).
	var old *controlplane.Site
	oldName := placeWords(c)
	if !gone {
		site, done, err := s.site(c, st)
		if err != nil {
			return fmt.Errorf("reaching the control plane where it runs now: %w%s", err, s.goneHint(c, st))
		}
		defer done()
		old, oldName = site, site.Host.Name()
	}
	peers := -1
	if copyData {
		if peers, err = old.API().Peers(token); err != nil {
			return fmt.Errorf("the control plane isn't answering where it runs now, so there's nothing sound to move: %w", err)
		}
	}

	if to == config.OnVPS {
		if st, err = s.ensureVPS(next, confirm); err != nil {
			return err
		}
	}
	dst, dstDone, err := s.site(next, st)
	if err != nil {
		return err
	}
	defer dstDone()

	s.say("== the control plane's bundle on %s ==", dst.Host.Name())
	if err := dst.Deploy(s.options(next), false); err != nil {
		return err
	}
	if copyData {
		// Downloaded before anything stops, so the gap is the copy alone.
		if err := dst.Pull(); err != nil {
			return err
		}
	}

	// Counted again as the last thing before it stops: a device that joined while the images were
	// downloaded is in the data that's copied, and must not make a whole copy look incomplete.
	if copyData {
		if n, err := old.API().Peers(token); err == nil {
			peers = n
		}
	}
	if !watch.Enter(moveSwitching) {
		return fmt.Errorf("%w before anything was stopped", interrupt.ErrStopped)
	}
	if old != nil {
		s.say("== stopping the control plane on %s (devices keep the direct tunnels they have) ==", oldName)
		if err := old.Stop(); err != nil {
			return err
		}
	} else {
		s.say("== the control plane on %s is taken as out of reach: nothing is stopped there ==", oldName)
	}
	// From here the control plane is down until the destination is up. If anything fails, the old
	// place still has everything: say how to get it back.
	// started: the destination was brought up. With the old one started again beside it, two
	// control planes would run on the same keys: it's stopped first.
	started := false
	back := func(err error) error {
		if started {
			if serr := dst.Stop(); serr != nil {
				err = fmt.Errorf("%w\nThe new control plane on %s could NOT be stopped (%v): stop it there before the old one is started", err, dst.Host.Name(), serr)
			}
		}
		if old == nil {
			return fmt.Errorf("%w\n\nNothing was switched: the settings still have the control plane on %s, where nothing was touched, "+
				"and the copy on %s is stopped as it was. Once that is put right, run it again: hsctl controlplane rollback --unreachable",
				err, oldName, dst.Host.Name())
		}
		return fmt.Errorf("%w\n\nThe control plane is stopped. Its data on %s is untouched: start it there again with "+
			"`hsctl controlplane up`. The move can be run again once it's up", err, oldName)
	}
	if copyData {
		s.say("== copying its data to %s ==", dst.Host.Name())
		if err := dst.Stop(); err != nil {
			return back(err)
		}
		if watch.Stopped() {
			return back(interrupt.ErrStopped)
		}
		if err := old.CopyTo(dst); err != nil {
			return back(err)
		}
	}
	if watch.Stopped() {
		return back(interrupt.ErrStopped)
	}
	started = true
	if err := dst.Up(); err != nil {
		return back(err)
	}
	if err := dst.API().WaitReady(3 * time.Minute); err != nil {
		return back(err)
	}
	if peers >= 0 {
		got, err := dst.API().Peers(token)
		if err != nil {
			return back(fmt.Errorf("the control plane on %s doesn't accept hsctl's token after the copy: %w", dst.Host.Name(), err))
		}
		if got != peers {
			return back(fmt.Errorf("the copy isn't complete: %d devices before, %d after", peers, got))
		}
		s.say("all %d devices are known on %s", got, dst.Host.Name())
	}

	// The settings now describe the new place: a run that stops after this is finished by
	// `hsctl controlplane setup`, and the stack starts the right things at boot.
	if !watch.Enter(moveFinishing) {
		return back(interrupt.ErrStopped)
	}
	// Two files say where it runs: the settings, and the record of the place just left (the one
	// that can be returned to, or deleted — after a rollback too). What is being recorded is
	// written down first, in one write, so a run killed between the two is finished from it.
	st.Switching = &Switch{From: from, To: to, Rollback: !copyData, At: time.Now().Format(time.RFC3339)}
	if from == config.OnVPS {
		st.Switching.FromProvider = c.VPSProvider
	}
	if to == config.OnVPS {
		st.Switching.Provider, st.Switching.Region, st.Switching.Plan = next.VPSProvider, next.VPSRegion, next.VPSPlan
	}
	if err := s.saveState(st); err != nil {
		return back(err)
	}
	if s.cutOff != nil && s.cutOff("recorded") {
		return errCutOff
	}
	if err := s.Store.Save(next); err != nil {
		return err
	}
	switched = true
	if s.cutOff != nil && s.cutOff("settings") {
		return errCutOff
	}
	if err := s.settle(dst.Host.Name()); err != nil {
		return err
	}
	st = s.LoadState()
	token = s.token() // a rollback's is the one the database it went back to knows
	// What is left is finished by a setup, whatever stops it: said with every failure from here.
	defer func() {
		var ce *infra.ConfirmError
		if err != nil && !errors.As(err, &ce) {
			err = fmt.Errorf("%w\n\nThe control plane already runs on %s; the move isn't finished (its public DNS record, NetBird's "+
				"configuration or Caddy's route still have to follow). Once that is put right, finish it: hsctl controlplane setup.\n"+
				"To go back to where it was instead: hsctl controlplane rollback", err, dst.Host.Name())
		}
	}()

	// A VPS stops being a device on the VPN when the control plane leaves it; its group can only
	// go once it's out of it, and the next VPS takes its name. Done before anything that can stop
	// the run, so `hsctl controlplane setup` finishing it finds the VPS already gone.
	if from == config.OnVPS {
		if _, err := dst.API().RemovePeer(token, "controlplane"); err != nil {
			return err
		}
		if old != nil {
			// Its own client has nothing to connect to any more.
			_ = old.Host.Docker(layout.NetBirdClient, nil, s.Out, s.Err, "compose", "down", "-v")
		}
	}

	ip, err := s.point(next, st, confirm)
	if err != nil {
		return err
	}
	if err := s.waitPublic(next, ip, dst.RetryCertificate); err != nil {
		return err
	}

	s.say("== NetBird's configuration follows the move ==")
	target := apiTarget{site: dst}
	// A VPS joins with a key that works once, and the VPS just left has used it: the next one
	// gets a new key now, instead of after waiting in vain with the old.
	var fresh []string
	if copyData && from == config.OnVPS && to == config.OnVPS {
		fresh = []string{"netbird_setup_key.controlplane[0]"}
	}
	out, err := s.applyNetBird(next, target, homeIP, confirm, fresh...)
	if err != nil {
		return err
	}
	upstream := "host.docker.internal:" + strconv.Itoa(controlplane.AdminPort)
	if to == config.OnVPS {
		s.say("== the VPS joins the VPN ==")
		if upstream, err = s.joinVPS(next, target, out, homeIP, confirm); err != nil {
			return err
		}
	}
	if err := s.serve(next, upstream); err != nil {
		return err
	}

	s.say("\nThe control plane now runs on %s. Devices don't have to do anything.", dst.Host.Name())
	if old == nil {
		s.say("The one on %s could NOT be stopped: it was out of reach. If that server still stands, it keeps running there and costs money.", oldName)
		s.say("Delete it once you're sure: hsctl controlplane remove-old. Should it come back, `hsctl controlplane rollback` returns to it as it is.")
		return nil
	}
	s.say("The old one on %s is stopped, with its data, so this can be undone: hsctl controlplane rollback", oldName)
	s.say("Once you're sure, delete it: hsctl controlplane remove-old%s", map[bool]string{true: " (the VPS keeps costing money until then)"}[from == config.OnVPS])
	return nil
}

// SwitchPending reports whether a record of a move is half-written: by a move that is running
// right now, or by one that was killed.
func (s *Service) SwitchPending() bool { return s.LoadState().Switching != nil }

// errCutOff stands in for a run killed at a point a test names (Service.cutOff).
var errCutOff = errors.New("cut off")

// FinishSwitch finishes the record of a move or rollback that was killed while it wrote down where the
// control plane runs: the settings name the new place, the place left is kept as the old copy,
// and Terraform's record of NetBird's configuration follows. The control plane itself had been
// started and checked at the new place before any of this was written. Nothing to do, and nothing
// said, the rest of the time.
//
// It writes the settings, the state and Terraform's state files: only ever under the operation
// lock, which the move that writes the same record holds while it runs.
func (s *Service) FinishSwitch() error {
	sw := s.LoadState().Switching
	if sw == nil {
		return nil
	}
	c := s.settings()
	c.ControlPlane = sw.To
	if sw.To == config.OnVPS {
		c.VPSProvider = sw.Provider
	}
	where := placeWords(c)
	if err := s.settle(where); err != nil {
		return fmt.Errorf("a move of the control plane was cut off while it was being recorded, and the record can't be finished: %w\n"+
			"It runs on %s. Run this again as root: sudo hsctl controlplane setup", err, where)
	}
	fmt.Fprintf(s.Err, "A move of the control plane was cut off while it was being recorded. The record is finished now: it runs on %s, "+
		"and the copy at the place it left is kept. What may be left to do (its public DNS record, NetBird's configuration, Caddy's route) "+
		"is finished by: hsctl controlplane setup\n", where)
	return nil
}

// settle writes what State.Switching describes into the settings and the state, and clears it.
// Run again after it broke off, it finishes or does nothing.
func (s *Service) settle(where string) error {
	st := s.LoadState()
	sw := st.Switching
	if sw == nil {
		return nil
	}
	c := s.settings()
	from := c
	from.ControlPlane = sw.From
	if sw.From == config.OnVPS {
		from.VPSProvider = sw.FromProvider
	}
	next := c
	next.ControlPlane = sw.To
	if sw.To == config.OnVPS {
		next.VPSProvider, next.VPSRegion, next.VPSPlan = sw.Provider, sw.Region, sw.Plan
	}
	if err := s.Store.Save(next); err != nil {
		return err
	}
	st.Previous, st.PreviousProvider, st.MovedAt = sw.From, sw.FromProvider, sw.At
	st.Switching = nil
	if err := s.followState(from, next, sw.Rollback); err != nil {
		// The place is recorded all the same: only Terraform's record is behind.
		if serr := s.saveState(st); serr != nil {
			return serr
		}
		return fmt.Errorf("the control plane runs on %s now, but Terraform's record of NetBird's configuration couldn't follow it: %w\n"+
			"Once that is fixed, finish with: hsctl controlplane setup", where, err)
	}
	return s.saveState(st)
}

// OldName is what the operator types to delete the control plane's previous place: the server's
// name at the provider for a VPS, "homeserver" for the copy on this box. "" when there is none.
func (s *Service) OldName() string {
	switch st := s.LoadState(); st.Previous {
	case config.OnVPS:
		if name := st.Old().Name; name != "" {
			return name
		}
		return VPSName
	case config.OnHomeserver:
		return config.OnHomeserver
	}
	return ""
}

// oldVPSRoot is the Terraform root of the provider the old VPS is at, once its keys are there.
func (s *Service) oldVPSRoot() (infra.Root, error) {
	c := s.settings()
	st := s.LoadState()
	c.VPSProvider, c.VPSRegion = st.PreviousProvider, st.Old().Region
	prov, err := s.needProvider(c)
	return infra.Root(prov.ID), err
}

// PreviewRemoveOld says what RemoveOld would delete, in plain sentences.
func (s *Service) PreviewRemoveOld() ([]string, error) {
	lines, _, _, err := s.planRemoveOld(false)
	return lines, err
}

// planRecord plans the deletion of the control plane's public DNS record when nothing of yours
// answers its name any more: the control plane is NetBird Cloud's. Left behind, the name would
// keep naming an address that is given back with the old server — whoever gets it next answers
// for the name. word is "" when there's no record to delete. A preview (write unset) stores
// nothing: when only Caddy has the Cloudflare token so far, it says what goes without a plan.
func (s *Service) planRecord(write bool) (lines []string, word string, err error) {
	if s.settings().SelfHosted() || !s.TF.Applied(infra.DNS) {
		return nil, "", nil
	}
	if !s.HasToken(Cloudflare) {
		return nil, "", fmt.Errorf("the old control plane's public DNS record goes with it, and that needs:\n  - %s\n"+
			"enter it on the dashboard's Remote access page, or with: hsctl infra token cloudflare --file <file>", tokenHelp[Cloudflare])
	}
	if s.env()[envCloudflare] == "" {
		if !write {
			return []string{"Delete the old control plane's public DNS record"}, "", nil
		}
		if err := s.needTokens(Cloudflare); err != nil {
			return nil, "", err
		}
	}
	p, err := s.TF.PlanDestroy(infra.DNS)
	if err != nil {
		return nil, "", err
	}
	return p.Sentences(), p.Confirmation(), nil
}

// planRemoveOld plans the old place's deletion: what goes, in plain sentences, and for a VPS the
// word its teardown plan wants before it's carried out. That word is the plan's own business (a
// provider's server needn't have a name); what the operator types is always OldName. dnsWord is
// the same for the public record's deletion, "" when the record stays (planRecord).
func (s *Service) planRemoveOld(write bool) (lines []string, word, dnsWord string, err error) {
	previous := s.LoadState().Previous
	if previous != config.OnVPS && previous != config.OnHomeserver {
		return nil, "", "", errors.New("there's no old control plane left to delete")
	}
	record, dnsWord, err := s.planRecord(write)
	if err != nil {
		return nil, "", "", err
	}
	if previous == config.OnHomeserver {
		lines = []string{"Delete the stopped control plane on this server: its containers and its copy of the data (the database and the public certificate)"}
		return append(lines, record...), "", dnsWord, nil
	}
	root, err := s.oldVPSRoot()
	if err != nil {
		return nil, "", "", err
	}
	p, err := s.TF.PlanDestroy(root)
	if err != nil {
		return nil, "", "", err
	}
	return append(p.Sentences(), record...), p.Confirmation(), dnsWord, nil
}

// RemoveOld deletes the control plane's previous place for good: the VPS with everything on it,
// its static IP, firewall and key, or the stopped copy on this box. It needs confirm to be the
// old place's name (OldName), typed by the operator; after it, Rollback is no longer possible.
func (s *Service) RemoveOld(confirm string) error {
	st := s.LoadState()
	if st.Previous == "" {
		return errors.New("there's no old control plane left to delete")
	}
	c := s.settings()
	if st.leftAlready(c) {
		return errBrokenRebuild(c)
	}
	// Deleting the VPS deletes everything on it, an app that was moved there included.
	if st.Previous == config.OnVPS {
		if err := s.ServerBusy(st.Old().IP); err != nil {
			return err
		}
	}
	lines, word, dnsWord, err := s.planRemoveOld(true)
	if err != nil {
		return err
	}
	want := s.OldName()
	if strings.TrimSpace(confirm) != want {
		return &infra.ConfirmError{Losses: lines, Want: want}
	}
	for _, l := range lines {
		s.say("  - %s", l)
	}
	if dnsWord != "" {
		// First, while the address the record names is still the old server's.
		if err := s.TF.Apply(infra.DNS, dnsWord); err != nil {
			return fmt.Errorf("deleting the old control plane's public DNS record: %w", err)
		}
	}
	switch st.Previous {
	case config.OnVPS:
		root, err := s.oldVPSRoot()
		if err != nil {
			return err
		}
		if err := s.TF.Apply(root, word); err != nil {
			return err
		}
		s.keys().Forget(st.Old().IP)
		delete(st.Servers, st.PreviousProvider)
		old := c
		old.ControlPlane, old.VPSProvider = config.OnVPS, st.PreviousProvider
		_ = os.Remove(s.stateAt(old)) // Terraform's state of the database that just went
	case config.OnHomeserver:
		c.ControlPlane = config.OnHomeserver
		_ = os.Remove(s.stateAt(c))
		site, done, err := s.site(c, st)
		if err != nil {
			return err
		}
		defer done()
		if err := site.Remove(); err != nil {
			return err
		}
	}
	st.Previous, st.PreviousProvider, st.MovedAt = "", "", ""
	if err := s.saveState(st); err != nil {
		return err
	}
	s.say("\nDeleted. The move can no longer be undone.")
	return nil
}
