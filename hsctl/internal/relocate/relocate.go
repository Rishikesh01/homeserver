// Package relocate moves the apps, all together, to another server and back: the control plane's
// VPS, or a machine of the operator's own that hsctl reaches over SSH (move.go).
//
// The mechanism is the backup's: a snapshot is taken where the apps run, each app's share of it is
// extracted here and put back into Docker volumes on the destination with the same code a restore
// uses. The app's compose folder goes along, with an override that publishes its port on the
// destination's loopback only.
//
// Everything is done from this box over SSH, with the key and the pinned host keys the control
// plane's VPS is reached with. The one thing of hsctl's a server keeps is the job that backs the
// apps up there every night (job.go).
//
// Where each app runs is kept in infra/state/apps.json. The stack and the backup read it (Away)
// so that neither starts, stops or waits for an app that isn't here.
package relocate

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"slices"
	"sort"
	"strconv"
	"time"

	"github.com/Rishikesh01/homeserver/hsctl/internal/backup"
	"github.com/Rishikesh01/homeserver/hsctl/internal/config"
	"github.com/Rishikesh01/homeserver/hsctl/internal/fsutil"
	"github.com/Rishikesh01/homeserver/hsctl/internal/infra"
	"github.com/Rishikesh01/homeserver/hsctl/internal/interrupt"
	"github.com/Rishikesh01/homeserver/hsctl/internal/layout"
	"github.com/Rishikesh01/homeserver/hsctl/internal/paths"
	"github.com/Rishikesh01/homeserver/hsctl/internal/remote"
)

// The places an app can run that aren't a server the operator registered.
const (
	Home = config.OnHomeserver // this box
	VPS  = config.OnVPS        // the control plane's VPS, while it runs on one hsctl made
)

// Base is the folder in the login user's home on a server that an app's compose folder is put
// under (~/homeserver-apps/<app>), and Marker the file in such a folder that says hsctl put it
// there (see layout).
const (
	Base   = layout.ServerBase
	Marker = layout.ServerMarker
)

// Machine is a server an app can be moved to: a remote.Host that also runs shell commands, for
// what Docker can't say (how much disk is free) or do (delete the app's folder).
type Machine interface {
	remote.Host
	// Run runs a shell script on the machine, starting in the login user's home.
	Run(script string, stdin io.Reader, stdout, stderr io.Writer) error
}

// Store loads the settings.
type Store interface {
	Loaded() config.Settings
}

// Backup is what a move needs of the backups (backup.Service).
type Backup interface {
	// RunKeepingAll is a backup that prunes nothing: the snapshot a move is about to restore must
	// not be the one the retention policy drops for the snapshot just taken.
	RunKeepingAll() error
	SnapshotList() ([]backup.Snapshot, error)
	ExtractApp(app, snapshot, target string) error
	Put(plan backup.Plan, to backup.Place) ([]string, error)
	Here() backup.Place
	// Shared says why the repository can't be the one a server backs the apps up to; nil when it can.
	Shared() error
	// ServerJob makes a server its own key for the repository and says what its backup job runs with.
	ServerJob(host string) (backup.ServerJob, error)
	// KeepKeys takes the repository's key away from every server but the ones named.
	KeepKeys(hosts ...string) error
}

// Publisher makes an app's VPN name lead to the place it runs (access.Service): a server's place
// on the VPN, the front door with its certificate there, the name's record in NetBird's zone, and
// this box's Caddy. Move asks Ready before anything is changed. Once the move is on record it
// calls Publish for the place each app runs and Unpublish for the others; one that fails is
// reported, and the same command again does it.
type Publisher interface {
	Ready(place string) error
	Publish(app, place string) error
	Unpublish(app, place string) error
}

// Service moves one repo's apps.
type Service struct {
	Repo   paths.Repo
	Store  Store
	Backup Backup
	// Local is this box as a host for the apps' compose folders.
	Local remote.Host
	// Keys is hsctl's SSH identity and the servers' pinned host keys.
	Keys remote.Keys
	// Connect opens the SSH connection to a server.
	Connect func(srv Server) (Machine, func(), error)
	// VPS is the control plane's VPS, when it runs on one hsctl made.
	VPS func() (Server, bool)
	// HomeFree is how many bytes are free where this box keeps Docker's volumes.
	HomeFree func() (int64, error)
	// Publish points the VPN names at where the apps run; nil while nothing does.
	Publish Publisher
	// StartWait is how long an app gets to answer at its new place; Poll how often it's asked.
	StartWait, Poll time.Duration
	// Now is the clock, for the time a move is recorded with.
	Now func() time.Time
	// moving are the apps a move is under way for: stopped on their server by that move, they
	// aren't reported as down there.
	moving map[string]bool
	// onInterrupt has a function run when the process is told to stop, until the function it
	// returns is called (interrupt.On).
	onInterrupt func(func(os.Signal)) func()

	Out, Err io.Writer
}

