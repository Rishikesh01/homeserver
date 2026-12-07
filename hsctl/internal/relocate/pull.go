package relocate

import (
	"archive/tar"
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"time"

	"github.com/Rishikesh01/homeserver/hsctl/internal/backup"
	"github.com/Rishikesh01/homeserver/hsctl/internal/envfile"
	"github.com/Rishikesh01/homeserver/hsctl/internal/fsutil"
	"github.com/Rishikesh01/homeserver/hsctl/internal/layout"
	"github.com/Rishikesh01/homeserver/hsctl/internal/paths"
)

// Backing up an app that runs on another server. The backup repository and its password stay on
// this box, so the server can't back itself up: instead this box fetches the app's data over the
// SSH connection, into the volumes the app has here — the copy it left, which so becomes a mirror
// of the app as it is today — and the snapshot takes those like any other app's. A snapshot so
// looks the same wherever the app ran when it was taken, and every restore works on it.
//
// The data comes as a tar stream of each whole volume, every time: nothing on the server tells
// what changed since the last run. That is fine for an app of a few gigabytes, and slow for one
// with hundreds.

// pullScratch is where an app's data lands before it replaces the mirror (under backups/, which
// git ignores): plaintext copies, deleted when the pull ends. The mirror is only replaced once
// everything has arrived, so a connection that drops half-way leaves the last good copy whole.
func (s *Service) pullScratch() string { return s.Repo.Path(paths.Backups, "pull") }

// Pull fetches the current data of an app that runs on another server into this box's volumes
// for it, with the care a backup takes at home: Vaultwarden is stopped there for the moment its
// database files are copied, and Nextcloud's database is dumped there, the dump landing in
// staging (the backup's staging folder). An app that is stopped on its server is at rest and is
// copied as it lies. The app's .env and compose file aren't fetched: the ones here are what it
// runs with there.
//
// It is the backup's Fetch. An error from before the data replaces the copy here means nothing was
// changed on this box. One from then on wraps backup.ErrCopyBroken: the volumes here are part old,
// part new, and must not go into a snapshot as the app's last good data.
func (s *Service) Pull(app, staging string) error {
	warning, err := s.pull(app, staging)
	if warning != "" {
		// Said with whatever else went wrong: an error must not hide that the app is down there.
		return &backup.FetchWarning{Msg: warning, Err: err}
	}
	return err
}

// pull is Pull; warning is what it left wrong on the app's server, whether or not it went through.
func (s *Service) pull(app, staging string) (warning string, err error) {
	st := s.LoadState()
	place := st.Apps[app].place()
	if place == Home {
		return warning, nil
	}
	srv, err := s.lookup(st, place)
	if err != nil {
		return warning, err
	}
	x, done, err := s.open(place, srv, false)
	if err != nil {
		return warning, err
	}
	defer done()
	all, err := x.allVolumes(app)
	if err != nil {
		return warning, err
	}
	vols := backup.AppVolumes(all, app)
	if len(vols) == 0 {
		// An app that keeps no data — unless it has some here: then its volumes are gone from its
		// server, and the copy on this box must not pass for the app as it is today.
		if here, herr := s.home().allVolumes(app); herr == nil && len(backup.AppVolumes(here, app)) > 0 {
			return warning, fmt.Errorf("%s has no data volumes on %s any more, though it has some on this server: nothing could be fetched. "+
				"Look at it there (docker volume ls)", app, place)
		}
		return warning, nil
	}

	scratch := s.pullScratch()
	// A run that is interrupted leaves no plaintext copy behind. (While Vaultwarden is stopped
	// for its database, the interrupt is that window's: it starts Vaultwarden again first.)
	defer x.clearOnInterrupt(scratch)()
	defer os.RemoveAll(scratch)
	if err := backup.PrepareTarget(scratch); err != nil {
		return warning, err
	}
	// The layout of an extracted snapshot, so that the same code checks it and puts it into the volumes.
	data := func(vol string) string {
		return filepath.Join(scratch, "var", "lib", "docker", "volumes", vol, "_data")
	}
	for _, vol := range vols {
		if err := x.fetch(vol, "tar -C /data -cf - .", data(vol)); err != nil {
			return warning, fmt.Errorf("fetching %s from %s: %w", vol, place, err)
		}
		s.say("  fetched %s from %s", vol, place)
	}
	dump := ""
	switch app {
	case layout.Vaultwarden:
		if warning, err = x.fetchVaultwardenDB(data(layout.VaultwardenVolume)); err != nil {
			return warning, err
		}
	case layout.NextcloudFolder:
		if dump, err = x.dumpNextcloud(scratch); err != nil {
			return warning, err
		}
	}
	plan, err := backup.PlanApp(app, scratch, vols)
	if err != nil {
		return warning, fmt.Errorf("what came from %s isn't %s's data: %w", place, app, err)
	}
	broken := func(err error) error {
		return fmt.Errorf("replacing the copy of %s on this server with its data from %s: %w: %w", app, place, backup.ErrCopyBroken, err)
	}
	// From here the volumes on this box are neither the old copy nor the new one, until the end:
	// the mark keeps them out of a snapshot if this breaks off, tonight and on later nights.
	mark := backup.IncompleteMark(s.Repo, app)
	if err := fsutil.WritePrivate(mark, "the copy of "+app+"'s data on this server was being replaced\n"); err != nil {
		return warning, err
	}
	// whole: the copy is complete again.
	whole := func() error {
		if err := os.Remove(mark); err != nil {
			// The copy is good; only its mark is wrong, and would keep it out of the snapshots.
			warning = strings.TrimSpace(warning + "\n" + fmt.Sprintf("the copy of %s on this server is whole again, but the file that marks it "+
				"incomplete couldn't be removed (%v): delete %s, or the backups keep leaving %s out", app, err, mark, app))
		}
		return nil
	}
	if _, err := s.Backup.Put(plan, s.Backup.Here()); err != nil {
		return warning, broken(err)
	}
	// The staged databases belong to the data just put in place: Vaultwarden's is inside its
	// volume, Nextcloud's is the dump from its server — or none, when it's at rest there.
	switch app {
	case layout.Vaultwarden:
		if err := os.RemoveAll(filepath.Join(staging, layout.Vaultwarden)); err != nil {
			return warning, broken(err)
		}
	case layout.NextcloudFolder:
		staged := filepath.Join(staging, backup.NextcloudDumpFile)
		if dump == "" {
			if err := os.Remove(staged); err != nil && !os.IsNotExist(err) {
				return warning, broken(err)
			}
			return warning, whole()
		}
		if err := os.Rename(dump, staged); err != nil {
			return warning, broken(err)
		}
		fsutil.InheritOwner(staged)
	}
	return warning, whole()
}

