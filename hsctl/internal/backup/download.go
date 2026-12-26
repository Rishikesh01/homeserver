package backup

import (
	"archive/tar"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/Rishikesh01/homeserver/hsctl/internal/fsutil"
	"github.com/Rishikesh01/homeserver/hsctl/internal/layout"
	"github.com/Rishikesh01/homeserver/hsctl/internal/paths"
)

// A copy of the latest backup to keep somewhere of one's own (a USB disk, a PC): a small restic
// repository that holds only the newest snapshot — and, while the apps run on another server,
// the newest one that server took of them. It is encrypted with the backup password like the
// repository it comes from, and hsctl restores from it like from any repository.

// DownloadPrefix starts the name of a copy's folder; the date of its snapshot follows.
const DownloadPrefix = "homeserver-backup-"

// DownloadDir is where copies go when no other place is named, and where the dashboard looks
// for the one to hand out.
func (s *Service) DownloadDir() string { return s.Repo.Path(paths.Backups, "download") }

// Download makes the copy in a new folder under dir (DownloadDir when empty) and returns the
// folder. With ids it copies those snapshots instead of the latest. In DownloadDir only the newest
// copy is kept: an older one is removed first.
func (s *Service) Download(dir string, ids ...string) (string, error) {
	cfg, err := s.preflight()
	if err != nil {
		return "", err
	}
	if err := s.RequirePassword(); err != nil {
		return "", err
	}
	snaps, err := s.SnapshotList()
	if err != nil {
		return "", err
	}
	var take []Snapshot
	if len(ids) > 0 {
		// The ones asked for, whatever they are of.
		for _, id := range ids {
			sn, err := FindSnapshot(snaps, id)
			if err != nil {
				return "", err
			}
			if !slices.ContainsFunc(take, func(t Snapshot) bool { return t.ID == sn.ID }) {
				take = append(take, sn)
			}
		}
	} else {
		// This box's newest, and the apps' server's newest while they are away.
		var own, apps *Snapshot
		for i := range snaps {
			sn := &snaps[i]
			if sn.OfApps() {
				if apps == nil || sn.Time.After(apps.Time) {
					apps = sn
				}
			} else if own == nil || sn.Time.After(own.Time) {
				own = sn
			}
		}
		away := len(s.Away()) > 0
		// The apps are home, and this box has taken no backup with them since: its newest
		// snapshot was taken without them, or before their server's last one. The newest snapshot
		// that holds them whole goes along then (the one a move home takes: NewestHolding).
		var movable []string
		for _, a := range layout.Apps() {
			if layout.HomeOnly[a] == "" {
				movable = append(movable, a)
			}
		}
		owed := !away && own != nil && apps != nil && (!own.Holds(movable...) || apps.Time.After(own.Time))
		var passed *Snapshot // a newer one of the apps that was saved with problems
		switch {
		case owed:
			if apps.Degraded() {
				passed = apps
			}
			apps = nil
			if whole, ok := NewestHolding(snaps, movable...); ok && whole.ID != own.ID {
				apps = &whole
			}
		case !away:
			apps = nil
		}
		for _, sn := range []*Snapshot{own, apps} {
			if sn != nil {
				take = append(take, *sn)
			}
		}
		if len(take) == 0 {
			return "", fmt.Errorf("there are no snapshots yet — take one with: sudo hsctl backup run")
		}
		// What the latest doesn't hold is said, not left to be found out at a restore.
		const other = "To copy other snapshots, name them: hsctl backup download --snapshot <id> (several times for several; the ids: hsctl backup list)"
		switch {
		case owed && apps == nil:
			fmt.Fprintf(s.Err, "NOTE: this server has taken no backup since the apps came home, and no other snapshot holds them whole: "+
				"this copy does NOT hold their data as it is now. A backup of this server puts that right: sudo hsctl backup run. %s\n", other)
		case owed:
			also := ""
			if passed != nil && passed.Time.After(apps.Time) {
				also = fmt.Sprintf(" (A newer one, %s, was saved with problems and is passed over.)", passed.Short)
			}
			fmt.Fprintf(s.Err, "NOTE: this server has taken no backup since the apps came home, so its newest snapshot doesn't hold them as "+
				"they are now. The newest snapshot that holds them whole (%s, from %s, %s) is copied too.%s A backup of this server puts that "+
				"right: sudo hsctl backup run. %s\n", apps.Short, apps.Host, apps.Time.Local().Format("2006-01-02 15:04"), also, other)
		case away && apps == nil:
			fmt.Fprintf(s.Err, "NOTE: the apps run on another server, which has saved no snapshot of them yet: this copy does NOT hold their data. %s\n", other)
		case away && apps.Degraded():
			fmt.Fprintf(s.Err, "NOTE: the newest snapshot of the apps (%s, from %s) was saved with problems, so it may not hold all of their data. %s\n",
				apps.Short, apps.Host, other)
		case away && apps.Time.Before(time.Now().Add(-StaleAfter)):
			fmt.Fprintf(s.Err, "NOTE: the newest snapshot of the apps (%s, from %s) is from %s: nothing newer was saved. %s\n",
				apps.Short, apps.Host, apps.Time.Local().Format("2006-01-02 15:04"), other)
		}
	}
	newest := take[0]
	for _, sn := range take {
		if sn.Time.After(newest.Time) {
			newest = sn
		}
	}

	mine := dir == ""
	if mine {
		dir = s.DownloadDir()
		if err := fsutil.MkdirAllOwned(dir, 0700); err != nil {
			return "", err
		}
		defer fsutil.HandBackTree(dir, s.Repo.Root)
	} else if fi, err := os.Stat(dir); err != nil || !fi.IsDir() {
		return "", fmt.Errorf("%s isn't a folder that exists: make it (or mount the disk) first", dir)
	}
	dest := filepath.Join(dir, DownloadPrefix+newest.Time.Local().Format("2006-01-02"))
	if fsutil.Exists(dest) && !mine {
		return "", fmt.Errorf("%s is there already: move it away, or name another folder with --to", dest)
	}
	// It is made under another name and gets its own once it is whole: a copy that broke off, or
	// is still being made, is never taken for a backup.
	final := dest
	dest = filepath.Join(dir, ".partial-"+filepath.Base(final))
	// (Also what a run that was killed left under another day's name.)
	stale, _ := filepath.Glob(filepath.Join(dir, ".partial-"+DownloadPrefix+"*"))
	for _, d := range append(stale, dest) {
		if err := os.RemoveAll(d); err != nil {
			return "", err
		}
	}
	if mine {
		// One copy at a time here: it takes the room of all the data.
		for _, old := range s.downloads() {
			if err := os.RemoveAll(old); err != nil {
				return "", err
			}
		}
	}
	pw := s.Repo.Path(paths.ResticPassword)
	fmt.Fprintf(s.Out, "copying the latest backup to %s\n", final)
	for _, sn := range take {
		who := "this server"
		if sn.OfApps() {
			who = "the apps on " + sn.Host
		}
		fmt.Fprintf(s.Out, "  snapshot %s, %s, of %s\n", sn.Short, sn.Time.Local().Format("2006-01-02 15:04"), who)
	}
	// The same chunking as the repository it comes from, so that nothing is stored twice.
	if err := s.restic(dest, "init", "--from-repo", cfg.Repo, "--from-password-file", pw, "--copy-chunker-params"); err != nil {
		_ = os.RemoveAll(dest)
		return "", fmt.Errorf("making the copy's repository at %s: %w", final, err)
	}
	args := []string{"copy", "--from-repo", cfg.Repo, "--from-password-file", pw}
	for _, sn := range take {
		args = append(args, sn.ID)
	}
	if err := s.restic(dest, args...); err != nil {
		_ = os.RemoveAll(dest)
		return "", fmt.Errorf("copying the latest backup to %s failed (see restic's output above; is there room for it?): %w", final, err)
	}
	if err := os.Rename(dest, final); err != nil {
		_ = os.RemoveAll(dest)
		return "", err
	}
	dest = final
	fmt.Fprintf(s.Out, "\nDone: %s\n"+
		"It is an encrypted restic repository. It opens with the backup password (hsctl secrets show): keep that with it,\n"+
		"somewhere other than this server. To restore from it: hsctl backup config --repo <where it is>, then\n"+
		"sudo hsctl backup restore --into-volumes\n", dest)
	return dest, nil
}

