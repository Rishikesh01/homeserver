package relocate

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/Rishikesh01/homeserver/hsctl/internal/backup"
	"github.com/Rishikesh01/homeserver/hsctl/internal/envfile"
	"github.com/Rishikesh01/homeserver/hsctl/internal/images"
	"github.com/Rishikesh01/homeserver/hsctl/internal/layout"
	"github.com/Rishikesh01/homeserver/hsctl/internal/remote"
	"github.com/Rishikesh01/homeserver/hsctl/internal/vpn"
)

// site is a place an app's compose project lives: this box, or a server. A move drives its two
// ends through it the same way.
type site struct {
	s    *Service
	name string      // "homeserver", "vps" or a server's name
	host remote.Host // docker in the app's folder there
	m    Machine     // the server; nil for this box
	srv  Server
	// place is where a snapshot's data is put back there.
	place  backup.Place
	report Report // what a server said about itself (open, with check)
}

// words names the site in a sentence.
func (x *site) words() string {
	if x.m == nil {
		return "this server"
	}
	return x.name
}

// home is this box as a site.
func (s *Service) home() *site {
	return &site{s: s, name: Home, host: s.Local, place: s.Backup.Here()}
}

// open connects to the place called name. With check, a server must also be fit to run an app
// (CheckServer's report has no problems); that's asked of a destination, not of the place an app
// is leaving.
func (s *Service) open(name string, srv Server, check bool) (*site, func(), error) {
	if name == Home {
		return s.home(), func() {}, nil
	}
	m, done, err := s.Connect(srv)
	if err != nil {
		return nil, nil, s.unreachable(name, srv, err)
	}
	x := &site{s: s, name: name, host: m, m: m, srv: srv}
	// Docker commands that belong to no app run in the folder the apps' folders go under.
	if err := m.Run("umask 077 && mkdir -p "+quote(Base), nil, io.Discard, io.Discard); err != nil {
		done()
		return nil, nil, fmt.Errorf("making ~/%s on %s: %w", Base, name, err)
	}
	image, err := s.helperImage()
	if err != nil {
		done()
		return nil, nil, err
	}
	x.place = &serverPlace{m: m, image: image, out: s.Out, err: s.Err}
	if check {
		if x.report, err = probe(m); err != nil {
			done()
			return nil, nil, err
		}
		if p := x.report.Problems(); len(p) > 0 {
			done()
			return nil, nil, fmt.Errorf("%s can't run an app yet:\n  - %s\ncheck it again with: hsctl server check %s",
				name, strings.Join(p, "\n  - "), name)
		}
	}
	return x, done, nil
}

// docker runs a docker command in a folder at the site and returns what it printed.
func (x *site) docker(dir string, args ...string) (string, error) {
	var out, errb bytes.Buffer
	if err := x.host.Docker(dir, nil, &out, &errb, args...); err != nil {
		return out.String(), fmt.Errorf("docker %s on %s: %w %s", strings.Join(args, " "), x.words(), err, strings.TrimSpace(errb.String()))
	}
	return out.String(), nil
}

// allVolumes are the volumes of the app's compose project there, caches included.
func (x *site) allVolumes(app string) ([]string, error) {
	out, err := x.docker("", "volume", "ls", "--format", "{{.Name}}")
	if err != nil {
		return nil, err
	}
	var vols []string
	for _, v := range strings.Fields(out) {
		if strings.HasPrefix(v, app+"_") {
			vols = append(vols, v)
		}
	}
	sort.Strings(vols)
	return vols, nil
}

// containers are the app's containers that exist there, running or not.
func (x *site) containers(app string) ([]string, error) {
	out, err := x.docker("", "ps", "-a", "--format", "{{.Names}}")
	if err != nil {
		return nil, err
	}
	have := strings.Fields(out)
	var found []string
	for _, c := range layout.AppContainers(app) {
		for _, h := range have {
			if h == c {
				found = append(found, c)
			}
		}
	}
	return found, nil
}

// folder is the app's compose folder on a server, from the login user's home.
func folder(app string) string { return Base + "/" + app }

