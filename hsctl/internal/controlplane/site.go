package controlplane

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Rishikesh01/homeserver/hsctl/internal/envfile"
	"github.com/Rishikesh01/homeserver/hsctl/internal/fsutil"
	"github.com/Rishikesh01/homeserver/hsctl/internal/layout"
	"github.com/Rishikesh01/homeserver/hsctl/internal/remote"
)

// Gateway is the gateway of the bundle's Docker network (fixed in its compose file). Connections
// that reach the admin listener from the machine itself (hsctl, through Docker's port forward)
// arrive from it.
const Gateway = "172.31.213.1"

// Site is the bundle on one machine: the homeserver, or a VPS.
type Site struct {
	Host remote.Host
	// Source is the repo's controlplane/ folder: the compose file and Caddyfile every machine
	// runs, and where this box keeps the rendered config.yaml and .env.
	Source string
	// Remote is set for a VPS: the bundle's folder there is a copy hsctl pushes, not Source.
	Remote bool
	// Admin is where the admin listener answers on the machine itself (host:port).
	Admin    string
	Out, Err io.Writer
}

// bundleFiles are the tracked files every machine needs.
var bundleFiles = []string{"docker-compose.yml", "Caddyfile"}

// Deploy renders the bundle's settings for this site and puts the bundle on its machine, with the
// setup call's admin token switched on or off (on only while the owner is being made; the server
// reads it at start).
//
// The secrets are made on the first Deploy anywhere and are the same ever after, so the database
// stays readable wherever it moves. This box always keeps them in Source's .env, also while the
// bundle runs on a VPS: that copy is what backups hold and what a later move starts from.
//
// A machine that already holds a control plane's database is never given new secrets: without
// the key in Source's .env, Deploy refuses (ErrKeyMissing).
func (s *Site) Deploy(o Options, setupToken bool) error {
	if err := s.keyFits(); err != nil {
		return err
	}
	dir := s.Source
	if s.Remote {
		tmp, err := os.MkdirTemp("", "hsctl-controlplane-")
		if err != nil {
			return err
		}
		defer os.RemoveAll(tmp)
		if b, err := os.ReadFile(filepath.Join(s.Source, ".env")); err == nil {
			if err := fsutil.WritePrivate(filepath.Join(tmp, ".env"), string(b)); err != nil {
				return err
			}
		}
		dir = tmp
	}
	if err := Write(dir, o); err != nil {
		return err
	}
	if err := SetSetupToken(dir, setupToken); err != nil {
		return err
	}
	if !s.Remote {
		return nil // Source is the folder it runs from
	}
	rendered, err := envfile.Read(filepath.Join(dir, ".env"))
	if err != nil {
		return err
	}
	for _, k := range []string{keyAuthSecret, keyStoreKey, keyCookieKey} {
		if err := envfile.Upsert(filepath.Join(s.Source, ".env"), k, rendered[k]); err != nil {
			return err
		}
	}
	files := map[string]string{}
	for _, name := range []string{"config.yaml", ".env"} {
		b, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			return err
		}
		files[name] = string(b)
	}
	for _, name := range bundleFiles {
		b, err := os.ReadFile(filepath.Join(s.Source, name))
		if err != nil {
			return err
		}
		files[name] = string(b)
	}
	// Only there when the public listener keeps to several named addresses. One left on the
	// machine from before is harmless: .env no longer names it.
	if b, err := os.ReadFile(filepath.Join(dir, BindOverlay)); err == nil {
		files[BindOverlay] = string(b)
	}
	return s.Host.Write(Folder, files)
}

// ErrKeyMissing is Deploy refusing to make new secrets for a machine that already holds a control
// plane's data: the database there was encrypted with a key this box no longer has.
var ErrKeyMissing = errors.New("the control plane's encryption key is missing")

// HasData reports whether the control plane's database volume exists on the site's machine.
func (s *Site) HasData() bool {
	return s.Host.Docker(Folder, nil, io.Discard, io.Discard, "volume", "inspect", layout.NetBirdVolume) == nil
}

