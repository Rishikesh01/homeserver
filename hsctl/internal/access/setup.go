package access

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Rishikesh01/homeserver/hsctl/internal/config"
	"github.com/Rishikesh01/homeserver/hsctl/internal/controlplane"
	"github.com/Rishikesh01/homeserver/hsctl/internal/envfile"
	"github.com/Rishikesh01/homeserver/hsctl/internal/fsutil"
	"github.com/Rishikesh01/homeserver/hsctl/internal/infra"
	"github.com/Rishikesh01/homeserver/hsctl/internal/layout"
	"github.com/Rishikesh01/homeserver/hsctl/internal/paths"
	"github.com/Rishikesh01/homeserver/hsctl/internal/provider"
	"github.com/Rishikesh01/homeserver/hsctl/internal/remote"
	"github.com/Rishikesh01/homeserver/hsctl/internal/vpn"
)

// HomeserverHTTPSPort is where the control plane's public listener is published on this box: the
// port the router forwards 443 to (443 itself is the apps' Caddy).
const HomeserverHTTPSPort = 8449

// SetupOptions are `hsctl controlplane setup`'s choices; empty ones keep what's saved.
type SetupOptions struct {
	On        string // config.OnHomeserver, OnVPS or OnCloud
	Domain    string // the control plane's public name (self-hosted)
	Zone      string // the DNS zone that holds it
	URL       string // the management API (NetBird Cloud)
	Provider  string // the VPS's provider: a folder under infra/providers/
	Region    string // the VPS's region
	Plan      string // the VPS's plan
	AppDomain string // the base the app names live under
	Email     string // the owner's login and the certificates' contact
	// Rebuild allows switching between NetBird Cloud and a control plane of our own: nothing
	// carries over, and every device signs in again.
	Rebuild bool
	// Confirm is what the operator typed for a plan that deletes or replaces something.
	Confirm string
}

// merge lays the options over the saved settings.
func (o SetupOptions) merge(c *config.Settings) {
	clean := func(s string) string { return strings.ToLower(strings.TrimSuffix(strings.TrimSpace(s), ".")) }
	set := func(dst *string, v string) {
		if strings.TrimSpace(v) != "" {
			*dst = strings.TrimSpace(v)
		}
	}
	set(&c.ControlPlane, o.On)
	if o.Domain != "" {
		// A new name usually means a new zone too: let Normalize derive it again.
		if d := clean(o.Domain); d != c.NetBirdDomain && o.Zone == "" {
			c.DNSZone = ""
		}
		c.NetBirdDomain = clean(o.Domain)
	}
	if o.Zone != "" {
		c.DNSZone = clean(o.Zone)
	}
	if o.AppDomain != "" {
		c.AppDomain = clean(o.AppDomain)
	}
	set(&c.NetBirdURL, o.URL)
	// Another provider has other regions and plans: the saved ones don't carry over.
	if id := strings.TrimSpace(o.Provider); id != "" && id != c.VPSProvider {
		c.VPSProvider, c.VPSRegion, c.VPSPlan = id, "", ""
	}
	set(&c.VPSRegion, o.Region)
	set(&c.VPSPlan, o.Plan)
	set(&c.ACMEEmail, o.Email)
}

