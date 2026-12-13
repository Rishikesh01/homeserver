package access

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/Rishikesh01/homeserver/hsctl/internal/config"
	"github.com/Rishikesh01/homeserver/hsctl/internal/fsutil"
)

// FetchControlPlane copies the data of a control plane that runs on a VPS into dir, for the
// backup to keep: on the VPS it is in no volume of this box. It returns where the control plane
// is, "" when there is nothing to fetch: it runs on this box (the backup takes its volume) or at
// NetBird Cloud. A VPS that is off the record, or whose setup isn't finished, is a fetch that
// failed: the backup then keeps the copy it has.
//
// The server is given half a minute to answer, not the minutes a new one gets: this runs in the
// nightly backup, which goes on without it.
func (s *Service) FetchControlPlane(dir string) (string, error) {
	c := s.settings()
	if c.ControlPlane != config.OnVPS || !c.SelfHosted() {
		return "", nil
	}
	if err := Check(s.Repo); err != nil {
		return "a VPS", err
	}
	st := s.LoadState()
	srv := st.Servers[c.VPSProvider]
	// Not "nothing to fetch": told that, the backup drops the copy it keeps from earlier nights —
	// which, with the server gone, is the only one there is.
	if srv.IP == "" {
		return "a VPS", errors.New("the control plane is set to run on a VPS, but no server is on record for it (it was torn down, or never made). " +
			"To bring it back from a backup's copy: sudo hsctl controlplane restore")
	}
	where := "the VPS at " + srv.IP
	if st.Unfinished {
		return where, errors.New("the control plane's setup on its VPS isn't finished, so its data wasn't copied. Finish it (hsctl controlplane setup), " +
			"or bring it back from a backup's copy: sudo hsctl controlplane restore")
	}
	s.sshWait = 30 * time.Second
	defer func() { s.sshWait = 0 }()
	site, done, err := s.site(c, st)
	if err != nil {
		// (The usual reason on a home line: its address changed, and the server's firewall still
		// has the old one.)
		if moved := s.AddressChanged(); moved != "" && !strings.Contains(err.Error(), moved) {
			err = fmt.Errorf("%w\n%s", err, moved)
		}
		return where, err
	}
	defer done()
	if !site.HasData() {
		return where, errors.New("that server holds no control plane's data")
	}
	if err := site.SaveTo(dir); err != nil {
		return where, err
	}
	// With the copy: the token this database knows hsctl by. A restore of this copy after the
	// token was renewed would otherwise have no token the control plane accepts.
	if tok := s.token(); tok != "" {
		if err := fsutil.WritePrivate(filepath.Join(dir, savedTokenFile), tok+"\n"); err != nil {
			return where, err
		}
	}
	if !site.Running() {
		return where, &Stopped{Where: where}
	}
	return where, nil
}

// Stopped is a control plane whose data was copied whole, but which isn't running on its server.
type Stopped struct{ Where string }

// CopiedAnyway marks it for the backup: the snapshot has the data, and still ends with a problem.
func (e *Stopped) CopiedAnyway() {}

func (e *Stopped) Error() string {
	return fmt.Sprintf("the control plane on %s is NOT RUNNING (its data was copied). Devices can't sign in or find each other "+
		"anew until it runs. Start it: hsctl controlplane setup", e.Where)
}
