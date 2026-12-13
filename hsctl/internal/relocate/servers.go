package relocate

import (
	"bytes"
	"errors"
	"fmt"
	"maps"
	"net"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/Rishikesh01/homeserver/hsctl/internal/remote"
)

// The servers apps can be moved to: machines of the operator's own, registered by name. hsctl
// logs in with its own SSH key, which the operator puts in the machine's authorized_keys.

var (
	// nameShape is what a server can be called: the shape of a VPS provider's name.
	nameShape = regexp.MustCompile(`^[a-z][a-z0-9-]{1,30}$`)
	userShape = regexp.MustCompile(`^[a-z_][a-z0-9_-]{0,31}$`)
	hostShape = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9.-]{0,251}[A-Za-z0-9])?$`)
)

// ValidName reports whether name can name a server.
func ValidName(name string) error {
	if !nameShape.MatchString(name) {
		return fmt.Errorf("a server's name is 2 to 31 lower-case letters, digits and dashes, starting with a letter — not %q", name)
	}
	if name == Home || name == VPS {
		return fmt.Errorf("%q is taken: it names %s — pick another name for the server", name,
			map[string]string{Home: "this server", VPS: "the control plane's VPS"}[name])
	}
	return nil
}

// parseTarget splits user@host.
func parseTarget(target string, port int) (Server, error) {
	user, host, ok := strings.Cut(strings.TrimSpace(target), "@")
	if !ok || !userShape.MatchString(user) {
		return Server{}, fmt.Errorf("say who to log in as and where: user@host — not %q", target)
	}
	if net.ParseIP(host) == nil && !hostShape.MatchString(host) {
		return Server{}, fmt.Errorf("%q isn't a host name or an IP address", host)
	}
	if port < 0 || port > 65535 {
		return Server{}, fmt.Errorf("--port is a number from 1 to 65535, not %d", port)
	}
	if port == 22 {
		port = 0
	}
	return Server{Host: host, User: user, Port: port}, nil
}

// ValidTarget reports whether target (user@host) and port can be a server's login, as AddServer
// would take them.
func ValidTarget(target string, port int) error {
	_, err := parseTarget(target, port)
	return err
}

// AddServer registers a machine under name and makes the first contact with it: that pins its SSH
// host key, which every later connection insists on. It prints the public key the machine has to
// accept; until it does, the contact ends at the login, with the host key already pinned.
func (s *Service) AddServer(name, target string, port int) error {
	if err := ValidName(name); err != nil {
		return err
	}
	srv, err := parseTarget(target, port)
	if err != nil {
		return err
	}
	st := s.LoadState()
	if old, ok := st.Servers[name]; ok {
		return fmt.Errorf("there's already a server called %s (%s@%s) — remove it first, or pick another name", name, old.User, old.Host)
	}
	pub, err := s.Keys.Public()
	if err != nil {
		return err
	}
	st.Servers[name] = srv
	if err := s.saveState(st); err != nil {
		return err
	}
	s.say("Added %s (%s@%s).", name, srv.User, srv.addr())
	s.say("\nhsctl logs in with its own key. Put this line in ~/.ssh/authorized_keys of %s on that machine:\n", srv.User)
	s.say("  %s\n", pub)

	_, done, cerr := s.Connect(srv)
	if cerr == nil {
		done()
	}
	// The host key is taken on trust at this first contact, like the VPS's: say which key that
	// was, so it can be compared with the machine's own.
	if fp, kind := s.Keys.Pinned(srv.addr()); fp != "" {
		s.say("Its SSH host key is now pinned: %s", fp)
		// A machine has a key of each kind; the one to compare is the kind that was pinned.
		file := "/etc/ssh/ssh_host_" + kind + "_key.pub"
		if kind == "" {
			file = "each of /etc/ssh/ssh_host_*_key.pub"
		}
		s.say("(compare it on the machine: ssh-keygen -lf %s — hsctl refuses any other key from now on)", file)
	}
	if cerr != nil {
		s.say("\nIt doesn't let hsctl in yet (%s).", firstLine(cerr.Error()))
		s.say("Once the key is there, check it: hsctl server check %s", name)
		return nil
	}
	s.say("\nIt lets hsctl in. Check it's fit to run an app: hsctl server check %s", name)
	return nil
}

// ServerStatus is one server as `hsctl server list` shows it.
type ServerStatus struct {
	Name string
	Server
	Uses []string // what's on it, one phrase per app
}

// Logins are the servers on record as machines hsctl logs in to over SSH, for a change of its key.
func (s *Service) Logins() []remote.Target {
	st := s.LoadState()
	var out []remote.Target
	for _, name := range slices.Sorted(maps.Keys(st.Servers)) {
		srv := st.Servers[name]
		out = append(out, remote.Target{Name: name, Addr: srv.addr(), User: srv.User})
	}
	return out
}

// Servers lists the servers, by name.
func (s *Service) Servers() []ServerStatus {
	st := s.LoadState()
	var out []ServerStatus
	for name, srv := range st.Servers {
		out = append(out, ServerStatus{Name: name, Server: srv, Uses: st.uses(name)})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// RemoveServer forgets a server, and its pinned host key. It refuses while an app runs there or
// left its old copy there: hsctl would no longer know how to reach them.
func (s *Service) RemoveServer(name string) error {
	if name == VPS || name == Home {
		return fmt.Errorf("%s isn't a server you registered, so there's nothing to remove", name)
	}
	st := s.LoadState()
	srv, ok := st.Servers[name]
	if !ok {
		return fmt.Errorf("there's no server called %s — see: hsctl server list", name)
	}
	if uses := st.uses(name); len(uses) > 0 {
		return fmt.Errorf("%s is still in use: %s. Move the app away (sudo hsctl apps move <app> --to homeserver) "+
			"or delete its old copy (hsctl apps remove-old <app>) first", name, strings.Join(uses, "; "))
	}
	delete(st.Servers, name)
	if err := s.saveState(st); err != nil {
		return err
	}
	// The pinned key goes with the last name that reaches the machine.
	shared := false
	for _, other := range st.Servers {
		shared = shared || other.addr() == srv.addr()
	}
	if vps, ok := s.VPS(); ok && vps.addr() == srv.addr() {
		shared = true
	}
	if !shared {
		s.Keys.Forget(srv.addr())
	}
	return nil
}

// errNoVPS is the refusal to use "vps" while the control plane isn't on a VPS of hsctl's.
var errNoVPS = errors.New("there's no VPS to move to: an app can go to the control plane's VPS only while the control plane " +
	"runs on one hsctl made (hsctl controlplane status). Any other machine of yours can be registered: hsctl server add <name> <user@host>")

// lookup finds the server a name stands for. "vps" is the control plane's VPS: the one recorded
// when an app went onto it, for as long as something of an app is there, else the one the control
// plane runs on now.
func (s *Service) lookup(st State, name string) (Server, error) {
	if srv, ok := st.Servers[name]; ok {
		return srv, nil
	}
	if name == VPS {
		if srv, ok := s.VPS(); ok {
			return srv, nil
		}
		return Server{}, errNoVPS
	}
	return Server{}, fmt.Errorf("there's no server called %s — register it first: hsctl server add %s <user@host> (the ones there are: hsctl server list)", name, name)
}

// destination is lookup for the place an app is about to be moved to. For "vps" that has to be
// the VPS the control plane runs on today: a recorded one that differs is the VPS it left, with
// an app still on it, and nothing new is put there.
func (s *Service) destination(st State, name string) (Server, error) {
	srv, err := s.lookup(st, name)
	if err != nil || name != VPS {
		return srv, err
	}
	now, ok := s.VPS()
	if !ok {
		return srv, errNoVPS
	}
	if now.Host != srv.Host {
		return srv, fmt.Errorf("vps still names the server at %s (%s), which the control plane has left. "+
			"Bring that app home first; vps then names the control plane's server at %s", srv.Host, strings.Join(st.uses(VPS), "; "), now.Host)
	}
	return srv, nil
}

// ---- checking a server ---------------------------------------------------------

// Report is what a server says about itself.
type Report struct {
	OS        string // `uname -s`
	Tar       bool   // tar is installed
	Compose   string // the compose plugin's version, "" when the login user can't run it
	DockerErr string // why `docker info` fails for the login user, "" when it works
	FreeDisk  int64  // bytes free where Docker keeps its volumes
	FreeMem   int64  // bytes of memory available
}

// Problems are the reasons the server can't run an app, each with what to do about it; none when
// it can.
func (r Report) Problems() []string {
	var out []string
	if r.OS != "Linux" {
		out = append(out, fmt.Sprintf("it runs %s — the apps need Linux", orUnknown(r.OS)))
	}
	if r.DockerErr != "" {
		out = append(out, "its login user can't use Docker ("+r.DockerErr+") — install Docker Engine there "+
			"(curl -fsSL https://get.docker.com | sh) and add the user to the docker group (sudo usermod -aG docker <user>)")
	} else if r.Compose == "" {
		out = append(out, "Docker's compose plugin is missing — install it there (the docker-compose-plugin package)")
	}
	if !r.Tar {
		out = append(out, "tar is missing — install it there")
	}
	return out
}

func orUnknown(s string) string {
	if s == "" {
		return "an unknown system"
	}
	return s
}

// probeScript prints one key=value line per thing a Report holds. Every probe is guarded, so one
// missing tool doesn't hide the answers after it.
const probeScript = `echo "os=$(uname -s 2>/dev/null)"
command -v tar >/dev/null 2>&1 && echo "tar=yes"
if root=$(docker info -f '{{.DockerRootDir}}' 2>/dev/null) && [ -n "$root" ]; then
  echo "docker=yes"
  echo "compose=$(docker compose version --short 2>/dev/null)"
  echo "disk_kb=$(df -Pk "$root" 2>/dev/null | awk 'NR==2 {print $4}')"