// Setup makes the apps reachable from anywhere, with the control plane where o says: it creates
// what's missing (the VPS, the public record, the control plane and its owner, NetBird's groups,
// policies and VPN-only zone), joins this box to the VPN and switches Caddy's VPN sites on. Every
// step leaves things as it found them when they're already right, so a run that stopped half-way
// is finished by running it again. LAN access isn't touched at any point.
func (s *Service) Setup(o SetupOptions) error {
	if err := s.Docker.Require(); err != nil {
		return err
	}
	if !fsutil.Exists(s.Repo.Path(layout.Proxy, ".env")) {
		return errors.New("the stack isn't set up yet — run the setup first (dashboard, or hsctl setup), then set up remote access")
	}
	c := s.settings()
	before := c
	was, wasAt := c.ControlPlane, c.VPSProvider
	o.merge(&c)
	s.Store.Normalize(&c)
	if c.ControlPlane == "" {
		return fmt.Errorf("choose where the control plane runs: --on %s", strings.Join(config.ControlPlanes, "|"))
	}
	if c.AppDomain == "" {
		return errors.New("choose the base the app names live under: --app-domain home.example.com")
	}
	check := c
	check.VPN = true // the VPN settings are needed from here on, whether the mode is on yet or not
	if err := config.Validate(check); err != nil {
		return err
	}
	if c.SelfHosted() && (c.ACMEEmail == "" || strings.HasSuffix(c.ACMEEmail, "@example.com")) {
		return errors.New("give your email address (--email): it becomes the control plane's owner login and the certificates' contact")
	}
	// rebuild: between NetBird Cloud and a control plane of your own. restart: between this server
	// and a VPS, while the setup at the place the settings name never finished — there is no
	// control plane to move then, only what the unfinished setup left to clear away.
	rebuild, restart := false, false
	if was != "" && was != c.ControlPlane && (was == config.OnCloud) == (c.ControlPlane == config.OnCloud) {
		st := s.LoadState()
		if st.Unfinished && st.Previous == "" && len(st.Names) > 0 {
			// Its setup has to be finished where it is (its server was torn down, say): apps on
			// other servers are reached over this VPN, and another place would start a new one.
			return fmt.Errorf("%s runs on another server and is reached over the VPN of the control plane on the %s, whose setup isn't finished. "+
				"Finish it there (hsctl controlplane setup --on %s), or bring every app home first (sudo hsctl apps move <app> --to homeserver)",
				s.movedWords(st.Names), was, was)
		}
		if !st.Unfinished || st.Previous != "" {
			return fmt.Errorf("the control plane already runs on the %s — move it with: hsctl controlplane move --to %s", was, c.ControlPlane)
		}
		if was == config.OnVPS && s.TF.Applied(infra.Root(wasAt)) {
			return fmt.Errorf("the setup on a VPS at %s never finished, but a server was made there and costs money while it stands. "+
				"Delete it first, then run this again: hsctl infra destroy %s", wasAt, wasAt)
		}
		restart = true
	} else if was != "" && was != c.ControlPlane {
		if names := s.LoadState().Names; len(names) > 0 {
			return fmt.Errorf("%s runs on another server and is reached over the VPN that a rebuild replaces. "+
				"Bring every app home first (hsctl apps where; sudo hsctl apps move <app> --to homeserver)", s.movedWords(names))
		}
		// A rebuild keeps one old place, the one it leaves, and never takes an old copy's data up
		// again: one still kept from an earlier move or rebuild would be forgotten where it stands —
		// a VPS still billed — or be in the way where the new control plane goes.
		// (The place being left recorded as old is this same rebuild, broken off after it had
		// said goodbye: it's finished by running it again.)
		if st := s.LoadState(); st.Previous != "" && !st.leftAlready(before) {
			return fmt.Errorf("the control plane's old copy is still kept (%s), and a rebuild starts anew without it. Delete it first: "+
				"hsctl controlplane remove-old --confirm %s", s.oldWords(st), s.OldName())
		}
		// (A setup that never finished has nobody signed in: there is nothing to warn about.)
		if !o.Rebuild && !s.LoadState().Unfinished {
			return fmt.Errorf("switching between NetBird Cloud and your own control plane is a rebuild, not a move: " +
				"NetBird Cloud has no export, so every person signs each device in again and this server gets a new " +
				"VPN address. Run it again with --rebuild to go ahead")
		}
		rebuild = true
	}
	if !rebuild && s.LoadState().leftAlready(before) {
		return errBrokenRebuild(before)
	}
	// A finished control plane under another public name: every device is set to the old one, and
	// nothing hsctl does reaches a phone. Asked for, in so many words, before the record is renamed.
	if st := s.LoadState(); !rebuild && !restart && was == c.ControlPlane && c.SelfHosted() && !st.Unfinished &&
		before.NetBirdDomain != "" && before.NetBirdDomain != c.NetBirdDomain {
		if len(st.Names) > 0 {
			return fmt.Errorf("%s runs on another server and is reached over the VPN of the control plane at %s. Under another name "+
				"that server would be cut off from it. Bring every app home first (hsctl apps where; sudo hsctl apps move <app> --to homeserver), "+
				"then change the name", s.movedWords(st.Names), before.NetBirdDomain)
		}
		if strings.TrimSpace(o.Confirm) != RenameWord {
			return &infra.ConfirmError{Want: RenameWord, Losses: []string{
				fmt.Sprintf("Change the control plane's public name from %s to %s: the DNS record %s is replaced by %s, and the old "+
					"name stops answering", before.NetBirdDomain, c.NetBirdDomain, before.NetBirdDomain, c.NetBirdDomain),
				fmt.Sprintf("Every phone, laptop and other device is set to https://%s and loses the VPN until its NetBird client is "+
					"given the new address by hand (https://%s) and signed in again. hsctl re-points only this server and the machines "+
					"it joined itself", before.NetBirdDomain, c.NetBirdDomain),
			}}
		}
	}
	if c.ControlPlane == config.OnVPS {
		if _, err := provider.Load(s.providersDir(), c.VPSProvider); err != nil {
			return err
		}
		if was == config.OnVPS && wasAt != c.VPSProvider && s.TF.Applied(infra.Root(wasAt)) {
			if s.LoadState().Unfinished {
				return fmt.Errorf("the setup on a VPS at %s never finished, but a server was made there and costs money while it stands. "+
					"Delete it first, then run this again: hsctl infra destroy %s", wasAt, wasAt)
			}
			return fmt.Errorf("the control plane runs on a server at %s — to have it at %s instead, move it there: "+
				"hsctl controlplane move --to vps --provider %s", wasAt, c.VPSProvider, c.VPSProvider)
		}
		if err := s.noStray(c.VPSProvider); err != nil {
			return err
		}
		prov, err := s.needProvider(c)
		if err != nil {
			return err
		}
		// Before the choice is saved: a region or plan the standing server wasn't made with is never
		// a setting to apply.
		if err := s.asMade(prov, c.VPSRegion, c.VPSPlan); err != nil {
			return err
		}
	}
	if rebuild {
		// Only now, with every refusal behind: from here this box is off the VPN it was on, until
		// the setup below has joined it to the new one. What that needs is asked for first.
		need := []Token{Cloudflare}
		if c.ControlPlane == config.OnCloud {
			need = append(need, NetBird)
		}
		if err := s.needTokens(need...); err != nil {
			return err
		}
		if c.ControlPlane == config.OnCloud {
			// A token is stored either way: hsctl's own for the control plane being left. Only
			// NetBird Cloud can say whether it's one of its own.
			if err := s.CheckToken(c.NetBirdURL, s.token()); errors.Is(err, controlplane.ErrNoToken) {
				return errors.New("the NetBird access token that is stored isn't NetBird Cloud's: it is the one of the control plane " +
					"being replaced. Create one in NetBird Cloud's dashboard and store it first: hsctl infra token netbird --file <file>")
			} else if err != nil {
				return fmt.Errorf("NetBird Cloud couldn't be asked whether it accepts the stored token, so nothing was changed: %w", err)
			}
		}
		if err := s.leave(before); err != nil {
			return err
		}
		if err := s.forgetNetwork(c.ControlPlane == config.OnCloud); err != nil {
			return err
		}
	}
	if restart {
		if err := s.abandon(before, o.Confirm); err != nil {
			return err
		}
	}
	// Until this run (or a later one) gets to the end, nothing is set up at the place chosen. (With
	// no place in the settings but a finished setup on record — the settings were lost, by an
	// uninstall say — there is a control plane, with devices on it: that one is never "unfinished".)
	if (was == "" && !s.onRecord()) || rebuild || restart {
		st := s.LoadState()
		st.Unfinished = true
		if err := s.saveState(st); err != nil {
			return err
		}
	}
	if err := s.Store.Save(c); err != nil {
		return err
	}

	var err error
	switch c.ControlPlane {
	case config.OnCloud:
		err = s.setupCloud(c, o.Confirm)
	default:
		err = s.setupSelfHosted(c, o.Confirm)
	}
	if err != nil {
		return s.unfinished(c, err)
	}
	if st := s.LoadState(); st.Unfinished {
		st.Unfinished = false
		if err := s.saveState(st); err != nil {
			return err
		}
	}
	s.say("\nRemote access is set up. On each device: install NetBird, set the server to")
	s.say("  %s", c.ManagementURL())
	s.say("and sign in. The apps are then at:")
	for _, h := range vpn.Hosts(c) {
		s.say("  https://%s", h)
	}
	if c.ControlPlane == config.OnCloud {
		s.say("\nIn NetBird's dashboard, put each person's devices in the group \"family\" (Team → Users →")
		s.say("auto-assigned groups): only that group resolves the app names and may reach this server.")
	}
	s.say("\nOn the home network, https://%s and the app ports work as before.", c.ServerIP)
	if c.SelfHosted() {
		s.say("The owner's login is shown again by: hsctl secrets show")
	} else if st := s.LoadState(); st.Previous != "" {
		// A rebuild left the control plane you ran yourself stopped, and kept.
		cost := ""
		if st.Previous == config.OnVPS {
			cost = " Its server keeps costing money until then."
		}
		s.say("\nThe control plane you ran yourself is stopped and still kept (%s). It can't be taken up again.%s", s.oldWords(st), cost)
		s.say("Delete it: hsctl controlplane remove-old --confirm %s", s.OldName())
	}
	return nil
}

// abandon clears away what a setup that never finished left at the place before names, so that
// the control plane can be set up at another: the bundle and its data on this server (a VPS is
// torn down by its own command, which Setup asks for first), hsctl's token for it, Terraform's
// record of its configuration and this box's identity on it. Nothing had joined it.
//
// That it never finished is hsctl's record, not proof that nobody signed in: the data is only
// deleted once the operator typed AfreshWord (wipe).
func (s *Service) abandon(before config.Settings, confirm string) error {
	if before.ControlPlane == config.OnHomeserver && controlplane.Bootstrapped(s.Repo.Path(controlplane.Folder)) {
		site, done, err := s.site(before, s.LoadState())
		if err != nil {
			return err
		}
		defer done()
		if site.HasData() {
			if err := s.wipe(before, site, confirm, "the control plane is set up at another place instead"); err != nil {
				return err
			}
		}
	}
	return s.forgetNetwork(false)
}

// RenameWord is what the operator types to give a finished control plane another public name.
const RenameWord = "rename-control-plane"

// AfreshWord is what the operator types to have a control plane whose setup never finished
// deleted with its data, so that it can be started afresh or set up somewhere else. A word of its
// own: no server's name and no Terraform root's, so it confirms nothing else in the same run.
const AfreshWord = "delete-control-plane"

// wipe deletes the control plane's bundle and data at the place c names (site), once the operator
// has typed AfreshWord; until then it returns what would go as a *infra.ConfirmError. hsctl's
// record that the setup there never finished is no proof that no device has joined: whoever
// confirms is told what to do instead when one has. why says what the deletion is for.
func (s *Service) wipe(c config.Settings, site *controlplane.Site, confirm, why string) error {
	if strings.TrimSpace(confirm) != AfreshWord {
		return &infra.ConfirmError{Want: AfreshWord, Losses: []string{
			fmt.Sprintf("Delete the control plane's database on %s — every device, user and key it knows — so that %s. "+
				"Its setup never finished, which is why hsctl takes it that nothing has joined; it can't check", placeWords(c), why),
			fmt.Sprintf("If devices HAVE joined it, don't confirm. Sign in to its admin dashboard at https://%s (over the VPN) as the "+
				"owner — hsctl secrets show prints the login it was made with — create an access token there, and store it: "+
				"hsctl infra token netbird --file <file>. Then run the setup again, with the same --on as before", c.AdminHost()),
		}}
	}
	s.say("== deleting the control plane on %s with its data, as confirmed: its setup never finished ==", site.Host.Name())
	return site.Remove()
}

