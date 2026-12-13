//go:build integration

package access_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Rishikesh01/homeserver/hsctl/internal/access"
	"github.com/Rishikesh01/homeserver/hsctl/internal/config"
	"github.com/Rishikesh01/homeserver/hsctl/internal/controlplane"
	"github.com/Rishikesh01/homeserver/hsctl/internal/envfile"
	"github.com/Rishikesh01/homeserver/hsctl/internal/infra"
	"github.com/Rishikesh01/homeserver/hsctl/internal/interrupt"
	"github.com/Rishikesh01/homeserver/hsctl/internal/itest"
	"github.com/Rishikesh01/homeserver/hsctl/internal/paths"
	"github.com/Rishikesh01/homeserver/hsctl/internal/remote"
)

// TestUnfinishedSetupOnThisServerCanGoToAVPS: a first setup on this server that the line can't
// carry (CGNAT) isn't a control plane to move. A setup with another place clears away what it
// left and starts there, with an owner of its own.
func TestUnfinishedSetupOnThisServerCanGoToAVPS(t *testing.T) {
	s, w, store := setup(t)
	w.wipeOwner = true
	w.dnsIP, w.certErr = homeIP, errors.New("connection timed out")
	err := s.Setup(selfHosted("homeserver"))
	if err == nil || !strings.Contains(err.Error(), "The setup didn't finish") || !strings.Contains(err.Error(), "another --on") {
		t.Fatalf("Setup on a line that can't be reached = %v, want it to say the setup didn't finish and how to go on", err)
	}
	if !s.LoadState().Unfinished || store.Load().ControlPlane != "homeserver" {
		t.Fatalf("after the failed setup: unfinished %v, control plane %q", s.LoadState().Unfinished, store.Load().ControlPlane)
	}
	// There is nothing to move: the move says what to do instead, and starts nothing.
	before := snapshot(s, w)
	if err := s.Move(access.MoveOptions{To: "vps", Region: "eu-central-1"}); err == nil || !strings.Contains(err.Error(), "hsctl controlplane setup --on") {
		t.Fatalf("Move of a control plane that was never set up = %v", err)
	}
	if got := snapshot(s, w); got != before {
		t.Errorf("the refused move did something: %+v, was %+v", got, before)
	}

	// What the unfinished setup left here is only deleted once the operator said so: that nothing
	// has joined it is hsctl's record, not something it can check. Until then nothing is changed.
	w.dataAt["home"] = "the database of the setup that never finished"
	w.dnsIP, w.certErr = vpsIP, nil
	before = snapshot(s, w)
	var ce *infra.ConfirmError
	if err := s.Setup(selfHosted("vps")); !errors.As(err, &ce) || ce.Want != access.AfreshWord ||
		!strings.Contains(err.Error(), "every device, user and key") || !strings.Contains(err.Error(), "hsctl infra token netbird") {
		t.Fatalf("Setup on a VPS over an unfinished one here, unconfirmed = %v, want the deletion asked for and the way to a token said", err)
	}
	if got := snapshot(s, w); got.settings != before.settings || got.state != before.state || w.dataAt["home"] == "" || w.Applied("aws") {
		t.Errorf("the unconfirmed setup did something: %+v, was %+v (data here %q)", got, before, w.dataAt["home"])
	}
	start := len(w.log)
	o := selfHosted("vps")
	o.Confirm = access.AfreshWord
	if err := s.Setup(o); err != nil {
		t.Fatalf("Setup on a VPS after the unfinished one here = %v\n%s", err, strings.Join(w.logSince(start), "\n"))
	}
	log := w.logSince(start)
	down := slices.IndexFunc(log, func(l string) bool { return strings.HasPrefix(l, "home/controlplane: compose down -v") })
	made := slices.Index(log, "api POST /api/setup")
	if down < 0 || made < down {
		t.Errorf("the unfinished control plane here must go before the new one gets its owner (down at %d, owner at %d):\n%s", down, made, strings.Join(log, "\n"))
	}
	if st := s.LoadState(); st.Unfinished || st.Previous != "" || store.Load().ControlPlane != "vps" {
		t.Errorf("after the setup: state %+v, control plane %q", st, store.Load().ControlPlane)
	}
	if infraEnv(t, s.Repo)["NB_PAT"] != hsctlPAT || !w.joined["home"] || !w.running["vps/controlplane"] || w.running["home/controlplane"] {
		t.Error("the control plane on the VPS isn't set up, or the one here still runs")
	}
	if w.applied[infra.DNS]["ipv4"] != vpsIP {
		t.Errorf("the public record still names %v", w.applied[infra.DNS]["ipv4"])
	}
}

