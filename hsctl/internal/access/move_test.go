//go:build integration

package access_test

import (
	"encoding/json"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/Rishikesh01/homeserver/hsctl/internal/access"
	"github.com/Rishikesh01/homeserver/hsctl/internal/config"
	"github.com/Rishikesh01/homeserver/hsctl/internal/envfile"
	"github.com/Rishikesh01/homeserver/hsctl/internal/infra"
	"github.com/Rishikesh01/homeserver/hsctl/internal/itest"
	"github.com/Rishikesh01/homeserver/hsctl/internal/paths"
)

const data = "the database, key and certificate"

// put makes the repo look as if the control plane ran at on (at provider prov, for a VPS) with st
// as what hsctl remembers, without running a setup: for what is decided before anything is done.
// Every server st records stands in the fake Terraform.
func put(t *testing.T, s *access.Service, w *world, store *config.Store, on, prov string, st access.State) {
	t.Helper()
	c := store.Load()
	c.ControlPlane, c.AppDomain, c.NetBirdDomain, c.DNSZone = on, "home.example.com", "netbird.example.com", "example.com"
	c.ACMEEmail = "owner@example.org"
	if on == config.OnCloud {
		c.NetBirdURL = config.NetBirdCloudURL
	}
	if prov != "" {
		c.VPSProvider, c.VPSRegion, c.VPSPlan = prov, st.Servers[prov].Region, st.Servers[prov].Plan
	}
	if err := store.Save(c); err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(st)
	itest.WriteFile(t, s.Repo.Root, "infra/state/access.json", string(b))
	for id := range st.Servers {
		w.applied[infra.Root(id)] = map[string]any{}
	}
}

// The servers put records.
var (
	awsServer = access.Server{IP: vpsIP, User: "admin", Name: access.VPSName, Region: "eu-central-1"}
	doServer  = access.Server{IP: doIP, User: "root", Name: access.VPSName, Region: "fra1"}
)

// saved is everything a refused operation must leave alone: the settings, hsctl's own state, and
// whether a backup was taken or anything was planned, applied or run on a machine.
type saved struct {
	settings, state string
	backups, steps  int
}

func snapshot(s *access.Service, w *world) saved {
	w.mu.Lock()
	defer w.mu.Unlock()
	return saved{settings: itest.ReadFile(s.Repo.Path(paths.SetupConf)), state: itest.ReadFile(s.Repo.Path("infra", "state", "access.json")),
		backups: w.backups, steps: len(w.log)}
}

// logSince is what the world saw from step n on.
func (w *world) logSince(n int) []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.Clone(w.log[n:])
}

