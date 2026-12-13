package remote

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Rishikesh01/homeserver/hsctl/internal/fsutil"
	"golang.org/x/crypto/ssh"
)

// The files of a rotation: the key being brought in until every reachable server has it, and the
// key being retired while a server is left that accepts only that one.
const (
	newKeyFile = "id_ed25519.new"
	oldKeyFile = "id_ed25519.old"
	// putBackFile marks the old key as one a saved key was put back over (Install), not one a
	// rotation is moving away from.
	putBackFile = "id_ed25519.old.putback"
)

// Exists reports whether hsctl has made its SSH key yet.
func (k Keys) Exists() bool { return fsutil.Exists(filepath.Join(k.Dir, keyFile)) }

// Private returns hsctl's private key as it is kept (OpenSSH's PEM), and the fingerprint of its
// public half. It is what logs in to the VPS and to every server apps are moved to: whoever saves
// a copy can put it back on a rebuilt homeserver (Install) and reach them again.
func (k Keys) Private() (key, fingerprint string, err error) {
	b, err := os.ReadFile(filepath.Join(k.Dir, keyFile))
	if err != nil {
		return "", "", err
	}
	signer, err := ssh.ParsePrivateKey(b)
	if err != nil {
		return "", "", err
	}
	return string(b), ssh.FingerprintSHA256(signer.PublicKey()), nil
}

// Rotating reports whether a rotation is unfinished: a server is left that only takes the old key.
func (k Keys) Rotating() bool { return fsutil.Exists(filepath.Join(k.Dir, oldKeyFile)) }

// Install makes key (a private key in OpenSSH's or PEM format, without a passphrase) hsctl's SSH
// key: a saved copy put back. A different key that was here is kept beside it, as the old key of
// a rotation, so that a server which only knows that one can still be reached.
func (k Keys) Install(key []byte) (fingerprint string, err error) {
	signer, err := ssh.ParsePrivateKey(key)
	if err != nil {
		return "", fmt.Errorf("that isn't a private SSH key hsctl can use (OpenSSH format, no passphrase): %w", err)
	}
	if err := fsutil.MkdirAllOwned(k.Dir, 0700); err != nil {
		return "", err
	}
	path := filepath.Join(k.Dir, keyFile)
	if was, err := os.ReadFile(path); err == nil {
		if cur, err := ssh.ParsePrivateKey(was); err == nil && string(cur.PublicKey().Marshal()) != string(signer.PublicKey().Marshal()) {
			if k.Rotating() {
				return "", errors.New("a key rotation is unfinished (hsctl secrets rotate-ssh-key finishes it): the key can't be replaced until then")
			}
			if err := fsutil.WritePrivate(filepath.Join(k.Dir, putBackFile), "the old key is the one a saved key was put back over\n"); err != nil {
				return "", err
			}
			if err := fsutil.WritePrivate(filepath.Join(k.Dir, oldKeyFile), string(was)); err != nil {
				return "", err
			}
		}
	}
	if !strings.HasSuffix(string(key), "\n") {
		key = append(key, '\n')
	}
	return ssh.FingerprintSHA256(signer.PublicKey()), fsutil.WritePrivate(path, string(key))
}

// Target is a server hsctl logs in to.
type Target struct {
	Name string // for messages: "the VPS at 203.0.113.7", "mybox"
	Addr string // host:port
	User string
}

// Shell runs a script on a server.
type Shell interface {
	Output(script string) (string, error)
}

// Rotation replaces hsctl's SSH key on every server it logs in to.
type Rotation struct {
	Keys Keys
	// Dial logs in to a server with the given keys; nil is SSH.
	Dial func(t Target, k Keys) (Shell, func(), error)
	Out  io.Writer
}

func (r Rotation) dial(t Target, k Keys) (Shell, func(), error) {
	if r.Dial != nil {
		return r.Dial(t, k)
	}
	h := &SSH{Addr: t.Addr, User: t.User, Keys: k}
	if err := h.Connect(20 * time.Second); err != nil {
		return nil, nil, err
	}
	return h, h.Close, nil
}