// TestUnfinishedSetupOnAVPS: a setup on a VPS that fails after the server was made says the server
// costs money and how to give it up; another place is refused until it's gone, and taken after.
func TestUnfinishedSetupOnAVPS(t *testing.T) {
	s, w, store := setup(t)
	w.wipeOwner = true
	w.dnsIP = vpsIP
	w.failOn = "vps/controlplane: compose up"
	err := s.Setup(selfHosted("vps"))
	if err == nil || !strings.Contains(err.Error(), "A server was made at aws") || !strings.Contains(err.Error(), "hsctl infra destroy aws") {
		t.Fatalf("Setup that fails after the server was made = %v, want the server and its teardown named", err)
	}
	w.failOn = ""
	before := snapshot(s, w)
	if err := s.Setup(selfHosted("homeserver")); err == nil || !strings.Contains(err.Error(), "hsctl infra destroy aws") {
		t.Fatalf("Setup on this server while the unfinished one's server stands = %v", err)
	}
	if got := snapshot(s, w); got != before {
		t.Errorf("the refused setup did something: %+v, was %+v", got, before)
	}
	// hsctl infra destroy aws.
	delete(w.applied, "aws")
	w.running["vps/controlplane"] = false
	if err := s.ForgetDestroyed("aws"); err != nil {
		t.Fatal(err)
	}
	w.dnsIP = homeIP
	if err := s.Setup(selfHosted("homeserver")); err != nil {
		t.Fatalf("Setup on this server once the server is gone = %v", err)
	}
	if st := s.LoadState(); st.Unfinished || store.Load().ControlPlane != "homeserver" || !w.running["home/controlplane"] || w.Applied("aws") {
		t.Errorf("after the setup: state %+v, control plane %q, server standing: %v", st, store.Load().ControlPlane, w.Applied("aws"))
	}
}

// TestFinishedSetupIsMovedNotSetUpElsewhere: once a setup got to the end, another place is a move.
// A control plane whose server was torn down has nothing to move: a setup takes any place.
func TestFinishedSetupIsMovedNotSetUpElsewhere(t *testing.T) {
	s, w, store := setup(t)
	w.wipeOwner = true
	w.dnsIP = vpsIP
	if err := s.Setup(selfHosted("vps")); err != nil {
		t.Fatal(err)
	}
	before := snapshot(s, w)
	if err := s.Setup(selfHosted("homeserver")); err == nil || !strings.Contains(err.Error(), "hsctl controlplane move --to homeserver") {
		t.Fatalf("Setup elsewhere of a control plane that works = %v", err)
	}
	if got := snapshot(s, w); got != before {
		t.Errorf("the refused setup did something: %+v, was %+v", got, before)
	}
	delete(w.applied, "aws")
	w.owner, w.running["vps/controlplane"], w.joined["vps"] = false, false, false
	if err := s.ForgetDestroyed("aws"); err != nil {
		t.Fatal(err)
	}
	if !s.LoadState().Unfinished {
		t.Fatal("with its server torn down, the control plane counts as set up still")
	}
	w.dnsIP = homeIP
	if err := s.Setup(selfHosted("homeserver")); err != nil {
		t.Fatalf("Setup on this server after the VPS was torn down = %v", err)
	}
	if store.Load().ControlPlane != "homeserver" || s.LoadState().Unfinished || !w.joined["home"] {
		t.Errorf("after the setup: control plane %q, state %+v", store.Load().ControlPlane, s.LoadState())
	}
}

// TestOwnerLoginIsKept: the owner's login is stored as it was made, for the repo's owner only,
// and goes with the control plane it belongs to.
func TestOwnerLoginIsKept(t *testing.T) {
	s, w, _ := setup(t)
	var out bytes.Buffer
	s.Out = &out
	w.dnsIP = vpsIP
	if err := s.Setup(selfHosted("vps")); err != nil {
		t.Fatal(err)
	}
	path := s.Repo.Path(paths.NetBirdOwner)
	kv, err := envfile.Read(path)
	if err != nil || kv["NB_OWNER_EMAIL"] != "owner@example.org" || len(kv["NB_OWNER_PASSWORD"]) < 20 {
		t.Fatalf("%s = %v (%v), want the owner's email and password", path, kv, err)
	}
	if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != 0600 {
		t.Errorf("%s must be readable by its owner only: %v %v", path, fi, err)
	}
	if !strings.Contains(out.String(), "password: "+kv["NB_OWNER_PASSWORD"]) || !strings.Contains(out.String(), "hsctl secrets show") {
		t.Errorf("the setup didn't print the login it stored, or where it is shown again:\n%s", out.String())
	}
	// A second run makes no new owner, and leaves the login as it is.
	if err := s.Setup(access.SetupOptions{}); err != nil {
		t.Fatal(err)
	}
	if again, _ := envfile.Read(path); again["NB_OWNER_PASSWORD"] != kv["NB_OWNER_PASSWORD"] {
		t.Error("a repeated setup changed the stored login")
	}
	delete(w.applied, "aws")
	if err := s.ForgetDestroyed("aws"); err != nil {
		t.Fatal(err)
	}
	if fileExists(path) {
		t.Error("the login of an owner whose control plane is gone is still stored")
	}
}