// keyFits refuses to render the bundle when Source's .env has no encryption key while the machine
// already holds a control plane's database: Write would make a new key, and with it that database
// could never be read again (on a VPS the new .env would also replace the only other copy of the
// old key).
func (s *Site) keyFits() error {
	if Bootstrapped(s.Source) || !s.HasData() {
		return nil
	}
	where := "Put that file back from a backup (every snapshot taken since remote access was set up holds it)"
	if s.Remote {
		where += ", or copy it from the server (~/homeserver/" + Folder + "/.env on " + s.Host.Name() + ")"
	}
	return fmt.Errorf("%w: %s holds a control plane's database, but %s, which keeps the key that database is encrypted with "+
		"(%s), is gone or has no key in it. A new key would make the database unreadable for good, so nothing was changed. %s, then run this again",
		ErrKeyMissing, s.Host.Name(), filepath.Join(s.Source, ".env"), keyStoreKey, where)
}

func (s *Site) compose(stdin io.Reader, stdout io.Writer, args ...string) error {
	if err := s.Host.Docker(Folder, stdin, stdout, s.Err, append([]string{"compose"}, args...)...); err != nil {
		return fmt.Errorf("docker compose %s on %s: %w", args[0], s.Host.Name(), err)
	}
	return nil
}

// Up starts the bundle (or recreates what changed).
func (s *Site) Up() error {
	return s.compose(nil, s.Out, "up", "-d", "--quiet-pull", "--remove-orphans")
}

// RetryCertificate restarts the bundle's proxy, so it asks for its certificate again now. After
// failed attempts (the router's forward wasn't there yet, say) Caddy waits longer and longer
// before the next one: ten minutes after a few, hours after more.
func (s *Site) RetryCertificate() error { return s.compose(nil, s.Out, "restart", "nb-proxy") }

// Pull downloads the bundle's images without starting anything.
func (s *Site) Pull() error { return s.compose(nil, s.Out, "pull", "--quiet") }

// Stop stops the bundle's containers and keeps them, with their data: Up brings it back as it was.
func (s *Site) Stop() error { return s.compose(nil, s.Out, "stop") }

// Remove deletes the bundle's containers AND its data on this machine.
func (s *Site) Remove() error {
	return s.compose(nil, s.Out, "down", "-v", "--remove-orphans")
}

// Running reports whether the server's container is running.
func (s *Site) Running() bool {
	var out bytes.Buffer
	if err := s.Host.Docker(Folder, nil, &out, io.Discard, "inspect", "-f", "{{.State.Running}}", "netbird-server"); err != nil {
		return false
	}
	return strings.TrimSpace(out.String()) == "true"
}

// Export writes the control plane's data (its database, and the public certificate) to w as a tar
// stream. The server must be stopped: it's a copy of files a running database would be changing.
func (s *Site) Export(w io.Writer) error {
	return s.data(nil, w, "tar -C /data -cf - --exclude "+incoming+" netbird proxy")
}

// Databases are the SQLite databases the control plane writes (each with its journals: store.db,
// store.db-wal, …): the devices and their keys, the logins, the event and access logs. What else
// is in its volume is reference data it downloads again.
var Databases = []string{"store.db", "idp.db", "events.db", "access_logs.db"}

// The folders of a saved copy (SaveTo, RestoreFrom), and of the stream Export writes.
const (
	savedDBs   = "netbird" // the databases
	savedProxy = "proxy"   // the public certificate
)

// saveScript is what the data container runs to write a copy of the databases and the certificate
// as a tar stream: Export without the reference data, which is tens of megabytes.
var saveScript = `: save; set -e; cd /data; set --
for f in ` + dbGlobs() + `; do if [ -e "$f" ]; then set -- "$@" "$f"; fi; done
if [ $# -eq 0 ]; then echo "the control plane has no database" >&2; exit 1; fi
tar -cf - --exclude ` + incoming + ` "$@" ` + savedProxy

func dbGlobs() string {
	var g []string
	for _, db := range Databases {
		g = append(g, savedDBs+"/"+db+"*")
	}
	return strings.Join(g, " ")
}

// scripter is a machine that runs a shell script in a project folder as one command of its own
// (remote.SSH): what the script arranges for its end happens there even when the connection that
// started it is cut.
type scripter interface {
	Script(dir, script string, stdin io.Reader, stdout, stderr io.Writer) error
}