// blob is the key itself in a public key line: what a line in authorized_keys is matched by,
// whatever comment or options it has there.
func blob(pub string) string {
	if f := strings.Fields(pub); len(f) >= 2 {
		return f[1]
	}
	return pub
}

// hasKey is a shell test for a key being in authorized_keys as a key: its type and the key itself
// as two fields of their own, one after the other, on a line that isn't a comment. (As a mere
// piece of text it may be in another key's comment — glued onto the last line of a file that
// didn't end in a newline — where it logs nobody in.)
func hasKey(pub, file string) string {
	kind := "ssh-ed25519"
	if f := strings.Fields(pub); len(f) >= 2 {
		kind = f[0]
	}
	return "awk -v t=" + Quote(kind) + " -v k=" + Quote(blob(pub)) +
		` 'BEGIN{f=1} $1 !~ /^#/ {for(i=2;i<=NF;i++) if($i==k && $(i-1)==t) f=0} END{exit f}' ` + file
}

func addScript(pub string) string {
	f := "~/.ssh/authorized_keys"
	// A file whose last line has no newline gets one first: the key would be glued onto that line.
	return "umask 077; mkdir -p ~/.ssh && touch " + f + " && " +
		"{ " + hasKey(pub, f) + " || { [ -z \"$(tail -c 1 " + f + ")\" ] || echo >> " + f + "; echo " + Quote(pub+" hsctl") + " >> " + f + "; }; }"
}

// dropScript takes a key out of authorized_keys — only when another of hsctl's (keep) is in it, so
// that it can never be the script that locks hsctl out.
func dropScript(pub, keep string) string {
	f := "~/.ssh/authorized_keys"
	return "umask 077; grep -qF " + Quote(blob(keep)) + " " + f + " && { grep -vF " + Quote(blob(pub)) + " " + f + " > " + f + ".hsctl; " +
		"grep -qF " + Quote(blob(keep)) + " " + f + ".hsctl && cat " + f + ".hsctl > " + f + "; rc=$?; rm -f " + f + ".hsctl; exit $rc; }"
}

