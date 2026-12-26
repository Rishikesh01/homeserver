//go:build integration

package backup_test

import (
	"archive/tar"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Rishikesh01/homeserver/hsctl/internal/backup"
	"github.com/Rishikesh01/homeserver/hsctl/internal/docker"
	"github.com/Rishikesh01/homeserver/hsctl/internal/itest"
	"github.com/Rishikesh01/homeserver/hsctl/internal/paths"
	"github.com/Rishikesh01/homeserver/hsctl/internal/restic"
)

// TestDownload: the copy of the latest backup is a repository of its own that the backup password
// opens, with the newest snapshot only — and, while the apps run on another server, the newest
// one that server took of them. The dashboard's copy is replaced by the next one and goes out as
// one tar file.
func TestDownload(t *testing.T) {
	itest.NeedRestic(t)
	repo := itest.CheckoutFolders(t, "caddy")
	src := filepath.Join(t.TempDir(), "repo")
	itest.WriteFile(t, repo.Root, paths.BackupConf, "RESTIC_REPO="+src+"\n")
	itest.WriteFile(t, repo.Root, paths.ResticPassword, "pw-123456789\n")
	var out bytes.Buffer
	rs := restic.New(repo.Path(paths.ResticPassword), nil)
	rs.Stdout, rs.Stderr = &out, &out
	svc := backup.New(repo, docker.New(repo.Root), rs, nil, nil)
	svc.Out, svc.Err = &out, &out
	away := map[string]string{}
	svc.Away = func() map[string]string { return away }

	if _, err := svc.Download(""); err == nil {
		t.Error("a copy was made of a repository that isn't there")
	}
	// What is backed up stands for a volume of an app: this server's snapshots hold the apps.
	data := filepath.Join(t.TempDir(), "vaultwarden_data")
	if err := os.MkdirAll(data, 0o755); err != nil {
		t.Fatal(err)
	}
	take := func(body string, args ...string) {
		t.Helper()
		itest.WriteFile(t, data, "file.txt", body)
		if err := rs.Run(src, append(append([]string{"backup", "--tag", "homeserver"}, args...), data)...); err != nil {
			t.Fatalf("restic backup: %v\n%s", err, out.String())
		}
	}
	if err := rs.Run(src, "init"); err != nil {
		t.Fatalf("restic init: %v\n%s", err, out.String())
	}
	take("first")
	take("of the apps", "--tag", backup.AppsTag, "--host", "nas")
	take("newest of this server")

	// holds reads file.txt out of every snapshot of the repository at dir.
	holds := func(dir string) []string {
		t.Helper()
		listed, err := rs.Output(dir, "snapshots", "--json")
		if err != nil {
			t.Fatalf("the copy doesn't open with the backup password: %v\n%s", err, listed)
		}
		var rows []struct {
			ID string `json:"id"`
		}
		for _, line := range strings.Split(listed, "\n") {
			if strings.HasPrefix(strings.TrimSpace(line), "[") {
				if err := json.Unmarshal([]byte(line), &rows); err != nil {
					t.Fatal(err)
				}
			}
		}
		var got []string
		for _, row := range rows {
			id := row.ID
			target := t.TempDir()
			if err := rs.Run(dir, "restore", id, "--target", target); err != nil {
				t.Fatalf("restoring from the copy: %v\n%s", err, out.String())
			}
			_ = filepath.WalkDir(target, func(path string, d os.DirEntry, err error) error {
				if err == nil && d.Name() == "file.txt" {
					got = append(got, itest.ReadFile(path))
				}
				return nil
			})
		}
		return got
	}

	first, err := svc.Download("")
	if err != nil {
		t.Fatalf("Download: %v\n%s", err, out.String())
	}
	if got := holds(first); len(got) != 1 || got[0] != "newest of this server" {
		t.Errorf("with every app here the copy holds %q, want this server's newest snapshot alone", got)
	}
	name, size, ok := svc.Downloadable()
	if !ok || name != filepath.Base(first) || !strings.HasPrefix(name, backup.DownloadPrefix) || size == "" {
		t.Errorf("Downloadable = %q, %q, %v", name, size, ok)
	}
	var file bytes.Buffer
	if err := svc.WriteDownload(&file); err != nil {
		t.Fatalf("WriteDownload: %v", err)
	}
	entries := map[string]bool{}
	for tr := tar.NewReader(&file); ; {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("the download isn't a tar file: %v", err)
		}
		entries[h.Name] = true
	}
	if !entries[name+"/config"] || !entries[name+"/keys/"] {
		t.Errorf("the tar file isn't the repository under its name: %v", entries)
	}

	// With the apps on a server, their server's newest snapshot goes along. The dashboard's copy is replaced.
	away["vaultwarden"] = "nas"
	if err := os.Rename(first, filepath.Join(filepath.Dir(first), backup.DownloadPrefix+"2000-01-01")); err != nil {
		t.Fatal(err)
	}
	second, err := svc.Download("")
	if err != nil {
		t.Fatalf("Download: %v\n%s", err, out.String())
	}
	if got := strings.Join(holds(second), "|"); got != "of the apps|newest of this server" && got != "newest of this server|of the apps" {
		t.Errorf("with the apps away the copy holds %q", got)
	}
	if left, _ := filepath.Glob(filepath.Join(svc.DownloadDir(), "*")); len(left) != 1 {
		t.Errorf("the older copy was kept beside the new one: %v", left)
	}

	// Into a folder of one's own: never over what is there.
	usb := t.TempDir()
	if _, err := svc.Download(usb); err != nil {
		t.Fatalf("Download to a folder: %v\n%s", err, out.String())
	}
	if _, err := svc.Download(usb); err == nil || !strings.Contains(err.Error(), "is there already") {
		t.Errorf("a second copy into the same folder = %v", err)
	}
	if _, err := svc.Download(filepath.Join(usb, "missing")); err == nil {
		t.Error("a copy went into a folder that doesn't exist")
	}
}

// TestNewestHoldingPassesOverProblems: a snapshot a server saved with problems — Vaultwarden's
// database copied while it ran — is never the one taken unasked for the apps.
func TestNewestHoldingPassesOverProblems(t *testing.T) {
	day := func(d int) time.Time { return time.Date(2026, 12, d, 1, 0, 0, 0, time.UTC) }
	snaps := []backup.Snapshot{
		{ID: "good", Time: day(1), Tags: []string{backup.AppsTag}},
		{ID: "bad", Time: day(2), Tags: []string{backup.AppsTag, backup.ProblemsTag}},
		{ID: "home", Time: day(3), Tags: []string{"homeserver"}},
	}
	got, ok := backup.NewestHolding(snaps, "vaultwarden")
	if !ok || got.ID != "good" {
		t.Errorf("got %q (%v), want the last one saved whole", got.ID, ok)
	}
	if _, ok := backup.NewestHolding(snaps[1:], "vaultwarden"); ok {
		t.Error("a snapshot saved with problems was offered")
	}
}