// TestRefusedTokenOnAnUnfinishedSetup: the token a setup starts with lasts a day. A setup taken up
// again after it ran out starts the control plane afresh instead of failing on every call — but
// only once the operator typed the word for it. The control plane was up and its owner's login
// printed: devices may have signed in, which hsctl can't check without a token, so the database is
// never deleted on its own record that the setup didn't finish.
func TestRefusedTokenOnAnUnfinishedSetup(t *testing.T) {
	s, w, _ := setup(t)
	w.wipeOwner = true
	w.dnsIP, w.certErr = homeIP, errors.New("the router doesn't forward yet")
	if err := s.Setup(selfHosted("homeserver")); err == nil {
		t.Fatal("the setup went through without a certificate")
	}
	if infraEnv(t, s.Repo)["NB_PAT"] != setupPAT {
		t.Fatalf("the setup call's token wasn't kept: %v", infraEnv(t, s.Repo))
	}
	first, _ := envfile.Read(s.Repo.Path(paths.NetBirdOwner))
	// Meanwhile people signed in from outside, with the owner's login the setup printed.
	w.dataAt["home"] = "the database, with a phone and a laptop on it"
	w.badToken, w.certErr = setupPAT, nil // a day later
	start := len(w.log)
	var ce *infra.ConfirmError
	err := s.Setup(access.SetupOptions{})
	if !errors.As(err, &ce) || ce.Want != access.AfreshWord {
		t.Fatalf("the setup taken up again after its token ran out, unconfirmed = %v, want the deletion asked for", err)
	}
	for _, want := range []string{"every device, user and key", "on this server", "If devices HAVE joined", "hsctl secrets show", "hsctl infra token netbird"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the question doesn't say %q:\n%v", want, err)
		}
	}
	if log := w.logSince(start); w.dataAt["home"] == "" || slices.ContainsFunc(log, func(l string) bool { return strings.Contains(l, "compose down") }) {
		t.Fatalf("the control plane's data was deleted without the operator's word:\n%s", strings.Join(log, "\n"))
	}
	if env, _ := envfile.Read(s.Repo.Path("controlplane", ".env")); env["NB_SETUP_PAT_ENABLED"] != "false" {
		t.Errorf("the setup call's token was left switched on by the question: %v", env["NB_SETUP_PAT_ENABLED"])
	}
	if again, _ := envfile.Read(s.Repo.Path(paths.NetBirdOwner)); again["NB_OWNER_PASSWORD"] != first["NB_OWNER_PASSWORD"] || !s.LoadState().Unfinished {
		t.Error("the question changed the owner's stored login, or what is recorded of the setup")
	}

	start = len(w.log)
	if err := s.Setup(access.SetupOptions{Confirm: access.AfreshWord}); err != nil {
		t.Fatalf("the setup taken up again after its token ran out, confirmed = %v\n%s", err, strings.Join(w.logSince(start), "\n"))
	}
	log := w.logSince(start)
	var setups int
	for _, l := range log {
		if l == "api POST /api/setup" {
			setups++
		}
	}
	if setups != 2 || !slices.ContainsFunc(log, func(l string) bool { return strings.HasPrefix(l, "home/controlplane: compose down -v") }) {
		t.Errorf("want the setup call refused once (an owner is there), the data cleared, and the owner made anew:\n%s", strings.Join(log, "\n"))
	}
	second, _ := envfile.Read(s.Repo.Path(paths.NetBirdOwner))
	if second["NB_OWNER_PASSWORD"] == "" || second["NB_OWNER_PASSWORD"] == first["NB_OWNER_PASSWORD"] {
		t.Error("the new owner's login wasn't stored in place of the old one's")
	}
	if infraEnv(t, s.Repo)["NB_PAT"] != hsctlPAT || !w.joined["home"] || s.LoadState().Unfinished {
		t.Error("the setup didn't get to the end")
	}
	if env, _ := envfile.Read(s.Repo.Path("controlplane", ".env")); env["NB_SETUP_PAT_ENABLED"] != "false" {
		t.Errorf("the setup call's token is still switched on: %v", env["NB_SETUP_PAT_ENABLED"])
	}
}

// TestRefusedTokenOnAFinishedSetup: a control plane people are signed in to is never started
// afresh. With an owner there, the way to a new token is said; with none — its server was made
// anew — the owner is.
func TestRefusedTokenOnAFinishedSetup(t *testing.T) {
	s, w, _ := setup(t)
	w.wipeOwner = true
	w.dnsIP = homeIP
	if err := s.Setup(selfHosted("homeserver")); err != nil {
		t.Fatal(err)
	}
	w.badToken = hsctlPAT
	start := len(w.log)
	err := s.Setup(access.SetupOptions{})
	if err == nil || !strings.Contains(err.Error(), "hsctl secrets show") || !strings.Contains(err.Error(), "hsctl infra token netbird") ||
		!strings.Contains(err.Error(), "netbird-admin.home.example.com") {
		t.Fatalf("Setup with a token the control plane refuses = %v, want the way to a new one", err)
	}
	if log := w.logSince(start); slices.ContainsFunc(log, func(l string) bool { return strings.Contains(l, "compose down") }) {
		t.Errorf("a control plane that is in use was taken down:\n%s", strings.Join(log, "\n"))
	}
	if env, _ := envfile.Read(s.Repo.Path("controlplane", ".env")); env["NB_SETUP_PAT_ENABLED"] != "false" {
		t.Errorf("the setup call's token was left switched on: %v", env["NB_SETUP_PAT_ENABLED"])
	}
	if !w.owner || !w.joined["home"] {
		t.Error("the refusal changed the control plane or took this server off the VPN")
	}

	// Its database is a new one: no owner, and none of the old tokens.
	w.owner = false
	start = len(w.log)
	if err := s.Setup(access.SetupOptions{}); err != nil {
		t.Fatalf("Setup on a control plane with a new database = %v\n%s", err, strings.Join(w.logSince(start), "\n"))
	}
	if log := w.logSince(start); !slices.Contains(log, "api POST /api/setup") || !slices.Contains(log, "apply netbird") {
		t.Errorf("the new database was never given its owner and its configuration:\n%s", strings.Join(log, "\n"))
	}
	if !w.owner || !w.joined["home"] || infraEnv(t, s.Repo)["NB_PAT"] != hsctlPAT {
		t.Error("the control plane with the new database isn't set up")
	}
}

