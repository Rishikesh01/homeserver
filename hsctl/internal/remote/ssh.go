package remote

import (
	"archive/tar"
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/Rishikesh01/homeserver/hsctl/internal/fsutil"
	"golang.org/x/crypto/ssh"
)

// Keys is where hsctl keeps its SSH identity and the servers' pinned host keys: a folder only the
// repo's owner can read (infra/state/ssh). It isn't in backups; with the key lost, the provider's
// own console is the way onto the server.
type Keys struct {
	Dir string
}

const keyFile = "id_ed25519"

// Public returns hsctl's public key in OpenSSH format, making the key pair on first use.
func (k Keys) Public() (string, error) {
	signer, err := k.signer()
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(signer.PublicKey()))) + " hsctl", nil
}

func (k Keys) signer() (ssh.Signer, error) {
	path := filepath.Join(k.Dir, keyFile)
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		if err := fsutil.MkdirAllOwned(k.Dir, 0700); err != nil {
			return nil, err
		}
		_, priv, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			return nil, err
		}
		block, err := ssh.MarshalPrivateKey(priv, "hsctl")
		if err != nil {
			return nil, err
		}
		b = pem.EncodeToMemory(block)
		if err := fsutil.WritePrivate(path, string(b)); err != nil {
			return nil, err
		}
	} else if err != nil {
		return nil, err
	}
	return ssh.ParsePrivateKey(b)
}

// hostKey pins a server's host key at the first connection and insists on it afterwards. The
// first connection is to a server hsctl created moments ago at an address the provider returned.
func (k Keys) hostKey(addr string) ssh.HostKeyCallback {
	path := k.hostKeyPath(addr)
	return func(_ string, _ net.Addr, key ssh.PublicKey) error {
		got := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key)))
		want, err := os.ReadFile(path)
		if errors.Is(err, os.ErrNotExist) {
			return fsutil.WritePrivate(path, got+"\n")
		}
		if err != nil {
			return err
		}
		if strings.TrimSpace(string(want)) != got {
			return fmt.Errorf("the server at %s isn't the one hsctl set up: its SSH host key changed. "+
				"If you rebuilt it on purpose, delete %s and try again", addr, path)
		}
		return nil
	}
}

// Pinned returns the fingerprint (SHA256:…) of the host key pinned for the server at addr (host
// or host:port) and which of the machine's keys it is, as sshd names its key files (ecdsa,
// ed25519, rsa); both "" when none is pinned. It's what the operator compares with the machine's
// own, since the first connection takes the key on trust — and a machine has one key of each
// kind, with a fingerprint each.
func (k Keys) Pinned(addr string) (fingerprint, kind string) {
	b, err := os.ReadFile(k.hostKeyPath(addr))
	if err != nil {
		return "", ""
	}
	key, _, _, _, err := ssh.ParseAuthorizedKey(b)
	if err != nil {
		return "", ""
	}
	switch t := key.Type(); {
	case t == ssh.KeyAlgoED25519:
		kind = "ed25519"
	case strings.HasPrefix(t, "ecdsa-"):
		kind = "ecdsa"
	case t == ssh.KeyAlgoRSA:
		kind = "rsa"
	}
	return ssh.FingerprintSHA256(key), kind
}

// Forget drops the pinned host key for the server at addr (host or host:port): the server there
// is gone, and a new one may get the same address.
func (k Keys) Forget(addr string) { _ = os.Remove(k.hostKeyPath(addr)) }

// hostKeyPath is the file the pinned key of the server at addr (host or host:port) is kept in.
// The port is part of it: behind one public address, each forwarded port is another machine. On
// port 22 the file is named for the host alone, as it was before ports were told apart.
func (k Keys) hostKeyPath(addr string) string {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		host, port = addr, "22"
	}
	name := host
	if port != "22" {
		name += "_port" + port
	}
	return filepath.Join(k.Dir, "host-"+strings.NewReplacer(":", "_", "/", "_").Replace(name)+".pub")
}

// SSH is a server reached over SSH. Project folders live under Base in the login user's home.
type SSH struct {
	Addr string // host:port
	User string
	Base string // e.g. "homeserver": projects are ~/homeserver/<dir>
	Keys Keys

	mu     sync.Mutex
	client *ssh.Client
}