// New returns the service for repo. local is this box as a host (remote.Local).
func New(repo paths.Repo, store Store, bk Backup, local remote.Host, keys remote.Keys) *Service {
	s := &Service{Repo: repo, Store: store, Backup: bk, Local: local, Keys: keys,
		StartWait: 5 * time.Minute, Poll: 2 * time.Second, Now: time.Now, Out: os.Stdout, Err: os.Stderr}
	s.Connect = s.connect
	s.onInterrupt = interrupt.On
	s.VPS = func() (Server, bool) { return Server{}, false }
	s.HomeFree = s.homeFree
	return s
}

func (s *Service) say(format string, a ...any) { fmt.Fprintf(s.Out, format+"\n", a...) }

// connectWait is how long a server gets to accept the SSH connection.
const connectWait = 20 * time.Second

func (s *Service) connect(srv Server) (Machine, func(), error) {
	h := &remote.SSH{Addr: srv.addr(), User: srv.User, Base: Base, Keys: s.Keys}
	if err := h.Connect(connectWait); err != nil {
		return nil, nil, err
	}
	return h, h.Close, nil
}

// ---- state -------------------------------------------------------------------

// State is where the apps run and the servers they can run on. It lives beside the control
// plane's state (infra/state/access.json), readable by the repo's owner only.
type State struct {
	// unreadable is why the file couldn't be parsed: such a state is never saved (Check).
	unreadable error
	// Servers are the machines apps can be moved to, by name: the ones the operator registered,
	// and under "vps" the control plane's VPS from the moment an app is moved onto it.
	Servers map[string]Server `json:"servers,omitempty"`
	// Apps are the apps that were ever moved, by compose folder. One that isn't listed runs here.
	Apps map[string]App `json:"apps,omitempty"`
	// ID names this homeserver in what it puts on a server (Marker), so that it only ever
	// deletes there what it put there itself. Made with the first record written.
	ID string `json:"id,omitempty"`
}

// Server is one machine reached over SSH.
type Server struct {
	Host string `json:"host"`
	User string `json:"user"`
	Port int    `json:"port,omitempty"` // 22 when unset
	// Made is set for a server hsctl made at a VPS provider (hsctl server create): it is deleted
	// there (hsctl server destroy), never only forgotten, which would leave it running and costing
	// money.
	Made *Made `json:"made,omitempty"`
}

// Made is how hsctl made a server at a VPS provider.
type Made struct {
	Provider string `json:"provider"`           // the folder under infra/providers/
	Region   string `json:"region,omitempty"`   // as it was made in
	Plan     string `json:"plan,omitempty"`     // as it was asked for; "" for the provider's default
	Name     string `json:"name,omitempty"`     // its name at the provider
	SSHFrom  string `json:"ssh_from,omitempty"` // this line's address as its firewall was told it
}

func (srv Server) addr() string {
	port := srv.Port
	if port == 0 {
		port = 22
	}
	return net.JoinHostPort(srv.Host, strconv.Itoa(port))
}

// App is where one app runs.
type App struct {
	// On is the place it runs: "homeserver", "vps" or a server's name.
	On string `json:"on"`
	// MovedAt is when the last move finished (RFC 3339); Snapshot the snapshot it restored.
	MovedAt  string `json:"moved_at,omitempty"`
	Snapshot string `json:"snapshot,omitempty"`
}

// put records an app, or takes it out of the record when it is as on a box no app ever left.
func (st State) put(app string, a App) {
	if a.place() == Home {
		delete(st.Apps, app)
		return
	}
	st.Apps[app] = a
}

// place is where the app runs: this box unless a move said otherwise.
func (a App) place() string {
	if a.On == "" {
		return Home
	}
	return a.On
}

// StatePath is the state file of a repo.
func StatePath(repo paths.Repo) string { return repo.Path(paths.AppsState) }