// TestMoveRefusals: what a move refuses in each place the control plane can be, with and without an
// old copy kept. A refusal names the way out, and changes nothing: not the settings, not hsctl's
// state, no backup, no plan, nothing on any machine.
func TestMoveRefusals(t *testing.T) {
	both := map[string]access.Server{"aws": awsServer, "digitalocean": doServer}
	named := awsServer
	named.Name = "family-vps"
	for _, c := range []struct {
		name     string
		on, prov string
		st       access.State
		prep     func(*access.Service, *world)
		o        access.MoveOptions
		want     []string
		bug      string // a known bug this case shows: skipped until it's fixed
	}{
		{name: "not set up", o: access.MoveOptions{To: "vps", Region: "eu-central-1"},
			want: []string{"isn't set up yet", "hsctl controlplane setup"}},
		{name: "from NetBird Cloud", on: "cloud", o: access.MoveOptions{To: "homeserver"},
			want: []string{"a rebuild, not a move", "hsctl controlplane setup --on homeserver --rebuild"}},
		{name: "an unknown place, before anything else", o: access.MoveOptions{To: "cloud"}, want: []string{"homeserver or vps"}},
		{name: "home to home", on: "homeserver", o: access.MoveOptions{To: "homeserver"}, want: []string{"already runs on the homeserver"}},
		{name: "home to home, old VPS kept", on: "homeserver",
			st: access.State{Servers: map[string]access.Server{"aws": awsServer}, Previous: "vps", PreviousProvider: "aws"},
			o:  access.MoveOptions{To: "homeserver"}, want: []string{"already runs on the homeserver"}},
		// The old VPS is the only place to go back to: its name at the provider is what deletes it.
		{name: "home to another provider, old VPS kept", on: "homeserver",
			st:   access.State{Servers: map[string]access.Server{"aws": named}, Previous: "vps", PreviousProvider: "aws"},
			o:    access.MoveOptions{To: "vps", Provider: "digitalocean", Region: "fra1"},
			want: []string{"old copy from the last move is still kept (the VPS at aws)", "hsctl controlplane remove-old --confirm family-vps"}},
		{name: "VPS to another provider, old copy at home kept", on: "vps", prov: "aws",
			st:   access.State{Servers: map[string]access.Server{"aws": awsServer}, Previous: "homeserver"},
			o:    access.MoveOptions{To: "vps", Provider: "digitalocean", Region: "fra1"},
			want: []string{"still kept (on this server)", "hsctl controlplane remove-old --confirm homeserver"}},
		{name: "VPS to the provider it's at, old copy at home kept", on: "vps", prov: "aws",
			st: access.State{Servers: map[string]access.Server{"aws": awsServer}, Previous: "homeserver"},
			o:  access.MoveOptions{To: "vps"}, want: []string{"already runs on a VPS at aws", "--provider <name>"}},
		{name: "VPS home, old VPS kept", on: "vps", prov: "digitalocean",
			st: access.State{Servers: both, Previous: "vps", PreviousProvider: "aws"},
			o:  access.MoveOptions{To: "homeserver"}, want: []string{"still kept (the VPS at aws)", "remove-old --confirm " + access.VPSName}},
		{name: "a region that isn't one word", on: "homeserver", o: access.MoveOptions{To: "vps", Region: "eu central"}, want: []string{"VPS_REGION"}},
		{name: "a plan that isn't one word", on: "homeserver", o: access.MoveOptions{To: "vps", Region: "eu-central-1", Plan: "big one"},
			want: []string{"VPS_PLAN"}},
		{name: "no region for a new server", on: "homeserver", o: access.MoveOptions{To: "vps"}, want: []string{"VPS_REGION"}},
		{name: "no NetBird token", on: "homeserver", o: access.MoveOptions{To: "vps", Region: "eu-central-1"},
			prep: func(s *access.Service, _ *world) {
				if _, err := envfile.RemoveKeys(s.Repo.Path("infra", ".env"), "NB_PAT"); err != nil {
					t.Fatal(err)
				}
			}, want: []string{"missing:", "a NetBird access token", "hsctl infra token"}},
		{name: "the keys of the provider it leaves are gone", on: "vps", prov: "aws",
			st: access.State{Servers: map[string]access.Server{"aws": awsServer}},
			prep: func(s *access.Service, _ *world) {
				if err := os.Remove(s.Repo.Path("infra", "state", "aws", "keys.env")); err != nil {
					t.Fatal(err)
				}
			}, o: access.MoveOptions{To: "homeserver"}, want: []string{"the keys for AWS Lightsail"}},
		// A server that neither runs the control plane nor is its kept old place would be forgotten.
		{name: "a forgotten server at the provider the settings name", on: "homeserver",
			prep: func(_ *access.Service, w *world) { w.applied["aws"] = map[string]any{} },
			o:    access.MoveOptions{To: "vps", Provider: "digitalocean", Region: "fra1"},
			want: []string{"still stands at aws, and nothing uses it", "hsctl infra destroy aws"},
			bug: "Move keeps the settings' VPS_PROVIDER out of the stray check even when the control plane runs on this server " +
				"(move.go: noStray(next.VPSProvider, c.VPSProvider)): a server left at it by an earlier failed move is not noticed, " +
				"and a second one is made at another provider"},
		{name: "a forgotten server at a third provider", on: "vps", prov: "aws",
			st:   access.State{Servers: map[string]access.Server{"aws": awsServer}},
			prep: func(s *access.Service, w *world) { addMine(t, s, ""); w.applied["mine"] = map[string]any{} },
			o:    access.MoveOptions{To: "vps", Provider: "digitalocean", Region: "fra1"},
			want: []string{"still stands at mine", "hsctl infra destroy mine"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			if c.bug != "" {
				t.Skip("BUG: " + c.bug)
			}
			s, w, store := setup(t)
			if err := s.SetProviderKeys("digitalocean", map[string]string{"DIGITALOCEAN_TOKEN": doToken}); err != nil {
				t.Fatal(err)
			}
			if c.on != "" {
				put(t, s, w, store, c.on, c.prov, c.st)
			}
			if c.prep != nil {
				c.prep(s, w)
			}
			before := snapshot(s, w)
			err := s.Move(c.o)
			if err == nil {
				t.Fatalf("Move(%+v) went ahead:\n%s", c.o, strings.Join(w.log, "\n"))
			}
			for _, want := range c.want {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("Move(%+v) = %v\nwant it to say %q", c.o, err, want)
				}
			}
			if after := snapshot(s, w); after != before {
				t.Errorf("the refused move changed something:\nbefore %+v\nafter  %+v\n%s", before, after, strings.Join(w.logSince(before.steps), "\n"))
			}
			if len(w.pending) != 0 {
				t.Errorf("the refused move left a plan behind: %v", w.pending)
			}
		})
	}
}

