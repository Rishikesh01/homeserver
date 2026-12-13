//go:build integration

package access_test

import (
	"archive/tar"
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Rishikesh01/homeserver/hsctl/internal/access"
	"github.com/Rishikesh01/homeserver/hsctl/internal/infra"
	"github.com/Rishikesh01/homeserver/hsctl/internal/itest"
	"github.com/Rishikesh01/homeserver/hsctl/internal/remote"
)

// savedTar is what a machine's data container writes for a backup: the database, and the
// certificate's folder.
func savedTar(w io.Writer, db string) error {
	if db == "" {
		return errors.New("the control plane has no database")
	}
	tw := tar.NewWriter(w)
	_ = tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: "netbird/store.db", Mode: 0600, Size: int64(len(db))})
	_, _ = tw.Write([]byte(db))
	_ = tw.WriteHeader(&tar.Header{Typeflag: tar.TypeDir, Name: "proxy/", Mode: 0700})
	_ = tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: "proxy/caddy/cert.pem", Mode: 0600, Size: 4})
	_, _ = tw.Write([]byte("cert"))
	return tw.Close()
}

// savedDB reads the database out of a stream a restore sends, when b is one.
func savedDB(b []byte) (string, bool) {
	tr := tar.NewReader(bytes.NewReader(b))
	for {
		h, err := tr.Next()
		if err != nil {
			return "", false
		}
		if h.Name == "netbird/store.db" {
			db, _ := io.ReadAll(tr)
			return string(db), true
		}
	}
}

// onVPS is a finished setup with the control plane on the VPS, which holds db.
func onVPS(t *testing.T, db string) (*access.Service, *world) {
	t.Helper()
	s, w, _ := setup(t)
	w.dnsIP = vpsIP
	if err := s.Setup(selfHosted("vps")); err != nil {
		t.Fatalf("%v\n%s", err, strings.Join(w.log, "\n"))
	}
	w.dataAt["vps"] = db
	return s, w
}

// A backup fetches the control plane's database from its VPS, with the server stopped for the
// copy and started again after it; with the control plane on this box there is nothing to fetch.
func TestControlPlaneIsFetched(t *testing.T) {
	s, w := onVPS(t, "the devices")
	dir := filepath.Join(t.TempDir(), "copy")
	n := len(w.log)
	where, err := s.FetchControlPlane(dir)
	if err != nil || !strings.Contains(where, vpsIP) {
		t.Fatalf("FetchControlPlane = %q, %v\n%s", where, err, strings.Join(w.log, "\n"))
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "netbird", "store.db")); string(b) != "the devices" {
		t.Errorf("the copy's database = %q", b)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "proxy", "caddy", "cert.pem")); string(b) != "cert" {
		t.Errorf("the copy's certificate = %q", b)
	}
	steps := w.logSince(n)
	stop := slices.Index(steps, "vps/controlplane: stop netbird-server")
	save := slices.IndexFunc(steps, func(l string) bool { return strings.Contains(l, ": save;") })
	start := slices.Index(steps, "vps/controlplane: start netbird-server")
	if stop < 0 || !(stop < save && save < start) || !w.running["vps/controlplane"] {
		t.Errorf("the server must be stopped for the copy and started after it:\n%s", strings.Join(steps, "\n"))
	}

	// A copy that fails still starts the server again, and leaves nothing behind that passes for one.
	w.failOnce = "vps/controlplane: compose --profile tools run"
	if _, err := s.FetchControlPlane(dir); err == nil || !w.running["vps/controlplane"] {
		t.Errorf("a failed copy: err = %v, running = %v", err, w.running["vps/controlplane"])
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Errorf("a failed copy left %s behind", dir)
	}

	// A server that was stopped is copied as it lies, left stopped, and reported.
	w.running["vps/controlplane"] = false
	n = len(w.log)
	_, err = s.FetchControlPlane(dir)
	var stopped *access.Stopped
	if !errors.As(err, &stopped) || w.running["vps/controlplane"] {
		t.Errorf("a stopped control plane: err = %v", err)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "netbird", "store.db")); string(b) != "the devices" {
		t.Errorf("its data wasn't copied: %q", b)
	}
	if steps := w.logSince(n); slices.Contains(steps, "vps/controlplane: start netbird-server") {
		t.Errorf("it was started:\n%s", strings.Join(steps, "\n"))
	}

	// On this box, the backup takes the control plane's volume: nothing to fetch.
	s2, w2, _ := setup(t)
	w2.dnsIP = homeIP
	if err := s2.Setup(selfHosted("homeserver")); err != nil {
		t.Fatal(err)
	}
	if where, err := s2.FetchControlPlane(dir); where != "" || err != nil {
		t.Errorf("with the control plane at home: %q, %v", where, err)
	}
}

