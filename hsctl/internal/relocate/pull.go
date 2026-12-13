package relocate

import (
	"archive/tar"
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/Rishikesh01/homeserver/hsctl/internal/backup"
	"github.com/Rishikesh01/homeserver/hsctl/internal/envfile"
	"github.com/Rishikesh01/homeserver/hsctl/internal/fsutil"
	"github.com/Rishikesh01/homeserver/hsctl/internal/interrupt"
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
// fetchTries is how often a volume's copy is tried before the app counts as not fetched.
const fetchTries = 3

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
	a := st.Apps[app]
	if s.atRest == app {
		// A move's own backup of the copy the app just left here, stopped: that copy is what the
		// snapshot is to hold, and nothing is fetched over it.
		s.say("  nothing is fetched: the copy %s left on this server, stopped, is backed up as it lies", app)
		return warning, nil
	}
	if p := a.Pending; p != nil && p.Named {
		// Which of its two copies is the app can't be told until the move is finished: nothing is
		// fetched over either.
		err := fmt.Errorf("a move of %s to %s was broken off after the app was started there, and was never recorded. "+
			"Until it is finished nothing of %s is fetched or replaced — finish it: sudo hsctl apps move %s --to %s",
			app, placeWords(p.To), app, app, p.To)
		if p.To == Home || a.place() == Home {
			// One of the two is the copy on this box — filled from a snapshot before the app was
			// started on it, or the one it left here — and may be the one in use: it is backed up
			// like an app that runs here, not as a mirror beside a database fetched on an earlier
			// night, which a restore would lay over it.
			return warning, &backup.HereCopyError{Err: err, Whole: true}
		}
		return warning, err
	}
	place := a.place()
	if place == Home {
		return warning, nil
	}
	// The fetch empties the app's volumes on this box and fills them with its data from its server.
	// Run here as well (started by hand, or by a move that never got recorded), the app would have
	// its data replaced under it, and what was written to it here would be in no snapshot.
	if up, err := s.runningHere(app); err != nil {
		return warning, err
	} else if len(up) > 0 {
		// What runs here is backed up like an app that runs here, unless its volumes are the ones a
		// fetch left incomplete (HereCopyError).
		return warning, &backup.HereCopyError{Err: fmt.Errorf("%s is recorded as running on %s, but it runs on this server too (%s). Its data "+
			"here is NOT replaced by the copy from %s. If this server is where it should run, move it here properly (sudo hsctl apps "+
			"move %s --to homeserver); if not, stop it here: docker stop %s",
			app, place, strings.Join(up, ", "), place, app, strings.Join(up, " "))}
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
	// One of its volumes gone there, the rest present: the copy of that one on this box would go
	// into the snapshot beside today's data of the others, as if it were the app's.
	if here, herr := s.home().allVolumes(app); herr == nil {
		for _, v := range backup.AppVolumes(here, app) {
			if !slices.Contains(vols, v) {
				return warning, fmt.Errorf("%s has no volume %s on %s any more, though it has one on this server: its data wasn't fetched. "+
					"Look at it there (docker volume ls)", app, v, place)
			}
		}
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
	// An app that isn't running on the server it is recorded on is copied as it lies — and said:
	// nothing else would, and it would stay down there behind backups that pass. (Stopped by the
	// move this backup is part of, it is as it should be.)
	if s.moving != app {
		var down []string
		for _, c := range layout.AppContainers(app) {
			on, err := x.running(c)
			if err != nil {
				return warning, fmt.Errorf("whether %s runs on %s couldn't be seen, so its data wasn't fetched: %w", app, place, err)
			}
			if !on {
				down = append(down, c)
			}
		}
		if len(down) > 0 {
			notUp := fmt.Sprintf("%s is NOT RUNNING on %s (%s): its data was copied as it lies there — start it there: %s",
				app, place, strings.Join(down, ", "), startHint(place, app))
			defer func() { warning = strings.TrimSpace(warning + "\n" + notUp) }()
		}
	}
	// The database first, then the files, as a backup does it at home: a file written while they
	// are copied is then at worst one the database doesn't list yet (an upload Nextcloud's file
	// scan finds), never one the database lists and the snapshot lacks (an attachment gone).
	dump, dbSet := "", ""
	switch app {
	case layout.Vaultwarden:
		dbSet = data(layout.VaultwardenVolume) + ".db"
		var copied bool
		if warning, copied, err = x.copyVaultwardenDB(dbSet); err != nil {
			return warning, err
		}
		if !copied {
			dbSet = "" // at rest there: the files that come with the volume are the database
		}
	case layout.NextcloudFolder:
		if dump, err = x.dumpNextcloud(scratch); err != nil {
			return warning, err
		}
	}
	for _, vol := range vols {
		// A volume is copied while the app writes to it, and tar gives up on a file that goes away
		// under it (a database's temporary file, an upload's chunk): tried again, from nothing.
		for try := 1; ; try++ {
			err := x.fetch(vol, "tar -C /data -cf - .", data(vol))
			if err == nil {
				break
			}
			if try == fetchTries {
				return warning, fmt.Errorf("fetching %s from %s: %w", vol, place, err)
			}
			s.say("  fetching %s from %s didn't go through (%s) — once more", vol, place, firstLine(err.Error()))
			if err := os.RemoveAll(data(vol)); err != nil {
				return warning, err
			}
		}
		s.say("  fetched %s from %s", vol, place)
	}
	if dbSet != "" {
		// The database files that came with the volume were copied while Vaultwarden ran: the set
		// copied while it was stopped takes their place.
		if err := laySet(dbSet, data(layout.VaultwardenVolume)); err != nil {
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

// clearOnInterrupt has dir — the plaintext copy fetched so far — removed if the process is told
// to stop during a fetch, until the function it returns is called.
func (x *site) clearOnInterrupt(dir string) (stop func()) {
	return interrupt.On(func(sig os.Signal) {
		fmt.Fprintf(x.s.Err, "\ninterrupted (%v) while fetching from %s — removing what was fetched so far\n", sig, x.name)
		removeFor(dir)
	})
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

// runningHere lists the app's containers that run on this box.
func (s *Service) runningHere(app string) ([]string, error) {
	var up []string
	for _, c := range layout.AppContainers(app) {
		on, err := s.home().running(c)
		if err != nil {
			return nil, err
		}
		if on {
			up = append(up, c)
		}
	}
	return up, nil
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

// copyVaultwardenDB copies Vaultwarden's database files into dir as a consistent set, while
// Vaultwarden is stopped on the server for that moment; copied says whether it did. Stopped there
// already, nothing is copied: the files that come with its volume are at rest. warning is set when
// the copy went well but Vaultwarden couldn't be started there again: the backup must end with
// that, or the password manager stays down unnoticed.
func (x *site) copyVaultwardenDB(dir string) (warning string, copied bool, err error) {
	if on, err := x.running(layout.Vaultwarden); err != nil {
		return "", false, fmt.Errorf("whether Vaultwarden runs on %s couldn't be seen, so its database wasn't copied: %w", x.name, err)
	} else if !on {
		return "", false, nil
	}
	restart := func() error {
		_, err := x.docker("", "start", layout.Vaultwarden)
		return err
	}
	// As at home: an interrupt during the stop restarts the password manager before hsctl exits.
	defer backup.StopWindow(x.s.Err, layout.Vaultwarden+" on "+x.name, restart, func() bool { on, _ := x.running(layout.Vaultwarden); return on })()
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
		return warning, false, err
	}
	ferr := x.fetch(layout.VaultwardenVolume, vaultwardenDB, dir)
	// Always, even if the copy failed: the password manager is never left down.
	if err := restart(); err != nil {
		warning = down(err)
	}
	if ferr != nil {
		return warning, false, fmt.Errorf("copying Vaultwarden's database from %s: %w", x.name, ferr)
	}
	x.s.say("  vaultwarden: copied its database while it was stopped on %s for a moment", x.name)
	return warning, true, nil
}

// laySet puts the database files in set (copyVaultwardenDB) in place of those in dir, and removes
// set. The whole set is replaced: a -wal that was there while it ran and is gone now must not stay.
func laySet(set, dir string) error {
	torn, _ := filepath.Glob(filepath.Join(dir, "db.sqlite3*"))
	for _, f := range torn {
		if err := os.Remove(f); err != nil {
			return err
		}
	}
	files, _ := filepath.Glob(filepath.Join(set, "db.sqlite3*"))
	for _, f := range files {
		if err := os.Rename(f, filepath.Join(dir, filepath.Base(f))); err != nil {
			return err
		}
	}
	return os.RemoveAll(set)
}

// dumpNextcloud writes a consistent dump of Nextcloud's database on the server into dir and
// returns its path: the copy a restore rebuilds the database from, as at home (the volume was
// fetched while Postgres ran). With the database stopped there's nothing to dump — its volume is
// at rest — and it returns "".
func (x *site) dumpNextcloud(dir string) (string, error) {
	if on, err := x.running(layout.NextcloudDB); err != nil {
		return "", fmt.Errorf("whether Nextcloud's database runs on %s couldn't be seen, so it wasn't dumped: %w", x.name, err)
	} else if !on {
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