// clearOnInterrupt is the one thing that happens when the process is told to stop during a fetch,
// until the function it returns is called: Vaultwarden is started again on its server, if the
// fetch has it stopped there at that moment (restartOnInterrupt), then dir — the plaintext copy
// fetched so far — is removed, and the process exits. One handler for both, so that a signal is
// never taken by one that then leaves the other undone.
func (x *site) clearOnInterrupt(dir string) (stop func()) {
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, backup.StopSignals()...)
	done := make(chan struct{})
	go func() {
		select {
		case sig := <-sigs:
			fmt.Fprintf(x.s.Err, "\ninterrupted (%v) while fetching from %s — removing what was fetched so far\n", sig, x.name)
			x.restartMu.Lock()
			restart := x.restart
			x.restartMu.Unlock()
			if restart != nil {
				fmt.Fprintf(x.s.Err, "vaultwarden is stopped on %s for the copy of its database — starting it again first\n", x.name)
				if err := restart(); err != nil {
					fmt.Fprintf(x.s.Err, "vaultwarden could NOT be started again on %s (%v) — start it there: %s\n", x.name, err, startHint(x.name, layout.Vaultwarden))
				}
			}
			removeFor(dir)
			os.Exit(130)
		case <-done:
		}
	}()
	return func() {
		signal.Stop(sigs)
		close(done)
	}
}

// restartOnInterrupt says what an interrupt has to start again on the server before the process
// exits; nil for nothing.
func (x *site) restartOnInterrupt(restart func() error) {
	x.restartMu.Lock()
	x.restart = restart
	x.restartMu.Unlock()
}