// exists reports whether a path (from the login user's home) is there on the server.
func (x *site) exists(path string) bool {
	return x.m != nil && x.m.Run("test -e "+quote(path), nil, io.Discard, io.Discard) == nil
}

// deployed reports whether this hsctl put the app's folder on the server.
func (x *site) deployed(app string) bool { return x.mine(folder(app)) }

// mine reports whether the folder on the server carries hsctl's marker, and not that of another
// homeserver's hsctl. (A marker that names nobody is from before they did, and counts as ours.)
func (x *site) mine(dir string) bool {
	owner, marked := x.owner(dir)
	return marked && (owner == "" || owner == x.s.LoadState().ID)
}

// owner is who the marker in a folder on the server names, and whether there is a marker at all.
func (x *site) owner(dir string) (id string, marked bool) {
	if x.m == nil {
		return "", false
	}
	var out bytes.Buffer
	if x.m.Run("cat "+quote(dir+"/"+Marker), nil, &out, io.Discard) != nil {
		return "", false
	}
	for _, line := range strings.Split(out.String(), "\n") {
		if v, ok := strings.CutPrefix(line, ownerLine); ok {
			return strings.TrimSpace(v), true
		}
	}
	return "", true
}

// claim decides what the app's names on a destination server mean before anything is written
// there. A folder, containers or volumes with those names that hsctl didn't put there are someone
// else's: writing over them would destroy data hsctl knows nothing about. With hsctl's marker
// there, they're what an interrupted move left, to be cleared first
// (leftover).
func (x *site) claim(app string) (leftover bool, err error) {
	if x.m == nil {
		return false, nil // on this box the app's names are the app's
	}
	deployed := x.deployed(app)
	cs, err := x.containers(app)
	if err != nil {
		return false, err
	}
	vols, err := x.allVolumes(app)
	if err != nil {
		return false, err
	}
	if !deployed {
		theirs := append(cs, vols...)
		what := map[bool]string{true: "a container", false: "a volume"}[len(cs) > 0]
		if len(theirs) == 0 && x.exists(folder(app)) {
			theirs, what = []string{"~/" + folder(app)}, "a folder"
		}
		if _, marked := x.owner(folder(app)); marked {
			return false, fmt.Errorf("%s already has %s, put there by the hsctl of another homeserver. A machine runs the apps of one "+
				"homeserver: take them off it from that one first (sudo hsctl apps move --to homeserver, there)", x.name, app)
		}
		if len(theirs) > 0 {
			return false, fmt.Errorf("%s already has %s that hsctl didn't put there: %s. Moving %s there would overwrite it — "+
				"remove or rename it on that machine first", x.name, what, strings.Join(theirs, ", "), app)
		}
	}
	return deployed, nil
}

// free is how many bytes are free where the site keeps Docker's volumes.
func (x *site) free() (int64, error) {
	if x.m == nil {
		return x.s.HomeFree()
	}
	return x.report.FreeDisk, nil
}

// homeFree asks this box's Docker where its data is and the filesystem how much is free there.
func (s *Service) homeFree() (int64, error) {
	out, err := s.home().docker("", "info", "-f", "{{.DockerRootDir}}")
	if err != nil {
		return 0, err
	}
	var fsStat syscall.Statfs_t
	if err := syscall.Statfs(strings.TrimSpace(out), &fsStat); err != nil {
		return 0, fmt.Errorf("free space under %s: %w", strings.TrimSpace(out), err)
	}
	return int64(fsStat.Bavail) * int64(fsStat.Bsize), nil
}

// up starts the app there.
func (x *site) up(app string) error {
	if err := x.place.EnsureNetwork(layout.EdgeNetwork); err != nil {
		return err
	}
	_, err := x.docker(app, "compose", "up", "-d", "--quiet-pull", "--remove-orphans")
	return err
}

// down stops the app there and removes its containers. Its volumes stay.
func (x *site) down(app string) error {
	_, err := x.docker(app, "compose", "down", "--remove-orphans")
	return err
}