// SaveTo copies the control plane's databases and its certificate from the site's machine into
// dir (emptied first), as dir/netbird and dir/proxy: what a backup keeps of a control plane that
// runs on a VPS, and what RestoreFrom puts back.
//
// A database copied while the server writes it can be torn, so the server is stopped for the
// copy — a few seconds; devices that are connected to each other stay so — and started again
// whatever happens: on a VPS the stop, the copy and the start are one script that runs there, so
// that a connection that drops in the middle doesn't leave the VPN's control plane down. A server
// that was stopped already is left stopped.
func (s *Site) SaveTo(dir string) error {
	if err := os.RemoveAll(dir); err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	pr, pw := io.Pipe()
	done := make(chan error, 1)
	go func() {
		err := unpackSaved(pr, dir)
		_, _ = io.Copy(io.Discard, pr) // never leave the sender blocked on a pipe nobody reads
		done <- err
	}()
	err := s.save(pw)
	_ = pw.CloseWithError(err)
	if uerr := <-done; err == nil {
		err = uerr
	}
	if err == nil && len(savedFiles(filepath.Join(dir, savedDBs))) == 0 {
		err = errors.New("the copy holds no database")
	}
	if err != nil {
		_ = os.RemoveAll(dir)
		return fmt.Errorf("copying the control plane's data from %s: %w", s.Host.Name(), err)
	}
	return nil
}

func (s *Site) save(w io.Writer) error {
	if sh, ok := s.Host.(scripter); ok {
		script := `trap '' HUP PIPE
if [ "$(docker inspect -f '{{.State.Running}}' ` + layout.NetBirdServer + ` 2>/dev/null)" = true ]; then
  trap 'docker start ` + layout.NetBirdServer + ` >/dev/null 2>&1' EXIT
  docker stop ` + layout.NetBirdServer + ` >/dev/null
fi
docker compose --profile tools run --rm -T data ` + remote.Quote(saveScript)
		var errb bytes.Buffer
		if err := sh.Script(Folder, script, nil, w, &errb); err != nil {
			if msg := strings.TrimSpace(errb.String()); msg != "" {
				return fmt.Errorf("%w: %s", err, msg)
			}
			return err
		}
		return nil
	}
	if s.Running() {
		if err := s.Host.Docker(Folder, nil, io.Discard, s.Err, "stop", layout.NetBirdServer); err != nil {
			return fmt.Errorf("stopping the control plane on %s: %w", s.Host.Name(), err)
		}
		defer func() {
			if err := s.Host.Docker(Folder, nil, io.Discard, s.Err, "start", layout.NetBirdServer); err != nil {
				fmt.Fprintf(s.Err, "WARNING: the control plane on %s was stopped for its backup and didn't start again (%v). Start it: hsctl controlplane setup\n", s.Host.Name(), err)
			}
		}()
	}
	return s.data(nil, w, saveScript)
}

// unpackSaved writes the stream saveScript made into dir. The stream comes from a machine on the
// internet: nothing in it is written outside dir, and nothing but plain files and folders.
func unpackSaved(r io.Reader, dir string) error {
	tr := tar.NewReader(r)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return fmt.Errorf("the copy broke off: %w", err)
		}
		name := filepath.Clean(filepath.FromSlash(h.Name))
		top, _, _ := strings.Cut(name, string(filepath.Separator))
		if !filepath.IsLocal(name) || (top != savedDBs && top != savedProxy) {
			return fmt.Errorf("the copy holds %q, which isn't part of a control plane's data", h.Name)
		}
		path := filepath.Join(dir, name)
		switch h.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(path, 0700); err != nil {
				return err
			}
		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
				return err
			}
			f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
			if err != nil {
				return err
			}
			n, err := io.Copy(f, tr)
			if cerr := f.Close(); err == nil {
				err = cerr
			}
			if err == nil && n != h.Size {
				err = fmt.Errorf("%s came short", h.Name)
			}
			if err != nil {
				return err
			}
		default:
			return fmt.Errorf("the copy holds %q, which is neither a file nor a folder", h.Name)
		}
	}
}

// savedFiles are the files right in dir.
func savedFiles(dir string) []string {
	var out []string
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if e.Type().IsRegular() {
			out = append(out, e.Name())
		}
	}
	return out
}

// HasSaved reports whether dir holds a copy SaveTo made: the main database is there.
func HasSaved(dir string) bool {
	st, err := os.Stat(filepath.Join(dir, savedDBs, Databases[0]))
	return err == nil && st.Mode().IsRegular() && st.Size() > 0
}