// TestMoveBackWithData: while the old server is kept, moving to it (rather than undoing the move)
// takes today's data along. The server is used as it was made, whatever region and plan the
// settings hold for the provider being left, and the one left becomes the old place in turn.
func TestMoveBackWithData(t *testing.T) {
	s, w, store := setup(t)
	w.dnsIP = vpsIP
	o := selfHosted("vps")
	o.Plan = "medium_3_0"
	if err := s.Setup(o); err != nil {
		t.Fatal(err)
	}
	w.dataAt["vps"] = data
	w.peers = append(w.peers, "controlplane")
	if err := s.SetProviderKeys("digitalocean", map[string]string{"DIGITALOCEAN_TOKEN": doToken}); err != nil {
		t.Fatal(err)
	}
	w.dnsIP = doIP
	if err := s.Move(access.MoveOptions{To: "vps", Provider: "digitalocean", Region: "fra1"}); err != nil {
		t.Fatalf("%v\n%s", err, strings.Join(w.log, "\n"))
	}
	// The new server didn't get AWS's plan: it isn't one of DigitalOcean's.
	if c := store.Load(); c.VPSPlan != "" || w.applied["digitalocean"]["plan"] != "s-1vcpu-2gb" {
		t.Fatalf("the plan at the new provider: settings %q, applied %v", c.VPSPlan, w.applied["digitalocean"]["plan"])
	}
	// Life goes on at the new place: a device joins.
	w.dataAt["vps2"] = data + ", and a tablet"
	w.peers = append(w.peers, "tablet", "controlplane")
	start := len(w.log)

	w.dnsIP = vpsIP
	if err := s.Move(access.MoveOptions{To: "vps", Provider: "aws"}); err != nil {
		t.Fatalf("Move back to the kept server = %v\n%s", err, strings.Join(w.logSince(start), "\n"))
	}
	if w.dataAt["vps"] != data+", and a tablet" || w.dataAt["vps2"] != w.dataAt["vps"] {
		t.Errorf("data: aws=%q digitalocean=%q, want today's on both (a move, not an undo)", w.dataAt["vps"], w.dataAt["vps2"])
	}
	if w.backups != 2 {
		t.Errorf("backups = %d, want one before each move", w.backups)
	}
	if c := store.Load(); c.ControlPlane != "vps" || c.VPSProvider != "aws" || c.VPSRegion != "eu-central-1" || c.VPSPlan != "medium_3_0" {
		t.Errorf("settings = %s at %s, region %q, plan %q; want the kept server's own", c.ControlPlane, c.VPSProvider, c.VPSRegion, c.VPSPlan)
	}
	if aws := w.applied["aws"]; aws["region"] != "eu-central-1" || aws["plan"] != "medium_3_0" {
		t.Errorf("the kept server was planned with %v, want the region and plan it was made with", aws)
	}
	if !w.running["vps/controlplane"] || w.running["vps2/controlplane"] || !w.joined["vps"] || w.joined["vps2"] {
		t.Errorf("running = %v, on the VPN = %v", w.running, w.joined)
	}
	if w.applied[infra.DNS]["ipv4"] != vpsIP {
		t.Errorf("the record = %v, want it back at %s", w.applied[infra.DNS], vpsIP)
	}
	if slices.Contains(w.peers, "controlplane") || !slices.Contains(w.peers, "tablet") {
		t.Errorf("devices = %v, want the tablet kept and the server just left gone", w.peers)
	}
	// The kept server used its one-time key the first time round.
	if w.index("replace netbird netbird_setup_key.controlplane[0]") < 0 {
		t.Error("no new join key was made for the server gone back to")
	}
	st := s.LoadState()
	if st.Previous != "vps" || st.PreviousProvider != "digitalocean" || st.Old().IP != doIP || len(st.Servers) != 2 || s.OldName() != access.VPSName {
		t.Errorf("state = %+v (old name %q), want DigitalOcean's server as the old place", st, s.OldName())
	}
}

// TestMoveKeepsAStandingServersRegion: `--region` and `--plan` are for a server that is yet to be
// made. Going back to one that stands uses the region and plan in its record when none is given.
func TestMoveKeepsAStandingServersRegion(t *testing.T) {
	old := awsServer
	old.Region, old.Plan = "eu-west-1", "medium_3_0"
	for _, c := range []struct {
		name               string
		o                  access.MoveOptions
		wantRegion, wantPl string
	}{
		{"nothing said", access.MoveOptions{To: "vps"}, "eu-west-1", "medium_3_0"},
		{"the provider named", access.MoveOptions{To: "vps", Provider: "aws"}, "eu-west-1", "medium_3_0"},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, w, store := setup(t)
			w.dnsIP = homeIP
			if err := s.Setup(selfHosted("homeserver")); err != nil {
				t.Fatal(err)
			}
			// As after a move home from that server, with another provider looked at since: the
			// settings' provider, region and plan aren't the standing server's.
			cfg := store.Load()
			cfg.VPSProvider, cfg.VPSRegion, cfg.VPSPlan = "digitalocean", "fra1", "s-2vcpu-4gb"
			if err := store.Save(cfg); err != nil {
				t.Fatal(err)
			}
			b, _ := json.Marshal(access.State{Servers: map[string]access.Server{"aws": old}, Previous: "vps", PreviousProvider: "aws"})
			itest.WriteFile(t, s.Repo.Root, "infra/state/access.json", string(b))
			w.applied["aws"] = map[string]any{}
			w.dataAt["home"] = data
			w.dnsIP = vpsIP
			if err := s.Move(c.o); err != nil {
				t.Fatalf("%v\n%s", err, strings.Join(w.log, "\n"))
			}
			if aws := w.applied["aws"]; aws["region"] != c.wantRegion || aws["plan"] != c.wantPl {
				t.Errorf("the standing server was planned with region %v, plan %v; want %s, %s", aws["region"], aws["plan"], c.wantRegion, c.wantPl)
			}
			if got := store.Load(); got.VPSRegion != c.wantRegion || got.VPSPlan != c.wantPl || got.VPSProvider != "aws" {
				t.Errorf("settings: region %q, plan %q at %s", got.VPSRegion, got.VPSPlan, got.VPSProvider)
			}
			if w.dataAt["vps"] != data {
				t.Errorf("the data didn't go along: %q", w.dataAt["vps"])
			}
		})
	}
}

