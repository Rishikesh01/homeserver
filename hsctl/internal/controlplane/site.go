package controlplane

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Rishikesh01/homeserver/hsctl/internal/envfile"
	"github.com/Rishikesh01/homeserver/hsctl/internal/fsutil"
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
func (s *Site) Deploy(o Options, setupToken bool) error {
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
	return s.compose(nil, w, "--profile", "tools", "run", "--rm", "-T", "data", "tar -C /data -cf - netbird proxy")
}

// Import replaces the control plane's data on this machine with a stream Export wrote.
func (s *Site) Import(r io.Reader) error {
	return s.compose(r, s.Out, "--profile", "tools", "run", "--rm", "-T", "data",
		"find /data/netbird /data/proxy -mindepth 1 -delete && tar -C /data -xf -")
}

// CopyTo moves the data to another site: stopped here, replaced there.
func (s *Site) CopyTo(to *Site) error {
	pr, pw := io.Pipe()
	done := make(chan error, 1)
	go func() {
		err := to.Import(pr)
		// An import that gave up must not leave the export blocked on a pipe nobody reads: over
		// SSH that command would never return.
		_, _ = io.Copy(io.Discard, pr)
		done <- err
	}()
	err := s.Export(pw)
	_ = pw.CloseWithError(err)
	if ierr := <-done; err == nil {
		err = ierr
	}
	return err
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
