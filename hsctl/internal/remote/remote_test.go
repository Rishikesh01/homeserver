//go:build integration

package remote_test

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Rishikesh01/homeserver/hsctl/internal/remote"
	"golang.org/x/crypto/ssh"
)

// server is a real SSH server on a loopback port: it runs each command with sh in home (PATH
// starting at home/bin, where the tests put a docker and an ip that say what they were asked),
// and forwards connections. It accepts only the public key authorized.
type server struct {
	addr string
	home string

	mu    sync.Mutex
	conns []net.Conn
}

// drop cuts every connection the server holds, the way a restarted sshd or a rebooting machine does.
func (s *server) drop() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, c := range s.conns {
		c.Close()
	}
	s.conns = nil
}

func startServer(t *testing.T, authorized string) *server {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	hostKey, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	cfg := &ssh.ServerConfig{PublicKeyCallback: func(_ ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
		if got := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key))); !strings.HasPrefix(authorized, got) {
			return nil, fmt.Errorf("unknown key")
		}
		return nil, nil
	}}
	cfg.AddHostKey(hostKey)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	s := &server{addr: ln.Addr().String(), home: t.TempDir()}
	bin := filepath.Join(s.home, "bin")
	if err := os.MkdirAll(bin, 0755); err != nil {
		t.Fatal(err)
	}
	for name, script := range map[string]string{
		"docker": "#!/bin/sh\necho \"docker in $(basename \"$PWD\"):\" \"$@\"\ncat\n",
		"ip":     "#!/bin/sh\n[ -f \"$HOME/joined\" ] && echo '5: wt0    inet 100.92.1.7/16 brd 100.92.255.255 scope global wt0'\nexit 0\n",
	} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0755); err != nil {
			t.Fatal(err)
		}
	}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go s.serve(c, cfg)
		}
	}()
	return s
}

func (s *server) serve(c net.Conn, cfg *ssh.ServerConfig) {
	s.mu.Lock()
	s.conns = append(s.conns, c)
	s.mu.Unlock()
	conn, chans, reqs, err := ssh.NewServerConn(c, cfg)
	if err != nil {
		return
	}
	defer conn.Close()
	go ssh.DiscardRequests(reqs)
	for nc := range chans {
		switch nc.ChannelType() {
		case "session":
			ch, creqs, _ := nc.Accept()
			go func() {
				for req := range creqs {
					if req.Type != "exec" {
						_ = req.Reply(false, nil)
						continue
					}
					var payload struct{ Command string }
					_ = ssh.Unmarshal(req.Payload, &payload)
					_ = req.Reply(true, nil)
					cmd := exec.Command("sh", "-c", payload.Command)
					cmd.Dir = s.home
					cmd.Env = []string{"HOME=" + s.home, "PATH=" + filepath.Join(s.home, "bin") + ":/usr/bin:/bin"}
					cmd.Stdin, cmd.Stdout, cmd.Stderr = ch, ch, ch.Stderr()
					code := 0
					if err := cmd.Run(); err != nil {
						code = 1
					}
					_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{uint32(code)}))
					ch.Close()
				}
			}()
		case "direct-tcpip":
			var d struct {
				Host  string
				Port  uint32
				OHost string
				OPort uint32
			}
			_ = ssh.Unmarshal(nc.ExtraData(), &d)
			up, err := net.Dial("tcp", net.JoinHostPort(d.Host, fmt.Sprint(d.Port)))
			if err != nil {
				_ = nc.Reject(ssh.ConnectionFailed, err.Error())
				continue
			}
			ch, creqs, _ := nc.Accept()
			go ssh.DiscardRequests(creqs)
			go func() { _, _ = io.Copy(ch, up); ch.Close() }()
			go func() { _, _ = io.Copy(up, ch); up.Close() }()
		default:
			_ = nc.Reject(ssh.UnknownChannelType, "no")
		}
	}
}