// TestMoveStopsBeforeTheSwitch: a move that fails while the data is being taken over leaves the
// settings and the old place as they were, says where the data still is, and goes through once
// the old place is started again.
func TestMoveStopsBeforeTheSwitch(t *testing.T) {
	for _, c := range []struct {
		name    string
		failOn  string // the machine's command that fails
		lose    bool   // or: the copy arrives without some devices
		want    string // what the error says, besides how to get the control plane back
		stopped bool   // the old place was already stopped when it failed
	}{
		{name: "the images can't be downloaded", failOn: "vps/controlplane: compose pull", want: "docker compose pull on vps"},
		{name: "the old place won't stop", failOn: "home/controlplane: compose stop", want: "docker compose stop on home"},
		{name: "the data can't be read", failOn: "home/controlplane: compose --profile tools run", want: "on home", stopped: true},
		{name: "the data can't be written", failOn: "vps/controlplane: compose --profile tools run", want: "on vps", stopped: true},
		{name: "the destination doesn't start", failOn: "vps/controlplane: compose up", want: "docker compose up on vps", stopped: true},
		{name: "the copy lost devices", lose: true, want: "3 devices before, 1 after", stopped: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, w, store := setup(t)
			w.dnsIP = homeIP
			if err := s.Setup(selfHosted("homeserver")); err != nil {
				t.Fatal(err)
			}
			w.dataAt["home"] = data
			settings := itest.ReadFile(s.Repo.Path(paths.SetupConf))
			all := w.peers
			w.failOn = c.failOn
			if c.lose {
				w.onImport = func() { w.peers = all[:1] }
			}
			w.dnsIP = vpsIP
			move := access.MoveOptions{To: "vps", Region: "eu-central-1"}
			err := s.Move(move)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("Move = %v, want an error with %q", err, c.want)
			}
			if c.stopped && !(strings.Contains(err.Error(), "Its data on home is untouched") && strings.Contains(err.Error(), "hsctl controlplane up")) {
				t.Errorf("the error doesn't say where the data is and how to start it again: %v", err)
			}
			if w.running["home/controlplane"] == c.stopped {
				t.Errorf("the old place is running: %v, want stopped: %v", w.running["home/controlplane"], c.stopped)
			}
			if got := itest.ReadFile(s.Repo.Path(paths.SetupConf)); got != settings {
				t.Errorf("the settings changed before the copy was verified:\n%s", got)
			}
			if st := s.LoadState(); st.Previous != "" || st.MovedAt != "" {
				t.Errorf("state = %+v, want no old place: nothing moved", st)
			}
			if w.dataAt["home"] != data {
				t.Errorf("the data on the old place = %q", w.dataAt["home"])
			}
			if w.Applied(infra.DNS) && w.applied[infra.DNS]["ipv4"] != homeIP {
				t.Errorf("the record already names the new place: %v", w.applied[infra.DNS])
			}

			// What went wrong is put right, and the control plane started where it still is.
			w.failOn, w.onImport, w.peers = "", nil, all
			if err := s.Start(); err != nil {
				t.Fatal(err)
			}
			if !w.running["home/controlplane"] {
				t.Fatal("Start didn't start the control plane where the settings say it runs")
			}
			if err := s.Move(move); err != nil {
				t.Fatalf("the same move again = %v\n%s", err, strings.Join(w.log, "\n"))
			}
			if c := store.Load(); c.ControlPlane != "vps" || w.dataAt["vps"] != data || !w.running["vps/controlplane"] || w.running["home/controlplane"] {
				t.Errorf("after the second try: on %s, data %q, running %v", c.ControlPlane, w.dataAt["vps"], w.running)
			}
			if st := s.LoadState(); st.Previous != "homeserver" || st.Servers["aws"].IP != vpsIP {
				t.Errorf("state = %+v", st)
			}
		})
	}
}