// TestTokenAndZoneAreTriedBeforeAServerIsMade: a server costs money from the moment it's made, so
// a Cloudflare token or zone that Terraform can't use stops the setup before that.
func TestTokenAndZoneAreTriedBeforeAServerIsMade(t *testing.T) {
	s, w, _ := setup(t)
	w.dnsIP = vpsIP
	w.planErr = map[infra.Root]error{infra.DNS: errors.New("no zone found")}
	err := s.Setup(selfHosted("vps"))
	if err == nil || !strings.Contains(err.Error(), "no server was made") || !strings.Contains(err.Error(), "no zone found") {
		t.Fatalf("Setup with a zone the token can't read = %v", err)
	}
	if w.Applied("aws") || w.index("plan aws") >= 0 || w.index("ssh") >= 0 {
		t.Errorf("a server was planned or made before the token was known to work:\n%s", strings.Join(w.log, "\n"))
	}
	// Put right, the same setup goes through, and the record names the server, not the placeholder.
	w.planErr = nil
	if err := s.Setup(access.SetupOptions{}); err != nil {
		t.Fatal(err)
	}
	if w.index("plan dns") > w.index("plan aws") || w.applied[infra.DNS]["ipv4"] != vpsIP {
		t.Errorf("the record must be tried before the server is planned, and applied with the server's address: %v\n%s",
			w.applied[infra.DNS], strings.Join(w.log, "\n"))
	}
}

// onVPSFromHome sets the control plane up on this server and moves it to a VPS at AWS: the copy
// here is kept, stopped.
func onVPSFromHome(t *testing.T, s *access.Service, w *world) {
	t.Helper()
	w.dnsIP = homeIP
	if err := s.Setup(selfHosted("homeserver")); err != nil {
		t.Fatal(err)
	}
	w.dataAt["home"] = data
	w.dnsIP = vpsIP
	if err := s.Move(access.MoveOptions{To: "vps", Region: "eu-central-1"}); err != nil {
		t.Fatal(err)
	}
}

// TestRollbackFromAnUnreachableVPS: when the VPS the control plane runs on can't be reached, the
// copy its move kept is still a control plane to go back to — without stopping anything on the
// server, which then is the old place.
func TestRollbackFromAnUnreachableVPS(t *testing.T) {
	s, w, store := setup(t)
	if err := s.Rollback("", true); err == nil {
		t.Error("a rollback with nothing set up went through")
	}
	onVPSFromHome(t, s, w)
	reach := s.ConnectVPS
	s.ConnectVPS = func(ip, user string) (remote.Host, func(), error) {
		w.note("ssh %s@%s", user, ip)
		return nil, nil, errors.New("i/o timeout")
	}
	before := snapshot(s, w)
	err := s.Rollback("", false)
	if err == nil || !strings.Contains(err.Error(), "hsctl controlplane rollback --unreachable") {
		t.Fatalf("Rollback from a server that doesn't answer = %v, want the way past it", err)
	}
	if got := snapshot(s, w); got.settings != before.settings || got.state != before.state {
		t.Error("the rollback that couldn't reach the server changed something")
	}
	if err := s.Move(access.MoveOptions{To: "homeserver"}); err == nil || !strings.Contains(err.Error(), "hsctl controlplane rollback --unreachable") {
		t.Errorf("Move back from a server that doesn't answer = %v, want the way past it", err)
	}

	start := len(w.log)
	w.dnsIP = homeIP
	if err := s.Rollback("", true); err != nil {
		t.Fatalf("Rollback --unreachable = %v\n%s", err, strings.Join(w.logSince(start), "\n"))
	}
	log := w.logSince(start)
	if slices.ContainsFunc(log, func(l string) bool {
		return strings.HasPrefix(l, "ssh ") || strings.HasPrefix(l, "vps/") || l == "plan aws"
	}) {
		t.Errorf("the server that is out of reach was asked for something:\n%s", strings.Join(log, "\n"))
	}
	st := s.LoadState()
	if store.Load().ControlPlane != "homeserver" || !w.running["home/controlplane"] || st.Previous != "vps" || st.PreviousProvider != "aws" {
		t.Errorf("after the rollback: control plane %q, running here %v, state %+v", store.Load().ControlPlane, w.running["home/controlplane"], st)
	}
	if w.applied[infra.DNS]["ipv4"] != homeIP || !w.Applied("aws") {
		t.Errorf("the record must name this line again, and the server stays until it's deleted: %v", w.applied[infra.DNS])
	}
	// The server is the old place now: deleted through its provider, which needs no SSH.
	s.ConnectVPS = reach
	if err := s.RemoveOld(access.VPSName); err != nil || w.Applied("aws") {
		t.Errorf("RemoveOld of the server that was out of reach = %v (standing: %v)", err, w.Applied("aws"))
	}
	// Where the control plane runs can always be reached when that is this server.
	if err := s.Rollback("", true); err == nil {
		t.Error("--unreachable was taken for a control plane that runs on this server")
	}
}