// MayHaveSaved is HasSaved for whoever must not go on when a copy exists: a folder that can't be
// looked into — the backup made it as root, and this run isn't — counts as holding one.
func MayHaveSaved(dir string) (may, unseen bool) {
	if HasSaved(dir) {
		return true, false
	}
	_, err := os.Stat(filepath.Join(dir, savedDBs, Databases[0]))
	unseen = errors.Is(err, fs.ErrPermission)
	return unseen, unseen
}

// RestoreFrom replaces the control plane's data on this machine with the copy in dir (SaveTo's).
// The server must be stopped. What is there stays until the whole copy has arrived beside it.
func (s *Site) RestoreFrom(dir string) error {
	if !HasSaved(dir) {
		return fmt.Errorf("%s holds no copy of a control plane's database", dir)
	}
	pr, pw := io.Pipe()
	go func() { _ = pw.CloseWithError(packSaved(pw, dir)) }()
	err := s.Import(pr)
	_, _ = io.Copy(io.Discard, pr)
	return err
}

// packSaved writes dir's copy as the stream Import takes: netbird/ and proxy/, both always there.
func packSaved(w io.Writer, dir string) error {
	tw := tar.NewWriter(w)
	for _, top := range []string{savedDBs, savedProxy} {
		if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeDir, Name: top + "/", Mode: 0700, ModTime: time.Now()}); err != nil {
			return err
		}
		root := filepath.Join(dir, top)
		if _, err := os.Stat(root); os.IsNotExist(err) {
			continue // a copy without a certificate: the proxy asks for a new one
		}
		err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
			if err != nil || path == root {
				return err
			}
			rel, _ := filepath.Rel(dir, path)
			info, err := d.Info()
			if err != nil {
				return err
			}
			switch {
			case d.IsDir():
				return tw.WriteHeader(&tar.Header{Typeflag: tar.TypeDir, Name: filepath.ToSlash(rel) + "/", Mode: 0700, ModTime: info.ModTime()})
			case info.Mode().IsRegular():
				if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: filepath.ToSlash(rel), Mode: 0600, Size: info.Size(), ModTime: info.ModTime()}); err != nil {
					return err
				}
				f, err := os.Open(path)
				if err != nil {
					return err
				}
				defer f.Close()
				_, err = io.Copy(tw, f)
				return err
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	return tw.Close()
}

// incoming is the folder in each of the two data volumes that a copy is unpacked into before it
// takes the place of what is there.
const incoming = ".hsctl-incoming"

// The scripts the data container runs to take a copy in. (Each check ends the script by itself:
// under set -e a failing "a && b" does not, when it is a that fails.) The stream is unpacked beside the data
// that is there (stage); only once all of it has arrived does it take that data's place (commit).
// Each starts with its name.
const (
	stageScript = `: stage; set -e
in=/data/netbird/` + incoming + `; pin=/data/proxy/` + incoming + `
rm -rf "$in" "$pin"
mkdir -p "$in"
tar -C "$in" -xf -
test -d "$in/netbird" || { echo "the copy has no netbird/ folder: it is not a control plane's data" >&2; exit 1; }
test -d "$in/proxy" || { echo "the copy has no proxy/ folder: it is not a control plane's data" >&2; exit 1; }
cp -a "$in/proxy" "$pin"
rm -rf "$in/proxy"`
	commitScript = `: commit; set -e
in=/data/netbird/` + incoming + `; pin=/data/proxy/` + incoming + `
test -d "$in/netbird" || { echo "nothing whole was unpacked to take the data's place" >&2; exit 1; }
test -d "$pin" || { echo "nothing whole was unpacked to take the data's place" >&2; exit 1; }
find /data/netbird -mindepth 1 -maxdepth 1 ! -name ` + incoming + ` -exec rm -rf {} +
find /data/proxy -mindepth 1 -maxdepth 1 ! -name ` + incoming + ` -exec rm -rf {} +
find "$in/netbird" -mindepth 1 -maxdepth 1 -exec mv {} /data/netbird/ \;
find "$pin" -mindepth 1 -maxdepth 1 -exec mv {} /data/proxy/ \;
rm -rf "$in" "$pin"`
	discardScript = `: discard; rm -rf /data/netbird/` + incoming + ` /data/proxy/` + incoming
)

// data runs a script in the bundle's data container, which has both data volumes under /data.
func (s *Site) data(stdin io.Reader, stdout io.Writer, script string) error {
	return s.compose(stdin, stdout, "--profile", "tools", "run", "--rm", "-T", "data", script)
}