// Load reads a repo's state; a missing file is the state of a box no app ever left.
func Load(repo paths.Repo) State {
	var st State
	if b, err := os.ReadFile(StatePath(repo)); err == nil {
		if err := json.Unmarshal(b, &st); err != nil {
			st = State{unreadable: err}
		}
	}
	if st.Servers == nil {
		st.Servers = map[string]Server{}
	}
	if st.Apps == nil {
		st.Apps = map[string]App{}
	}
	return st
}

// marker is what hsctl's marker file in a folder on a server says: what the folder is, and
// whose. A machine two homeservers know is cleared by neither of what the other put there.
func (s *Service) marker(what string) string {
	return what + "\n" + ownerLine + s.LoadState().ID + "\n"
}

const ownerLine = "owner: "

// preview reports whether the record was written by the preview's per-app moves and still
// holds what only that version understands: an old copy kept somewhere, or a move not finished.
func errPreview(repo paths.Repo) error {
	return fmt.Errorf("the record of where the apps run (%s) was written by the preview that moved apps one at a time, and "+
		"holds what this version doesn't do: apps on more than one server, or an old copy kept somewhere. With that version "+
		"(preview-v2.0.0), bring each app home and delete its old copy (hsctl apps move <app> --to homeserver; hsctl apps remove-old <app>), then come back to this one",
		StatePath(repo))
}

func preview(repo paths.Repo) bool {
	var raw struct {
		Apps map[string]map[string]json.RawMessage `json:"apps"`
	}
	b, err := os.ReadFile(StatePath(repo))
	if err != nil || json.Unmarshal(b, &raw) != nil {
		return false
	}
	for _, a := range raw.Apps {
		for _, k := range []string{"previous", "unsaved", "pending"} {
			if v, ok := a[k]; ok && string(v) != "null" && string(v) != `""` && string(v) != "false" {
				return true
			}
		}
	}
	return false
}

// LoadState reads the state.
func (s *Service) LoadState() State { return Load(s.Repo) }

func (s *Service) saveState(st State) error {
	// Written over an unreadable file, the record of where the moved apps run would be gone.
	if st.unreadable != nil {
		return Check(s.Repo)
	}
	// Written anew, a record from the preview would lose what says where its old copies are.
	if preview(s.Repo) {
		return errPreview(s.Repo)
	}
	if st.ID == "" {
		b := make([]byte, 8)
		if _, err := rand.Read(b); err != nil {
			return err
		}
		st.ID = hex.EncodeToString(b)
	}
	// "vps" only means something while an app is on that server: once none
	// is, the name is free to follow the control plane to its next VPS.
	if len(st.uses(VPS)) == 0 {
		delete(st.Servers, VPS)
	}
	if err := fsutil.MkdirAllOwned(s.Repo.Path(infra.Folder, "state"), 0700); err != nil {
		return err
	}
	b, _ := json.MarshalIndent(st, "", "  ")
	return fsutil.WritePrivate(StatePath(s.Repo), string(b)+"\n")
}

// Check refuses a state file that is there and can't be read. Read as empty it would say every
// app runs here: the stack would start a second copy of each moved app on the data it left, and
// the next change would write the record of where they run away.
func Check(repo paths.Repo) error {
	b, err := os.ReadFile(StatePath(repo))
	if os.IsNotExist(err) {
		return nil
	}
	var st State
	if err == nil {
		err = json.Unmarshal(b, &st)
	}
	if err != nil {
		return fmt.Errorf("%s, the record of which apps were moved to another server, can't be read (%v). "+
			"Nothing is done until it can: repair it, or put it back from a backup (every snapshot holds it). "+
			"Only if no app was ever moved, delete it", StatePath(repo), err)
	}
	return nil
}

// Away lists the apps of a repo that run on another server (app -> the server's name). The stack
// and the backup leave those alone here.
func Away(repo paths.Repo) map[string]string {
	out := map[string]string{}
	for app, a := range Load(repo).Apps {
		if a.place() != Home {
			out[app] = a.place()
		}
	}
	return out
}

// AwaySince is when the apps of a repo that run on another server were last moved there; the zero
// time when none does or the record doesn't say.
func AwaySince(repo paths.Repo) time.Time {
	var since time.Time
	for _, a := range Load(repo).Apps {
		if a.place() == Home {
			continue
		}
		if t, err := time.Parse(time.RFC3339, a.MovedAt); err == nil && t.After(since) {
			since = t
		}
	}
	return since
}

// uses says what a place is used for, one phrase per app. Empty when nothing is on it.
func (st State) uses(place string) []string {
	var out []string
	for _, app := range layout.Apps() {
		a, ok := st.Apps[app]
		if !ok {
			continue
		}
		if a.place() == place {
			out = append(out, app+" runs there")
		}
	}
	return out
}