// TestDestroyOfTheLiveServer: tearing down the server the control plane runs on is said for what
// it is before it's asked for, and refused while the copy of the last move is the way back.
func TestDestroyOfTheLiveServer(t *testing.T) {
	s, w, _ := setup(t)
	if warn, err := s.CheckDestroy("aws"); warn != "" || err != nil {
		t.Errorf("CheckDestroy with nothing set up = %q, %v", warn, err)
	}
	onVPSFromHome(t, s, w)
	if _, err := s.CheckDestroy("aws"); err == nil || !strings.Contains(err.Error(), "hsctl controlplane rollback") ||
		!strings.Contains(err.Error(), "remove-old") {
		t.Fatalf("CheckDestroy of the live server with a copy kept = %v", err)
	}
	if warn, err := s.CheckDestroy("digitalocean"); warn != "" || err != nil {
		t.Errorf("CheckDestroy of a provider nothing runs at = %q, %v", warn, err)
	}
	// Torn down some other way: the copy is still the way back, so what it needs is kept.
	delete(w.applied, "aws")
	if err := s.ForgetDestroyed("aws"); err != nil {
		t.Fatal(err)
	}
	if st := s.LoadState(); st.Previous != "homeserver" || st.Unfinished || infraEnv(t, s.Repo)["NB_PAT"] == "" {
		t.Fatalf("after the live server vanished with a copy kept: state %+v, token %q", st, infraEnv(t, s.Repo)["NB_PAT"])
	}
	w.dnsIP = homeIP
	if err := s.Rollback("", true); err != nil {
		t.Fatalf("Rollback --unreachable after the server vanished = %v", err)
	}
	if !w.running["home/controlplane"] || !w.joined["home"] {
		t.Error("the kept copy wasn't taken up again")
	}

	// With no copy kept, the teardown is allowed, and says what it costs.
	s, w, _ = setup(t)
	w.dnsIP = vpsIP
	if err := s.Setup(selfHosted("vps")); err != nil {
		t.Fatal(err)
	}
	if warn, err := s.CheckDestroy("aws"); err != nil || !strings.Contains(warn, "signs each device in again") {
		t.Errorf("CheckDestroy of the live server = %q, %v", warn, err)
	}
}

// TestDestroyNetBird: the teardown of NetBird's configuration reaches a control plane of your own
// the way every apply does (through its machine), asks first, and leaves hsctl's login standing.
func TestDestroyNetBird(t *testing.T) {
	s, w, _ := setup(t)
	if err := s.DestroyNetBird(""); err != nil || w.index("plan-destroy") >= 0 {
		t.Fatalf("DestroyNetBird with nothing set up = %v", err)
	}
	w.dnsIP = vpsIP
	if err := s.Setup(selfHosted("vps")); err != nil {
		t.Fatal(err)
	}
	if err := envfile.Upsert(s.Repo.Path("infra", ".env"), "NB_MANAGEMENT_URL", "http://127.0.0.1:1"); err != nil {
		t.Fatal(err)
	}
	start := len(w.log)
	err := s.DestroyNetBird("")
	var ce *infra.ConfirmError
	if !errors.As(err, &ce) || ce.Want != "netbird" || !w.Applied(infra.NetBird) {
		t.Fatalf("DestroyNetBird unconfirmed = %v, want it to ask for the root's name and delete nothing", err)
	}
	if len(ce.Losses) != 1 {
		t.Errorf("hsctl's own login and the family group must stay; the plan loses %v", ce.Losses)
	}
	log := w.logSince(start)
	ssh := slices.IndexFunc(log, func(l string) bool { return strings.HasPrefix(l, "ssh ") })
	if plan := slices.Index(log, "plan-destroy netbird"); ssh < 0 || plan < ssh {
		t.Errorf("the control plane wasn't reached through its server before the plan:\n%s", strings.Join(log, "\n"))
	}
	if url := infraEnv(t, s.Repo)["NB_MANAGEMENT_URL"]; !strings.HasPrefix(url, "http://127.0.0.1:") || url == "http://127.0.0.1:1" {
		t.Errorf("Terraform was left with last run's address of the API: %s", url)
	}
	if err := s.DestroyNetBird("netbird"); err != nil || w.Applied(infra.NetBird) {
		t.Fatalf("DestroyNetBird confirmed = %v (still applied: %v)", err, w.Applied(infra.NetBird))
	}
}

// signalWriter closes seen once text has been written to it.
type signalWriter struct {
	mu   sync.Mutex
	buf  bytes.Buffer
	text string
	seen chan struct{}
	done bool
}

func (w *signalWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.buf.Write(p)
	if !w.done && strings.Contains(w.buf.String(), w.text) {
		w.done = true
		close(w.seen)
	}
	return len(p), nil
}

func (w *signalWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.String()
}

// interruptAt has the move told to stop when a machine is given the docker command that starts
// with at, and waits there until the handler has said text. It returns what is closed when the
// handler has returned — the moment the process would exit.
func interruptAt(t *testing.T, s *access.Service, w *world, at, text string) (errOut *signalWriter, exited chan struct{}) {
	t.Helper()
	grace := interrupt.Grace
	interrupt.Grace = time.Millisecond
	t.Cleanup(func() { interrupt.Grace = grace })
	errOut = &signalWriter{text: text, seen: make(chan struct{})}
	s.Err = errOut
	var handler func(os.Signal)
	s.OnInterrupt(func(h func(os.Signal)) func() {
		handler = h
		return func() {}
	})
	exited = make(chan struct{})
	fired := false
	w.onStep = func(key, line string) {
		if fired || !strings.HasPrefix(key+": "+line, at) {
			return
		}
		fired = true
		go func() {
			handler(os.Interrupt)
			close(exited)
		}()
		select {
		case <-errOut.seen:
		case <-time.After(10 * time.Second):
			t.Errorf("the handler never said %q:\n%s", text, errOut.String())
		}
	}
	return errOut, exited
}