// TestMoveStopsAfterTheSwitch: once the copy is verified the settings name the new place, so a
// move that then can't finish (the name doesn't answer there yet) is finished by a setup. The old
// place stays kept through it.
func TestMoveStopsAfterTheSwitch(t *testing.T) {
	for _, c := range []struct {
		name      string
		start, to string
		breakIt   func(*world)
		want      []string
		wantRetry string // the proxy is asked for its certificate again
	}{
		{name: "to a VPS, no certificate served", start: "homeserver", to: "vps",
			breakIt: func(w *world) { w.dnsIP, w.certErr = vpsIP, errors.New("remote error: tls: internal error") },
			want:    []string{"doesn't answer at " + vpsIP + " with a public certificate", "tls: internal error"}, wantRetry: "vps/controlplane: compose restart nb-proxy"},
		{name: "to a VPS, DNS never answers", start: "homeserver", to: "vps",
			breakIt: func(w *world) { w.dnsIP = homeIP }, // the record's old answer
			want:    []string{"public DNS still doesn't give " + vpsIP + " for netbird.example.com"}},
		{name: "home, the router doesn't forward", start: "vps", to: "homeserver",
			breakIt: func(w *world) { w.dnsIP, w.certErr = homeIP, errors.New("connection timed out") },
			want:    []string{"forward TCP 443 → 10.0.0.5:8449", "CGNAT"}, wantRetry: "home/controlplane: compose restart nb-proxy"},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, w, store := setup(t)
			from := map[string]string{"homeserver": "home", "vps": "vps"}
			w.dnsIP = map[string]string{"homeserver": homeIP, "vps": vpsIP}[c.start]
			if err := s.Setup(selfHosted(c.start)); err != nil {
				t.Fatal(err)
			}
			w.dataAt[from[c.start]] = data
			if c.start == "vps" {
				w.peers = append(w.peers, "controlplane") // the VPS is a device on the VPN
			}
			start := len(w.log)
			c.breakIt(w)
			err := s.Move(access.MoveOptions{To: c.to, Region: "eu-central-1"})
			if err == nil {
				t.Fatal("the move finished though the name never answered at the new place")
			}
			for _, want := range c.want {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("Move = %v\nwant it to say %q", err, want)
				}
			}
			if c.wantRetry != "" && !slices.Contains(w.logSince(start), c.wantRetry) {
				t.Errorf("the proxy wasn't asked for its certificate again:\n%s", strings.Join(w.logSince(start), "\n"))
			}
			// The data is over and verified: the new place is where it runs now, the old one is kept.
			if got := store.Load().ControlPlane; got != c.to {
				t.Errorf("settings say %s, want %s: the copy was verified", got, c.to)
			}
			if st := s.LoadState(); st.Previous != c.start || st.MovedAt == "" {
				t.Errorf("state = %+v, want %s kept as the old place", st, c.start)
			}
			if w.dataAt[from[c.to]] != data || w.dataAt[from[c.start]] != data || !w.running[from[c.to]+"/controlplane"] || w.running[from[c.start]+"/controlplane"] {
				t.Errorf("data %v, running %v", w.dataAt, w.running)
			}
			if slices.Contains(w.logSince(start), "apply netbird") {
				t.Error("NetBird's configuration followed a move the devices can't follow yet")
			}

			// The name answers: a setup finishes what the move started.
			w.certErr = nil
			w.dnsIP = map[string]string{"homeserver": homeIP, "vps": vpsIP}[c.to]
			if err := s.Setup(access.SetupOptions{}); err != nil {
				t.Fatalf("Setup after the stopped move = %v\n%s", err, strings.Join(w.logSince(start), "\n"))
			}
			if nb := w.applied[infra.NetBird]; nb["control_plane_on_vps"] != (c.to == "vps") {
				t.Errorf("infra/netbird = %v", nb)
			}
			wantUp := map[string]string{"homeserver": "host.docker.internal:8450", "vps": vpsVPN + ":8450"}[c.to]
			if caddy, _ := envfile.Read(s.Repo.Path("caddy", ".env")); caddy["NETBIRD_ADMIN_UPSTREAM"] != wantUp {
				t.Errorf("Caddy reaches the admin dashboard at %q, want %q", caddy["NETBIRD_ADMIN_UPSTREAM"], wantUp)
			}
			if w.dataAt[from[c.to]] != data {
				t.Errorf("the setup that finished the move lost the data: %q", w.dataAt[from[c.to]])
			}
			if st := s.LoadState(); st.Previous != c.start {
				t.Errorf("state = %+v, want the old place still kept", st)
			}
			// And the old place can still be gone back to.
			w.dnsIP = map[string]string{"homeserver": homeIP, "vps": vpsIP}[c.start]
			if err := s.Rollback(""); err != nil {
				t.Fatalf("Rollback = %v", err)
			}
			if got := store.Load().ControlPlane; got != c.start || !w.running[from[c.start]+"/controlplane"] {
				t.Errorf("after the rollback: on %s, running %v", got, w.running)
			}
		})
	}
}