// A VPS that can't be reached is a failed fetch that says why when this line's address changed:
// the server's firewall still has the old one.
func TestFetchSaysTheAddressChanged(t *testing.T) {
	s, _ := onVPS(t, "the devices")
	s.ConnectVPS = func(ip, user string) (remote.Host, func(), error) { return nil, nil, errors.New("i/o timeout") }
	dir := filepath.Join(t.TempDir(), "copy")
	_, err := s.FetchControlPlane(dir)
	if err == nil || strings.Contains(err.Error(), "public address changed") {
		t.Fatalf("with the address unchanged: %v", err)
	}
	if s.AddressChanged() != "" {
		t.Errorf("AddressChanged = %q", s.AddressChanged())
	}
	s.PublicIP = func() (string, error) { return "198.51.100.99", nil }
	_, err = s.FetchControlPlane(dir)
	for _, want := range []string{"i/o timeout", "changed from " + homeIP + " to 198.51.100.99", "hsctl controlplane setup"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("the error lacks %q: %v", want, err)
		}
	}
	if o := s.Overview(); !strings.Contains(o.AddressChanged, "198.51.100.99") {
		t.Errorf("the overview doesn't say it: %+v", o.AddressChanged)
	}
	if !strings.Contains(s.AddressChanged(), vpsIP) {
		t.Errorf("AddressChanged = %q", s.AddressChanged())
	}
}

// savedCopy gives the service a backup whose copy of the control plane holds db.
func savedCopy(t *testing.T, s *access.Service, db string) {
	t.Helper()
	dir := t.TempDir()
	itest.WriteFile(t, dir, "netbird/store.db", db)
	itest.WriteFile(t, dir, "proxy/caddy/cert.pem", "cert")
	s.Saved = func(string) (string, string, func(), error) { return dir, "2026-12-09T02:00:00Z", func() {}, nil }
}

// The control plane's data comes back from a backup onto its server: asked first when the server
// holds data, never with a new owner, and with what the server held left alone when the copy
// doesn't arrive whole.
func TestRestoreControlPlane(t *testing.T) {
	s, w := onVPS(t, "damaged")
	savedCopy(t, s, "the devices")

	// The server holds data: nothing is replaced until the word is typed.
	n := len(w.log)
	err := s.Restore(access.RestoreOptions{})
	var ce *infra.ConfirmError
	if !errors.As(err, &ce) || ce.Want != access.RestoreWord || w.dataAt["vps"] != "damaged" {
		t.Fatalf("unconfirmed: %v, data %q", err, w.dataAt["vps"])
	}
	if steps := w.logSince(n); slices.ContainsFunc(steps, func(l string) bool { return strings.Contains(l, ": stage;") || strings.Contains(l, "compose stop") }) {
		t.Fatalf("something was touched before it was confirmed:\n%s", strings.Join(steps, "\n"))
	}

	// A copy that breaks off leaves the server's data as it was.
	w.cutCopy = true
	if err := s.Restore(access.RestoreOptions{Confirm: access.RestoreWord}); err == nil || w.dataAt["vps"] != "damaged" {
		t.Fatalf("a copy that broke off: %v, data %q", err, w.dataAt["vps"])
	}
	w.cutCopy = false

	n = len(w.log)
	if err := s.Restore(access.RestoreOptions{Confirm: access.RestoreWord}); err != nil {
		t.Fatalf("%v\n%s", err, strings.Join(w.logSince(n), "\n"))
	}
	steps := w.logSince(n)
	if w.dataAt["vps"] != "the devices" || !w.running["vps/controlplane"] {
		t.Errorf("data = %q, running = %v", w.dataAt["vps"], w.running["vps/controlplane"])
	}
	if slices.ContainsFunc(steps, func(l string) bool { return strings.HasPrefix(l, "api POST /api/setup") }) {
		t.Errorf("a restore made a new owner:\n%s", strings.Join(steps, "\n"))
	}
	stop := slices.Index(steps, "vps/controlplane: compose stop")
	commit := slices.IndexFunc(steps, func(l string) bool { return strings.Contains(l, ": commit;") })
	up := slices.IndexFunc(steps, func(l string) bool { return strings.HasPrefix(l, "vps/controlplane: compose up") })
	if stop < 0 || !(stop < commit && commit < up) {
		t.Errorf("stopped, replaced, started — in that order:\n%s", strings.Join(steps, "\n"))
	}
	if kv := infraEnv(t, s.Repo); kv["NB_PAT"] != hsctlPAT {
		t.Errorf("hsctl's token was changed: %v", kv)
	}
}

