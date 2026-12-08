// Package remote is the machines the NetBird projects run on, behind one interface: this box, and
// a VPS reached over SSH. hsctl drives both the same way (write a project's files, run docker in
// its folder, connect to a port on it), so setting the control plane up and moving it between the
// two is one piece of code.
//
// The VPS gets nothing of hsctl's: no binary, no repo, no tokens. Everything is done from the
// homeserver over SSH, with a key only this box holds and the server's host key pinned at the
// first connection.
package remote

import (
	"io"
	"net"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"

	"github.com/Rishikesh01/homeserver/hsctl/internal/fsutil"
)

// Host is a machine that runs compose projects for hsctl.
type Host interface {
	// Name says which machine this is, for messages: "this server", or the VPS's address.
	Name() string
	// Write puts files (name -> content) into the project folder dir, readable by its owner only.
	Write(dir string, files map[string]string) error
	// Docker runs `docker <args>` in the project folder dir.
	Docker(dir string, stdin io.Reader, stdout, stderr io.Writer, args ...string) error
	// Dial connects to a TCP address as seen from the machine (127.0.0.1:8450 is its own port).
	Dial(addr string) (net.Conn, error)
	// VPNAddr is the address NetBird gave the machine, "" while it hasn't joined.
	VPNAddr() (string, error)
}

// VPNInterface is the network interface NetBird's client brings up.
const VPNInterface = "wt0"

// DockerCLI builds a docker command for this box (docker.Client: it knows when sudo is needed).
type DockerCLI interface {
	Command(dir string, args ...string) *exec.Cmd
}

// Local is this box. Project folders are the repo's own.
type Local struct {
	Root string // the repo
	CLI  DockerCLI
}

func (l Local) Name() string { return "this server" }

func (l Local) Write(dir string, files map[string]string) error {
	for name, content := range files {
		if err := fsutil.WritePrivate(filepath.Join(l.Root, dir, name), content); err != nil {
			return err
		}
	}
	return nil
}

func (l Local) Docker(dir string, stdin io.Reader, stdout, stderr io.Writer, args ...string) error {
	cmd := l.CLI.Command(filepath.Join(l.Root, dir), args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, stdout, stderr
	return cmd.Run()
}

func (l Local) Dial(addr string) (net.Conn, error) { return net.Dial("tcp", addr) }

func (l Local) VPNAddr() (string, error) {
	ifc, err := net.InterfaceByName(VPNInterface)
	if err != nil {
		return "", nil // no interface: not joined
	}
	addrs, err := ifc.Addrs()
	if err != nil {
		return "", err
	}
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && n.IP.To4() != nil {
			return n.IP.String(), nil
		}
	}
	return "", nil
}

// Quote makes s one word for a POSIX shell.
func Quote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// QuoteAll quotes every argument and joins them into a command line.
func QuoteAll(args ...string) string {
	q := make([]string, len(args))
	for i, a := range args {
		q[i] = Quote(a)
	}
	return strings.Join(q, " ")
}

// Forward listens on a free loopback port of this box and carries each connection to addr on h,
// for tools that need an address to talk to (Terraform's NetBird provider). It returns the
// listening address; stop closes it.
func Forward(h Host, addr string) (local string, stop func(), err error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", nil, err
	}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				up, err := h.Dial(addr)
				if err != nil {
					return
				}
				defer up.Close()
				done := make(chan struct{}, 2)
				go func() { _, _ = io.Copy(up, c); done <- struct{}{} }()
				go func() { _, _ = io.Copy(c, up); done <- struct{}{} }()
				<-done
			}()
		}
	}()
	return ln.Addr().String(), func() { _ = ln.Close() }, nil
}

func sortedNames(files map[string]string) []string {
	names := make([]string, 0, len(files))
	for n := range files {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}