else
  echo "docker_err=$(docker info 2>&1 | tail -n 1)"
fi
echo "mem_kb=$(awk '/^MemAvailable:/ {print $2}' /proc/meminfo 2>/dev/null)"
`

// probe asks a server about itself.
func probe(m Machine) (Report, error) {
	var out, errb bytes.Buffer
	if err := m.Run(probeScript, nil, &out, &errb); err != nil {
		return Report{}, fmt.Errorf("asking %s about itself: %w %s", m.Name(), err, strings.TrimSpace(errb.String()))
	}
	r := Report{DockerErr: "docker didn't answer"}
	for _, line := range strings.Split(out.String(), "\n") {
		k, v, _ := strings.Cut(strings.TrimSpace(line), "=")
		switch k {
		case "os":
			r.OS = v
		case "tar":
			r.Tar = true
		case "docker":
			r.DockerErr = ""
		case "docker_err":
			if v != "" {
				r.DockerErr = v
			}
		case "compose":
			r.Compose = v
		case "disk_kb":
			kb, _ := strconv.ParseInt(v, 10, 64)
			r.FreeDisk = kb * 1024
		case "mem_kb":
			kb, _ := strconv.ParseInt(v, 10, 64)
			r.FreeMem = kb * 1024
		}
	}
	return r, nil
}

// CheckServer logs in to a server and reports whether it can run an app: Linux, Docker and its
// compose plugin usable by the login user, tar, and how much disk and memory are free.
func (s *Service) CheckServer(name string) (Report, error) {
	if name == Home {
		return Report{}, errors.New("homeserver is this server — the ones apps can be moved to: hsctl server list")
	}
	srv, err := s.lookup(s.LoadState(), name)
	if err != nil {
		return Report{}, err
	}
	m, done, err := s.Connect(srv)
	if err != nil {
		return Report{}, s.unreachable(name, srv, err)
	}
	defer done()
	return probe(m)
}

// unreachable explains a failed connection: hsctl's key is the usual reason.
func (s *Service) unreachable(name string, srv Server, err error) error {
	if name == VPS {
		return fmt.Errorf("can't reach the control plane's VPS at %s: %w\nIts firewall lets SSH in from this line's address only; "+
			"if that changed, `hsctl controlplane setup` brings it up to date", srv.Host, err)
	}
	pub, _ := s.Keys.Public()
	return fmt.Errorf("can't log in to %s (%s@%s): %w\nIs it on, and is hsctl's key in ~/.ssh/authorized_keys of %s there?\n  %s",
		name, srv.User, srv.addr(), err, srv.User, pub)
}

// Bytes prints a size the way people read it.
func Bytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for v := n / unit; v >= unit; v /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}

func firstLine(s string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(s), "\n")
	return line
}

// quote makes a path one word for the server's shell.
func quote(s string) string { return remote.Quote(s) }
