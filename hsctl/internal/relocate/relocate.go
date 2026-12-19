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
	"context"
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
	// atRest is the app whose stopped copy on this box a move is backing up as it lies: Pull
	// fetches nothing over it.
	atRest string
	// moving is the app a move is under way for: stopped on its server by that move, it isn't
	// reported as down there.
	moving string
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
	// Pending is a move of the app that was started and isn't recorded as finished yet.
	Pending *Pending `json:"pending,omitempty"`
}

// Pending is a move under way, written down before the new place is touched. A move that ends —
// done, failed or undone — takes it away again; one that is cut off (the power, a kill) leaves it,
// and with it what the copy at the new place is.
type Pending struct {
	// To is the place the app is being made at.
	To string `json:"to"`
	// Snapshot is the snapshot whose data it gets there.
	Snapshot string `json:"snapshot,omitempty"`
	// Named is set before the app's name is pointed at the new place. From then on that copy may be
	// the one in use, and hold what nothing else does: it is never cleared as a leftover, and the
	// move is finished instead of started over.
	Named bool `json:"named,omitempty"`
	// Unsaved is what the finished move records for the copy the app leaves (App.Unsaved).
	Unsaved bool `json:"unsaved,omitempty"`
	// SourceGone: the move was told the app's server can't be reached any more.
	SourceGone bool `json:"source_gone,omitempty"`
}

// put records an app, or takes it out of the record when it is as on a box no app ever left.
func (st State) put(app string, a App) {
	if a.place() == Home && a.Previous == "" && a.Pending == nil {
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
		} else if p := a.Pending; p != nil && p.Named && p.To != Home {
			// A move away that was cut off once the app ran at its new place under its name: the
			// copy here must not be started beside it, nor pass for the app in a snapshot.
			out[app] = p.To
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
		if a.Pending != nil && a.Pending.To == place && place != a.place() {
			out = append(out, "a move of "+app+" there was started and isn't finished")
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
	// Unfinished is the place a move of the app was started to and never recorded as done or
	// undone ("" when there is none); Named whether the app was started there under its name
	// before the move was cut off, so that the copy there may be the one in use.
	Unfinished string
	Named      bool
}

// Where lists every app and where it runs, in the stack's order.
func (s *Service) Where() []Placement {
	st := s.LoadState()
	var out []Placement
	for _, app := range layout.Apps() {
		a := st.Apps[app]
		p := Placement{App: app, On: a.place(), Previous: a.Previous, MovedAt: a.MovedAt, Snapshot: a.Snapshot, Unsaved: a.Unsaved && a.Previous != ""}
		if a.Pending != nil && a.Pending.To != a.place() {
			p.Unfinished, p.Named = a.Pending.To, a.Pending.Named
		}
		out = append(out, p)
	}
	return out
}

// Busy says why the server at host can't be taken away (an app runs on it, or left its old copy
// there), nil when nothing of the apps is on it. Whoever deletes a server asks first.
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
				"an app: %s. Move it away (sudo hsctl apps move <app> --to homeserver) or delete its old copy (hsctl apps remove-old <app>) first",
				name, uses[0])
		}
		if !s.isAt(st.Servers[name], host) {
			continue
		}
		return fmt.Errorf("the server at %s still holds an app: %s. Move it away (sudo hsctl apps move <app> --to homeserver) "+
			"or delete its old copy (hsctl apps remove-old <app>) first", host, uses[0])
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
		if !ok {
			continue
		}
		if a.place() != Home {
			there = append(there, fmt.Sprintf("%s runs on %s", app, a.place()))
			copy := fmt.Sprintf("the copy of %s's data kept on this server (%s itself runs on %s, and stays there)", app, app, a.place())
			// The copy here is the one place for what was written to the app before it left, when
			// it left as an older snapshot has it (App.Unsaved).
			if a.Previous == Home && a.Unsaved {
				copy = fmt.Sprintf("the old copy of %s kept on this server, which holds data NO backup has: %s went to %s as an older "+
					"snapshot has it, and what was written to it here after that snapshot is in this copy alone", app, app, a.place())
			}
			here = append(here, copy)
		}
		if p := a.Pending; p != nil && p.Named && p.To != a.place() && p.To != Home {
			there = append(there, fmt.Sprintf("%s may run on %s: a move there was cut off after the app was started", app, p.To))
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