// onRecord reports whether this box's records show a remote access that was set up to the end at
// some time, whatever the settings say now: Terraform applied NetBird's configuration (the step
// before the machines join), or a move or an app's move was recorded.
func (s *Service) onRecord() bool {
	st := s.LoadState()
	return s.TF.Applied(infra.NetBird) || st.Previous != "" || len(st.Names) > 0 || len(st.Doors) > 0
}

// asMade refuses a region or plan that differs from the ones the server standing at prov was made
// with. Applied as a setting, Terraform would make the server anew — empty, the control plane and
// every app on it gone — or, at a provider whose regions are separate, a second one beside it.
func (s *Service) asMade(prov provider.Provider, region, plan string) error {
	srv, known := s.LoadState().Servers[prov.ID]
	if !known || !s.TF.Applied(infra.Root(prov.ID)) {
		return nil
	}
	orDefault := func(p string) string {
		if p == "" {
			return prov.Plan()
		}
		return p
	}
	var differs []string
	if srv.Region != "" && region != srv.Region {
		differs = append(differs, fmt.Sprintf("region %s (the server is in %s)", region, srv.Region))
	}
	if orDefault(plan) != orDefault(srv.Plan) {
		differs = append(differs, fmt.Sprintf("plan %s (the server is on %s)", orDefault(plan), orDefault(srv.Plan)))
	}
	if len(differs) == 0 {
		return nil
	}
	return fmt.Errorf("the server at %s stands, and was made otherwise: %s. A server's region or plan isn't changed in one step — "+
		"it would be made anew, empty, and everything on it lost. Nothing was changed or saved. Move the control plane off it first "+
		"(hsctl controlplane move --to homeserver, or to another provider), delete the old server (hsctl controlplane remove-old), "+
		"and move back with the region and plan you want. A server whose setup never finished and holds nothing can be deleted "+
		"instead: hsctl infra destroy %s", prov.Name, strings.Join(differs, ", "), prov.ID)
}

// unfinished adds to a setup's failure what the operator can do about it: the setup is finished
// by running it again, or given up, and a server that was made costs money meanwhile. A plan that
// waits for its confirmation isn't a failure, and is passed on as it is.
func (s *Service) unfinished(c config.Settings, err error) error {
	var ce *infra.ConfirmError
	if errors.As(err, &ce) || !s.LoadState().Unfinished {
		return err
	}
	msg := "The setup didn't finish. Once that is put right, run it again: hsctl controlplane setup. " +
		"To have the control plane somewhere else instead, run it with another --on"
	if c.ControlPlane == config.OnVPS && s.TF.Applied(infra.Root(c.VPSProvider)) {
		msg += fmt.Sprintf(".\nA server was made at %s and costs money while it stands; to give it up: hsctl infra destroy %s", c.VPSProvider, c.VPSProvider)
	}
	return fmt.Errorf("%w\n\n%s", err, msg)
}

// leave is a rebuild's goodbye to the control plane of your own that it replaces with NetBird
// Cloud: stopped — it would run on beside the new one, a VPS billing for nothing or containers at
// home that `hsctl down` no longer knows — and recorded as the old one, with its data, so that
// `hsctl controlplane remove-old` deletes it. The other way round there is nothing of yours to
// stop. (No old copy is kept from before: Setup refuses a rebuild until it's deleted.)
func (s *Service) leave(before config.Settings) error {
	if !before.SelfHosted() {
		return nil
	}
	st := s.LoadState()
	if site, done, err := s.site(before, st); err != nil {
		fmt.Fprintf(s.Err, "the control plane that is being replaced couldn't be reached to stop it (%v) — stop it there by hand\n", err)
	} else {
		s.say("== stopping the control plane on %s: NetBird Cloud takes over ==", site.Host.Name())
		if err := site.Stop(); err != nil {
			fmt.Fprintf(s.Err, "it couldn't be stopped (%v) — stop it there by hand\n", err)
		}
		done()
	}
	st.Previous, st.PreviousProvider, st.MovedAt = before.ControlPlane, "", time.Now().Format(time.RFC3339)
	if before.ControlPlane == config.OnVPS {
		st.PreviousProvider = before.VPSProvider
	}
	return s.saveState(st)
}

// netbirdState is Terraform's state of infra/netbird: what it believes the control plane's
// database holds.
func (s *Service) netbirdState() string {
	return s.Repo.Path(infra.Folder, "state", string(infra.NetBird), "terraform.tfstate")
}

// atPlace marks the copy of that state kept for the place a move left.
const atPlace = ".at-"

// stateAt is where the state is kept that matches the control plane's database at the place c
// names, while that place is the old one.
func (s *Service) stateAt(c config.Settings) string {
	place := c.ControlPlane
	if place == config.OnVPS {
		place += "-" + c.VPSProvider
	}
	return s.netbirdState() + atPlace + place
}

// followState keeps Terraform's state of infra/netbird in step with the database the control
// plane runs on once it has gone from one place to another. A move takes the database along, so
// the state stays; a copy of it is kept for the place just left, whose database stays as it is
// now. A rollback starts that older database again: the state kept for it is put back — or
// Terraform would make anew what the old database still has (the group of the VPS it left) and
// log in with a token the old database never heard of — and the one for the place it leaves is
// kept in turn. Run again after it broke off, it finishes or does nothing.
func (s *Service) followState(from, to config.Settings, rollback bool) error {
	cur := s.netbirdState()
	if !rollback {
		b, err := os.ReadFile(cur)
		if os.IsNotExist(err) {
			return nil
		} else if err != nil {
			return err
		}
		if err := fsutil.WritePrivate(s.stateAt(from), string(b)); err != nil {
			return err
		}
		fsutil.InheritOwner(s.stateAt(from))
		// The database at the destination was replaced by the copy: a state kept for it is void.
		if err := os.Remove(s.stateAt(to)); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	}
	kept := s.stateAt(to)
	if !fsutil.Exists(kept) {
		// Moved before states were kept — or already put back, by a run that was cut off before
		// the token followed: hsctl's token is the one the state in place knows.
		if fsutil.Exists(cur) {
			return s.syncToken()
		}
		return nil
	}
	if fsutil.Exists(cur) {
		if err := os.Rename(cur, s.stateAt(from)); err != nil {
			return err
		}
	}
	if err := os.Rename(kept, cur); err != nil {
		return err
	}
	// hsctl's token is the one that state, and so that database, knows.
	return s.syncToken()
}

// leftAlready reports whether the place c has the control plane at is recorded as the old one: a
// rebuild to NetBird Cloud said goodbye to it (leave) and broke off before the settings said so.
func (st State) leftAlready(c config.Settings) bool {
	return c.SelfHosted() && st.Previous == c.ControlPlane && (st.Previous != config.OnVPS || st.PreviousProvider == c.VPSProvider)
}

// errBrokenRebuild says how to get out of that state.
func errBrokenRebuild(c config.Settings) error {
	where := "on this server"
	if c.ControlPlane == config.OnVPS {
		where = "on the VPS at " + c.VPSProvider
	}
	return fmt.Errorf("a rebuild at NetBird Cloud was broken off after it had stopped the control plane %s: that one is "+
		"recorded as the old copy, though the settings still say it runs there. Finish the rebuild: hsctl controlplane setup --on cloud --rebuild", where)
}

