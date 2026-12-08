//go:build integration

package access_test

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Rishikesh01/homeserver/hsctl/internal/access"
	"github.com/Rishikesh01/homeserver/hsctl/internal/config"
	"github.com/Rishikesh01/homeserver/hsctl/internal/envfile"
	"github.com/Rishikesh01/homeserver/hsctl/internal/infra"
	"github.com/Rishikesh01/homeserver/hsctl/internal/itest"
)

// TestStatus: `hsctl controlplane status` says where the control plane is, what this server's
// place on the VPN is, which tokens are stored, and how to go back to or delete a kept old copy.
func TestStatus(t *testing.T) {
	for _, c := range []struct {
		name     string
		on, prov string
		st       access.State
		want     []string
		not      []string
	}{
		{name: "not set up", want: []string{"Remote access isn't set up: the apps are on the home network only.", "hsctl controlplane setup --on homeserver|vps|cloud"},
			not: []string{"devices connect to", "tokens stored"}},
		{name: "on this server", on: "homeserver",
			want: []string{"The NetBird control plane runs on this server.", "devices connect to:   https://netbird.example.com", "its server here:      running",
				"this server's client: running", "this server's VPN address: none", "tokens stored:        cloudflare, netbird, aws", "hsctl vpn status"},
			not: []string{"the VPS:", "rollback", "remove-old"}},
		{name: "on a VPS", on: "vps", prov: "aws", st: access.State{Servers: map[string]access.Server{"aws": awsServer}},
			want: []string{"runs on a VPS.", "the VPS:              " + vpsIP + " (AWS Lightsail, eu-central-1, plan the provider's default)"},
			not:  []string{"its server here", "rollback"}},
		{name: "on a VPS that isn't made yet", on: "vps", prov: "aws", want: []string{"the VPS:              none (AWS Lightsail, "}},
		{name: "at NetBird Cloud", on: "cloud", want: []string{"runs at NetBird Cloud.", "devices connect to:   https://api.netbird.io"},
			not: []string{"the VPS:", "its server here"}},
		{name: "after a move, the old copy on this server", on: "vps", prov: "aws",
			st: access.State{Servers: map[string]access.Server{"aws": awsServer}, Previous: "homeserver", MovedAt: "2026-12-01T10:00:00Z"},
			want: []string{"The control plane was on this server until 2026-12-01T10:00:00Z. That copy is stopped and kept:", "go back to it:  hsctl controlplane rollback",
				"delete it:      hsctl controlplane remove-old --confirm homeserver"}},
		{name: "after a move, the old VPS", on: "homeserver",
			st:   access.State{Servers: map[string]access.Server{"aws": awsServer}, Previous: "vps", PreviousProvider: "aws", MovedAt: "2026-12-01T10:00:00Z"},
			want: []string{"The control plane was on a VPS until", "hsctl controlplane remove-old --confirm " + access.VPSName}},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, w, store := setup(t)
			if c.on != "" {
				put(t, s, w, store, c.on, c.prov, c.st)
			}
			var out bytes.Buffer
			s.Out = &out
			if err := s.Status(); err != nil {
				t.Fatal(err)
			}
			for _, want := range c.want {
				if !strings.Contains(out.String(), want) {
					t.Errorf("the status lacks %q:\n%s", want, out.String())
				}
			}
			for _, not := range c.not {
				if strings.Contains(out.String(), not) {
					t.Errorf("the status says %q:\n%s", not, out.String())
				}
			}
			if strings.Contains(out.String(), cfToken) || strings.Contains(out.String(), nbToken) {
				t.Errorf("the status prints a token:\n%s", out.String())
			}
			// Reading the status changes nothing and reaches nothing outside this box.
			if len(w.log) != 0 {
				t.Errorf("the status did something: %v", w.log)
			}
			if got := s.Where(); got != c.on {
				t.Errorf("Where = %q, want %q", got, c.on)
			}
		})
	}
}

