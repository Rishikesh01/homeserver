package access

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Rishikesh01/homeserver/hsctl/internal/config"
	"github.com/Rishikesh01/homeserver/hsctl/internal/controlplane"
	"github.com/Rishikesh01/homeserver/hsctl/internal/infra"
	"github.com/Rishikesh01/homeserver/hsctl/internal/paths"
)

// RestoreWord is what the operator types to have the data of a control plane that is on its
// server replaced by a backup's copy.
const RestoreWord = "restore-control-plane"

// RestoreOptions are what a restore of the control plane is given.
type RestoreOptions struct {
	Snapshot string // "" is the newest snapshot
	Confirm  string
}

// savedTokenFile is the file in the backup's copy of a control plane that holds the token hsctl
// logged in to it with when the copy was taken. A copy that is put back knows that token, and not
// one made since. (It stays on this box: only the databases and the certificate go to the server.)
const savedTokenFile = "hsctl-token"

// savedHere is where the nightly backup keeps its copy of a control plane on a VPS, between runs.
func (s *Service) savedHere() string { return s.Repo.Path(paths.Staging, "controlplane") }

// Restore puts the data of a control plane that runs on a VPS back from a backup: onto the server
// that is there, or onto a new one when it is gone. The database comes back with every device,
// user and key in it, and the key it is encrypted with never left this box, so nobody signs in
// again: devices find the control plane by its name, which is pointed at the server.
//
// What the server holds is replaced only once the operator typed RestoreWord, and only after the
// whole copy has arrived beside it (controlplane.Site.Import).
func (s *Service) Restore(o RestoreOptions) error {
	if err := Check(s.Repo); err != nil {
		return err
	}
	c := s.settings()
	switch {
	case !c.SelfHosted():
		return errors.New("there's no control plane of your own to restore (remote access isn't set up, or it uses NetBird Cloud)")
	case c.ControlPlane != config.OnVPS:
		return errors.New("the control plane runs on this server: its data is in this server's volumes, which every snapshot holds. " +
			"It comes back with them: sudo hsctl backup restore")
	case s.Saved == nil:
		return errors.New("backups aren't available")
	}
	if !controlplane.Bootstrapped(s.Repo.Path(controlplane.Folder)) {
		return fmt.Errorf("%w: %s, which keeps the key the control plane's database is encrypted with, is gone or has no key in it. "+
			"Put it back first — every snapshot holds it (sudo hsctl backup restore --snapshot <id>, or restic restore --include controlplane/.env)",
			controlplane.ErrKeyMissing, s.Repo.Path(controlplane.Folder, ".env"))
	}
	snapshot := o.Snapshot
	if snapshot == "" {
		snapshot = "latest"
	}
	dir, fetched, cleanup, err := s.Saved(snapshot)
	if cleanup != nil {
		// Also when it failed: what was extracted so far is the database in plain.
		defer cleanup()
	}
	if err != nil {
		return err
	}
	asOf := "an unknown time"
	if t, err := time.Parse(time.RFC3339, fetched); err == nil {
		asOf = t.Local().Format("2006-01-02 15:04")
	}
	if err := s.needTokens(Cloudflare); err != nil {
		return err
	}
	st, err := s.ensureVPS(c, o.Confirm)
	if err != nil {
		return err
	}
	site, done, err := s.site(c, st)
	if err != nil {
		return err
	}
	defer done()
	if site.HasData() && strings.TrimSpace(o.Confirm) != RestoreWord {
		return &infra.ConfirmError{Want: RestoreWord, Losses: []string{
			fmt.Sprintf("Replace the control plane's database on %s with the backup's copy, as it was on %s. Devices and users "+
				"added after that are gone from it and join again; devices it knew keep their place", site.Host.Name(), asOf),
			"If the control plane on that server works, there is nothing to restore: don't confirm",
		}}
	}
	s.say("== the control plane's data on %s, as the backup has it (%s) ==", site.Host.Name(), asOf)
	if err := site.Deploy(s.options(c), false); err != nil {
		return err
	}
	wasRunning := site.Running()
	if site.HasData() {
		if err := site.Stop(); err != nil {
			return err
		}
	}
	if err := site.RestoreFrom(dir); err != nil {
		left := "what " + site.Host.Name() + " held was left as it was"
		if wasRunning {
			// It worked before this, on the data that is still there: it is started again.
			if uerr := site.Up(); uerr != nil {
				left += fmt.Sprintf(", but the control plane, stopped for the restore, could NOT be started again (%v) — start it: hsctl controlplane setup", uerr)
			} else {
				left += ", and the control plane runs on it again"
			}
		}
		return fmt.Errorf("the copy didn't arrive whole; %s: %w", left, err)
	}
	// From here it is a setup's work: start it, check hsctl's token, point the name, bring this
	// box and the groups, policies and keys in line.
	s.restoring = true
	s.savedToken = ""
	if b, err := os.ReadFile(filepath.Join(dir, savedTokenFile)); err == nil {
		s.savedToken = strings.TrimSpace(string(b))
	}
	defer func() { s.restoring, s.savedToken = false, "" }()
	if err := s.setupSelfHosted(c, o.Confirm); err != nil {
		return fmt.Errorf("%w\n\nThe control plane's data is back on %s. Once what stopped this is fixed, finish with: hsctl controlplane setup",
			err, site.Host.Name())
	}
	if st := s.LoadState(); st.Unfinished {
		st.Unfinished = false
		if err := s.saveState(st); err != nil {
			return err
		}
	}
	s.say("\nThe control plane is back, as it was on %s. Devices it knew then reconnect by themselves, within a few minutes;", asOf)
	s.say("one that joined after that backup has to join again.")
	return nil
}