// forgetNetwork drops what belongs to the control plane being left behind: Terraform's record of
// its groups and keys (they don't exist on the new one) and this box's identity on it. The token
// goes too when it was hsctl's own on the control plane being left; one stored for NetBird Cloud,
// which only the operator can make, is what the rebuild is about to use (keepToken).
func (s *Service) forgetNetwork(keepToken bool) error {
	state := s.netbirdState()
	if fsutil.Exists(state) {
		if err := os.Rename(state, state+".before-"+time.Now().Format("20060102-150405")); err != nil {
			return err
		}
	}
	// What was noted of the token in that state, and the states kept for a rollback, go with it;
	// so does the login of the owner that control plane had.
	_ = os.Remove(s.tokenNotePath())
	_ = os.Remove(s.Repo.Path(paths.NetBirdOwner))
	if kept, _ := filepath.Glob(state + atPlace + "*"); len(kept) > 0 {
		for _, f := range kept {
			_ = os.Remove(f)
		}
	}
	if fsutil.Exists(s.Repo.Path(layout.NetBirdClient, ".env")) {
		_ = s.Local.Docker(layout.NetBirdClient, nil, s.Out, s.Err, "compose", "down", "-v")
		_ = os.Remove(s.Repo.Path(layout.NetBirdClient, ".env"))
	}
	drop := []string{envNetBirdURL}
	if !keepToken {
		drop = append(drop, envNetBird)
	}
	_, err := envfile.RemoveKeys(s.envPath(), drop...)
	return err
}

func (s *Service) setupCloud(c config.Settings, confirm string) error {
	if err := s.needTokens(Cloudflare, NetBird); err != nil {
		return err
	}
	s.say("== NetBird Cloud: groups, the access policy and the VPN-only zone %s ==", c.AppDomain)
	target := apiTarget{url: c.NetBirdURL}
	out, err := s.applyJoining(c, target, confirm)
	if err != nil {
		return err
	}
	return s.finish(c, target, out, confirm)
}

// joinedAddr is this box's VPN address when it's already on c's control plane, else "". The app
// names keep pointing at it through a repeated setup, instead of vanishing until the end. Only
// for an apply on the way to joining (applyJoining); any other asks homeAddr.
func (s *Service) joinedAddr(c config.Settings) string {
	kv, _ := envfile.Read(s.Repo.Path(layout.NetBirdClient, ".env"))
	if kv["NB_MANAGEMENT_URL"] != c.ManagementURL() {
		return ""
	}
	addr, _ := s.Local.VPNAddr()
	return addr
}

func (s *Service) setupSelfHosted(c config.Settings, confirm string) error {
	if err := s.needTokens(Cloudflare); err != nil {
		return err
	}
	st := s.LoadState()
	if c.ControlPlane == config.OnVPS {
		// A server costs money from the moment it's made: before the first one is, the Cloudflare
		// token and the zone are tried on a plan of the public record, which reads the zone and
		// changes nothing. (The address is a placeholder; the record is planned anew once the
		// server has its own.)
		if !s.TF.Applied(infra.Root(c.VPSProvider)) && !s.TF.Applied(infra.DNS) {
			s.say("== checking the Cloudflare token and the zone %s, before a server is made ==", c.DNSZone)
			if _, err := s.TF.Plan(infra.DNS, dnsVars(c, "192.0.2.1")); err != nil {
				return fmt.Errorf("the public DNS record %s couldn't be planned in the zone %s, so no server was made. "+
					"Check that the Cloudflare token is valid and has Zone → Zone → Read and Zone → DNS → Edit on that zone "+
					"(hsctl infra token cloudflare --file <file>), and that the zone is the right one (--zone): %w", c.NetBirdDomain, c.DNSZone, err)
			}
		}
		var err error
		if st, err = s.ensureVPS(c, confirm); err != nil {
			return err
		}
	}
	site, done, err := s.site(c, st)
	if err != nil {
		return err
	}
	defer done()

	s.say("== the control plane on %s ==", site.Host.Name())
	api := site.API()
	// start brings the bundle up, with the setup call's token switched on or off, and waits for its API.
	start := func(setupToken bool, wait time.Duration) error {
		if err := site.Deploy(s.options(c), setupToken); err != nil {
			return err
		}
		if err := site.Up(); err != nil {
			return err
		}
		return api.WaitReady(wait)
	}
	token := s.token()
	fresh := token == "" || !controlplane.Bootstrapped(site.Source)
	// A server that holds nothing, for a control plane hsctl has a token for: its data is gone (the
	// server was made anew). Started as it is, it would be given a new owner, and every device
	// would have to join again — while a backup holds the database they are in.
	// (The copy the backup keeps is root's when the backup ran as root: a run without sudo that
	// can't look into it takes it to be there.)
	saved, unseen := false, false
	if !fresh && !s.restoring && c.ControlPlane == config.OnVPS && !site.HasData() {
		saved, unseen = controlplane.MayHaveSaved(s.savedHere())
	}
	if saved && strings.TrimSpace(confirm) != AfreshWord {
		holds := "The backups hold the control plane's database"
		if unseen {
			holds = "The backups may hold the control plane's database (the copy they keep on this server can only be read as root)"
		}
		return &infra.ConfirmError{Want: AfreshWord, Losses: []string{
			fmt.Sprintf("Start a NEW control plane on %s: it holds no data (the server is new?), so every device and user would "+
				"have to join again", site.Host.Name()),
			holds + ". To put it back instead, so that nobody joins again, don't confirm, and run: sudo hsctl controlplane restore",
		}}
	}
	if err := start(fresh, 3*time.Minute); err != nil {
		return err
	}
	if !fresh {
		// The token that is stored has to be this control plane's still. The one a setup starts
		// with lasts a day, and a server that was made anew knows nothing of any: either way the
		// owner is made (again) below, instead of every later step failing on a refused token.
		// (Anything but a refusal — the API not answering — is the next call's to report.)
		err := api.CheckToken(token)
		if saved := s.savedToken; errors.Is(err, controlplane.ErrNoToken) && s.restoring && saved != "" && saved != token &&
			api.CheckToken(saved) == nil {
			// The database that was just put back is older than hsctl's token (it was renewed
			// since): the token hsctl had when the copy was taken is the one it knows.
			s.say("the control plane, as the backup has it, knows the token hsctl had then: that one is hsctl's again")
			if serr := s.setEnv(envNetBird, saved); serr != nil {
				return serr
			}
			token, err = saved, nil
		}
		if errors.Is(err, controlplane.ErrNoToken) {
			s.say("this control plane doesn't accept hsctl's token any more")
			fresh = true
			if err := start(true, 2*time.Minute); err != nil {
				return err
			}
		}
	}
	if fresh {
		owner := controlplane.NewOwner(c.ACMEEmail)
		setup, err := api.Bootstrap(owner)
		if errors.Is(err, controlplane.ErrSetupDone) {
			// It has an owner already, and hsctl no token it accepts: the reply that carried the
			// token was lost, or the token ran out before the setup got further.
			// (Nor is a database that a restore just put back ever started over.)
			if !s.LoadState().Unfinished || s.restoring {
				_ = start(false, 2*time.Minute) // the setup call's token is switched off again
				return fmt.Errorf("this control plane already has an owner, and hsctl has no token that it accepts. "+
					"Sign in to its admin dashboard at https://%s (over the VPN) as the owner — hsctl secrets show prints the login "+
					"it was made with — create an access token there, and store it: hsctl infra token netbird --file <file>", c.AdminHost())
			}
			// A control plane whose setup never finished starts over — once the operator said so:
			// that nothing has joined it is what hsctl takes from its own record, and can't check.
			if err := s.wipe(c, site, confirm, "it can be started afresh, with a new owner"); err != nil {
				var ce *infra.ConfirmError
				if errors.As(err, &ce) {
					_ = start(false, 2*time.Minute) // the setup call's token is switched off again
				}
				return err
			}
			if err := start(true, 3*time.Minute); err != nil {
				return err
			}
			setup, err = api.Bootstrap(owner)
		}
		if setup.Token == "" {
			return err
		}
		// A new owner means a new database. What was recorded of an earlier one — its token,
		// Terraform's state of its groups and keys, this box's identity on it — means nothing to it.
		if token != "" {
			if ferr := s.forgetNetwork(false); ferr != nil {
				return ferr
			}
		}
		// The setup call works once: keep its token, and the owner's login, before anything else can fail.
		if serr := s.setEnv(envNetBird, setup.Token); serr != nil {
			return serr
		}
		if serr := s.keepOwner(owner); serr != nil {
			return serr
		}
		s.say("\nThe control plane's owner login — for NetBird's admin dashboard, and for signing devices in. Save it:")
		s.say("  email:    %s", owner.Email)
		s.say("  password: %s", owner.Password)
		s.say("(shown again by: hsctl secrets show)\n")
		if err != nil {
			return err
		}
		if err := start(false, 2*time.Minute); err != nil {
			return err
		}
	}

	// NetBird starts out letting every device reach every other; the policies hsctl declares are
	// to be the only ones. (Done at the bootstrap too; this catches a run that stopped there.)
	if _, err := api.RemoveDefaultPolicy(s.token()); err != nil {
		return err
	}

	ip, err := s.point(c, st, confirm)
	if err != nil {
		return err
	}
	if err := s.waitPublic(c, ip, site.RetryCertificate); err != nil {
		return err
	}

	s.say("== NetBird: groups, access policies, setup keys and the VPN-only zone %s ==", c.AppDomain)
	target := apiTarget{site: site}
	out, err := s.applyJoining(c, target, confirm)
	if err != nil {
		return err
	}
	return s.finish(c, target, out, confirm)
}