// Connect opens the connection, retrying until timeout: a new server takes a minute to boot.
func (s *SSH) Connect(timeout time.Duration) error {
	signer, err := s.Keys.signer()
	if err != nil {
		return err
	}
	cfg := &ssh.ClientConfig{User: s.User, Auth: []ssh.AuthMethod{ssh.PublicKeys(signer)},
		HostKeyCallback: s.Keys.hostKey(s.Addr), Timeout: 10 * time.Second}
	deadline := time.Now().Add(timeout)
	for {
		c, err := ssh.Dial("tcp", s.Addr, cfg)
		if err == nil {
			s.mu.Lock()
			s.client = c
			s.mu.Unlock()
			go s.forgetWhenCut(c)
			return nil
		}
		// A changed host key never gets better by waiting.
		if strings.Contains(err.Error(), "host key changed") || time.Now().After(deadline) {
			return fmt.Errorf("SSH to %s@%s: %w", s.User, s.Addr, err)
		}
		time.Sleep(3 * time.Second)
	}
}

// forgetWhenCut drops a connection once it has ended — sshd restarted, the machine rebooted, the
// line dropped — so that the next call makes a new one (conn). Kept, it would fail everything that
// follows with a bare "EOF", the cleanup after a failed move included, even with the server back.
func (s *SSH) forgetWhenCut(c *ssh.Client) {
	_ = c.Wait()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.client == c {
		s.client = nil
	}
}

// Close ends the connection.
func (s *SSH) Close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.client != nil {
		_ = s.client.Close()
		s.client = nil
	}
}

func (s *SSH) conn() (*ssh.Client, error) {
	s.mu.Lock()
	c := s.client
	s.mu.Unlock()
	if c != nil {
		return c, nil
	}
	if err := s.Connect(30 * time.Second); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.client == nil {
		return nil, fmt.Errorf("SSH to %s@%s: the connection was cut as soon as it was made", s.User, s.Addr)
	}
	return s.client, nil
}

func (s *SSH) Name() string {
	host, _, _ := net.SplitHostPort(s.Addr)
	return "the server at " + host
}

// Run runs a shell script on the server.
func (s *SSH) Run(script string, stdin io.Reader, stdout, stderr io.Writer) error {
	c, err := s.conn()
	if err != nil {
		return err
	}
	sess, err := c.NewSession()
	if err != nil {
		return err
	}
	defer sess.Close()
	sess.Stdin, sess.Stdout, sess.Stderr = stdin, stdout, stderr
	if err := sess.Run(script); err != nil {
		return fmt.Errorf("on %s: %w", s.Name(), err)
	}
	return nil
}

// Output runs a script and returns what it printed; its errors carry what it wrote to stderr.
func (s *SSH) Output(script string) (string, error) {
	var out, errb bytes.Buffer
	if err := s.Run(script, nil, &out, &errb); err != nil {
		if msg := strings.TrimSpace(errb.String()); msg != "" {
			return out.String(), fmt.Errorf("%w: %s", err, msg)
		}
		return out.String(), err
	}
	return out.String(), nil
}

func (s *SSH) folder(dir string) string { return filepath.ToSlash(filepath.Join(s.Base, dir)) }

func (s *SSH) Write(dir string, files map[string]string) error {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, name := range sortedNames(files) {
		content := files[name]
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0600, Size: int64(len(content)), ModTime: time.Now()}); err != nil {
			return err
		}
		if _, err := tw.Write([]byte(content)); err != nil {
			return err
		}
	}
	if err := tw.Close(); err != nil {
		return err
	}
	d := Quote(s.folder(dir))
	var errb bytes.Buffer
	// umask first: the files hold secrets from the moment they exist.
	if err := s.Run("umask 077 && mkdir -p "+d+" && tar -xf - -C "+d, &buf, io.Discard, &errb); err != nil {
		return fmt.Errorf("%w: %s", err, strings.TrimSpace(errb.String()))
	}
	return nil
}

func (s *SSH) Docker(dir string, stdin io.Reader, stdout, stderr io.Writer, args ...string) error {
	return s.Run("cd "+Quote(s.folder(dir))+" && docker "+QuoteAll(args...), stdin, stdout, stderr)
}

func (s *SSH) Dial(addr string) (net.Conn, error) {
	c, err := s.conn()
	if err != nil {
		return nil, err
	}
	return c.Dial("tcp", addr)
}

func (s *SSH) VPNAddr() (string, error) {
	out, err := s.Output("ip -4 -o addr show dev " + VPNInterface + " 2>/dev/null || true")
	if err != nil {
		return "", err
	}
	// "5: wt0    inet 100.92.1.7/16 brd … scope global wt0"
	f := strings.Fields(out)
	for i, w := range f {
		if w == "inet" && i+1 < len(f) {
			ip, _, _ := strings.Cut(f[i+1], "/")
			return ip, nil
		}
	}
	return "", nil
}