// TestMoveInterruptedWhileSwitching: told to stop while the control plane is stopped at the old
// place and not yet running at the new, the move finishes the step it is in, stops the new place
// again and says how to start the old one. The process doesn't exit before that.
func TestMoveInterruptedWhileSwitching(t *testing.T) {
	s, w, store := setup(t)
	w.dnsIP = homeIP
	if err := s.Setup(selfHosted("homeserver")); err != nil {
		t.Fatal(err)
	}
	w.dataAt["home"] = data
	errOut, exited := interruptAt(t, s, w, "vps/controlplane: compose up", "given up where it is")
	w.dnsIP = vpsIP
	start := len(w.log)
	err := s.Move(access.MoveOptions{To: "vps", Region: "eu-central-1"})
	if !errors.Is(err, interrupt.ErrStopped) || !strings.Contains(err.Error(), "hsctl controlplane up") {
		t.Fatalf("Move interrupted during the switch = %v, want it stopped with the way to start the old place\n%s", err, errOut.String())
	}
	if !strings.Contains(err.Error(), "A server was made at aws") {
		t.Errorf("the server the move made isn't named: %v", err)
	}
	select {
	case <-exited:
	case <-time.After(10 * time.Second):
		t.Fatal("the handler never returned after the move had")
	}
	log := w.logSince(start)
	up := slices.IndexFunc(log, func(l string) bool { return strings.HasPrefix(l, "vps/controlplane: compose up") })
	stop := slices.IndexFunc(log[up+1:], func(l string) bool { return strings.HasPrefix(l, "vps/controlplane: compose stop") })
	if up < 0 || stop < 0 {
		t.Errorf("the new place was left running beside the old one's data:\n%s", strings.Join(log, "\n"))
	}
	if store.Load().ControlPlane != "homeserver" || s.LoadState().Previous != "" || slices.Contains(log, "apply dns") {
		t.Errorf("the interrupted move went on: control plane %q, state %+v", store.Load().ControlPlane, s.LoadState())
	}
}

// TestMoveInterruptedBeforeTheStop: told to stop before anything is stopped, the move stops nothing.
func TestMoveInterruptedBeforeTheStop(t *testing.T) {
	s, w, store := setup(t)
	w.dnsIP = homeIP
	if err := s.Setup(selfHosted("homeserver")); err != nil {
		t.Fatal(err)
	}
	errOut, exited := interruptAt(t, s, w, "vps/controlplane: compose pull", "Nothing was stopped")
	w.dnsIP = vpsIP
	start := len(w.log)
	err := s.Move(access.MoveOptions{To: "vps", Region: "eu-central-1"})
	if !errors.Is(err, interrupt.ErrStopped) {
		t.Fatalf("Move interrupted before the stop = %v", err)
	}
	<-exited
	if !strings.Contains(errOut.String(), "A server was made at aws") {
		t.Errorf("the handler didn't name the server the move had made:\n%s", errOut.String())
	}
	if log := w.logSince(start); slices.ContainsFunc(log, func(l string) bool { return strings.HasPrefix(l, "home/controlplane: compose stop") }) ||
		store.Load().ControlPlane != "homeserver" || !w.running["home/controlplane"] {
		t.Errorf("the control plane was stopped after the move was told to stop:\n%s", strings.Join(log, "\n"))
	}
}

// TestFailedMoveNamesTheServerItMade: a move that fails after it made a server says the server
// stands and costs money; one that went through says nothing of the kind.
func TestFailedMoveNamesTheServerItMade(t *testing.T) {
	s, w, _ := setup(t)
	w.dnsIP = homeIP
	if err := s.Setup(selfHosted("homeserver")); err != nil {
		t.Fatal(err)
	}
	w.failOn = "vps/controlplane: compose pull"
	err := s.Move(access.MoveOptions{To: "vps", Region: "eu-central-1"})
	if err == nil || !strings.Contains(err.Error(), "A server was made at aws") || !strings.Contains(err.Error(), "hsctl infra destroy aws") {
		t.Fatalf("Move that fails after making the server = %v", err)
	}
	var out bytes.Buffer
	s.Out = &out
	if err := s.Status(); err != nil || !strings.Contains(out.String(), "hsctl infra destroy aws") {
		t.Errorf("Status doesn't show the server nothing uses (%v):\n%s", err, out.String())
	}
	// The same move again uses that server, and has nothing to add.
	w.failOn = ""
	w.dnsIP = vpsIP
	out.Reset()
	if err := s.Move(access.MoveOptions{To: "vps", Region: "eu-central-1"}); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := s.Status(); err != nil || strings.Contains(out.String(), "hsctl infra destroy") {
		t.Errorf("Status calls the server in use a leftover (%v):\n%s", err, out.String())
	}
}

// TestRebuildToCloudNamesWhatIsLeft: the control plane a rebuild leaves keeps standing (a VPS
// keeps costing money) until it's deleted, and the rebuild says so.
func TestRebuildToCloudNamesWhatIsLeft(t *testing.T) {
	s, w, _ := setup(t)
	w.dnsIP = vpsIP
	if err := s.Setup(selfHosted("vps")); err != nil {
		t.Fatal(err)
	}
	if err := s.SetToken(access.NetBird, nbToken); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	s.Out = &out
	if err := s.Setup(access.SetupOptions{On: config.OnCloud, Rebuild: true}); err != nil {
		t.Fatal(err)
	}
	want := fmt.Sprintf("hsctl controlplane remove-old --confirm %s", access.VPSName)
	if !strings.Contains(out.String(), want) || !strings.Contains(out.String(), "costing money") {
		t.Errorf("the rebuild didn't say the old server stands and how to delete it:\n%s", out.String())
	}
}