// stage unpacks a stream Export wrote beside the data on this machine, which it leaves alone.
func (s *Site) stage(r io.Reader) error { return s.data(r, s.Out, stageScript) }

// commit has what stage unpacked take the place of the data on this machine.
func (s *Site) commit() error { return s.data(nil, s.Out, commitScript) }

// discard drops what stage unpacked.
func (s *Site) discard() { _ = s.data(nil, io.Discard, discardScript) }

// Import replaces the control plane's data on this machine with a stream Export wrote. What is
// there stays until the whole stream has been unpacked beside it: a stream that breaks off leaves
// the machine's data as it was.
func (s *Site) Import(r io.Reader) error {
	if err := s.stage(r); err != nil {
		s.discard()
		return err
	}
	return s.commit()
}

// CopyTo moves the data to another site: stopped here, replaced there — and there only once the
// export has ended well and all of it is unpacked. Until then, and when either fails, the other
// site's data is as it was.
func (s *Site) CopyTo(to *Site) error {
	pr, pw := io.Pipe()
	done := make(chan error, 1)
	go func() {
		err := to.stage(pr)
		// A stage that gave up must not leave the export blocked on a pipe nobody reads: over
		// SSH that command would never return.
		_, _ = io.Copy(io.Discard, pr)
		done <- err
	}()
	err := s.Export(pw)
	_ = pw.CloseWithError(err)
	if ierr := <-done; err == nil {
		err = ierr
	}
	if err != nil {
		to.discard()
		return err
	}
	return to.commit()
}

// API is the site's REST API, reached through its machine (so over SSH for a VPS: the admin
// listener is never open to the internet).
func (s *Site) API() *Client {
	return &Client{AdminURL: "http://" + s.Admin, HTTP: &http.Client{Timeout: 20 * time.Second,
		Transport: &http.Transport{DialContext: func(context.Context, string, string) (net.Conn, error) {
			return s.Host.Dial(s.Admin)
		}}}}
}

// Bootstrapped reports whether Source's settings were ever rendered: the secrets exist.
func Bootstrapped(source string) bool {
	kv, err := envfile.Read(filepath.Join(source, ".env"))
	return err == nil && kv[keyStoreKey] != ""
}

// Peers counts the devices the control plane knows.
func (c *Client) Peers(token string) (int, error) {
	var peers []struct {
		ID string `json:"id"`
	}
	if err := c.api(token, http.MethodGet, "/api/peers", &peers); err != nil {
		return 0, err
	}
	return len(peers), nil
}

// ErrNoToken is the API refusing hsctl's token.
var ErrNoToken = errors.New("NetBird refused hsctl's token")

// CheckToken reports whether token is accepted.
func (c *Client) CheckToken(token string) error {
	var users []struct{}
	err := c.api(token, http.MethodGet, "/api/users", &users)
	// The status itself, not its digits somewhere in the answer: an outage isn't a refused token.
	// NetBird answers 401 to a token it can't read, and 404 "invalid token: pat … not found" to
	// one it doesn't know: one that was deleted, or another control plane's.
	var status *StatusError
	if errors.As(err, &status) && (status.Code == http.StatusUnauthorized ||
		status.Code == http.StatusNotFound && strings.Contains(status.Body, "invalid token")) {
		return ErrNoToken
	}
	return err
}

// OwnerID finds the account's owner: the person NetBird's setup call made.
func (c *Client) OwnerID(token string) (string, error) {
	var users []struct {
		ID      string `json:"id"`
		Role    string `json:"role"`
		Service bool   `json:"is_service_user"`
	}
	if err := c.api(token, http.MethodGet, "/api/users", &users); err != nil {
		return "", err
	}
	for _, u := range users {
		if u.Role == "owner" && !u.Service {
			return u.ID, nil
		}
	}
	return "", errors.New("the control plane has no owner account")
}

// RemovePeer deletes the device called name, if there is one, and reports whether it did.
func (c *Client) RemovePeer(token, name string) (bool, error) {
	var peers []struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	}
	if err := c.api(token, http.MethodGet, "/api/peers", &peers); err != nil {
		return false, err
	}
	removed := false
	for _, p := range peers {
		if p.Name == name {
			if err := c.api(token, http.MethodDelete, "/api/peers/"+p.ID, nil); err != nil {
				return removed, err
			}
			removed = true
		}
	}
	return removed, nil
}