// quiesce stops whatever writes to the app's data there, for a backup of the app as it is at that
// moment. For every app but Nextcloud that is the app itself, as down. Nextcloud's database is
// left running (rest), with nothing writing to it any more: the backup dumps it, and a restore
// rebuilds the database from that dump — which, unlike its files, any machine can read.
func (x *site) quiesce(app string) (rest bool, err error) {
	if app != layout.NextcloudFolder {
		return false, x.down(app)
	}
	if on, err := x.running(layout.NextcloudDB); err != nil {
		return false, err
	} else if !on {
		return false, x.down(app)
	}
	for _, c := range layout.AppContainers(app) {
		if on, err := x.running(c); err != nil {
			return true, err
		} else if c == layout.NextcloudDB || !on {
			continue
		}
		if _, err := x.docker("", "stop", c); err != nil {
			return true, err
		}
	}
	return true, nil
}

// remove deletes the app from the site: its containers, its volumes and, on a server, its folder.
// On this box the folder is the repo's own and stays.
func (x *site) remove(app string) error {
	if x.m == nil || x.deployed(app) {
		if _, err := x.docker(app, "compose", "down", "-v", "--remove-orphans"); err != nil {
			return err
		}
	}
	// `down -v` only removes the volumes compose made itself: the ones a put-back created go by name.
	vols, err := x.allVolumes(app)
	if err != nil {
		return err
	}
	if len(vols) > 0 {
		if _, err := x.docker("", append([]string{"volume", "rm"}, vols...)...); err != nil {
			return err
		}
	}
	if x.m == nil {
		return nil
	}
	var errb bytes.Buffer
	if err := x.m.Run("rm -rf "+quote(folder(app)), nil, io.Discard, &errb); err != nil {
		return fmt.Errorf("deleting ~/%s on %s: %w %s", folder(app), x.name, err, strings.TrimSpace(errb.String()))
	}
	return nil
}

// wait returns once the app answers at the site, or says it didn't within the time it gets.
func (x *site) wait(app string) error {
	deadline := time.Now().Add(x.s.StartWait)
	for {
		err := x.answers(app)
		if err == nil {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("%s was started on %s but didn't answer within %s (%v)", app, x.words(), x.s.StartWait, err)
		}
		time.Sleep(x.s.Poll)
	}
}

// answers checks the app once. On a server it asks the app's own port on the loopback for a page,
// through the SSH connection; any answer but a server error counts (a login page, a redirect).
// On this box the apps publish no port — Caddy is the way in — so its containers running is what
// can be seen.
func (x *site) answers(app string) error {
	if x.m == nil {
		for _, c := range layout.AppContainers(app) {
			out, err := x.docker("", "inspect", "-f", "{{.State.Status}}", c)
			if err != nil {
				return err
			}
			if state := strings.TrimSpace(out); state != "running" {
				return fmt.Errorf("%s is %s", c, state)
			}
		}
		return nil
	}
	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(x.s.port(app)))
	client := &http.Client{Timeout: 15 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Transport: &http.Transport{DisableKeepAlives: true,
			DialContext: func(context.Context, string, string) (net.Conn, error) { return x.m.Dial(addr) }}}
	resp, err := client.Get("http://localhost:" + strconv.Itoa(x.s.port(app)) + "/")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 500 {
		return fmt.Errorf("it answers %s", resp.Status)
	}
	return nil
}

// plainHTTP lets the Nextcloud on a server answer plain http://localhost:<port> with links that
// stay there. Its settings file, which is part of its data, says every link is https whatever the
// request was: at home Nextcloud saved the container's OVERWRITEPROTOCOL into it. The override
// unsets that variable on a server (override), but the saved value still wins, and the login page
// at the forwarded port would lead to an https address nothing answers. Taken out, Nextcloud goes
// by the request: https at its VPN name, where the front door says so (X-Forwarded-Proto), http on
// the loopback. Back home the container's own setting rules again, saved or not.
func (x *site) plainHTTP() error {
	_, err := x.docker("", "exec", "-u", "www-data", layout.NextcloudApp, "php", "occ", "config:system:delete", "overwriteprotocol")
	if err != nil {
		return fmt.Errorf("letting Nextcloud answer plain http on %s's loopback: %w", x.name, err)
	}
	return nil
}