// A server that was made anew holds nothing: the restore asks nothing and fills it, and a setup
// that would give it a new owner stops first and names the restore.
func TestRestoreOntoANewServer(t *testing.T) {
	s, w := onVPS(t, "the devices")
	// The backup's copy, as the nightly run keeps it.
	if _, err := s.FetchControlPlane(s.Repo.Path("backups", "staging", "controlplane")); err != nil {
		t.Fatal(err)
	}
	savedCopy(t, s, "the devices")
	// The server is new: no data, nothing running; the control plane it had refuses nothing yet
	// knows nothing either.
	w.dataAt["vps"], w.volume["vps"], w.running["vps/controlplane"] = "", false, false

	n := len(w.log)
	err := s.Setup(selfHosted("vps"))
	var ce *infra.ConfirmError
	if !errors.As(err, &ce) || ce.Want != access.AfreshWord || !strings.Contains(strings.Join(ce.Losses, " "), "hsctl controlplane restore") {
		t.Fatalf("a setup over an empty server with a backup to restore: %v", err)
	}
	if steps := w.logSince(n); slices.ContainsFunc(steps, func(l string) bool {
		return strings.HasPrefix(l, "api POST /api/setup") || strings.HasPrefix(l, "vps/controlplane: compose up")
	}) {
		t.Fatalf("the empty server was started:\n%s", strings.Join(steps, "\n"))
	}

	n = len(w.log)
	if err := s.Restore(access.RestoreOptions{}); err != nil {
		t.Fatalf("%v\n%s", err, strings.Join(w.logSince(n), "\n"))
	}
	if w.dataAt["vps"] != "the devices" || !w.running["vps/controlplane"] {
		t.Errorf("data = %q, running = %v", w.dataAt["vps"], w.running["vps/controlplane"])
	}
	if steps := w.logSince(n); slices.ContainsFunc(steps, func(l string) bool { return strings.HasPrefix(l, "api POST /api/setup") }) {
		t.Errorf("a restore made a new owner:\n%s", strings.Join(steps, "\n"))
	}
	if s.LoadState().Unfinished {
		t.Error("the setup counts as unfinished after a restore")
	}
}

// Restore refuses where there is nothing of a VPS's to put back.
func TestRestoreRefusals(t *testing.T) {
	s, w, _ := setup(t)
	if err := s.Restore(access.RestoreOptions{}); err == nil || !strings.Contains(err.Error(), "no control plane of your own") {
		t.Errorf("without remote access: %v", err)
	}
	w.dnsIP = homeIP
	if err := s.Setup(selfHosted("homeserver")); err != nil {
		t.Fatal(err)
	}
	if err := s.Restore(access.RestoreOptions{}); err == nil || !strings.Contains(err.Error(), "hsctl backup restore") {
		t.Errorf("with the control plane at home: %v", err)
	}

	s, w = onVPS(t, "the devices")
	savedCopy(t, s, "the devices")
	if err := os.Remove(s.Repo.Path("controlplane", ".env")); err != nil {
		t.Fatal(err)
	}
	n := len(w.log)
	if err := s.Restore(access.RestoreOptions{Confirm: access.RestoreWord}); err == nil || !strings.Contains(err.Error(), "encryption key") {
		t.Errorf("without the key: %v", err)
	}
	if len(w.logSince(n)) != 0 {
		t.Errorf("something was done without the key:\n%s", strings.Join(w.logSince(n), "\n"))
	}
}