// TestRemoveOld: deleting the place the control plane left, for each kind of place: what has to be
// typed, what goes, and that nothing goes without it.
func TestRemoveOld(t *testing.T) {
	unnamed := awsServer
	unnamed.Name = ""
	named := awsServer
	named.Name = "family-vps"
	for _, c := range []struct {
		name     string
		on, prov string
		st       access.State
		prep     func(*access.Service)
		wantName string   // OldName: what to type
		wantErr  string   // the refusal, even with that typed
		gone     []string // what the world saw go
		left     []string // the servers still recorded afterwards
	}{
		{name: "nothing moved yet", on: "homeserver", wantErr: "no old control plane left to delete"},
		{name: "not set up", wantErr: "no old control plane left to delete"},
		{name: "the stopped copy on this server", on: "vps", prov: "aws",
			st:       access.State{Servers: map[string]access.Server{"aws": awsServer}, Previous: "homeserver", MovedAt: "2026-12-01T10:00:00Z"},
			wantName: "homeserver", gone: []string{"home/controlplane: compose down -v --remove-orphans"}, left: []string{"aws"}},
		{name: "the old VPS, from this server", on: "homeserver",
			st:       access.State{Servers: map[string]access.Server{"aws": awsServer}, Previous: "vps", PreviousProvider: "aws", MovedAt: "2026-12-01T10:00:00Z"},
			wantName: access.VPSName, gone: []string{"plan-destroy aws", "apply aws"}},
		{name: "the old VPS, from a VPS elsewhere", on: "vps", prov: "digitalocean",
			st:       access.State{Servers: map[string]access.Server{"aws": awsServer, "digitalocean": doServer}, Previous: "vps", PreviousProvider: "aws"},
			wantName: access.VPSName, gone: []string{"plan-destroy aws", "apply aws"}, left: []string{"digitalocean"}},
		{name: "an old VPS recorded without its name", on: "homeserver",
			st:       access.State{Servers: map[string]access.Server{"aws": unnamed}, Previous: "vps", PreviousProvider: "aws"},
			wantName: access.VPSName, gone: []string{"apply aws"}},
		{name: "the old VPS's provider has lost its keys", on: "homeserver",
			st: access.State{Servers: map[string]access.Server{"aws": awsServer}, Previous: "vps", PreviousProvider: "aws"},
			prep: func(s *access.Service) {
				if err := os.Remove(s.Repo.Path("infra", "state", "aws", "keys.env")); err != nil {
					t.Fatal(err)
				}
			}, wantName: access.VPSName, wantErr: "the keys for AWS Lightsail"},
		// What the state calls old is where the settings say it runs: never deleted.
		{name: "the copy on this server is the one in use", on: "homeserver",
			st:       access.State{Previous: "homeserver"},
			wantName: "homeserver", wantErr: "runs there right now"},
		{name: "the VPS is the one in use", on: "vps", prov: "aws",
			st:       access.State{Servers: map[string]access.Server{"aws": awsServer}, Previous: "vps", PreviousProvider: "aws"},
			wantName: access.VPSName, wantErr: "runs there right now"},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, w, store := setup(t)
			if c.on != "" {
				put(t, s, w, store, c.on, c.prov, c.st)
			}
			if c.prep != nil {
				c.prep(s)
			}
			w.dataAt["home"], w.dataAt["vps"] = data, data
			if got := s.OldName(); got != c.wantName {
				t.Errorf("OldName = %q, want %q", got, c.wantName)
			}
			before := snapshot(s, w)
			untouched := func(what string) {
				t.Helper()
				after := snapshot(s, w)
				after.steps = before.steps // previewing a teardown plans it; nothing may be carried out
				ran := w.logSince(before.steps)
				if after != before || w.dataAt["home"] != data || !slices.Equal(appliedServers(w), serverIDs(c.st)) ||
					slices.ContainsFunc(ran, func(l string) bool { return strings.HasPrefix(l, "apply ") || strings.Contains(l, "compose down") }) {
					t.Errorf("%s deleted or changed something:\n%s", what, strings.Join(ran, "\n"))
				}
			}

			if c.wantErr != "" {
				err := s.RemoveOld(c.wantName)
				if err == nil || !strings.Contains(err.Error(), c.wantErr) {
					t.Fatalf("RemoveOld(%q) = %v, want an error with %q", c.wantName, err, c.wantErr)
				}
				var ce *infra.ConfirmError
				if errors.As(err, &ce) {
					t.Errorf("RemoveOld asked for a name to be typed (%q) for something it can't delete", ce.Want)
				}
				untouched("the refused removal")
				return
			}

			lines, err := s.PreviewRemoveOld()
			if err != nil || len(lines) == 0 {
				t.Fatalf("PreviewRemoveOld = %v, %v; want what would go", lines, err)
			}
			for _, wrong := range []string{"", "yes", strings.ToUpper(c.wantName), c.wantName + "x"} {
				var ce *infra.ConfirmError
				if err := s.RemoveOld(wrong); !errors.As(err, &ce) || ce.Want != c.wantName || len(ce.Losses) == 0 {
					t.Fatalf("RemoveOld(%q) = %v, want it to ask for %q and say what goes", wrong, err, c.wantName)
				}
			}
			untouched("a removal without the name")

			if err := s.RemoveOld(" " + c.wantName + "\n"); err != nil {
				t.Fatalf("RemoveOld(%q) = %v", c.wantName, err)
			}
			ran := w.logSince(before.steps)
			for _, want := range c.gone {
				if !slices.Contains(ran, want) {
					t.Errorf("%q wasn't done:\n%s", want, strings.Join(ran, "\n"))
				}
			}
			st := s.LoadState()
			if st.Previous != "" || st.PreviousProvider != "" || st.MovedAt != "" || !slices.Equal(serverIDs(st), c.left) || !slices.Equal(appliedServers(w), c.left) {
				t.Errorf("state = %+v, standing %v; want no old place and the servers %v", st, appliedServers(w), c.left)
			}
			if s.OldName() != "" {
				t.Errorf("OldName = %q after the old place is gone", s.OldName())
			}
			if got := store.Load().ControlPlane; got != c.on {
				t.Errorf("deleting the old place moved the control plane to %q", got)
			}
			// The place in use is never the one that goes.
			if c.st.Previous == "vps" && w.dataAt["home"] != data {
				t.Error("deleting the old VPS took the data on this server along")
			}
			if c.st.Previous == "homeserver" && w.dataAt["home"] != "" {
				t.Error("the stopped copy's data is still on this server")
			}
			if err := s.RemoveOld(c.wantName); err == nil || !strings.Contains(err.Error(), "no old control plane left") {
				t.Errorf("a second removal = %v", err)
			}
			if err := s.Rollback(""); err == nil || !strings.Contains(err.Error(), "nothing to go back to") {
				t.Errorf("Rollback once the old place is gone = %v", err)
			}
		})
	}
}

