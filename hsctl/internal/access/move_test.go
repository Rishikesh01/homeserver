//go:build integration

package access_test

import (
	"encoding/json"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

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
			want: []string{"still stands at aws, and nothing uses it", "hsctl infra destroy aws"}},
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
			if err := s.Rollback("", false); err != nil {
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
		{name: "an app was moved onto the old VPS", on: "homeserver",
			st: access.State{Servers: map[string]access.Server{"aws": awsServer}, Previous: "vps", PreviousProvider: "aws"},
			prep: func(s *access.Service) {
				s.ServerBusy = func(ip string) error { return errors.New("the server at " + ip + " still holds an app") }
			}, wantName: access.VPSName, wantErr: "the server at " + awsServer.IP + " still holds an app"},
		// What the state calls old is where the settings say it runs (a rebuild broke off): never deleted.
		{name: "the copy on this server is the one in use", on: "homeserver",
			st:       access.State{Previous: "homeserver"},
			wantName: "homeserver", wantErr: "the settings still say it runs there"},
		{name: "the VPS is the one in use", on: "vps", prov: "aws",
			st:       access.State{Servers: map[string]access.Server{"aws": awsServer}, Previous: "vps", PreviousProvider: "aws"},
			wantName: access.VPSName, wantErr: "the settings still say it runs there"},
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
			if err := s.Rollback("", false); err == nil || !strings.Contains(err.Error(), "nothing to go back to") {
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

// TestDestroyedOldServer: once `hsctl infra destroy` has torn the control plane's old VPS down,
// it is no longer the place to go back to: a rollback would make a new, empty server there.
func TestDestroyedOldServer(t *testing.T) {
	s, w, store := setup(t)
	put(t, s, w, store, "homeserver", "", access.State{Servers: map[string]access.Server{"aws": awsServer},
		Previous: "vps", PreviousProvider: "aws", MovedAt: "2026-12-01T10:00:00Z"})
	// While it stands, nothing is forgotten.
	if err := s.ForgetDestroyed("aws"); err != nil || s.LoadState().Previous != "vps" {
		t.Fatalf("ForgetDestroyed with the server standing = %v, state %+v", err, s.LoadState())
	}
	delete(w.applied, "aws")
	if err := s.ForgetDestroyed("aws"); err != nil {
		t.Fatal(err)
	}
	if st := s.LoadState(); st.Previous != "" || st.PreviousProvider != "" || st.MovedAt != "" || len(st.Servers) != 0 {
		t.Errorf("state after the old server was destroyed = %+v", st)
	}
	before := snapshot(s, w)
	if err := s.Rollback("", false); err == nil || !strings.Contains(err.Error(), "nothing to go back to") {
		t.Errorf("Rollback to a destroyed server = %v", err)
	}
	if log := w.logSince(before.steps); len(log) > 0 {
		t.Errorf("the refused rollback did something: %v", log)
	}
	// One whose record of the server is gone already, with the old place still named.
	put(t, s, w, store, "homeserver", "", access.State{Previous: "vps", PreviousProvider: "aws"})
	if err := s.ForgetDestroyed("aws"); err != nil || s.LoadState().Previous != "" {
		t.Errorf("ForgetDestroyed without a server record = %v, state %+v", err, s.LoadState())
	}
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
				w.joined["home"] = true // this server is on the VPN it runs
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
	t.Run("start it, then move again", func(t *testing.T) {
		s, w := atHome(t)
		w.failOn, w.dnsIP = "vps/controlplane: compose up", vpsIP
		if err := s.Move(move); err == nil || !strings.Contains(err.Error(), "`hsctl controlplane up`. The move can be run again once it's up") {
			t.Fatalf("Move = %v", err)
		}
		w.failOn = ""
		if err := s.Start(); err != nil {
			t.Fatal(err)
		}
		if err := s.Move(move); err != nil {
			t.Errorf("the move again after starting it, as the error said = %v", err)
		}
	})
	t.Run("finish with setup", func(t *testing.T) {
		s, w := atHome(t)
		// DNS still gives the old address.
		if err := s.Move(move); err == nil || !strings.Contains(err.Error(), "finish with: hsctl controlplane setup") {
			t.Fatalf("Move = %v", err)
		}
		w.dnsIP = vpsIP
		if err := s.Setup(access.SetupOptions{}); err != nil {
			t.Errorf("setup, as the error said = %v", err)
		}
	})
	t.Run("the VPS left behind stops being a device", func(t *testing.T) {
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

// TestBrokenOffRebuild: a rebuild at NetBird Cloud that stopped after it had said goodbye to the
// control plane — recorded as the old one, with the settings still naming it — isn't a dead end:
// every other command says so, and the rebuild run again finishes.
func TestBrokenOffRebuild(t *testing.T) {
	for _, on := range []string{"homeserver", "vps"} {
		t.Run(on, func(t *testing.T) {
			s, w, store := setup(t)
			st := access.State{Previous: on}
			prov := ""
			if on == "vps" {
				prov = "aws"
				st.Servers, st.PreviousProvider = map[string]access.Server{"aws": awsServer}, "aws"
			}
			put(t, s, w, store, on, prov, st)
			before := snapshot(s, w)
			for name, call := range map[string]func() error{
				"setup": func() error { return s.Setup(access.SetupOptions{}) },
				"move": func() error {
					return s.Move(access.MoveOptions{To: map[string]string{"homeserver": "vps", "vps": "homeserver"}[on], Region: "eu-central-1"})
				},
				"rollback":   func() error { return s.Rollback("", false) },
				"remove-old": func() error { return s.RemoveOld(s.OldName()) },
			} {
				if err := call(); err == nil || !strings.Contains(err.Error(), "hsctl controlplane setup --on cloud --rebuild") {
					t.Errorf("%s = %v, want it to say how the rebuild is finished", name, err)
				}
			}
			if after := snapshot(s, w); after.settings != before.settings || after.state != before.state {
				t.Errorf("a refusal changed something: %v", w.logSince(before.steps))
			}
			if err := s.Setup(access.SetupOptions{On: "cloud", Rebuild: true}); err != nil {
				t.Fatalf("the rebuild run again = %v\n%s", err, strings.Join(w.logSince(before.steps), "\n"))
			}
			if got := s.LoadState(); store.Load().ControlPlane != "cloud" || got.Previous != on || !w.joined["home"] {
				t.Errorf("after the rebuild: control plane %q, old one %q, this server on the VPN: %v", store.Load().ControlPlane, got.Previous, w.joined["home"])
			}
			if err := s.RemoveOld(s.OldName()); err != nil {
				t.Errorf("RemoveOld after the rebuild = %v", err)
			}
		})
	}
}

// TestNoServerIsMadeToLeave: a move or a rollback away from a VPS that doesn't stand — it was torn
// down, or never made — is refused before the server's Terraform is touched: applied, it would
// make a new server that costs money and has nothing on it. Nor is one made to go back to.
func TestNoServerIsMadeToLeave(t *testing.T) {
	for _, tc := range []struct {
		name string
		on   string
		st   access.State
		gone string
		call func(s *access.Service) error
		want string
	}{
		{"a move away from it", "vps", access.State{Servers: map[string]access.Server{"aws": awsServer}}, "aws",
			func(s *access.Service) error { return s.Move(access.MoveOptions{To: "homeserver"}) }, "no server stands there"},
		{"a rollback away from it", "vps", access.State{Servers: map[string]access.Server{"aws": awsServer}, Previous: "homeserver"}, "aws",
			func(s *access.Service) error { return s.Rollback("", false) }, "no server stands there"},
		{"a rollback to it", "homeserver", access.State{Servers: map[string]access.Server{"aws": awsServer}, Previous: "vps", PreviousProvider: "aws"}, "aws",
			func(s *access.Service) error { return s.Rollback("", false) }, "hsctl infra destroy aws"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, w, store := setup(t)
			prov := ""
			if tc.on == "vps" {
				prov = "aws"
			}
			put(t, s, w, store, tc.on, prov, tc.st)
			w.joined["home"], w.running["home/controlplane"] = true, tc.on == "homeserver"
			delete(w.applied, infra.Root(tc.gone))
			before := snapshot(s, w)
			if err := tc.call(s); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("= %v, want a refusal with %q", err, tc.want)
			}
			after := snapshot(s, w)
			if log := w.logSince(before.steps); after.settings != before.settings || after.state != before.state || after.backups != before.backups ||
				len(log) > 0 || w.Applied(infra.Root(tc.gone)) || w.running["home/controlplane"] != (tc.on == "homeserver") {
				t.Errorf("the refusal did something: %v", log)
			}
		})
	}
}

// TestDestroyedControlPlaneServer: once the VPS the control plane runs on is torn down, what
// belonged to that control plane is forgotten with it, so that a new setup gives the new one its
// owner instead of knocking at it with a token it never issued.
func TestDestroyedControlPlaneServer(t *testing.T) {
	s, w, _ := setup(t)
	w.dnsIP = vpsIP
	if err := s.Setup(selfHosted("vps")); err != nil {
		t.Fatal(err)
	}
	if infraEnv(t, s.Repo)["NB_PAT"] != hsctlPAT {
		t.Fatal("no token of hsctl's own after the setup")
	}
	// hsctl infra destroy aws: the server goes, and the control plane and its owner with it.
	delete(w.applied, "aws")
	w.owner, w.running["vps/controlplane"], w.joined["vps"], w.dataAt["vps"] = false, false, false, ""
	itest.WriteFile(t, s.Repo.Root, "infra/state/netbird/terraform.tfstate", `{"resources":[{"type":"netbird_group"}]}`)
	if err := s.ForgetDestroyed("aws"); err != nil {
		t.Fatal(err)
	}
	if kv := infraEnv(t, s.Repo); kv["NB_PAT"] != "" || fileExists(s.Repo.Path("infra", "state", "netbird", "terraform.tfstate")) || w.joined["home"] {
		t.Errorf("after the control plane's server was destroyed: token %q, this server on its VPN: %v", kv["NB_PAT"], w.joined["home"])
	}
	if err := s.Start(); err == nil || !strings.Contains(err.Error(), "hsctl controlplane setup") {
		t.Errorf("Start with no server = %v", err)
	}
	start := len(w.log)
	if err := s.Setup(access.SetupOptions{}); err != nil {
		t.Fatalf("the setup after the destroy = %v\n%s", err, strings.Join(w.logSince(start), "\n"))
	}
	if log := w.logSince(start); !slices.Contains(log, "api POST /api/setup") || !slices.Contains(log, "apply aws") {
		t.Errorf("the new control plane was never given its owner:\n%s", strings.Join(log, "\n"))
	}
	if infraEnv(t, s.Repo)["NB_PAT"] != hsctlPAT || !w.joined["home"] || !w.running["vps/controlplane"] {
		t.Error("the new control plane isn't set up")
	}
}

// TestRemoveOldTakesTheRecord: once the control plane is NetBird Cloud's, nothing of yours answers
// the old one's public name. Its record goes with the old place — before the address it names is
// given back with the server — and is named among what is deleted.
func TestRemoveOldTakesTheRecord(t *testing.T) {
	s, w, _ := setup(t)
	w.dnsIP = vpsIP
	if err := s.Setup(selfHosted("vps")); err != nil {
		t.Fatal(err)
	}
	if err := s.SetToken(access.NetBird, nbToken); err != nil {
		t.Fatal(err)
	}
	if err := s.Setup(access.SetupOptions{On: "cloud", Rebuild: true}); err != nil {
		t.Fatal(err)
	}
	if !w.Applied(infra.DNS) {
		t.Fatal("the record is gone before the old place is")
	}
	// A preview stores nothing, also when only Caddy has the Cloudflare token.
	if _, err := envfile.RemoveKeys(s.Repo.Path("infra", ".env"), "CLOUDFLARE_API_TOKEN"); err != nil {
		t.Fatal(err)
	}
	lines, err := s.PreviewRemoveOld()
	if err != nil || !strings.Contains(strings.Join(lines, "\n"), "public DNS record") || infraEnv(t, s.Repo)["CLOUDFLARE_API_TOKEN"] != "" {
		t.Fatalf("PreviewRemoveOld = %v, %v (token stored: %v)", lines, err, infraEnv(t, s.Repo)["CLOUDFLARE_API_TOKEN"] != "")
	}
	var ask *infra.ConfirmError
	if err := s.RemoveOld(""); !errors.As(err, &ask) || len(ask.Losses) < 2 || w.Applied(infra.DNS) == false {
		t.Fatalf("RemoveOld without its word = %v", err)
	}
	start := len(w.log)
	if err := s.RemoveOld(s.OldName()); err != nil {
		t.Fatal(err)
	}
	log := w.logSince(start)
	dns, vps := slices.Index(log, "apply dns"), slices.Index(log, "apply aws")
	if w.Applied(infra.DNS) || w.Applied("aws") || dns < 0 || vps < dns {
		t.Errorf("the record must go, and before the server (apply dns at %d, apply aws at %d):\n%s", dns, vps, strings.Join(log, "\n"))
	}
}

// TestRemoveOldKeepsTheRecordInUse: after a move the record names the control plane where it runs now.
func TestRemoveOldKeepsTheRecordInUse(t *testing.T) {
	s, w, store := setup(t)
	put(t, s, w, store, "homeserver", "", access.State{Servers: map[string]access.Server{"aws": awsServer}, Previous: "vps", PreviousProvider: "aws"})
	w.applied[infra.DNS] = map[string]any{"name": "netbird.example.com"}
	if err := s.RemoveOld(s.OldName()); err != nil {
		t.Fatal(err)
	}
	if !w.Applied(infra.DNS) || w.Applied("aws") {
		t.Error("the record of the control plane in use was deleted, or the old server wasn't")
	}
}

// TestRenewToken: hsctl's own token is renewed in the month before it runs out, by the nightly
// run too, and left alone before that. Never at the price of the names that lead here.
func TestRenewToken(t *testing.T) {
	s, w, _ := setup(t)
	w.dnsIP = homeIP
	if err := s.Setup(selfHosted("homeserver")); err != nil {
		t.Fatal(err)
	}
	start := len(w.log)
	if err := s.RenewToken(); err != nil || len(w.logSince(start)) > 0 {
		t.Fatalf("RenewToken with most of a year left = %v, did: %v", err, w.logSince(start))
	}
	// What hsctl noted when the token was made says when: Terraform isn't started to ask.
	note := "infra/state/netbird/hsctl-token.json"
	if !strings.Contains(itest.ReadFile(s.Repo.Path(note)), `"expires"`) {
		t.Fatalf("no note of when the token runs out: %q", itest.ReadFile(s.Repo.Path(note)))
	}
	w.tokenLeft = 20 * 24 * time.Hour
	itest.WriteFile(t, s.Repo.Root, note, `{"expires":"`+time.Now().Add(w.tokenLeft).Format(time.RFC3339)+`"}`)
	w.joined["home"] = false
	if err := s.RenewToken(); err == nil || !strings.Contains(err.Error(), "no address on the VPN") {
		t.Errorf("RenewToken with this server off the VPN = %v", err)
	}
	if w.index("apply netbird") >= start {
		t.Fatal("NetBird's configuration was applied without this server's address")
	}
	w.joined["home"] = true
	if err := s.RenewToken(); err != nil {
		t.Fatal(err)
	}
	if log := w.logSince(start); !slices.Contains(log, "replace netbird netbird_token.hsctl") || !slices.Contains(log, "apply netbird") {
		t.Errorf("the token wasn't renewed:\n%s", strings.Join(log, "\n"))
	}
	start = len(w.log)
	if err := s.RenewToken(); err != nil || len(w.logSince(start)) > 0 {
		t.Errorf("RenewToken right after a renewal = %v, did: %v", err, w.logSince(start))
	}
}

// TestRenewalBrokenOff: a renewal deletes the stored token inside the apply. One that breaks off
// before the new token is stored is finished by the next apply, which takes the token from
// Terraform's state before it logs in anywhere.
func TestRenewalBrokenOff(t *testing.T) {
	s, w, _ := setup(t)
	w.dnsIP = homeIP
	if err := s.Setup(selfHosted("homeserver")); err != nil {
		t.Fatal(err)
	}
	note := "infra/state/netbird/hsctl-token.json"
	itest.WriteFile(t, s.Repo.Root, note, `{"expires":"2020-01-01T00:00:00Z","renewing":true}`)
	if err := envfile.Upsert(s.Repo.Path("infra", ".env"), "NB_PAT", "nbp_deletedTokenDeletedToken00000"); err != nil {
		t.Fatal(err)
	}
	var seen []string
	w.onAPI = func(token string) { seen = append(seen, token) }
	if err := s.Setup(access.SetupOptions{}); err != nil {
		t.Fatal(err)
	}
	if infraEnv(t, s.Repo)["NB_PAT"] != hsctlPAT || strings.Contains(itest.ReadFile(s.Repo.Path(note)), "renewing") {
		t.Errorf("after the next apply: token %q, note %s", infraEnv(t, s.Repo)["NB_PAT"], itest.ReadFile(s.Repo.Path(note)))
	}
	if slices.ContainsFunc(seen, func(tok string) bool { return strings.Contains(tok, "deletedToken") }) {
		t.Error("the API was asked with the token the renewal had deleted")
	}
}

// TestStateFollowsTheDatabase: Terraform's state of NetBird's configuration describes one
// database. A move takes that database along; a rollback starts the older one again, and gets
// the state that was kept for it — not the one that has since followed the newer database.
func TestStateFollowsTheDatabase(t *testing.T) {
	s, w, _ := setup(t)
	w.dnsIP = vpsIP
	if err := s.Setup(selfHosted("vps")); err != nil {
		t.Fatal(err)
	}
	w.dataAt["vps"] = data
	state := s.Repo.Path("infra", "state", "netbird", "terraform.tfstate")
	itest.WriteFile(t, s.Repo.Root, "infra/state/netbird/terraform.tfstate", "as on the VPS")
	w.dnsIP = homeIP
	if err := s.Move(access.MoveOptions{To: "homeserver"}); err != nil {
		t.Fatal(err)
	}
	if itest.ReadFile(state) != "as on the VPS" || itest.ReadFile(state+".at-vps-aws") != "as on the VPS" {
		t.Fatalf("after the move: state %q, kept for the VPS %q", itest.ReadFile(state), itest.ReadFile(state+".at-vps-aws"))
	}
	// Life goes on at home: the state follows the database there.
	itest.WriteFile(t, s.Repo.Root, "infra/state/netbird/terraform.tfstate", "as at home, later")
	w.dnsIP = vpsIP
	start := len(w.log)
	if err := s.Rollback("", false); err != nil {
		t.Fatalf("%v\n%s", err, strings.Join(w.logSince(start), "\n"))
	}
	if itest.ReadFile(state) != "as on the VPS" || itest.ReadFile(state+".at-homeserver") != "as at home, later" || fileExists(state+".at-vps-aws") {
		t.Errorf("after the rollback: state %q, kept for this server %q, still kept for the VPS: %v",
			itest.ReadFile(state), itest.ReadFile(state+".at-homeserver"), fileExists(state+".at-vps-aws"))
	}
	if err := s.RemoveOld("homeserver"); err != nil {
		t.Fatal(err)
	}
	if fileExists(state + ".at-homeserver") {
		t.Error("the state of a database that was deleted is still kept")
	}
}

// TestBrokenCopyLeavesTheOldCopy: a move back to the old place replaces the copy kept there with
// today's data. When that copy breaks off half-way, the old copy must still be whole: it is what
// `hsctl controlplane rollback` would start.
func TestBrokenCopyLeavesTheOldCopy(t *testing.T) {
	const today = "today's data: a tablet joined"
	s, w, store := setup(t)
	w.dnsIP = homeIP
	if err := s.Setup(selfHosted("homeserver")); err != nil {
		t.Fatal(err)
	}
	w.dataAt["home"] = data
	w.dnsIP = vpsIP
	if err := s.Move(access.MoveOptions{To: "vps", Region: "eu-central-1"}); err != nil {
		t.Fatal(err)
	}
	w.dataAt["vps"] = today
	w.cutCopy = true
	w.dnsIP = homeIP
	start := len(w.log)
	err := s.Move(access.MoveOptions{To: "homeserver"})
	if err == nil || !strings.Contains(err.Error(), "hsctl controlplane up") {
		t.Fatalf("Move whose copy breaks off = %v, want how to start the control plane where it is", err)
	}
	log := w.logSince(start)
	if w.dataAt["home"] != data || len(w.staged) != 0 {
		t.Errorf("the copy kept on this server = %q (unpacked beside it: %v), want it as it was and nothing left over\n%s",
			w.dataAt["home"], w.staged, strings.Join(log, "\n"))
	}
	if slices.ContainsFunc(log, func(l string) bool {
		return strings.HasPrefix(l, "home/controlplane:") && strings.Contains(l, ": commit;")
	}) {
		t.Errorf("half a copy took the old copy's place:\n%s", strings.Join(log, "\n"))
	}
	if st := s.LoadState(); st.Previous != "homeserver" || store.Load().ControlPlane != "vps" || w.dataAt["vps"] != today {
		t.Errorf("after the failed move: previous %q, control plane %q, data on the VPS %q", st.Previous, store.Load().ControlPlane, w.dataAt["vps"])
	}
	// The whole copy takes its place.
	w.cutCopy = false
	w.running["vps/controlplane"] = true // hsctl controlplane up
	if err := s.Move(access.MoveOptions{To: "homeserver"}); err != nil {
		t.Fatal(err)
	}
	if w.dataAt["home"] != today {
		t.Errorf("after the move the data here = %q", w.dataAt["home"])
	}
}

// TestMoveKilledWhileRecorded: where the control plane runs is written in two files. A move or a
// rollback killed between them, or before the first, is recorded to the end by the next command:
// the settings name the new place, the place left is the kept copy, and it can be gone back to
// or deleted.
func TestMoveKilledWhileRecorded(t *testing.T) {
	for _, point := range []string{"recorded", "settings"} {
		t.Run("killed after "+point, func(t *testing.T) {
			s, w, store := setup(t)
			w.dnsIP = homeIP
			if err := s.Setup(selfHosted("homeserver")); err != nil {
				t.Fatal(err)
			}
			w.dataAt["home"] = data
			w.dnsIP = vpsIP
			s.CutOffAt(point)
			if err := s.Move(access.MoveOptions{To: "vps", Region: "eu-central-1"}); err == nil {
				t.Fatal("the move wasn't cut off")
			}
			s.NoCutOff()
			if !w.running["vps/controlplane"] || w.running["home/controlplane"] {
				t.Fatalf("running = %v, want the control plane on the VPS only", w.running)
			}
			if st := s.LoadState(); st.Switching == nil || st.Previous != "" {
				t.Fatalf("state after the kill = %+v, want the switch written down and nothing else", st)
			}

			var said strings.Builder
			s.Err = &said
			if err := s.FinishSwitch(); err != nil {
				t.Fatal(err)
			}
			if c := store.Load(); c.ControlPlane != "vps" || c.VPSProvider != "aws" || c.VPSRegion != "eu-central-1" {
				t.Errorf("settings = %s at %s (%s), want the VPS the control plane runs on", c.ControlPlane, c.VPSProvider, c.VPSRegion)
			}
			st := s.LoadState()
			if st.Switching != nil || st.Previous != "homeserver" || st.MovedAt == "" || s.OldName() != "homeserver" {
				t.Errorf("state = %+v, want this server as the kept old place", st)
			}
			if !strings.Contains(said.String(), "cut off while it was being recorded") || !strings.Contains(said.String(), "hsctl controlplane setup") {
				t.Errorf("said %q", said.String())
			}
			// Nothing more to finish, and nothing said, the next time.
			said.Reset()
			if err := s.FinishSwitch(); err != nil || said.Len() != 0 {
				t.Errorf("a second FinishSwitch = %v, said %q", err, said.String())
			}

			// The setup finishes the move, and the way back is open.
			if err := s.Setup(access.SetupOptions{}); err != nil {
				t.Fatalf("the setup that finishes the move = %v\n%s", err, strings.Join(w.log, "\n"))
			}
			if w.applied[infra.DNS]["ipv4"] != vpsIP || !w.joined["vps"] {
				t.Errorf("the record = %v, on the VPN = %v", w.applied[infra.DNS], w.joined)
			}
			w.dnsIP = homeIP
			if err := s.Rollback("", false); err != nil {
				t.Fatalf("Rollback = %v", err)
			}
			if c := store.Load(); c.ControlPlane != "homeserver" || !w.running["home/controlplane"] || w.running["vps/controlplane"] {
				t.Errorf("after the rollback: settings %s, running %v", c.ControlPlane, w.running)
			}
			if w.dataAt["home"] != data {
				t.Errorf("data at home = %q, want it as it was left", w.dataAt["home"])
			}
		})
	}
}
