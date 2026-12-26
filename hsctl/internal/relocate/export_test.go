package relocate

import (
	"io"
	"os"

	"github.com/Rishikesh01/homeserver/hsctl/internal/backup"
)

// ServerPlace is a server as the place a snapshot is put back, for testing it against a real Docker.
func ServerPlace(m Machine, image string, out io.Writer) backup.Place {
	return &serverPlace{m: m, image: image, out: out, err: out}
}

// The tests' servers have made-up names: nothing is asked of real DNS unless a test says what a
// name resolves to.
func init() { lookupHost = func(string) []string { return nil } }

// ResolveTo has the server name resolve to addrs for the length of a test.
func ResolveTo(t interface{ Cleanup(func()) }, name string, addrs ...string) {
	was := lookupHost
	lookupHost = func(n string) []string {
		if n == name {
			return addrs
		}
		return was(n)
	}
	t.Cleanup(func() { lookupHost = was })
}

// OnInterrupt has a test take the place of the process's signal handling: f is given the handler
// a move registers.
func (s *Service) OnInterrupt(f func(handler func(os.Signal)) func()) { s.onInterrupt = f }

// The backup job of a server, for the test that runs it for real: m is the server, name what
// hsctl calls it.
func (s *Service) jobSite(name string, m Machine) *site {
	return &site{s: s, name: name, host: m, m: m}
}
func (s *Service) DeployJob(name string, m Machine) error { return s.jobSite(name, m).deployJob() }
func (s *Service) BackUpNow(name string, m Machine) error {
	x := s.jobSite(name, m)
	if err := x.readyJob(); err != nil {
		return err
	}
	return x.backUpNow()
}
func (s *Service) RemoveJob(name string, m Machine) error { return s.jobSite(name, m).removeJob() }