// Run makes a new key and brings every server over to it, one at a time: the new key is added
// beside the old one, a login with the new key alone is tried, and only when that works is the
// old key taken off that server. A server that can't be reached, or where the new key doesn't
// log in, keeps the old key — which hsctl then keeps too, and goes on offering — and is returned
// in left: run it again to finish. Nothing is ever removed from a server that the new key hasn't
// just logged in to.
//
// With a rotation unfinished, Run makes no newer key: it finishes that one. An old key that is
// there because a saved key was put back over it (Install) is no rotation: the servers are brought
// to the key that was put back first, and the new key is made after that.
func (r Rotation) Run(servers []Target) (left []string, err error) {
	k := r.Keys
	say := func(format string, a ...any) { fmt.Fprintf(r.Out, format+"\n", a...) }
	cur, old, tmp := filepath.Join(k.Dir, keyFile), filepath.Join(k.Dir, oldKeyFile), filepath.Join(k.Dir, newKeyFile)
	if !k.Exists() {
		return nil, errors.New("hsctl has no SSH key yet: it makes one when it first needs it, and there is nothing to rotate")
	}
	// bringAll takes every server from the old key to the current one; left are those it couldn't.
	bringAll := func() (left []string, err error) {
		newPub, err := Keys{Dir: k.Dir, only: keyFile}.Offered()
		if err != nil {
			return nil, err
		}
		oldPub, err := Keys{Dir: k.Dir, only: oldKeyFile}.Offered()
		if err != nil {
			return nil, err
		}
		for _, t := range servers {
			if err := r.bring(t, newPub[0], oldPub[0]); err != nil {
				say("  %s: NOT changed — %v", t.Name, err)
				left = append(left, t.Name)
				continue
			}
			say("  %s: the new key logs in, the old one was removed", t.Name)
		}
		return left, nil
	}
	marker := filepath.Join(k.Dir, putBackFile)
	if k.Rotating() && sameKey(cur, old) {
		// A rotation that was cut off between keeping the old key and putting the new one in its
		// place: the "old" key is the current one, no server has been touched, and there is nothing
		// to finish (taking it off a server would take hsctl's only key off). It starts over.
		if err := os.Remove(old); err != nil {
			return nil, err
		}
		_ = os.Remove(tmp)
		_ = os.Remove(marker)
	}
	if k.Rotating() && fsutil.Exists(marker) {
		// The old key is one a saved key was put back over. That is no rotation: the servers are
		// first brought to the key that was put back, and then a new key is made as asked.
		say("a saved key was put back over another one: first every server is brought to the key that was put back")
		left, err := bringAll()
		if err != nil {
			return nil, err
		}
		if len(left) > 0 {
			return left, fmt.Errorf("NO new key was made yet: %s could not be brought to the key that was put back (hsctl infra ssh-key), "+
				"so the key it replaced is kept too. The key you have keeps logging in until this is run again and goes through: "+
				"hsctl secrets rotate-ssh-key", strings.Join(left, ", "))
		}
		if err := os.Remove(old); err != nil {
			return nil, err
		}
		_ = os.Remove(marker)
	}
	if !k.Rotating() {
		_ = os.Remove(marker) // (one left without its key means nothing)
		_, priv, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			return nil, err
		}
		block, err := ssh.MarshalPrivateKey(priv, "hsctl")
		if err != nil {
			return nil, err
		}
		// The new key becomes hsctl's own at once, with the old one kept beside it: from here
		// both are offered, so every server is reachable at each step, however this ends.
		if err := fsutil.WritePrivate(tmp, string(pem.EncodeToMemory(block))); err != nil {
			return nil, err
		}
		was, err := os.ReadFile(cur)
		if err != nil {
			return nil, err
		}
		if err := fsutil.WritePrivate(old, string(was)); err != nil {
			return nil, err
		}
		if err := os.Rename(tmp, cur); err != nil {
			return nil, err
		}
		say("a new key was made; the old one is kept until every server has the new one")
	} else {
		say("finishing the key rotation that was started")
	}
	left, err = bringAll()
	if err != nil {
		return nil, err
	}
	if len(left) > 0 {
		return left, nil
	}
	return nil, os.Remove(old)
}

// sameKey reports whether two private key files hold the same key. Files that can't be read as
// keys are not the same.
func sameKey(a, b string) bool {
	pub := func(path string) []byte {
		raw, err := os.ReadFile(path)
		if err != nil {
			return nil
		}
		signer, err := ssh.ParsePrivateKey(raw)
		if err != nil {
			return nil
		}
		return signer.PublicKey().Marshal()
	}
	pa, pb := pub(a), pub(b)
	return pa != nil && string(pa) == string(pb)
}

// bring gets one server from the old key to the new.
func (r Rotation) bring(t Target, newPub, oldPub string) error {
	sh, done, err := r.dial(t, r.Keys)
	if err != nil {
		return fmt.Errorf("it can't be reached: %w", err)
	}
	_, err = sh.Output(addScript(newPub))
	done()
	if err != nil {
		return fmt.Errorf("the new key couldn't be added: %w", err)
	}
	fresh, done, err := r.dial(t, Keys{Dir: r.Keys.Dir, only: keyFile})
	if err != nil {
		return fmt.Errorf("the new key was added but doesn't log in, so the old one stays: %w", err)
	}
	defer done()
	if _, err := fresh.Output(dropScript(oldPub, newPub)); err != nil {
		return fmt.Errorf("the new key logs in, but the old one couldn't be removed: %w", err)
	}
	return nil
}