// TestUnfinishedSetupWithAppsAway: apps on other servers are reached over the control plane's VPN.
// While its setup isn't finished — its server was torn down — it is finished where it is, not
// started somewhere else, until the apps are home.
func TestUnfinishedSetupWithAppsAway(t *testing.T) {
	s, w, store := setup(t)
	w.wipeOwner = true
	w.dnsIP = vpsIP
	if err := s.Setup(selfHosted("vps")); err != nil {
		t.Fatal(err)
	}
	delete(w.applied, "aws")
	w.owner, w.running["vps/controlplane"], w.joined["vps"] = false, false, false
	if err := s.ForgetDestroyed("aws"); err != nil {
		t.Fatal(err)
	}
	path := s.Repo.Path("infra", "state", "access.json")
	var st map[string]any
	if err := json.Unmarshal([]byte(itest.ReadFile(path)), &st); err != nil {
		t.Fatal(err)
	}
	st["names"] = map[string]string{"vault": "nas"}
	b, _ := json.Marshal(st)
	itest.WriteFile(t, filepath.Dir(path), filepath.Base(path), string(b))
	before := snapshot(s, w)
	err := s.Setup(selfHosted("homeserver"))
	if err == nil || !strings.Contains(err.Error(), "hsctl controlplane setup --on vps") || !strings.Contains(err.Error(), "bring every app home") {
		t.Fatalf("Setup elsewhere with an app away = %v", err)
	}
	if got := snapshot(s, w); got != before || store.Load().ControlPlane != "vps" {
		t.Errorf("the refused setup did something: %+v, was %+v", got, before)
	}
	// Where it was, the setup goes through.
	if err := s.Setup(access.SetupOptions{}); err != nil || s.LoadState().Unfinished {
		t.Fatalf("Setup at the same place = %v (state %+v)", err, s.LoadState())
	}
}

// storeKey is the database's encryption key in a bundle's .env.
func storeKey(env string) string {
	for _, l := range strings.Split(env, "\n") {
		if v, ok := strings.CutPrefix(l, "NB_STORE_ENCRYPTION_KEY="); ok {
			return v
		}
	}
	return ""
}

// TestSetupAfterAnUninstallKeepsTheControlPlane: `hsctl uninstall` deletes the settings and every
// .env — the one with the database's encryption key and the one with hsctl's token — and keeps
// infra/state/, so the VPS is still known, and still runs. A setup after that must neither give
// the server a new key (the database there could never be read again) nor take the control plane
// for one whose setup never finished and delete it: it stops and says where the key is.
func TestSetupAfterAnUninstallKeepsTheControlPlane(t *testing.T) {
	s, w, store := setup(t)
	w.wipeOwner = true
	w.dnsIP = vpsIP
	if err := s.Setup(selfHosted("vps")); err != nil {
		t.Fatal(err)
	}
	w.dataAt["vps"] = "the database, with every device of the family"
	bundle := w.pushed["vps/controlplane"][".env"]
	key := storeKey(bundle)
	if key == "" {
		t.Fatal("the bundle on the VPS has no encryption key")
	}
	// sudo hsctl uninstall, then the stack set up again and the Cloudflare token entered again.
	for _, f := range []string{"setup.conf", "controlplane/.env", "infra/.env", "netbird-client/.env", "caddy/.env"} {
		if err := os.Remove(s.Repo.Path(f)); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
	}
	itest.WriteFile(t, s.Repo.Root, "caddy/.env", "SERVER_IP=10.0.0.5\nACME_EMAIL=you@example.com\n")
	if err := s.SetToken(access.Cloudflare, cfToken); err != nil {
		t.Fatal(err)
	}

	start := len(w.log)
	untouched := func(when string) {
		t.Helper()
		log := strings.Join(w.logSince(start), "\n")
		if storeKey(w.pushed["vps/controlplane"][".env"]) != key {
			t.Errorf("%s: the VPS was given another encryption key", when)
		}
		if w.dataAt["vps"] == "" || strings.Contains(log, "compose down") {
			t.Errorf("%s: the control plane's data on the VPS was deleted:\n%s", when, log)
		}
		if s.LoadState().Unfinished {
			t.Errorf("%s: a control plane that was set up to the end is recorded as unfinished", when)
		}
	}
	err := s.Setup(selfHosted("vps"))
	if !errors.Is(err, controlplane.ErrKeyMissing) || !strings.Contains(err.Error(), "from a backup") || !strings.Contains(err.Error(), "copy it from the server") {
		t.Fatalf("Setup without the key, over a control plane that runs = %v, want it to stop and say where the key is\n%s",
			err, strings.Join(w.logSince(start), "\n"))
	}
	untouched("without the key")
	if fileExists(s.Repo.Path("controlplane", ".env")) {
		t.Error("a new key was made on this server")
	}

	// With the key back (from a backup, or the server), the control plane is one hsctl has no
	// token for: the way to a token is said, and still nothing is deleted.
	itest.WriteFile(t, s.Repo.Root, "controlplane/.env", bundle)
	err = s.Setup(selfHosted("vps"))
	if err == nil || !strings.Contains(err.Error(), "already has an owner") || !strings.Contains(err.Error(), "hsctl infra token netbird") {
		t.Fatalf("Setup with the key back and no token = %v, want the way to a token", err)
	}
	untouched("with the key back")
	if c := store.Load(); c.ControlPlane != "vps" {
		t.Errorf("settings = %+v", c)
	}
}