// ---- the app's folder on a server ---------------------------------------------

// port is the app's HTTPS port at this box's LAN address (caddy/.env, else the default). On a
// server the app's own port is published on the loopback under the same number.
func (s *Service) port(app string) int { return vpn.Port(s.Repo, app) }

// override is the compose override an app runs with on a server. At home the app publishes no
// port: Caddy reaches it over the edge network. A server has no Caddy of ours, so the app's port
// is published — on the loopback only, never on an address anyone else can reach — under the
// number it has on the LAN, for the front door there (vpn.DoorCompose) and for a forward made by
// hand (ssh -L).
func (s *Service) override(app string) string {
	web := layout.AppWeb[app]
	var b strings.Builder
	fmt.Fprintf(&b, "# Written by hsctl when %s was moved to this server; replaced at every move.\n", app)
	b.WriteString("# The app's port, on this machine's loopback only: nothing here is open to the network.\n")
	fmt.Fprintf(&b, "services:\n  %s:\n    ports:\n      - \"127.0.0.1:%d:%d\"\n", web.Service, s.port(app), web.Port)
	if app == layout.NextcloudFolder {
		// At home every request comes through Caddy's HTTPS, so Nextcloud is told its links are
		// https whatever it sees. Here it's also reached as plain http://localhost:<port>, where
		// forced https links would lead nowhere: unset, it goes by what the request (or a trusted
		// proxy's X-Forwarded-Proto) says.
		b.WriteString("    environment:\n      OVERWRITEPROTOCOL: \"\"\n")
	}
	return b.String()
}

// folderFiles reads the app's compose folder on this box as the files a server gets (name ->
// content), and the sub-folders among them: compose bind-mounts those into containers, which
// read them as their own users. Left out: the *.example templates, and a local compose override
// (it's about this box; the server gets hsctl's own).
func (s *Service) folderFiles(app string) (files map[string]string, subdirs []string, err error) {
	root := s.Repo.Path(app)
	files = map[string]string{}
	seen := map[string]bool{}
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, path)
		name := d.Name()
		if d.IsDir() || !d.Type().IsRegular() || strings.HasSuffix(name, ".example") || strings.HasPrefix(name, ".hsctl-tmp-") {
			return nil
		}
		if rel == layout.ComposeOverride {
			s.say("(%s/%s is this server's own override: it isn't copied)", app, layout.ComposeOverride)
			return nil
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		files[filepath.ToSlash(rel)] = string(b)
		if top, _, nested := strings.Cut(filepath.ToSlash(rel), "/"); nested && !seen[top] {
			seen[top] = true
			subdirs = append(subdirs, top)
		}
		return nil
	})
	if err != nil {
		return nil, nil, fmt.Errorf("reading %s's folder: %w", app, err)
	}
	if _, ok := files["docker-compose.yml"]; !ok {
		return nil, nil, fmt.Errorf("%s has no docker-compose.yml on this server", root)
	}
	files[layout.ComposeOverride] = s.override(app)
	files[Marker] = s.marker("hsctl put this folder here when " + app + " was moved to this machine, and deletes it when the app leaves.")
	return files, subdirs, nil
}

// deploy puts the app's compose folder on the server: its compose file and .env as they are
// here, whatever else the folder holds, and hsctl's override.
func (x *site) deploy(app string) error {
	files, subdirs, err := x.s.folderFiles(app)
	if err != nil {
		return err
	}
	if err := x.m.Write(app, files); err != nil {
		return fmt.Errorf("copying %s's folder to %s: %w", app, x.name, err)
	}
	// The folder and its .env stay the login user's alone. What compose bind-mounts from it is
	// read inside containers by other users (nginx's, for the image tool's pages).
	for _, d := range subdirs {
		var errb bytes.Buffer
		if err := x.m.Run("chmod -R a+rX "+quote(folder(app)+"/"+d), nil, io.Discard, &errb); err != nil {
			return fmt.Errorf("opening %s/%s on %s to its container: %w %s", app, d, x.name, err, strings.TrimSpace(errb.String()))
		}
	}
	return nil
}

