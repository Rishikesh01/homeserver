package access

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/Rishikesh01/homeserver/hsctl/internal/backup"
	"github.com/Rishikesh01/homeserver/hsctl/internal/config"
	"github.com/Rishikesh01/homeserver/hsctl/internal/controlplane"
	"github.com/Rishikesh01/homeserver/hsctl/internal/infra"
	"github.com/Rishikesh01/homeserver/hsctl/internal/layout"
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
// plane is down from the copy until DNS has caught up (the record's TTL is a minute); tunnels
// that are already up keep working throughout.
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
		var partial *backup.ProblemsError
		if errors.As(err, &partial) {
			fmt.Fprintf(s.Err, "(the snapshot was saved; its problems are not this move's: %s)\n", strings.Join(partial.Problems, "; "))
			err = nil
		}
		if err != nil {
			return fmt.Errorf("the backup before the move failed, so nothing was moved: %w", err)
		}
	}
	return s.relocate(c, next, true, o.Confirm)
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
func (s *Service) Rollback(confirm string) error {
	if err := s.Docker.Require(); err != nil {
		return err
	}
	c := s.settings()
	st := s.LoadState()
	if st.Previous == "" {
		return errors.New("there's nothing to go back to: no move has been made, or the old place was already deleted")
	}
	next := c
	next.ControlPlane = st.Previous
	if st.Previous == config.OnVPS {
		old := st.Old()
		next.VPSProvider, next.VPSRegion, next.VPSPlan = st.PreviousProvider, old.Region, old.Plan
	}
	if err := s.hostsApps(c.ControlPlane); err != nil {
		return err
	}
	if err := s.needTokens(Cloudflare, NetBird); err != nil {
		return err
	}
	if err := s.needProviders(c, next); err != nil {
		return err
	}
	s.say("Going back to %s. Changes made to the VPN since %s are lost.", s.oldWords(st), st.MovedAt)
	return s.relocate(c, next, false, confirm)
}

// relocate switches the control plane from where c has it to where next puts it. With copyData
// it takes the data along (a move); without, the destination's own data is used as it is (a
// rollback).
func (s *Service) relocate(c, next config.Settings, copyData bool, confirm string) error {
	from, to := c.ControlPlane, next.ControlPlane
	st := s.LoadState()
	token := s.env()[envNetBird]
	var err error
	if from == config.OnVPS {
		// This line's address may have changed since the VPS's firewall was told who may SSH in.
		if st, err = s.ensureVPS(c, confirm); err != nil {
			return err
		}
	}

	old, oldDone, err := s.site(c, st)
	if err != nil {
		return fmt.Errorf("reaching the control plane where it runs now: %w", err)
	}
	defer oldDone()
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
	s.say("== stopping the control plane on %s (devices keep the tunnels they have) ==", old.Host.Name())
	if err := old.Stop(); err != nil {
		return err
	}
	// From here the control plane is down until the destination is up. If anything fails, the old
	// place still has everything: say how to get it back.
	back := func(err error) error {
		return fmt.Errorf("%w\n\nThe control plane is stopped. Its data on %s is untouched: start it there again with "+
			"`hsctl controlplane up`. The move can be run again once it's up", err, old.Host.Name())
	}
	if copyData {
		s.say("== copying its data to %s ==", dst.Host.Name())
		if err := dst.Stop(); err != nil {
			return back(err)
		}
		if err := old.CopyTo(dst); err != nil {
			return back(err)
		}
	}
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
	if err := s.Store.Save(next); err != nil {
		return err
	}
	// The place just left is the one that can be returned to, or deleted (after a rollback too).
	st.Previous, st.PreviousProvider, st.MovedAt = from, "", time.Now().Format(time.RFC3339)
	if from == config.OnVPS {
		st.PreviousProvider = c.VPSProvider
	}
	if err := s.saveState(st); err != nil {
		return err
	}

	// A VPS stops being a device on the VPN when the control plane leaves it; its group can only
	// go once it's out of it, and the next VPS takes its name. Done before anything that can stop
	// the run, so `hsctl controlplane setup` finishing it finds the VPS already gone.
	if from == config.OnVPS {
		if _, err := dst.API().RemovePeer(token, "controlplane"); err != nil {
			return err
		}
		// Its own client has nothing to connect to any more.
		_ = old.Host.Docker(layout.NetBirdClient, nil, s.Out, s.Err, "compose", "down", "-v")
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
	homeIP, _ := s.Local.VPNAddr()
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
	s.say("The old one on %s is stopped, with its data, so this can be undone: hsctl controlplane rollback", old.Host.Name())
	s.say("Once you're sure, delete it: hsctl controlplane remove-old%s", map[bool]string{true: " (the VPS keeps costing money until then)"}[from == config.OnVPS])
	return nil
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
	lines, _, err := s.planRemoveOld()
	return lines, err
}

// planRemoveOld plans the old place's deletion: what goes, in plain sentences, and for a VPS the
// word its teardown plan wants before it's carried out. That word is the plan's own business (a
// provider's server needn't have a name); what the operator types is always OldName.
func (s *Service) planRemoveOld() (lines []string, word string, err error) {
	switch s.LoadState().Previous {
	case config.OnVPS:
		root, err := s.oldVPSRoot()
		if err != nil {
			return nil, "", err
		}
		p, err := s.TF.PlanDestroy(root)
		if err != nil {
			return nil, "", err
		}
		return p.Sentences(), p.Confirmation(), nil
	case config.OnHomeserver:
		return []string{"Delete the stopped control plane on this server: its containers and its copy of the data (the database and the public certificate)"}, "", nil
	}
	return nil, "", errors.New("there's no old control plane left to delete")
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
	if st.Previous == c.ControlPlane && (st.Previous == config.OnHomeserver || st.PreviousProvider == c.VPSProvider) {
		return errors.New("the control plane runs there right now — that isn't an old copy")
	}
	// Deleting the VPS deletes everything on it, an app that was moved there included.
	if st.Previous == config.OnVPS {
		if err := s.ServerBusy(st.Old().IP); err != nil {
			return err
		}
	}
	lines, word, err := s.planRemoveOld()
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
	case config.OnHomeserver:
		c.ControlPlane = config.OnHomeserver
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