// TestServerIsNotReplacedUnderAnApp: a plan that makes the server anew takes everything on it
// along. While an app runs there, or left its old copy there, it isn't carried out — whatever the
// operator typed.
func TestServerIsNotReplacedUnderAnApp(t *testing.T) {
	s, w, _ := setup(t)
	w.dnsIP = vpsIP
	if err := s.Setup(selfHosted("vps")); err != nil {
		t.Fatal(err)
	}
	var asked []string
	s.ServerBusy = func(ip string) error {
		asked = append(asked, ip)
		return errors.New("the server at " + ip + " still holds an app: vaultwarden runs there")
	}
	replace := func() {
		w.losses["aws"] = []infra.Change{{Address: "aws_lightsail_instance.control_plane", Type: "aws_lightsail_instance",
			Action: infra.Replace, Before: map[string]any{"name": access.VPSName}, After: map[string]any{"name": access.VPSName}}}
	}
	for _, run := range []struct {
		name string
		do   func() error
	}{
		{"a setup", func() error { return s.Setup(access.SetupOptions{Confirm: access.VPSName}) }},
		{"starting the control plane", s.Start},
		{"a move off the server", func() error { return s.Move(access.MoveOptions{To: "homeserver", Confirm: access.VPSName}) }},
	} {
		replace()
		asked = nil
		start := len(w.log)
		err := run.do()
		if err == nil || !strings.Contains(err.Error(), "vaultwarden runs there") || !strings.Contains(err.Error(), "replace or delete the server") {
			t.Errorf("%s whose plan replaces a server that holds an app = %v", run.name, err)
		}
		if !slices.Equal(asked, []string{vpsIP}) {
			t.Errorf("%s: asked whether a server holds an app: %v, want %s once", run.name, asked, vpsIP)
		}
		if log := w.logSince(start); slices.Contains(log, "apply aws") || slices.ContainsFunc(log, func(l string) bool { return strings.Contains(l, "compose") }) {
			t.Errorf("%s went on:\n%s", run.name, strings.Join(log, "\n"))
		}
	}
	// With nothing on the server, it is the operator's to confirm, as before.
	s.ServerBusy = func(string) error { return nil }
	replace()
	var ce *infra.ConfirmError
	if err := s.Setup(access.SetupOptions{}); !errors.As(err, &ce) || ce.Want != access.VPSName {
		t.Errorf("Setup whose plan replaces an empty server = %v, want its name asked for", err)
	}
}

// TestRegionAndPlanOfAStandingServerStay: a server's region or plan isn't a setting to change —
// Terraform would make the server anew, or a second one beside it. A setup and a move refuse,
// before anything is saved or planned, and say the way that works.
func TestRegionAndPlanOfAStandingServerStay(t *testing.T) {
	s, w, store := setup(t)
	w.dnsIP = vpsIP
	if err := s.Setup(selfHosted("vps")); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name string
		o    access.SetupOptions
		want string
	}{
		{"another region", access.SetupOptions{Region: "eu-west-1"}, "region eu-west-1 (the server is in eu-central-1)"},
		{"another plan", access.SetupOptions{Plan: "medium_3_0"}, "plan medium_3_0 (the server is on small_3_0)"},
	} {
		before := snapshot(s, w)
		err := s.Setup(c.o)
		if err == nil || !strings.Contains(err.Error(), c.want) || !strings.Contains(err.Error(), "hsctl controlplane move --to homeserver") ||
			!strings.Contains(err.Error(), "hsctl controlplane remove-old") {
			t.Errorf("Setup with %s = %v", c.name, err)
		}
		if got := snapshot(s, w); got != before {
			t.Errorf("Setup with %s did something: %+v, was %+v", c.name, got, before)
		}
	}
	if c := store.Load(); c.VPSRegion != "eu-central-1" || c.VPSPlan != "" {
		t.Errorf("the refused choices were saved: %+v", c)
	}
	// The plan the server has, named (the dashboard's form always names one), is no change.
	if err := s.Setup(access.SetupOptions{Region: "eu-central-1", Plan: "small_3_0"}); err != nil {
		t.Errorf("Setup naming the region and plan the server has = %v", err)
	}

	// The same for a move back onto the old server, which is used as it was made.
	w.dataAt["vps"] = "the database, key and certificate"
	w.dnsIP = homeIP
	if err := s.Move(access.MoveOptions{To: "homeserver"}); err != nil {
		t.Fatal(err)
	}
	for _, o := range []access.MoveOptions{{To: "vps", Plan: "medium_3_0"}, {To: "vps", Region: "eu-west-1"}} {
		before := snapshot(s, w)
		if err := s.Move(o); err == nil || !strings.Contains(err.Error(), "isn't changed in one step") {
			t.Errorf("Move back with %+v = %v", o, err)
		}
		if got := snapshot(s, w); got != before {
			t.Errorf("the refused move did something: %+v, was %+v", got, before)
		}
	}
	w.dnsIP = vpsIP
	if err := s.Move(access.MoveOptions{To: "vps"}); err != nil {
		t.Errorf("Move back onto the old server as it was made = %v", err)
	}
}