// Placement is where one app runs, for `hsctl apps where`.
type Placement struct {
	App      string
	On       string // "homeserver", "vps" or a server's name
	MovedAt  string
	Snapshot string
}

// Where lists every app and where it runs, in the stack's order.
func (s *Service) Where() []Placement {
	st := s.LoadState()
	var out []Placement
	for _, app := range layout.Apps() {
		a := st.Apps[app]
		out = append(out, Placement{App: app, On: a.place(), MovedAt: a.MovedAt, Snapshot: a.Snapshot})
	}
	return out
}

// Place is where the apps run as a group, and whether they all do: false while an app is on
// record somewhere else than the others (a record or a setting changed by hand).
// The next move brings them together.
func (s *Service) Place() (place string, together bool) {
	st := s.LoadState()
	together = true
	for i, app := range s.Group() {
		at := st.Apps[app].place()
		if i == 0 {
			place = at
		} else if at != place {
			together = false
			if place == Home {
				place = at // the place that isn't this box is the one worth naming
			}
		}
	}
	if place == "" {
		place = Home
	}
	return place, together
}

// Busy says why the server at host can't be taken away (an app runs on it), nil when nothing of
// the apps is on it. Whoever deletes a server asks first.
//
// A server an app is on counts as the one at host when it is recorded under that address, under a
// name that resolves to it, or with the same pinned SSH host key (a machine registered a second
// time, by name). Without an address to go by (host is ""), no server can be told apart from the
// ones that hold an app: it refuses while any does.
func (s *Service) Busy(host string) error {
	st := s.LoadState()
	var names []string
	for name := range st.Servers {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		uses := st.uses(name)
		if len(uses) == 0 {
			continue
		}
		if host == "" {
			return fmt.Errorf("hsctl has no address on record for the server to delete, so it can't tell it from %s, which still holds "+
				"an app: %s. Bring the apps home first: sudo hsctl apps move --to homeserver",
				name, uses[0])
		}
		if !s.isAt(st.Servers[name], host) {
			continue
		}
		return fmt.Errorf("the server at %s still holds an app: %s. Bring the apps home first: sudo hsctl apps move --to homeserver", host, uses[0])
	}
	return nil
}

// lookupHost resolves a server's name to its addresses; none when it can't be resolved.
var lookupHost = func(name string) []string {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	addrs, _ := net.DefaultResolver.LookupHost(ctx, name)
	return addrs
}

// isAt reports whether srv is the machine at the address host: recorded under it, pinned with the
// same SSH host key as the server hsctl reaches there, or recorded under a name that resolves to it.
func (s *Service) isAt(srv Server, host string) bool {
	if srv.Host == host || s.sameMachine(srv, Server{Host: host}) {
		return true
	}
	return net.ParseIP(srv.Host) == nil && slices.Contains(lookupHost(srv.Host), host)
}

// Open connects to a place an app can run on besides this box — "vps", or a registered server —
// for whoever sets something up beside the apps there (the front door). done closes the connection.
func (s *Service) Open(place string) (Machine, func(), error) {
	if place == Home {
		return nil, nil, errors.New("homeserver is this server, not one to connect to")
	}
	srv, err := s.lookup(s.LoadState(), place)
	if err != nil {
		return nil, nil, err
	}
	m, done, err := s.Connect(srv)
	if err != nil {
		return nil, nil, s.unreachable(place, srv, err)
	}
	return m, done, nil
}

// Elsewhere says what of the apps is on another server, or kept here for an app that is, one
// sentence each: what removing this box's stack would leave behind there, and delete here.
func (s *Service) Elsewhere() (there, here []string) {
	st := s.LoadState()
	for _, app := range layout.Apps() {
		a, ok := st.Apps[app]
		if !ok || a.place() == Home {
			continue
		}
		there = append(there, fmt.Sprintf("%s runs on %s", app, a.place()))
		here = append(here, fmt.Sprintf("the copy of %s's data kept on this server (%s itself runs on %s, and stays there)", app, app, a.place()))
	}
	return there, here
}

// ---- for the dashboard ---------------------------------------------------------

// VPSHost is the address of the control plane's VPS while it runs on one hsctl made (an app can
// then be moved to "vps"), "" otherwise.
func (s *Service) VPSHost() string {
	if srv, ok := s.VPS(); ok {
		return srv.Host
	}
	return ""
}