// keepOwner stores the login of the owner the setup call just made, as it was made, where
// `hsctl secrets show` reads it: readable by the repo's owner only, beside the tokens, and like
// them never in a backup.
func (s *Service) keepOwner(o controlplane.Owner) error {
	path := s.Repo.Path(paths.NetBirdOwner)
	if err := fsutil.MkdirAllOwned(filepath.Dir(path), 0700); err != nil {
		return err
	}
	// Single quotes: read back as it is (the password has no quote in it).
	if err := fsutil.WritePrivate(path, fmt.Sprintf("NB_OWNER_EMAIL='%s'\nNB_OWNER_PASSWORD='%s'\n", o.Email, o.Password)); err != nil {
		return err
	}
	fsutil.InheritOwner(path)
	return nil
}

// finish joins this box (and the VPS) to the VPN, points the app names at this box, and switches
// Caddy's VPN sites on.
func (s *Service) finish(c config.Settings, target apiTarget, out map[string]any, confirm string) error {
	s.say("== this server joins the VPN ==")
	key, _ := out["homeserver_setup_key"].(string)
	addr, err := s.join(s.Local, false, c.ManagementURL(), key, "homeserver")
	if errors.Is(err, errJoin) {
		// The key was used up or ran out (they last a week): make a new one and try once more.
		s.say("the setup key didn't work (used or expired) — making a new one")
		if out, err = s.applyJoining(c, target, confirm, "netbird_setup_key.homeserver"); err != nil {
			return err
		}
		key, _ = out["homeserver_setup_key"].(string)
		addr, err = s.join(s.Local, false, c.ManagementURL(), key, "homeserver")
	}
	if err != nil {
		return err
	}
	s.say("this server's VPN address: %s", addr)

	upstream := ""
	switch c.ControlPlane {
	case config.OnHomeserver:
		upstream = "host.docker.internal:" + strconv.Itoa(controlplane.AdminPort)
	case config.OnVPS:
		s.say("== the VPS joins the VPN (so this server can reach its admin dashboard) ==")
		if upstream, err = s.joinVPS(c, target, out, addr, confirm); err != nil {
			return err
		}
	}

	s.say("== the app names point at this server, on the VPN only ==")
	if _, err := s.applyNetBird(c, target, addr, confirm); err != nil {
		return err
	}
	return s.serve(c, upstream)
}

// joinVPS joins the VPS the control plane runs on to the VPN, with the setup key in out (infra/
// netbird's outputs) or, when that one was used up or ran out, a new one. It returns where this
// box then reaches the admin listener: the VPS's VPN address.
func (s *Service) joinVPS(c config.Settings, target apiTarget, out map[string]any, homeserverIP, confirm string) (string, error) {
	key, _ := out["controlplane_setup_key"].(string)
	if s.joinedElsewhere(target.site.Host, c.ManagementURL()) {
		// Its client is still set to the name the control plane had: it joins again, under the
		// new one. (The device it was goes first, or this one would get a numbered name.)
		s.say("the VPS's NetBird client is set to the control plane's old name: it joins again")
		if _, err := s.peers(c, target).RemovePeer(s.token(), "controlplane"); err != nil {
			return "", err
		}
		_ = target.site.Host.Docker(layout.NetBirdClient, nil, s.Out, s.Err, "compose", "down", "-v")
	}
	addr, err := s.join(target.site.Host, true, c.ManagementURL(), key, "controlplane")
	if errors.Is(err, errJoin) {
		if out, err = s.applyNetBird(c, target, homeserverIP, confirm, "netbird_setup_key.controlplane[0]"); err != nil {
			return "", err
		}
		key, _ = out["controlplane_setup_key"].(string)
		addr, err = s.join(target.site.Host, true, c.ManagementURL(), key, "controlplane")
	}
	if err != nil {
		return "", err
	}
	return net.JoinHostPort(addr, strconv.Itoa(controlplane.AdminPort)), nil
}

// serve switches Caddy's VPN sites on (or re-applies them), with the admin dashboard's upstream.
func (s *Service) serve(c config.Settings, upstream string) error {
	caddyEnv := s.Repo.Path(layout.Proxy, ".env")
	if upstream == "" {
		if _, err := envfile.RemoveKeys(caddyEnv, "NETBIRD_ADMIN_UPSTREAM"); err != nil {
			return err
		}
	} else if err := envfile.Set(caddyEnv, "NETBIRD_ADMIN_UPSTREAM", upstream); err != nil {
		return err
	}
	s.say("== Caddy serves the app names, with public certificates ==")
	return s.VPN.Enable(vpn.EnableOptions{AppDomain: c.AppDomain, Token: s.env()[envCloudflare]})
}

// ---- the pieces --------------------------------------------------------------

// options are the bundle's settings where c puts it: on the homeserver or on a VPS.
func (s *Service) options(c config.Settings) controlplane.Options {
	o := controlplane.Options{Domain: c.NetBirdDomain, AdminURL: "https://" + c.AdminHost(), Email: c.ACMEEmail}
	// The admin listener answers NetBird addresses, and the machine's own connections: those come
	// through Docker's port forward, from one of its gateways.
	from := []string{c.VPNRange, controlplane.Gateway + "/32"}
	if c.ControlPlane == config.OnVPS {
		o.HTTPSPort, o.AdminBind = 443, "0.0.0.0" // the provider's firewall never opens the admin port
		// While an app runs on the VPS, its front door has 443 on the VPS's NetBird address.
		o.HTTPSBind = s.LoadState().PublicBind
		o.AdminFrom = append(from, "172.17.0.1/32")
		return o
	}
	gw := s.bridgeGateway()
	// Published on Docker's bridge gateway only: reachable from this box and its containers
	// (Caddy, which serves it as netbird-admin.<app domain>), never from the LAN.
	o.HTTPSPort, o.AdminBind = HomeserverHTTPSPort, gw
	from = append(from, gw+"/32")
	if out, err := s.Docker.Output(s.Repo.Root, "network", "inspect", layout.EdgeNetwork, "-f", "{{range .IPAM.Config}}{{.Subnet}} {{end}}"); err == nil {
		for _, f := range strings.Fields(out) {
			if config.ValidCIDR(f) == nil {
				from = append(from, f)
			}
		}
	}
	o.AdminFrom = from
	return o
}

// bridgeGateway is the address this box has on Docker's default bridge.
func (s *Service) bridgeGateway() string {
	if gw := s.Docker.BridgeGateway(); gw != "" {
		return gw
	}
	return "172.17.0.1"
}