// TestStartStop: the control plane is started and stopped where the settings say it runs, and
// there's nothing to start when it's NetBird's own or not set up.
func TestStartStop(t *testing.T) {
	for _, c := range []struct {
		name     string
		on, prov string
		st       access.State
		wantErr  string
		wantAt   string // the machine the bundle's commands go to
	}{
		{name: "not set up", wantErr: "there's no control plane of your own to start or stop"},
		{name: "NetBird Cloud", on: "cloud", wantErr: "there's no control plane of your own to start or stop"},
		{name: "on this server", on: "homeserver", wantAt: "home"},
		{name: "on a VPS", on: "vps", prov: "aws", st: access.State{Servers: map[string]access.Server{"aws": awsServer}}, wantAt: "vps"},
		// Starting or stopping never makes a (billable) server that isn't there.
		{name: "on a VPS that doesn't stand", on: "vps", prov: "digitalocean", wantErr: "no server stands there"},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, w, store := setup(t)
			if c.on != "" {
				put(t, s, w, store, c.on, c.prov, c.st)
			}
			for _, op := range []struct {
				run     func() error
				command string
				running bool
			}{{s.Start, "compose up -d", true}, {s.Stop, "compose stop", false}, {s.Start, "compose up -d", true}} {
				start := len(w.log)
				err := op.run()
				if c.wantErr != "" {
					if err == nil || !strings.Contains(err.Error(), c.wantErr) || len(w.log) != 0 {
						t.Fatalf("= %v (did %v), want a refusal with %q", err, w.log, c.wantErr)
					}
					continue
				}
				if err != nil {
					t.Fatal(err)
				}
				ran := w.logSince(start)
				if !slices.ContainsFunc(ran, func(l string) bool { return strings.HasPrefix(l, c.wantAt+"/controlplane: "+op.command) }) ||
					w.running[c.wantAt+"/controlplane"] != op.running {
					t.Errorf("%q didn't run on %s (running there: %v):\n%s", op.command, c.wantAt, w.running[c.wantAt+"/controlplane"], strings.Join(ran, "\n"))
				}
				// Only the bundle is touched: this server's own client, the record and NetBird's
				// configuration stay as they are.
				for _, l := range ran {
					if strings.Contains(l, "netbird-client") || l == "apply dns" || l == "apply netbird" || strings.Contains(l, "down") {
						t.Errorf("starting or stopping the control plane also did: %s", l)
					}
				}
			}
			if c.on == "vps" && c.wantErr == "" && w.index("ssh admin@"+vpsIP) < 0 {
				t.Errorf("the VPS wasn't reached over SSH as its record says:\n%s", strings.Join(w.log, "\n"))
			}
		})
	}
}

// TestPreview: `hsctl infra plan` says, root by root, what the settings would change outside this
// box, or why a root can't be planned yet. It applies nothing.
func TestPreview(t *testing.T) {
	for _, c := range []struct {
		name     string
		on, prov string
		st       access.State
		prep     func(*access.Service, *world)
		wantErr  string
		want     map[infra.Root]string // a part of what each root says; exactly these roots
	}{
		{name: "not set up", wantErr: "remote access isn't set up yet: choose where the control plane runs first"},
		{name: "NetBird Cloud keeps nothing outside but NetBird's own configuration", on: "cloud", want: map[infra.Root]string{}},
		{name: "on this server: the record", on: "homeserver", want: map[infra.Root]string{infra.DNS: "infra/dns"}},
		{name: "on this server, the record as it should be", on: "homeserver",
			prep: func(_ *access.Service, w *world) {
				w.applied[infra.DNS] = map[string]any{"zone": "example.com", "name": "netbird.example.com", "ipv4": homeIP, "ttl": 60}
			}, want: map[infra.Root]string{infra.DNS: "nothing to change"}},
		{name: "on this server, no Cloudflare token", on: "homeserver",
			prep: func(s *access.Service, _ *world) {
				for _, f := range []string{"infra/.env", "caddy/.env"} {
					if _, err := envfile.RemoveKeys(s.Repo.Path(f), "CLOUDFLARE_API_TOKEN", "CF_API_TOKEN"); err != nil {
						t.Fatal(err)
					}
				}
			}, want: map[infra.Root]string{infra.DNS: "the Cloudflare API token (cloudflare)"}},
		{name: "on this server, the Cloudflare token only in Caddy's settings", on: "homeserver",
			prep: func(s *access.Service, _ *world) {
				if _, err := envfile.RemoveKeys(s.Repo.Path("infra", ".env"), "CLOUDFLARE_API_TOKEN"); err != nil {
					t.Fatal(err)
				}
			}, want: map[infra.Root]string{infra.DNS: "stored for Caddy only so far"}},
		{name: "on a VPS that stands", on: "vps", prov: "aws", st: access.State{Servers: map[string]access.Server{"aws": awsServer}},
			want: map[infra.Root]string{"aws": "providers/aws", infra.DNS: "infra/dns"}},
		{name: "on a VPS that isn't made yet", on: "vps", prov: "aws",
			prep: func(_ *access.Service, w *world) { delete(w.applied, "aws") },
			want: map[infra.Root]string{"aws": "providers/aws", infra.DNS: "Create the public DNS record netbird.example.com → the VPS's address, once the VPS exists"}},
		{name: "on a VPS whose provider has no keys", on: "vps", prov: "digitalocean",
			want: map[infra.Root]string{"digitalocean": "the keys for DigitalOcean", infra.DNS: "once the VPS exists"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, w, store := setup(t)
			if c.on != "" {
				put(t, s, w, store, c.on, c.prov, c.st)
				if c.prov != "" && c.st.Servers == nil { // put leaves the region to the server's record
					cfg := store.Load()
					cfg.VPSRegion = map[string]string{"aws": "eu-central-1", "digitalocean": "fra1"}[c.prov]
					if err := store.Save(cfg); err != nil {
						t.Fatal(err)
					}
				}
			}
			if c.prep != nil {
				c.prep(s, w)
			}
			before, envBefore := snapshot(s, w), itest.ReadFile(s.Repo.Path("infra", ".env"))
			got, err := s.Preview()
			if env := itest.ReadFile(s.Repo.Path("infra", ".env")); env != envBefore {
				t.Errorf("a preview wrote to infra/.env:\n%s", env)
			}
			if c.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), c.wantErr) {
					t.Fatalf("Preview = %v, want an error with %q", err, c.wantErr)
				}
				return
			}
			if err != nil || len(got) != len(c.want) {
				t.Fatalf("Preview = %v, %v; want the roots %v", got, err, c.want)
			}
			for root, want := range c.want {
				// The fake plans a change as "<root>.thing": the sentence names it by its address.
				lines := strings.Join(got[root], "\n")
				if want == root.Path() {
					want = "Change " + string(root) + ".thing"
				} else if strings.HasPrefix(want, "providers/") {
					want = "Change " + string(root) + ".thing"
				}
				if !strings.Contains(lines, want) {
					t.Errorf("%s: %q, want it to say %q", root.Path(), lines, want)
				}
			}
			after := snapshot(s, w)
			after.steps = before.steps
			if after != before || slices.ContainsFunc(w.logSince(before.steps), func(l string) bool { return !strings.HasPrefix(l, "plan ") }) {
				t.Errorf("a preview did more than plan: %v", w.logSince(before.steps))
			}
		})
	}
}