// helperImage is the image of the throwaway container that unpacks data into a volume on a
// server: Caddy's pin, the small Alpine image the control plane's data is copied with too.
func (s *Service) helperImage() (string, error) {
	b, err := os.ReadFile(s.Repo.Path(layout.Proxy, "docker-compose.yml"))
	if err != nil {
		return "", err
	}
	env, _ := envfile.Read(s.Repo.Path(layout.Proxy, ".env"))
	for _, line := range strings.Split(string(b), "\n") {
		if name, def, ok := images.ParseComposeImage(line); ok {
			if ref := images.EffectiveRef(name, def, env); ref != "" {
				return ref, nil
			}
		}
	}
	return "", errors.New("caddy/docker-compose.yml pins no image to unpack the data with")
}

// ---- a server as the place a snapshot is put back -------------------------------

// serverPlace puts a snapshot's data into Docker volumes on a server. The files are streamed as
// a tar archive over SSH into a throwaway container that has the volume mounted: the login user
// needn't be root, and nothing is written to the server's disk outside the volume.
type serverPlace struct {
	m        Machine
	image    string
	out, err io.Writer
}

func (p *serverPlace) Docker(dir string, stdin io.Reader, stdout, stderr io.Writer, args ...string) error {
	return p.m.Docker(dir, stdin, stdout, stderr, args...)
}

func (p *serverPlace) EnsureNetwork(name string) error {
	if p.m.Docker("", nil, io.Discard, io.Discard, "network", "inspect", name) == nil {
		return nil
	}
	var errb bytes.Buffer
	if err := p.m.Docker("", nil, io.Discard, &errb, "network", "create", name); err != nil && !strings.Contains(errb.String(), "already exists") {
		return fmt.Errorf("create docker network %q on %s: %w %s", name, p.m.Name(), err, strings.TrimSpace(errb.String()))
	}
	return nil
}

// unpack runs script in a throwaway container with the volume at /data and the archive on stdin.
func (p *serverPlace) unpack(volume, script string, write func(io.Writer) error, args ...string) error {
	pr, pw := io.Pipe()
	wrote := make(chan error, 1)
	go func() {
		err := write(pw)
		_ = pw.CloseWithError(err)
		wrote <- err
	}()
	var errb bytes.Buffer
	run := append([]string{"run", "--rm", "-i", "--network", "none", "-v", volume + ":/data", "--entrypoint", "sh", p.image, "-c", script, "sh"}, args...)
	err := p.m.Docker("", pr, io.Discard, &errb, run...)
	// A container that died early leaves the writer blocked on the pipe: unblock it.
	_ = pr.CloseWithError(errors.New("the container on the server stopped reading"))
	werr := <-wrote
	if err != nil {
		return fmt.Errorf("%w %s", err, strings.TrimSpace(errb.String()))
	}
	// An archive cut short at a file's edge unpacks without complaint: the reading side's word
	// isn't enough.
	return werr
}

func (p *serverPlace) PutVolume(name, src string) error {
	var errb bytes.Buffer
	if err := p.m.Docker("", nil, io.Discard, &errb, "volume", "create", name); err != nil { // no-op if it already exists
		return fmt.Errorf("create volume: %w %s", err, strings.TrimSpace(errb.String()))
	}
	// Emptied first, as at home: files deleted since must not come back from an older copy.
	err := p.unpack(name, "find /data -mindepth 1 -delete && tar -C /data -xf -", func(w io.Writer) error { return tarTree(src, w) })
	if err != nil {
		return fmt.Errorf("copy restored data: %w", err)
	}
	fmt.Fprintf(p.out, "  restored %s on %s\n", name, p.m.Name())
	return nil
}