// A server reached over SSH does what this box does: project files land private, docker runs in
// the project's folder with its input and output, ports are reached through the connection, and
// the VPN address is read once there is one. The key is hsctl's own, and the server's is pinned.
func TestSSH(t *testing.T) {
	keys := remote.Keys{Dir: filepath.Join(t.TempDir(), "ssh")}
	pub, err := keys.Public()
	if err != nil {
		t.Fatal(err)
	}
	if again, _ := keys.Public(); again != pub || !strings.HasPrefix(pub, "ssh-ed25519 ") {
		t.Fatalf("the key must be made once and kept: %q then %q", pub, again)
	}
	if fi, err := os.Stat(filepath.Join(keys.Dir, "id_ed25519")); err != nil || fi.Mode().Perm() != 0600 {
		t.Fatalf("the private key must be readable by its owner only: %v %v", fi, err)
	}
	srv := startServer(t, pub)
	h := &remote.SSH{Addr: srv.addr, User: "admin", Base: "homeserver", Keys: keys}
	if err := h.Connect(10 * time.Second); err != nil {
		t.Fatal(err)
	}
	defer h.Close()

	// The pinned key says which of the machine's keys it is: that's the one to compare there.
	if fp, kind := keys.Pinned(srv.addr); !strings.HasPrefix(fp, "SHA256:") || kind != "ed25519" {
		t.Errorf("the pinned host key = %q, a %q key; the server's is an ed25519 one", fp, kind)
	}

	t.Run("files", func(t *testing.T) {
		if err := h.Write("controlplane", map[string]string{".env": "SECRET=it's \"quoted\"\n", "config.yaml": "a: b\n"}); err != nil {
			t.Fatal(err)
		}
		p := filepath.Join(srv.home, "homeserver", "controlplane", ".env")
		b, err := os.ReadFile(p)
		if err != nil || string(b) != "SECRET=it's \"quoted\"\n" {
			t.Fatalf(".env = %q, %v", b, err)
		}
		if fi, _ := os.Stat(p); fi.Mode().Perm() != 0600 {
			t.Errorf(".env mode = %v, want 0600", fi.Mode().Perm())
		}
		if fi, _ := os.Stat(filepath.Dir(p)); fi.Mode().Perm() != 0700 {
			t.Errorf("the project folder's mode = %v, want 0700", fi.Mode().Perm())
		}
	})

	t.Run("docker", func(t *testing.T) {
		var out bytes.Buffer
		if err := h.Docker("controlplane", strings.NewReader("stdin-data"), &out, io.Discard, "compose", "run", "data", "tar -C /data -xf - && echo 'it'\"'\"'s'"); err != nil {
			t.Fatal(err)
		}
		want := "docker in controlplane: compose run data tar -C /data -xf - && echo 'it'\"'\"'s'\nstdin-data"
		if out.String() != want {
			t.Errorf("got  %q\nwant %q", out.String(), want)
		}
		if err := h.Docker("nowhere", nil, io.Discard, io.Discard, "ps"); err == nil {
			t.Error("docker in a folder that isn't there must fail")
		}
	})

	t.Run("ports", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		go func() {
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				_, _ = io.WriteString(c, "admin listener")
				c.Close()
			}
		}()
		c, err := h.Dial(ln.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(c)
		if string(b) != "admin listener" {
			t.Errorf("through the connection: %q", b)
		}
		local, stop, err := remote.Forward(h, ln.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		defer stop()
		c2, err := net.Dial("tcp", local)
		if err != nil {
			t.Fatal(err)
		}
		b, _ = io.ReadAll(c2)
		if string(b) != "admin listener" || !strings.HasPrefix(local, "127.0.0.1:") {
			t.Errorf("through the forward at %s: %q", local, b)
		}
	})

	t.Run("VPN address", func(t *testing.T) {
		if a, err := h.VPNAddr(); err != nil || a != "" {
			t.Errorf("before joining: %q, %v", a, err)
		}
		if err := os.WriteFile(filepath.Join(srv.home, "joined"), nil, 0644); err != nil {
			t.Fatal(err)
		}
		if a, err := h.VPNAddr(); err != nil || a != "100.92.1.7" {
			t.Errorf("after joining: %q, %v", a, err)
		}
	})

	t.Run("a connection that was cut is made again", func(t *testing.T) {
		// sshd restarted, the machine rebooted, the line dropped: what comes next must not keep
		// failing on the dead connection for the rest of a move — not least the cleanup after it.
		srv.drop()
		var out string
		var err error
		for i := 0; i < 50 && (err != nil || i == 0); i++ { // the first call may be the one that finds it cut
			out, err = h.Output("echo back")
			time.Sleep(20 * time.Millisecond)
		}
		if err != nil || strings.TrimSpace(out) != "back" {
			t.Fatalf("after the connection was cut: %q %v", out, err)
		}
	})

	t.Run("another server at the same address is refused", func(t *testing.T) {
		// Another machine behind the same address, on another port, is pinned by itself: it
		// neither clashes with srv's key nor replaces it.
		other := startServer(t, pub)
		h2 := &remote.SSH{Addr: other.addr, User: "admin", Base: "homeserver", Keys: keys}
		if err := h2.Connect(5 * time.Second); err != nil {
			t.Fatalf("Connect to a second server at the same address, another port: %v", err)
		}
		h2.Close()
		first, _ := keys.Pinned(srv.addr)
		second, _ := keys.Pinned(other.addr)
		if first == "" || second == "" || first == second {
			t.Fatalf("the two servers' pinned keys: %q and %q", first, second)
		}
		// A different machine answering where other was is refused, until its pin is forgotten.
		pin, _ := filepath.Glob(filepath.Join(keys.Dir, "host-*.pub"))
		if len(pin) != 2 {
			t.Fatalf("pinned host keys: %v", pin)
		}
		_, port, _ := net.SplitHostPort(other.addr)
		otherPin := filepath.Join(keys.Dir, "host-127.0.0.1_port"+port+".pub")
		srvPin, err := os.ReadFile(strings.Replace(otherPin, "_port"+port, "_port"+portOf(srv.addr), 1))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(otherPin, srvPin, 0600); err != nil {
			t.Fatal(err)
		}
		if err := h2.Connect(2 * time.Second); err == nil || !strings.Contains(err.Error(), "host key changed") {
			t.Fatalf("Connect to a different server = %v", err)
		}
		keys.Forget(other.addr)
		if err := h2.Connect(5 * time.Second); err != nil {
			t.Fatalf("after Forget: %v", err)
		}
		if again, _ := keys.Pinned(srv.addr); again != first {
			t.Fatalf("forgetting one server's key changed the other's: %q, was %q", again, first)
		}
		h2.Close()
	})

	t.Run("a key the server doesn't know is refused", func(t *testing.T) {
		stranger := remote.Keys{Dir: filepath.Join(t.TempDir(), "ssh")}
		h3 := &remote.SSH{Addr: srv.addr, User: "admin", Base: "homeserver", Keys: stranger}
		if err := h3.Connect(time.Second); err == nil {
			h3.Close()
			t.Fatal("connected with a key the server never saw")
		}
	})
}

// This box behind the same interface: files into the repo's own folders, private.
func TestLocal(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "netbird-client"), 0755); err != nil {
		t.Fatal(err)
	}
	l := remote.Local{Root: root}
	if err := l.Write("netbird-client", map[string]string{".env": "NB_SETUP_KEY=k\n"}); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(filepath.Join(root, "netbird-client", ".env"))
	if err != nil || fi.Mode().Perm() != 0600 {
		t.Fatalf(".env: %v %v", fi, err)
	}
	if got := remote.QuoteAll("a b", "it's", "$HOME"); got != `'a b' 'it'\''s' '$HOME'` {
		t.Errorf("QuoteAll = %s", got)
	}
}

// portOf is the port of a host:port address.
func portOf(addr string) string {
	_, port, _ := net.SplitHostPort(addr)
	return port
}