// serverIDs are the providers st records a server at, sorted.
func serverIDs(st access.State) []string {
	var ids []string
	for id := range st.Servers {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids
}

// appliedServers are the providers a server stands at in the fake Terraform, sorted.
func appliedServers(w *world) []string {
	var ids []string
	for root := range w.applied {
		if root.IsProvider() {
			ids = append(ids, string(root))
		}
	}
	slices.Sort(ids)
	return ids
}

// TestStrayServer: a server hsctl made that nothing uses any more would be left behind, costing
// money, by making another one elsewhere. Setup and Move refuse to, and say how to delete it; a
// server that is used (it runs the control plane, it's the target, or it's the kept old place)
// is no reason to refuse.
func TestStrayServer(t *testing.T) {
	both := map[string]access.Server{"aws": awsServer, "digitalocean": doServer}
	for _, c := range []struct {
		name     string
		on, prov string
		st       access.State
		standing []string // servers that stand without hsctl remembering them
		run      func(*access.Service) error
		want     string // "" when it must go ahead
	}{
		{name: "a first setup elsewhere", standing: []string{"aws"},
			run: func(s *access.Service) error {
				o := selfHosted("vps")
				o.Provider, o.Region = "digitalocean", "fra1"
				return s.Setup(o)
			}, want: "hsctl infra destroy aws"},
		{name: "a first setup at the provider where it stands takes it over", standing: []string{"aws"},
			run: func(s *access.Service) error { return s.Setup(selfHosted("vps")) }},
		{name: "a first setup on this server needs no VPS at all", standing: []string{"aws"},
			run: func(s *access.Service) error { return s.Setup(selfHosted("homeserver")) }},
		{name: "a setup again on the VPS in use, another one standing", on: "vps", prov: "aws",
			st: access.State{Servers: map[string]access.Server{"aws": awsServer}}, standing: []string{"digitalocean"},
			run: func(s *access.Service) error { return s.Setup(access.SetupOptions{}) }, want: "hsctl infra destroy digitalocean"},
		{name: "a setup again on the VPS in use, the old one kept", on: "vps", prov: "digitalocean",
			st:  access.State{Servers: both, Previous: "vps", PreviousProvider: "aws"},
			run: func(s *access.Service) error { return s.Setup(access.SetupOptions{}) }},
		{name: "a move from this server to another provider", on: "homeserver", standing: []string{"digitalocean"},
			run:  func(s *access.Service) error { return s.Move(access.MoveOptions{To: "vps", Region: "eu-central-1"}) },
			want: "hsctl infra destroy digitalocean"},
		{name: "a move to the provider where it stands takes it over", on: "homeserver", standing: []string{"digitalocean"},
			run: func(s *access.Service) error {
				return s.Move(access.MoveOptions{To: "vps", Provider: "digitalocean", Region: "fra1"})
			}},
		{name: "a move back to the kept old VPS", on: "vps", prov: "digitalocean",
			st:  access.State{Servers: both, Previous: "vps", PreviousProvider: "aws"},
			run: func(s *access.Service) error { return s.Move(access.MoveOptions{To: "vps", Provider: "aws"}) }},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, w, store := setup(t)
			if err := s.SetProviderKeys("digitalocean", map[string]string{"DIGITALOCEAN_TOKEN": doToken}); err != nil {
				t.Fatal(err)
			}
			if c.on != "" {
				put(t, s, w, store, c.on, c.prov, c.st)
				// The control plane answers where the settings say it runs.
				at := map[string]string{"homeserver": "home", "aws": "vps", "digitalocean": "vps2"}
				host := at[c.on]
				if c.on == "vps" {
					host = at[c.prov]
				}
				w.running[host+"/controlplane"], w.dataAt[host] = true, data
			}
			for _, id := range c.standing {
				w.applied[infra.Root(id)] = map[string]any{}
			}
			// Wherever it ends up, the name answers there.
			s.Resolve = func(string) ([]string, error) { return []string{homeIP, vpsIP, doIP}, nil }
			before := snapshot(s, w)
			err := c.run(s)
			if c.want == "" {
				if err != nil {
					t.Fatalf("refused, though no server would be left behind: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), c.want) || !strings.Contains(err.Error(), "nothing uses it") {
				t.Fatalf("= %v, want a refusal with %q", err, c.want)
			}
			if after := snapshot(s, w); after != before {
				t.Errorf("the refusal changed something:\nbefore %+v\nafter  %+v", before, after)
			}
		})
	}
}

// TestSetupAtAnotherProvider: naming another provider for a control plane that is on a VPS is a
// move while its server stands, and a plain change of settings when no server was ever made.
func TestSetupAtAnotherProvider(t *testing.T) {
	for _, c := range []struct {
		name     string
		standing bool
		provider string
		want     string
	}{
		{"its server stands", true, "digitalocean", "hsctl controlplane move --to vps --provider digitalocean"},
		{"its server stands, the other is unknown", true, "moon", `no VPS provider "moon"`},
		{"no server was made yet, the other is unknown", false, "moon", `no VPS provider "moon"`},
		{"no server was made yet", false, "digitalocean", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, w, store := setup(t)
			if err := s.SetProviderKeys("digitalocean", map[string]string{"DIGITALOCEAN_TOKEN": doToken}); err != nil {
				t.Fatal(err)
			}
			st := access.State{}
			if c.standing {
				st.Servers = map[string]access.Server{"aws": awsServer}
			}
			put(t, s, w, store, "vps", "aws", st)
			cfg := store.Load()
			cfg.VPSRegion = "eu-central-1"
			if err := store.Save(cfg); err != nil {
				t.Fatal(err)
			}
			w.dnsIP = doIP
			before := snapshot(s, w)
			err := s.Setup(access.SetupOptions{Provider: c.provider, Region: "fra1"})
			if c.want != "" {
				if err == nil || !strings.Contains(err.Error(), c.want) {
					t.Fatalf("Setup = %v, want an error with %q", err, c.want)
				}
				if after := snapshot(s, w); after != before || w.Applied("digitalocean") {
					t.Errorf("the refused setup changed something:\nbefore %+v\nafter  %+v", before, after)
				}
				return
			}
			if err != nil {
				t.Fatalf("Setup at another provider before any server exists = %v\n%s", err, strings.Join(w.log, "\n"))
			}
			if got := store.Load(); got.VPSProvider != "digitalocean" || got.VPSRegion != "fra1" || w.applied["digitalocean"]["region"] != "fra1" || w.Applied("aws") {
				t.Errorf("settings: %s, %s; applied %v", got.VPSProvider, got.VPSRegion, w.applied)
			}
		})
	}
}