// site is the control plane's bundle where c puts it. For a VPS it opens the SSH connection; done closes it.
func (s *Service) site(c config.Settings, st State) (*controlplane.Site, func(), error) {
	source := s.Repo.Path(controlplane.Folder)
	if c.ControlPlane == config.OnVPS {
		srv := st.Servers[c.VPSProvider]
		if srv.IP == "" {
			return nil, nil, errors.New("there's no VPS yet (hsctl has no address for one)")
		}
		h, done, err := s.ConnectVPS(srv.IP, srv.User)
		if err != nil {
			return nil, nil, err
		}
		return &controlplane.Site{Host: h, Remote: true, Source: source, Out: s.Out, Err: s.Err,
			Admin: net.JoinHostPort("127.0.0.1", strconv.Itoa(controlplane.AdminPort))}, done, nil
	}
	gw := s.bridgeGateway()
	return &controlplane.Site{Host: s.Local, Source: source, Out: s.Out, Err: s.Err,
		Admin: net.JoinHostPort(gw, strconv.Itoa(controlplane.AdminPort))}, func() {}, nil
}

// apply shows a plan and carries it out. A plan that deletes or replaces something goes ahead
// only when every loss is one hsctl itself asked for (expected), or the operator typed confirm.
func (s *Service) apply(p *infra.Plan, confirm string, expected func(infra.Change) bool) error {
	if p.Empty() {
		return nil
	}
	for _, line := range p.Sentences() {
		s.say("  - %s", line)
	}
	if expected != nil && !slices.ContainsFunc(p.Losses(), func(c infra.Change) bool { return !expected(c) }) {
		confirm = p.Confirmation()
	}
	return s.TF.Apply(p.Root, confirm)
}

// vpsVars are the variables every provider's Terraform takes, but for the two that depend on this
// box (its SSH key and its address). Without a plan, the provider's own default applies.
func (s *Service) vpsVars(c config.Settings, prov provider.Provider) map[string]any {
	vars := map[string]any{"region": c.VPSRegion, "name": VPSName}
	if plan := c.VPSPlan; plan != "" {
		vars["plan"] = plan
	} else if plan := prov.Plan(); plan != "" {
		vars["plan"] = plan
	}
	return vars
}

func orDefault(v any) string {
	if s, _ := v.(string); s != "" {
		return s
	}
	return "the provider's default"
}

// ensureVPS creates the server (or brings its firewall up to date with this line's current
// address) and records where it is.
func (s *Service) ensureVPS(c config.Settings, confirm string) (State, error) {
	st := s.LoadState()
	prov, err := s.needProvider(c)
	if err != nil {
		return st, err
	}
	root := infra.Root(prov.ID)
	vars := s.vpsVars(c, prov)
	s.say("== the VPS (%s, %s, plan %s) ==", prov.Name, c.VPSRegion, orDefault(vars["plan"]))
	ip, err := s.PublicIP()
	if err != nil {
		return st, err
	}
	pub, err := s.keys().Public()
	if err != nil {
		return st, err
	}
	vars["ssh_public_key"], vars["ssh_from"] = pub, []string{ip + "/32"}
	p, err := s.TF.Plan(root, vars)
	if err != nil {
		return st, err
	}
	// A plan that deletes the server or makes it anew takes everything on it along, an app that
	// was moved there included: refused while there is one, whatever the operator typed.
	if slices.ContainsFunc(p.Losses(), func(ch infra.Change) bool { return ch.Type == p.Provider.Server }) {
		if err := s.ServerBusy(st.Servers[prov.ID].IP); err != nil {
			return st, fmt.Errorf("Terraform would replace or delete the server at %s, with everything on it, and that isn't done: %w", prov.Name, err)
		}
	}
	// hsctl's key as the provider keeps it changes when the key was rotated or put back from a
	// saved copy: that record is replaced, and the server — which got its key over SSH — isn't.
	keyOnly := func(ch infra.Change) bool {
		return ch.Type != p.Provider.Server && (strings.HasSuffix(ch.Type, "_key_pair") || strings.HasSuffix(ch.Type, "_ssh_key"))
	}
	// A server that is made, or made anew, has a new SSH host key — at the address the old one had,
	// which the provider keeps. The key pinned for that address is the old server's.
	remade := slices.ContainsFunc(p.Changes, func(ch infra.Change) bool {
		return ch.Type == p.Provider.Server && (ch.Action == infra.Create || ch.Action == infra.Replace)
	})
	if err := s.apply(p, confirm, keyOnly); err != nil {
		// An apply that broke off after the server was made anew (on a later resource, the
		// firewall say) leaves the new server behind the old one's pinned key — and the next run's
		// plan no longer says that it was remade. (A plan that was only refused changed nothing.)
		var ce *infra.ConfirmError
		if old := st.Servers[prov.ID].IP; remade && old != "" && !errors.As(err, &ce) {
			s.keys().Forget(old)
		}
		return st, err
	}
	if remade {
		if old := st.Servers[prov.ID].IP; old != "" {
			s.keys().Forget(old)
		}
		// The addresses the control plane's public listener kept to were the old server's: the
		// new one has others, and nothing of an app's front door on it yet.
		st.PublicBind = nil
	}
	out, err := s.TF.Outputs(root)
	if err != nil {
		return st, err
	}
	srv := Server{Region: c.VPSRegion, Plan: c.VPSPlan, SSHFrom: ip}
	srv.IP, _ = out["ipv4"].(string)
	srv.User, _ = out["ssh_user"].(string)
	srv.Name, _ = out["name"].(string)
	if srv.User == "" {
		srv.User = sshUser
	}
	if srv.IP == "" {
		return st, errors.New("the server was created, but Terraform reports no address for it")
	}
	if remade {
		s.keys().Forget(srv.IP)
	}
	s.say("the VPS is at %s", srv.IP)
	if st.Servers == nil {
		st.Servers = map[string]Server{}
	}
	st.Servers[prov.ID] = srv
	return st, s.saveState(st)
}

// dnsVars are infra/dns's variables: the control plane's public record, naming ip. Its TTL is a
// minute, so a move is over for every device soon after.
func dnsVars(c config.Settings, ip string) map[string]any {
	return map[string]any{"zone": c.DNSZone, "name": c.NetBirdDomain, "ipv4": ip, "ttl": 60}
}

// point makes the public record name the machine the control plane is on, and returns that address.
func (s *Service) point(c config.Settings, st State, confirm string) (string, error) {
	ip := st.Servers[c.VPSProvider].IP
	if c.ControlPlane == config.OnHomeserver {
		var err error
		if ip, err = s.PublicIP(); err != nil {
			return "", err
		}
	}
	s.say("== the public DNS record %s → %s ==", c.NetBirdDomain, ip)
	p, err := s.TF.Plan(infra.DNS, dnsVars(c, ip))
	if err != nil {
		return "", err
	}
	// The record changing where it points is the whole idea; the provider may do it by replacing it.
	return ip, s.apply(p, confirm, func(ch infra.Change) bool { return ch.Type == "cloudflare_dns_record" && ch.Action == infra.Replace })
}

// waitPublic waits until devices can reach the control plane by its name: public DNS gives the
// new address, and a certificate from a public CA is served there. On the homeserver the check
// goes through the name itself, so it also proves the router forwards the port and lets this box
// reach its own public address.
//
// When the name resolves but no certificate is served yet, retry is called once: it makes the
// proxy ask for one now, instead of at the end of the back-off earlier failures left it in.
func (s *Service) waitPublic(c config.Settings, ip string, retry func() error) error {
	s.say("waiting for %s to answer at %s with a public certificate…", c.NetBirdDomain, ip)
	addr := net.JoinHostPort(ip, "443")
	deadline := time.Now().Add(s.Settle)
	var dnsOK bool
	var certErr error
	for {
		if !dnsOK {
			addrs, _ := s.Resolve(c.NetBirdDomain)
			dnsOK = slices.Contains(addrs, ip)
		}
		if dnsOK {
			if certErr = s.CheckCert(addr, c.NetBirdDomain); certErr == nil {
				return nil
			}
			if retry != nil {
				if err := retry(); err != nil {
					return err
				}
				retry = nil
			}
		}
		if time.Now().After(deadline) {
			break
		}
		time.Sleep(min(5*time.Second, s.Settle/20+time.Millisecond))
	}
	if !dnsOK {
		return fmt.Errorf("public DNS still doesn't give %s for %s after %s — check the record in your DNS provider, then finish with: hsctl controlplane setup", ip, c.NetBirdDomain, s.Settle)
	}
	if c.ControlPlane == config.OnHomeserver {
		return fmt.Errorf("%s doesn't answer from the internet with a public certificate (%v).\n"+
			"On your router, forward TCP 443 → %s:%d and UDP 3478 → %s:3478, and make sure it lets this box reach "+
			"its own public address (NAT loopback). If your provider puts you behind CGNAT (no public IPv4 of your own), "+
			"the control plane can't run here: use a VPS or NetBird Cloud instead", c.NetBirdDomain, certErr, c.ServerIP, HomeserverHTTPSPort, c.ServerIP)
	}
	return fmt.Errorf("%s doesn't answer at %s with a public certificate: %v", c.NetBirdDomain, ip, certErr)
}