// TestRebuild: switching between NetBird Cloud and a control plane of one's own carries nothing
// over. What belonged to the one being left is dropped first: Terraform's record of its groups and
// keys (kept aside, not deleted), this server's identity on it, and the token for it.
func TestRebuild(t *testing.T) {
	s, w, store := setup(t)
	if err := s.Setup(access.SetupOptions{On: "cloud", AppDomain: "home.example.com"}); err != nil {
		t.Fatal(err)
	}
	state := itest.WriteFile(t, s.Repo.Root, "infra/state/netbird/terraform.tfstate", `{"resources":[{"type":"netbird_group"}]}`)
	if err := envfile.Upsert(s.Repo.Path("netbird-client", ".env"), "NETBIRD_CLIENT_IMAGE", "netbirdio/netbird:9.9.9"); err != nil {
		t.Fatal(err)
	}
	o := selfHosted("homeserver")
	if err := s.Setup(o); err == nil || !strings.Contains(err.Error(), "--rebuild") || store.Load().ControlPlane != "cloud" {
		t.Fatalf("Setup on this server without --rebuild = %v (settings: %s)", err, store.Load().ControlPlane)
	}
	if !fileExists(state) || !w.joined["home"] {
		t.Fatal("the refused switch already dropped something")
	}

	// A rebuild that is refused for something it lacks has dropped nothing either.
	onVPS := selfHosted("vps")
	onVPS.Provider, onVPS.Rebuild = "digitalocean", true
	if err := s.Setup(onVPS); err == nil || store.Load().ControlPlane != "cloud" {
		t.Fatalf("a rebuild onto a VPS without the provider's keys = %v (settings: %s)", err, store.Load().ControlPlane)
	}
	if !fileExists(state) || !w.joined["home"] {
		t.Fatal("the refused rebuild already took this server off the VPN")
	}

	start := len(w.log)
	w.dnsIP = homeIP
	o.Rebuild = true
	if err := s.Setup(o); err != nil {
		t.Fatalf("%v\n%s", err, strings.Join(w.logSince(start), "\n"))
	}
	if c := store.Load(); c.ControlPlane != "homeserver" || c.NetBirdDomain != "netbird.example.com" {
		t.Errorf("settings = %s, %s", c.ControlPlane, c.NetBirdDomain)
	}
	// Terraform starts from nothing on the new control plane; the old record is kept beside it.
	kept, _ := filepath.Glob(state + ".before-*")
	if fileExists(state) || len(kept) != 1 || !strings.Contains(itest.ReadFile(kept[0]), "netbird_group") {
		t.Errorf("Terraform's record of NetBird Cloud: still in place %v, kept aside %v", fileExists(state), kept)
	}
	// This server left the old VPN before it joined the new one, with a new identity.
	ran := w.logSince(start)
	down, owner, up := slices.Index(ran, "home/netbird-client: compose down -v"), slices.Index(ran, "api POST /api/setup"),
		slices.IndexFunc(ran, func(l string) bool { return strings.HasPrefix(l, "home/netbird-client: compose up") })
	if !(down >= 0 && down < owner && owner < up) {
		t.Errorf("leaving the old VPN at %d, the new owner at %d, joining at %d:\n%s", down, owner, up, strings.Join(ran, "\n"))
	}
	client, _ := envfile.Read(s.Repo.Path("netbird-client", ".env"))
	if client["NB_MANAGEMENT_URL"] != "https://netbird.example.com" || client["NETBIRD_CLIENT_IMAGE"] != "" {
		t.Errorf("netbird-client/.env = %v, want it made anew for the new control plane", client)
	}
	// NetBird Cloud's token means nothing to the new control plane: hsctl's own replaces it.
	if kv := infraEnv(t, s.Repo); kv["NB_PAT"] != hsctlPAT || strings.Contains(kv["NB_MANAGEMENT_URL"], "api.netbird.io") {
		t.Errorf("infra/.env = %v", kv)
	}
	if nb := w.applied[infra.NetBird]; nb["owner_user_id"] != "owner-1" || !strings.Contains(strings.Join(config.Settings{ControlPlane: "homeserver"}.VPNHosts(), " "), "netbird-admin") {
		t.Errorf("infra/netbird = %v", nb)
	}

	t.Run("back to NetBird Cloud", func(t *testing.T) {
		// The token that is stored is hsctl's own for the control plane here: NetBird Cloud is
		// asked before anything is left, and doesn't know it.
		before := snapshot(s, w)
		err := s.Setup(access.SetupOptions{On: "cloud", Rebuild: true})
		if err == nil || !strings.Contains(err.Error(), "isn't NetBird Cloud's") || !strings.Contains(err.Error(), "hsctl infra token netbird") {
			t.Fatalf("a rebuild at NetBird Cloud with the old control plane's token = %v", err)
		}
		if after := snapshot(s, w); after.settings != before.settings || after.state != before.state ||
			!w.running["home/controlplane"] || !w.joined["home"] {
			t.Fatalf("the refused rebuild already left the control plane: %v", w.logSince(before.steps))
		}
		if err := s.SetToken(access.NetBird, nbToken); err != nil {
			t.Fatal(err)
		}
		if err := s.Setup(access.SetupOptions{On: "cloud", Rebuild: true}); err != nil {
			t.Errorf("Setup at NetBird Cloud with its token stored = %v", err)
		}
		// The control plane that was replaced is stopped, and is the old one remove-old deletes.
		if w.running["home/controlplane"] {
			t.Error("the control plane on this server runs on beside NetBird Cloud")
		}
		if st := s.LoadState(); st.Previous != "homeserver" {
			t.Errorf("recorded as the old control plane: %q, want homeserver", st.Previous)
		}
		// The hint is one that works: the kept copy has an owner hsctl has no token for.
		err = s.Rollback("", false)
		if err == nil || !strings.Contains(err.Error(), "a rebuild isn't undone by a move") || !strings.Contains(err.Error(), "hsctl controlplane remove-old") {
			t.Errorf("Rollback from NetBird Cloud = %v", err)
		}
		// Nor is the old copy returned to, or forgotten, by another rebuild: it's deleted first.
		before = snapshot(s, w)
		back := selfHosted("homeserver")
		back.Rebuild = true
		err = s.Setup(back)
		if err == nil || !strings.Contains(err.Error(), "old copy is still kept (on this server)") ||
			!strings.Contains(err.Error(), "hsctl controlplane remove-old --confirm homeserver") {
			t.Errorf("a rebuild with the old copy still kept = %v", err)
		}
		if after := snapshot(s, w); after.settings != before.settings || after.state != before.state || !w.joined["home"] {
			t.Errorf("the refused rebuild did something: %v", w.logSince(before.steps))
		}
		if err := s.RemoveOld("homeserver"); err != nil {
			t.Fatal(err)
		}
		w.owner = false // its data went with it, and the owner in it
		if err := s.Setup(back); err != nil {
			t.Errorf("a rebuild once the old copy is deleted = %v", err)
		}
	})
}

func fileExists(p string) bool { _, err := os.Stat(p); return err == nil }
