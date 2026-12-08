// Package relocate moves one app at a time to another server and back: the control plane's VPS,
// or a machine of the operator's own that hsctl reaches over SSH.
//
// The mechanism is the backup's: a snapshot is taken at home, the app's share of a snapshot is
// extracted here and put back into Docker volumes on the destination with the same code a restore
// uses. The app's compose folder goes along, with an override that publishes its port on the
// destination's loopback only. The copy the app leaves behind is stopped and kept, with its data,
// so a move can be undone; it's deleted only by RemoveOld, once the operator typed the app's name.
//
// The server gets nothing of hsctl's: everything is done from this box over SSH, with the key and
// the pinned host keys the control plane's VPS is reached with.
//
// Where each app runs is kept in infra/state/apps.json. The stack and the backup read it (Away)
// so that neither starts, stops or waits for an app that isn't here.
package relocate

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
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
}

// Publisher makes an app's VPN name lead to the place it runs (access.Service): a server's place
// on the VPN, the front door with its certificate there, the name's record in NetBird's zone, and
// this box's Caddy. Move asks Ready before anything is changed, calls Publish once the app answers
// at its new place and before the old one is given up, and Unpublish for the place it left. A
// Publish that fails is undone by publishing the app where it was and unpublishing where it went.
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
}

// Server is one machine reached over SSH.
type Server struct {
	Host string `json:"host"`
	User string `json:"user"`
	Port int    `json:"port,omitempty"` // 22 when unset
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
	// Previous is the place it ran before the last move, where its stopped copy and data are still
	// kept. "" once that was deleted.
	Previous string `json:"previous,omitempty"`
	// MovedAt is when the last move finished (RFC 3339); Snapshot the snapshot it restored.
	MovedAt  string `json:"moved_at,omitempty"`
	Snapshot string `json:"snapshot,omitempty"`
	// Unsaved is set when the copy kept at Previous holds what no snapshot does: the app came away
	// from that server as an older snapshot has it, with no backup taken of it as it was there.
	// What was written to it there after that snapshot is in that copy alone.
	Unsaved bool `json:"unsaved,omitempty"`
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

// LoadState reads the state.
func (s *Service) LoadState() State { return Load(s.Repo) }

func (s *Service) saveState(st State) error {
	// Written over an unreadable file, the record of where the moved apps run would be gone.
	if st.unreadable != nil {
		return Check(s.Repo)
	}
	// "vps" only means something while an app is on that server or left a copy there: once none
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

// uses says what a place is used for, one phrase per app: running there, or its old copy kept
// there. Empty when nothing is on it.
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
		if a.Previous == place {
			out = append(out, "the old copy of "+app+" is kept there")
		}
	}
	return out
}

// Placement is where one app runs, for `hsctl apps where`.
type Placement struct {
	App      string
	On       string // "homeserver", "vps" or a server's name
	Previous string // where its old copy is kept, "" when there is none
	MovedAt  string
	Snapshot string
	// Unsaved: the old copy holds data no snapshot has (App.Unsaved); replacing or deleting it
	// asks for the app's name.
	Unsaved bool
}

// Where lists every app and where it runs, in the stack's order.
func (s *Service) Where() []Placement {
	st := s.LoadState()
	var out []Placement
	for _, app := range layout.Apps() {
		a := st.Apps[app]
		out = append(out, Placement{App: app, On: a.place(), Previous: a.Previous, MovedAt: a.MovedAt, Snapshot: a.Snapshot, Unsaved: a.Unsaved && a.Previous != ""})
	}
	return out
}

// Busy says why the server at host can't be taken away (an app runs on it, or left its old copy
// there), nil when nothing of the apps is on it. Whoever deletes a server asks first.
func (s *Service) Busy(host string) error {
	st := s.LoadState()
	var names []string
	for name := range st.Servers {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if st.Servers[name].Host != host {
			continue
		}
		if uses := st.uses(name); len(uses) > 0 {
			return fmt.Errorf("the server at %s still holds an app: %s. Move it away (sudo hsctl apps move <app> --to homeserver) "+
				"or delete its old copy (hsctl apps remove-old <app>) first", host, uses[0])
		}
	}
	return nil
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
		if !ok {
			continue
		}
		if a.place() != Home {
			there = append(there, fmt.Sprintf("%s runs on %s", app, a.place()))
			here = append(here, fmt.Sprintf("the copy of %s's data kept on this server (%s itself runs on %s, and stays there)", app, app, a.place()))
		}
		if a.Previous != "" && a.Previous != Home {
			there = append(there, fmt.Sprintf("the old copy of %s is kept on %s", app, a.Previous))
		}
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

// Snapshots lists the snapshots a move can restore, oldest first.
func (s *Service) Snapshots() ([]backup.Snapshot, error) { return s.Backup.SnapshotList() }

// OldCopy says what RemoveOld would delete for app, and the word the operator has to type for
// it. want is "" when there is no old copy to delete. Nothing is changed.
func (s *Service) OldCopy(app string) (want string, losses []string) {
	var confirm *infra.ConfirmError
	if errors.As(s.RemoveOld(app, "", false), &confirm) {
		return confirm.Want, confirm.Losses
	}
	return "", nil
}