// apiTarget is the control plane's REST API as Terraform reaches it: a URL (NetBird Cloud), or a
// site's admin listener, forwarded to a local port for the length of a run.
type apiTarget struct {
	url  string
	site *controlplane.Site
}

// applyNetBird applies infra/netbird and returns its outputs. homeserverIP is this box's VPN
// address once it has one (the app names then point at it); replace names resources to make anew.
// It leaves hsctl's own token, which the code makes, as the one stored.
func (s *Service) applyNetBird(c config.Settings, t apiTarget, homeserverIP, confirm string, replace ...string) (map[string]any, error) {
	return s.applyNetBirdAs(c, t, homeserverIP, confirm, false, replace...)
}

// applyJoining is applyNetBird on the way to this box joining the VPN (a setup, a rejoin): the
// names keep the address it has when it's on c's control plane already, and have none until it
// has joined otherwise — the caller points them at its new address right after.
func (s *Service) applyJoining(c config.Settings, t apiTarget, confirm string, replace ...string) (map[string]any, error) {
	return s.applyNetBirdAs(c, t, s.joinedAddr(c), confirm, true, replace...)
}

// hsctlToken is the address of hsctl's own token in infra/netbird.
const hsctlToken = "netbird_token.hsctl"

// KeptLogin picks, by address, what a teardown of infra/netbird leaves standing: hsctl's own user
// and token — the login Terraform does the teardown with — and the group people's devices are
// in. NetBird doesn't delete a group its owner's devices are assigned to, and the owner, a
// person's account that is only there through that group, isn't Terraform's to delete.
func KeptLogin(address string) bool {
	return address == hsctlToken || address == "netbird_user.hsctl" || address == "netbird_group.family" ||
		strings.HasPrefix(address, "netbird_user.owner")
}

// tokenNote is what hsctl keeps on this box about its own NetBird token, beside Terraform's state
// (which holds the token itself): asking Terraform means starting its container.
type tokenNote struct {
	// Expires is when the token runs out (RFC 3339).
	Expires string `json:"expires,omitempty"`
	// Renewing is set while an apply replaces the token: if that breaks off after the old token is
	// gone and before the new one is stored, the next apply takes it from Terraform's outputs.
	Renewing bool `json:"renewing,omitempty"`
}

func (s *Service) tokenNotePath() string {
	return s.Repo.Path(infra.Folder, "state", string(infra.NetBird), "hsctl-token.json")
}

func (s *Service) tokenNote() tokenNote {
	var n tokenNote
	if b, err := os.ReadFile(s.tokenNotePath()); err == nil {
		_ = json.Unmarshal(b, &n)
	}
	return n
}

func (s *Service) saveTokenNote(n tokenNote) error {
	if err := fsutil.MkdirAllOwned(filepath.Dir(s.tokenNotePath()), 0700); err != nil {
		return err
	}
	b, _ := json.Marshal(n)
	return fsutil.WritePrivate(s.tokenNotePath(), string(b)+"\n")
}

// token is the NetBird token to log in with. A renewal that broke off may have left the stored
// one deleted and the new one in Terraform's state only: it's taken from there first.
func (s *Service) token() string {
	if s.tokenNote().Renewing {
		if err := s.syncToken(); err != nil {
			fmt.Fprintf(s.Err, "hsctl's NetBird token was being renewed when a run broke off, and the new one couldn't be read: %v\n", err)
		}
	}
	return s.env()[envNetBird]
}

// keepToken stores what infra/netbird's outputs say of hsctl's token: the token itself, when it
// isn't the one stored, and when it runs out.
func (s *Service) keepToken(out map[string]any) error {
	if tok, _ := out["hsctl_token"].(string); tok != "" && tok != s.env()[envNetBird] {
		if err := s.setEnv(envNetBird, tok); err != nil {
			return err
		}
	}
	exp, _ := out["hsctl_token_expires"].(string)
	return s.saveTokenNote(tokenNote{Expires: exp})
}

// syncToken brings the stored token in step with Terraform's state: after a renewal that broke
// off before the new token was stored, and after a rollback put an older state back.
func (s *Service) syncToken() error {
	if !s.TF.Applied(infra.NetBird) {
		return s.saveTokenNote(tokenNote{})
	}
	out, err := s.TF.Outputs(infra.NetBird)
	if err != nil {
		return fmt.Errorf("reading hsctl's NetBird token from Terraform's state: %w", err)
	}
	return s.keepToken(out)
}

// tokenDue reports whether hsctl's own token, which lasts a year, is in the month before it runs out.
func (s *Service) tokenDue() (bool, error) {
	n := s.tokenNote()
	if n.Expires == "" {
		// Not noted yet (a setup from before hsctl kept the note): Terraform knows.
		if !s.TF.Applied(infra.NetBird) {
			return false, nil
		}
		if err := s.syncToken(); err != nil {
			return false, err
		}
		n = s.tokenNote()
	}
	when, err := time.Parse(time.RFC3339, n.Expires)
	if err != nil {
		return false, nil // no token of hsctl's own in the state
	}
	return time.Until(when) < 30*24*time.Hour, nil
}

// RenewToken makes hsctl's own token anew when it's in the month before it runs out, and does
// nothing otherwise. Every apply of NetBird's configuration does the same on its way; this is for
// the nightly run, so that an install nobody changes for a month doesn't lose its login.
func (s *Service) RenewToken() error {
	c := s.settings()
	if c.ControlPlane == "" {
		return nil
	}
	if due, err := s.tokenDue(); err != nil || !due {
		return err
	}
	s.say("== hsctl's NetBird token runs out within a month: renewing it ==")
	homeIP, err := s.homeAddr()
	if err != nil {
		return err
	}
	target, done, err := s.plane(c, s.LoadState())
	if err != nil {
		return err
	}
	defer done()
	_, err = s.applyNetBird(c, target, homeIP, "")
	return err
}