// downloads lists the copies in DownloadDir, oldest first.
func (s *Service) downloads() []string {
	found, _ := filepath.Glob(filepath.Join(s.DownloadDir(), DownloadPrefix+"*"))
	sort.Strings(found)
	return found
}

// Downloadable is the copy the dashboard hands out: its folder's name and how big it is, ok
// false when none was made yet.
func (s *Service) Downloadable() (name, howBig string, ok bool) {
	found := s.downloads()
	if len(found) == 0 {
		return "", "", false
	}
	var size int64
	dir := found[len(found)-1]
	_ = filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() {
			if fi, err := d.Info(); err == nil {
				size += fi.Size()
			}
		}
		return nil
	})
	return filepath.Base(dir), humanSize(float64(size)), true
}

// WriteDownload writes the copy the dashboard hands out to w as one tar archive, its files under
// a folder of the copy's name.
func (s *Service) WriteDownload(w io.Writer) error {
	found := s.downloads()
	if len(found) == 0 {
		return fmt.Errorf("no copy of the latest backup was made yet")
	}
	dir := found[len(found)-1]
	tw := tar.NewWriter(w)
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		if !fi.IsDir() && !fi.Mode().IsRegular() {
			return nil
		}
		rel, _ := filepath.Rel(filepath.Dir(dir), path)
		hdr := &tar.Header{Name: filepath.ToSlash(rel), ModTime: fi.ModTime(), Mode: 0600, Typeflag: tar.TypeReg, Size: fi.Size()}
		if fi.IsDir() {
			hdr.Name, hdr.Mode, hdr.Typeflag, hdr.Size = strings.TrimSuffix(hdr.Name, "/")+"/", 0700, tar.TypeDir, 0
		}
		if err := tw.WriteHeader(hdr); err != nil || fi.IsDir() {
			return err
		}
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		defer f.Close()
		_, err = io.Copy(tw, f)
		return err
	})
	if err != nil {
		return err
	}
	return tw.Close()
}