// removeFor removes dir on the way out of the process, while an unpack may still be writing into
// it: again until nothing is left, for a moment at most.
func removeFor(dir string) {
	for i := 0; i < 20; i++ {
		_ = os.RemoveAll(dir)
		if _, err := os.Lstat(dir); os.IsNotExist(err) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// running reports whether a container runs at the site.
func (x *site) running(container string) bool {
	out, err := x.docker("", "inspect", "-f", "{{.State.Status}}", container)
	return err == nil && strings.TrimSpace(out) == "running"
}

// fetch runs script in a throwaway container on the server with the volume at /data (read-only)
// and unpacks the tar archive it prints into dir on this box.
func (x *site) fetch(volume, script, dir string) error {
	image, err := x.s.helperImage()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	pr, pw := io.Pipe()
	unpacked := make(chan error, 1)
	go func() {
		err := untar(pr, dir)
		// The rest is read to its end either way. Done well, tar pads its archive past the end
		// marker. Given up on (this box's disk is full, say), the server's side must still be able
		// to finish: with nothing reading, its tar blocks, the command over SSH never returns, and
		// the backup would hang with its lock held — and with Vaultwarden stopped there, when this
		// was the copy of its database.
		_, _ = io.Copy(io.Discard, pr)
		unpacked <- err
	}()
	var errb bytes.Buffer
	err = x.m.Docker("", nil, pw, &errb, "run", "--rm", "--network", "none", "-v", volume+":/data:ro", "--entrypoint", "sh", image, "-c", script, "sh")
	_ = pw.Close()
	// What went wrong on this side comes first: the server's side then only failed for it. Unless
	// the archive just stopped short: then the server's side ended first, and it says why.
	if uerr := <-unpacked; uerr != nil {
		if err != nil && errors.Is(uerr, io.ErrUnexpectedEOF) {
			return fmt.Errorf("the archive stopped part-way: %w %s", err, strings.TrimSpace(errb.String()))
		}
		return uerr
	}
	if err != nil {
		return fmt.Errorf("%w %s", err, strings.TrimSpace(errb.String()))
	}
	return nil
}

// vaultwardenDB prints Vaultwarden's SQLite fileset (db.sqlite3 with its -wal and -shm) as a tar
// archive, or nothing when there's no database yet.
const vaultwardenDB = `cd /data && set -- db.sqlite3*; [ -e "$1" ] || exit 0; tar -cf - "$@"`

// fetchVaultwardenDB replaces the database files in dir — fetched with the rest of the volume
// while Vaultwarden ran, so possibly torn — with a consistent set, copied while Vaultwarden is
// stopped on the server for that moment. Stopped already, the files that came are at rest.
// warning is set when the copy went well but Vaultwarden couldn't be started there again: the
// backup must end with that, or the password manager stays down unnoticed.
func (x *site) fetchVaultwardenDB(dir string) (warning string, err error) {
	if !x.running(layout.Vaultwarden) {
		return "", nil
	}
	restart := func() error {
		_, err := x.docker("", "start", layout.Vaultwarden)
		return err
	}
	// As at home: an interrupt during the stop restarts the password manager before hsctl exits
	// (clearOnInterrupt). Said before the stop and until after the restart: started twice does
	// no harm, left stopped does.
	x.restartOnInterrupt(restart)
	defer x.restartOnInterrupt(nil)
	down := func(err error) string {
		msg := fmt.Sprintf("vaultwarden is DOWN on %s: it couldn't be started again after the backup's brief stop (%v) — start it there: %s",
			x.name, firstLine(err.Error()), startHint(x.name, layout.Vaultwarden))
		fmt.Fprintln(x.s.Err, msg)
		return msg
	}
	if _, err := x.docker("", "stop", layout.Vaultwarden); err != nil {
		// A stop that failed may have stopped it all the same.
		if rerr := restart(); rerr != nil {
			warning = down(rerr)
		}
		return warning, err
	}
	fresh := dir + ".db"
	defer os.RemoveAll(fresh)
	ferr := x.fetch(layout.VaultwardenVolume, vaultwardenDB, fresh)
	// Always, even if the copy failed: the password manager is never left down.
	if err := restart(); err != nil {
		warning = down(err)
	}
	if ferr != nil {
		return warning, fmt.Errorf("copying Vaultwarden's database from %s: %w", x.name, ferr)
	}
	// The whole set is replaced: a -wal that was there while it ran and is gone now must not stay.
	torn, _ := filepath.Glob(filepath.Join(dir, "db.sqlite3*"))
	for _, f := range torn {
		if err := os.Remove(f); err != nil {
			return warning, err
		}
	}
	set, _ := filepath.Glob(filepath.Join(fresh, "db.sqlite3*"))
	for _, f := range set {
		if err := os.Rename(f, filepath.Join(dir, filepath.Base(f))); err != nil {
			return warning, err
		}
	}
	x.s.say("  vaultwarden: copied its database while it was stopped on %s for a moment", x.name)
	return warning, nil
}

// dumpNextcloud writes a consistent dump of Nextcloud's database on the server into dir and
// returns its path: the copy a restore rebuilds the database from, as at home (the volume was
// fetched while Postgres ran). With the database stopped there's nothing to dump — its volume is
// at rest — and it returns "".
func (x *site) dumpNextcloud(dir string) (string, error) {
	if !x.running(layout.NextcloudDB) {
		return "", nil
	}
	user, db := "nextcloud", "nextcloud"
	if kv, err := envfile.Read(x.s.Repo.Path(layout.NextcloudFolder, ".env")); err == nil {
		if v := kv["POSTGRES_USER"]; v != "" {
			user = v
		}
		if v := kv["POSTGRES_DB"]; v != "" {
			db = v
		}
	}
	path := filepath.Join(dir, backup.NextcloudDumpFile)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0600)
	if err != nil {
		return "", err
	}
	var errb bytes.Buffer
	err = x.m.Docker("", nil, f, &errb, "exec", layout.NextcloudDB, "pg_dump", "-U", user, db)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return "", fmt.Errorf("dumping Nextcloud's database on %s: %w %s", x.name, err, strings.TrimSpace(errb.String()))
	}
	if !backup.DumpComplete(path) {
		return "", fmt.Errorf("the dump of Nextcloud's database came from %s incomplete", x.name)
	}
	x.s.say("  nextcloud: dumped its database on %s", x.name)
	return path, nil
}