// Sums reads back what the volume holds on the server: every file's checksum, worked out there by
// a throwaway container that has the volume mounted read-only.
func (p *serverPlace) Sums(volume string) (backup.Sums, error) {
	var out, errb bytes.Buffer
	err := p.m.Docker("", nil, &out, &errb, "run", "--rm", "--network", "none", "-v", volume+":/data:ro",
		"--entrypoint", "sh", p.image, "-c", "cd /data && "+backup.SumsScript, "sh")
	if err != nil {
		return nil, fmt.Errorf("%w %s", err, strings.TrimSpace(errb.String()))
	}
	return backup.ParseSums(out.String())
}

// Overlay adds files to the volume's top folder, owned like the volume (the staged copies belong
// to the admin of this box, not to the container's user).
func (p *serverPlace) Overlay(volume string, files []string) error {
	names := make([]string, len(files))
	for i, f := range files {
		names[i] = filepath.Base(f)
	}
	return p.unpack(volume, `tar -C /data -xf - && cd /data && chown "$(stat -c %u:%g /data)" "$@"`,
		func(w io.Writer) error { return tarFiles(files, w) }, names...)
}

// tarTree writes the folder src as a tar archive: its files, folders and symlinks, with their
// modes and numeric owners — the folder's own too (as "./"), which become the volume's: an app
// that doesn't run as root has to own the top of its data. The names of the owners are left out
// on purpose: the container that unpacks it would look them up in its own passwd, where www-data
// is another number than in the app's image. Sockets and device files aren't data and are skipped.
func tarTree(src string, w io.Writer) error {
	tw := tar.NewWriter(w)
	err := filepath.Walk(src, func(path string, fi os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, path)
		return tarEntry(tw, path, filepath.ToSlash(rel), fi)
	})
	if err != nil {
		return err
	}
	return tw.Close()
}

// tarFiles writes single files, each under its base name.
func tarFiles(files []string, w io.Writer) error {
	tw := tar.NewWriter(w)
	for _, f := range files {
		fi, err := os.Lstat(f)
		if err != nil {
			return err
		}
		if err := tarEntry(tw, f, filepath.Base(f), fi); err != nil {
			return err
		}
	}
	return tw.Close()
}

func tarEntry(tw *tar.Writer, path, name string, fi os.FileInfo) error {
	mode := fi.Mode()
	if !mode.IsRegular() && !mode.IsDir() && mode&os.ModeSymlink == 0 {
		return nil
	}
	link := ""
	if mode&os.ModeSymlink != 0 {
		var err error
		if link, err = os.Readlink(path); err != nil {
			return err
		}
	}
	hdr, err := tar.FileInfoHeader(fi, link)
	if err != nil {
		return err
	}
	hdr.Name = name
	if mode.IsDir() {
		hdr.Name += "/"
	}
	// GNU format: long names in the form busybox tar reads, and times to the second.
	hdr.Format = tar.FormatGNU
	hdr.Uname, hdr.Gname = "", ""
	hdr.ModTime = hdr.ModTime.Truncate(time.Second)
	hdr.AccessTime, hdr.ChangeTime = time.Time{}, time.Time{}
	if err := tw.WriteHeader(hdr); err != nil {
		return err
	}
	if !mode.IsRegular() {
		return nil
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	// Exactly the size the header promised, should the file grow or shrink meanwhile (it can't:
	// it's an extraction nobody else writes to — but a short copy must be an error, not a hang).
	_, err = io.CopyN(tw, f, hdr.Size)
	return err
}

// running reports whether a container runs at the site. A container that isn't there doesn't; one
// that can't be asked about is an error, never "stopped": taken for at rest, a database that runs
// would be copied as it is written to.
func (x *site) running(container string) (bool, error) {
	out, err := x.docker("", "ps", "-a", "--format", "{{.Names}}")
	if err != nil {
		return false, err
	}
	if !slices.Contains(strings.Fields(out), container) {
		return false, nil
	}
	if out, err = x.docker("", "inspect", "-f", "{{.State.Status}}", container); err != nil {
		return false, err
	}
	return strings.TrimSpace(out) == "running", nil
}