// The copy the nightly backup keeps is root's. A setup run without sudo can't look into it, and
// takes it to be there: it must not start an empty server afresh because it couldn't see the copy.
func TestSetupOverAnEmptyServerWithACopyItCannotRead(t *testing.T) {
	s, w := onVPS(t, "the devices")
	dir := s.Repo.Path("backups", "staging", "controlplane")
	if _, err := s.FetchControlPlane(dir); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0700) })
	w.dataAt["vps"], w.volume["vps"], w.running["vps/controlplane"] = "", false, false

	n := len(w.log)
	err := s.Setup(selfHosted("vps"))
	var ce *infra.ConfirmError
	if !errors.As(err, &ce) || ce.Want != access.AfreshWord || !strings.Contains(strings.Join(ce.Losses, " "), "hsctl controlplane restore") {
		t.Fatalf("a setup over an empty server with a copy it can't read: %v", err)
	}
	if steps := w.logSince(n); slices.ContainsFunc(steps, func(l string) bool {
		return strings.HasPrefix(l, "api POST /api/setup") || strings.HasPrefix(l, "vps/controlplane: compose up")
	}) {
		t.Fatalf("the empty server was started:\n%s", strings.Join(steps, "\n"))
	}
}

// A finished control plane isn't given another public name unasked: every device is set to the
// old one. Nothing is changed until the operator typed the word for it.
func TestRenamingAFinishedControlPlaneAsksFirst(t *testing.T) {
	s, w := onVPS(t, "the devices")
	o := selfHosted("vps")
	o.Domain = "vpn.example.com"
	n := len(w.log)
	err := s.Setup(o)
	var ce *infra.ConfirmError
	if !errors.As(err, &ce) || ce.Want != access.RenameWord || !strings.Contains(strings.Join(ce.Losses, " "), "netbird.example.com to vpn.example.com") {
		t.Fatalf("a setup under another name: %v", err)
	}
	if steps := w.logSince(n); slices.ContainsFunc(steps, func(l string) bool {
		return strings.HasPrefix(l, "apply ") || strings.Contains(l, "compose")
	}) {
		t.Fatalf("something was changed before the name was confirmed:\n%s", strings.Join(steps, "\n"))
	}
	if got := s.Store.Load().NetBirdDomain; got != "netbird.example.com" {
		t.Errorf("the name was saved unasked: %s", got)
	}
	// The same name again asks nothing.
	if err := s.Setup(selfHosted("vps")); err != nil {
		t.Fatalf("a setup under the name it has: %v", err)
	}
	o.Confirm = access.RenameWord
	n = len(w.log)
	if err := s.Setup(o); errors.As(err, &ce) {
		t.Fatalf("confirmed, it still asks: %v\n%s", err, strings.Join(w.logSince(n), "\n"))
	}
	if got := s.Store.Load().NetBirdDomain; got != "vpn.example.com" {
		t.Errorf("confirmed, the name is %s", got)
	}
}

// hsctl's token was renewed after the backup's copy was taken: the database that comes back only
// knows the token hsctl had then. The copy carries it, and the restore goes through with it —
// no new owner, and no token to make by hand.
func TestRestoreACopyOlderThanTheToken(t *testing.T) {
	s, w := onVPS(t, "the devices")
	copyDir := s.Repo.Path("backups", "staging", "controlplane")
	if _, err := s.FetchControlPlane(copyDir); err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(itest.ReadFile(filepath.Join(copyDir, "hsctl-token"))); got != hsctlPAT {
		t.Fatalf("the copy carries the token %q", got)
	}
	s.Saved = func(string) (string, string, func(), error) { return copyDir, "2026-12-09T02:00:00Z", func() {}, nil }
	// Renewed since: the token hsctl has now is one the copy's database never saw.
	const renewed = "nbp_renewedAfterTheCopyWasTaken012345"
	if err := s.SetToken(access.NetBird, renewed); err != nil {
		t.Fatal(err)
	}
	w.badToken = renewed
	w.dataAt["vps"], w.volume["vps"], w.running["vps/controlplane"] = "", false, false

	n := len(w.log)
	if err := s.Restore(access.RestoreOptions{}); err != nil {
		t.Fatalf("%v\n%s", err, strings.Join(w.logSince(n), "\n"))
	}
	if steps := w.logSince(n); slices.ContainsFunc(steps, func(l string) bool { return strings.HasPrefix(l, "api POST /api/setup") }) {
		t.Errorf("the restore made a new owner:\n%s", strings.Join(steps, "\n"))
	}
	if kv := infraEnv(t, s.Repo); kv["NB_PAT"] != hsctlPAT {
		t.Errorf("hsctl's token after the restore: %v", kv["NB_PAT"])
	}
	if s.LoadState().Unfinished || !w.running["vps/controlplane"] {
		t.Error("the restore didn't finish")
	}
}