// untar unpacks a tar archive into dir: files, folders, symlinks and hard links, with their modes,
// times and numeric owners — the top folder's too (the entry "./"), which becomes the volume's.
// The owners only take when this process is root, as a backup is.
//
// The archive comes from another machine, and this runs as root: nothing in it may make a write
// land outside dir. A name is checked as text, and every write goes through an os.Root on dir, so
// a symlink the archive itself brought ("a" -> "/etc", then "a/cron.d/job") isn't followed out of
// it. A symlink may still point anywhere — a volume's own do — it just isn't walked through here.
func untar(r io.Reader, dir string) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	// Only a path that leaves dir is called that: anything else that fails is said as it is.
	failed := func(hdr *tar.Header, err error) error {
		if strings.Contains(err.Error(), "path escapes") {
			return fmt.Errorf("the archive holds %q, which is outside the volume (%v)", hdr.Name, err)
		}
		return fmt.Errorf("unpacking %q: %w", hdr.Name, err)
	}
	tr := tar.NewReader(r)
	type stamp struct {
		name string
		at   time.Time
	}
	var dirs []stamp // their times are set last: writing into a folder changes its time
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("reading the archive: %w", err)
		}
		name := filepath.Clean(filepath.FromSlash(hdr.Name))
		if !filepath.IsLocal(name) {
			return fmt.Errorf("the archive holds %q, which is outside the volume", hdr.Name)
		}
		// The header's mode is Unix's bits (01777); FileInfo turns setuid, setgid and sticky into Go's.
		mode := hdr.FileInfo().Mode() & (os.ModePerm | os.ModeSetuid | os.ModeSetgid | os.ModeSticky)
		// What an earlier entry left under this name goes first, whatever it is, so that nothing
		// is written through it: a file is never opened over a symlink, a folder never made
		// behind one.
		replace := func() error {
			if name == "." {
				return nil
			}
			return root.RemoveAll(name)
		}
		switch hdr.Typeflag {
		case tar.TypeDir:
			if fi, err := root.Lstat(name); err == nil && !fi.IsDir() {
				if err := replace(); err != nil {
					return failed(hdr, err)
				}
			}
			if name != "." {
				if err := root.MkdirAll(name, 0700); err != nil {
					return failed(hdr, err)
				}
			}
			dirs = append(dirs, stamp{name, hdr.ModTime})
		case tar.TypeReg:
			if err := replace(); err != nil {
				return failed(hdr, err)
			}
			f, err := root.OpenFile(name, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0600)
			if err != nil {
				return failed(hdr, err)
			}
			_, err = io.Copy(f, tr)
			if cerr := f.Close(); err == nil {
				err = cerr
			}
			if err != nil {
				return fmt.Errorf("writing %s: %w", filepath.Join(dir, name), err)
			}
		case tar.TypeSymlink:
			if err := replace(); err != nil {
				return failed(hdr, err)
			}
			if err := root.Symlink(hdr.Linkname, name); err != nil {
				return failed(hdr, err)
			}
		case tar.TypeLink:
			target := filepath.Clean(filepath.FromSlash(hdr.Linkname))
			if !filepath.IsLocal(target) {
				return fmt.Errorf("the archive links %q to %q, which is outside the volume", hdr.Name, hdr.Linkname)
			}
			if err := replace(); err != nil {
				return failed(hdr, err)
			}
			if err := root.Link(target, name); err != nil {
				if strings.Contains(err.Error(), "path escapes") {
					return fmt.Errorf("the archive links %q to %q, which is outside the volume (%v)", hdr.Name, hdr.Linkname, err)
				}
				return fmt.Errorf("unpacking the link %q to %q: %w", hdr.Name, hdr.Linkname, err)
			}
			continue // it shares the owner, mode and time of the file it links to
		default:
			continue // sockets and device files aren't data
		}
		if err := root.Lchown(name, hdr.Uid, hdr.Gid); err != nil && os.Geteuid() == 0 {
			return err
		}
		if hdr.Typeflag == tar.TypeSymlink {
			continue
		}
		if err := root.Chmod(name, mode); err != nil {
			return err
		}
		if hdr.Typeflag == tar.TypeReg {
			_ = root.Chtimes(name, hdr.ModTime, hdr.ModTime)
		}
	}
	for i := len(dirs) - 1; i >= 0; i-- {
		_ = root.Chtimes(dirs[i].name, dirs[i].at, dirs[i].at)
	}
	return nil
}