// TestMoveRecoveryHints: what a stopped move tells the operator to do next has to work. Each case
// is a hint that doesn't yet, skipped with the bug it shows.
func TestMoveRecoveryHints(t *testing.T) {
	move := access.MoveOptions{To: "vps", Region: "eu-central-1"}
	atHome := func(t *testing.T) (*access.Service, *world) {
		s, w, _ := setup(t)
		w.dnsIP = homeIP
		if err := s.Setup(selfHosted("homeserver")); err != nil {
			t.Fatal(err)
		}
		w.dataAt["home"] = data
		return s, w
	}
	t.Run("run the move again to carry on", func(t *testing.T) {
		t.Skip("BUG: a move that fails after stopping the old place says \"or run the move again to carry on\" (move.go, relocate's back), " +
			"but the second run refuses: \"the control plane isn't answering where it runs now\". Only `hsctl controlplane up` first works " +
			"(TestMoveStopsBeforeTheSwitch covers that path)")
		s, w := atHome(t)
		w.failOn, w.dnsIP = "vps/controlplane: compose up", vpsIP
		if err := s.Move(move); err == nil || !strings.Contains(err.Error(), "run the move again to carry on") {
			t.Fatalf("Move = %v", err)
		}
		w.failOn = ""
		if err := s.Move(move); err != nil {
			t.Errorf("the same move again, as the error said = %v", err)
		}
	})
	t.Run("run this again", func(t *testing.T) {
		t.Skip("BUG: a move that stops waiting for the public name says \"then run this again\" (setup.go, waitPublic), but by then the " +
			"settings name the new place, so the same move refuses with \"already runs on a VPS at aws\". Only `hsctl controlplane setup` " +
			"finishes it (TestMoveStopsAfterTheSwitch covers that path)")
		s, w := atHome(t)
		// DNS still gives the old address.
		if err := s.Move(move); err == nil || !strings.Contains(err.Error(), "run this again") {
			t.Fatalf("Move = %v", err)
		}
		w.dnsIP = vpsIP
		if err := s.Move(move); err != nil {
			t.Errorf("the same move again, as the error said = %v", err)
		}
	})
	t.Run("the VPS left behind stops being a device", func(t *testing.T) {
		t.Skip("BUG: when a move from a VPS to this server stops waiting for the public name and `hsctl controlplane setup` finishes it, " +
			"the VPS is never removed from the VPN's devices and its client is never stopped: relocate does both only after waitPublic " +
			"(move.go). infra/netbird is then applied without the VPS's group while the device is still in it")
		s, w, _ := setup(t)
		w.dnsIP = vpsIP
		if err := s.Setup(selfHosted("vps")); err != nil {
			t.Fatal(err)
		}
		w.peers = append(w.peers, "controlplane")
		w.dataAt["vps"] = data
		w.dnsIP, w.certErr = homeIP, errors.New("connection timed out")
		if err := s.Move(access.MoveOptions{To: "homeserver"}); err == nil {
			t.Fatal("the move finished though the router forwards nothing")
		}
		w.certErr = nil
		if err := s.Setup(access.SetupOptions{}); err != nil {
			t.Fatal(err)
		}
		if slices.Contains(w.peers, "controlplane") || w.joined["vps"] {
			t.Errorf("devices = %v, the VPS's client up: %v; want the VPS off the VPN once the control plane has left it", w.peers, w.joined["vps"])
		}
	})
}