func (s *Service) applyNetBirdAs(c config.Settings, t apiTarget, homeserverIP, confirm string, joining bool, replace ...string) (map[string]any, error) {
	// A renewal that broke off may have left the stored token deleted and the new one in
	// Terraform's state only: taken from there before Terraform logs in with it.
	if s.tokenNote().Renewing {
		if err := s.syncToken(); err != nil {
			return nil, err
		}
	}
	url, owner := t.url, ""
	if t.site != nil {
		local, stop, err := remote.Forward(t.site.Host, t.site.Admin)
		if err != nil {
			return nil, err
		}
		defer stop()
		url = "http://" + local
		// Taken over by the code so the owner's devices land in the group that may use the apps.
		if owner, err = t.site.API().OwnerID(s.token()); err != nil {
			return nil, err
		}
	}
	if err := s.setEnv(envNetBirdURL, url); err != nil {
		return nil, err
	}
	vars := map[string]any{"app_domain": c.AppDomain, "hosts": c.VPNHosts(), "homeserver_ip": homeserverIP,
		"control_plane_on_vps": c.ControlPlane == config.OnVPS, "owner_user_id": owner}
	// The apps that run on another server, whatever this apply is for: their names keep leading
	// there, and their servers keep their place on the VPN.
	maps.Copy(vars, s.LoadState().hosting())
	// hsctl's own token lasts a year: renew it in the month before it runs out. (The new one is
	// made before the old one goes — infra/netbird — and stored below.)
	due, err := s.tokenDue()
	if err != nil {
		return nil, err
	}
	if due && !slices.Contains(replace, hsctlToken) {
		replace = append(replace, hsctlToken)
	}
	var p *infra.Plan
	if len(replace) > 0 {
		p, err = s.TF.PlanReplacing(infra.NetBird, vars, replace...)
	} else {
		p, err = s.TF.Plan(infra.NetBird, vars)
	}
	if err != nil {
		return nil, err
	}
	expected := func(ch infra.Change) bool {
		// What was asked to be made anew, and the VPS's group, policy and key going once the
		// control plane has left it.
		// And what follows an app from server to server: its name's record, and the group, key
		// and policy of the servers that host apps.
		// But never a name's record going because this box has no address to give: that takes
		// every name that leads here off the VPN, and is the operator's to say — unless this box
		// is about to join, and they come back with the address it gets (joining).
		record := strings.HasPrefix(ch.Address, "netbird_dns_record.app[") && (homeserverIP != "" || joining || ch.Action != infra.Delete)
		return slices.Contains(replace, ch.Address) ||
			(c.ControlPlane != config.OnVPS && strings.Contains(ch.Address, "controlplane")) ||
			strings.Contains(ch.Address, "app_server") || record
	}
	if slices.Contains(replace, hsctlToken) {
		// The apply deletes the token that is stored; the new one is stored once its outputs are read.
		n := s.tokenNote()
		n.Renewing = true
		if err := s.saveTokenNote(n); err != nil {
			return nil, err
		}
	}
	if err := s.apply(p, confirm, expected); err != nil {
		return nil, err
	}
	out, err := s.TF.Outputs(infra.NetBird)
	if err != nil {
		return nil, err
	}
	if err := s.keepToken(out); err != nil {
		return nil, err
	}
	return out, nil
}

// DestroyNetBird tears down what infra/netbird made at NetBird — the groups, policies, setup keys
// and the VPN-only zone — and leaves standing the login Terraform does it with (KeptLogin). Like
// every apply of that root it reaches a control plane of your own through its machine, for the
// length of the run: the API never answers on the internet. confirm is what the operator typed;
// without it, it returns what goes as a *infra.ConfirmError.
func (s *Service) DestroyNetBird(confirm string) error {
	c := s.settings()
	if c.ControlPlane == "" || !s.TF.Applied(infra.NetBird) {
		s.say("%s has nothing left to tear down.", infra.NetBird.Path())
		return nil
	}
	if s.tokenNote().Renewing {
		if err := s.syncToken(); err != nil {
			return err
		}
	}
	if err := s.needTokens(NetBird); err != nil {
		return err
	}
	target, done, err := s.plane(c, s.LoadState())
	if err != nil {
		return fmt.Errorf("NetBird's configuration lives in the control plane, and that one can't be asked to delete it: %w\n"+
			"(If its server is gone, so is everything this would tear down: hsctl infra destroy %s has hsctl forget it.)", err, c.VPSProvider)
	}
	defer done()
	url := target.url
	if target.site != nil {
		local, stop, err := remote.Forward(target.site.Host, target.site.Admin)
		if err != nil {
			return err
		}
		defer stop()
		url = "http://" + local
	}
	if err := s.setEnv(envNetBirdURL, url); err != nil {
		return err
	}
	p, err := s.TF.PlanDestroyBut(infra.NetBird, KeptLogin)
	if err != nil {
		return err
	}
	if p.Empty() {
		s.say("%s has nothing left to tear down.", infra.NetBird.Path())
		return nil
	}
	return s.TF.Apply(infra.NetBird, confirm)
}

// homeAddr is this box's address on the VPN, for an apply of infra/netbird that isn't about this
// box joining: the names that lead here keep pointing at it. Without one (its NetBird client is
// down) that apply would take every one of those names out of the zone, so there is none.
func (s *Service) homeAddr() (string, error) {
	addr, err := s.Local.VPNAddr()
	if err == nil && addr != "" {
		return addr, nil
	}
	why := ""
	if err != nil {
		why = fmt.Sprintf(" (%v)", err)
	}
	return "", fmt.Errorf("this server has no address on the VPN right now%s: its NetBird client isn't running, or never joined. "+
		"The app names that lead here would lose their address, so nothing was changed. Start it (hsctl up), or join again "+
		"(hsctl controlplane setup), then run this again", why)
}

// joinedElsewhere reports whether a machine hsctl joined to the VPN has its NetBird client set to
// another control plane address than url: the control plane was given another public name since.
// A machine that hasn't joined, or whose client can't be asked, is not.
func (s *Service) joinedElsewhere(h remote.Host, url string) bool {
	if addr, _ := h.VPNAddr(); addr == "" {
		return false
	}
	var out bytes.Buffer
	if err := h.Docker(layout.NetBirdClient, nil, &out, io.Discard, "inspect", "-f", "{{range .Config.Env}}{{println .}}{{end}}", layout.NetBirdClient); err != nil {
		return false
	}
	for _, line := range strings.Split(out.String(), "\n") {
		if was, ok := strings.CutPrefix(strings.TrimSpace(line), "NB_MANAGEMENT_URL="); ok {
			return was != "" && was != url
		}
	}
	return false
}

// errJoin is a machine that didn't come up on the VPN with the key it was given.
var errJoin = errors.New("didn't join the VPN")

// join connects a machine to the VPN with a setup key and returns the address NetBird gave it.
// A machine already on this control plane is left alone. pushCompose is set for a VPS, which has
// no checkout to take the project's compose file from.
func (s *Service) join(h remote.Host, pushCompose bool, url, key, hostname string) (string, error) {
	local := !pushCompose
	if local {
		kv, _ := envfile.Read(s.Repo.Path(layout.NetBirdClient, ".env"))
		if kv["NB_MANAGEMENT_URL"] == url {
			if addr, _ := h.VPNAddr(); addr != "" {
				return addr, nil
			}
		} else if kv["NB_MANAGEMENT_URL"] != "" {
			// An identity made for another control plane means nothing to this one.
			_ = h.Docker(layout.NetBirdClient, nil, s.Out, s.Err, "compose", "down", "-v")
		}
	} else if addr, _ := h.VPNAddr(); addr != "" {
		return addr, nil
	}
	if key == "" {
		return "", fmt.Errorf("%s: no setup key to join with: %w", h.Name(), errJoin)
	}
	env := fmt.Sprintf("NB_MANAGEMENT_URL=%s\nNB_SETUP_KEY=%s\nNB_HOSTNAME=%s\n", url, key, hostname)
	if local {
		// Whatever else is in the file stays: the image an update pinned the client to, above all.
		kv, _ := envfile.Read(s.Repo.Path(layout.NetBirdClient, ".env"))
		for _, k := range slices.Sorted(maps.Keys(kv)) {
			if !strings.HasPrefix(k, "NB_") {
				env += k + "=" + kv[k] + "\n"
			}
		}
	}
	files := map[string]string{".env": env}
	if pushCompose {
		b, err := os.ReadFile(filepath.Join(s.Repo.Root, layout.NetBirdClient, "docker-compose.yml"))
		if err != nil {
			return "", err
		}
		files["docker-compose.yml"] = string(b)
	}
	if err := h.Write(layout.NetBirdClient, files); err != nil {
		return "", err
	}
	if err := h.Docker(layout.NetBirdClient, nil, s.Out, s.Err, "compose", "up", "-d", "--quiet-pull", "--force-recreate"); err != nil {
		return "", fmt.Errorf("starting NetBird's client on %s: %w", h.Name(), err)
	}
	deadline := time.Now().Add(s.JoinWait)
	for {
		if addr, err := h.VPNAddr(); err == nil && addr != "" {
			return addr, nil
		}
		if time.Now().After(deadline) {
			return "", fmt.Errorf("%s got no VPN address within %s (see: docker logs netbird-client): %w", h.Name(), s.JoinWait, errJoin)
		}
		time.Sleep(min(2*time.Second, s.JoinWait/20+time.Millisecond))
	}
}
