package relocate

import (
	"bytes"
	_ "embed"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Rishikesh01/homeserver/hsctl/internal/backup"
	"github.com/Rishikesh01/homeserver/hsctl/internal/envfile"
	"github.com/Rishikesh01/homeserver/hsctl/internal/layout"
)

// While the apps run on a server, that server backs them up itself: a small compose project of
// hsctl's there (JobFolder) that runs backup.sh every night. This box may be switched off — that
// is what the apps were moved for — so nothing about the backup may wait for it.
//
// The job writes to the repository this box backs up to, in the layout this box's own snapshots
// have, with a repository key of the server's own. The key is taken away when the apps leave the
// server (or the server is declared gone): a server that comes back later can't write to the
// backups any more.

const (
	// JobFolder is the job's compose folder on a server, JobContainer its container.
	JobFolder    = "backup"
	JobContainer = "homeserver-backup"
	// jobImage is the stock image the job runs in: a shell and the docker CLI, which it stops
	// Vaultwarden, dumps Nextcloud's database and starts restic's own container with.
	jobImage = "docker:29.10.2-cli"
	// resticDefault is the restic the job runs when this box has none pinned (backup.conf).
	resticDefault = "0.18.1"
	// jobHour is when the job runs each night, in UTC, wherever the server and this box are.
	jobHour = 1
)

//go:embed backup.sh
var jobScript string

// jobCompose is the job's compose file. The docker socket is the server's own: the job starts
// and stops containers there, like the login user hsctl connects as.
const jobCompose = `# Written by hsctl (hsctl apps move): the nightly backup of the apps that run on this server.
# See backup.sh. Its log: docker logs ` + JobContainer + `
name: ` + JobContainer + `
services:
  backup:
    image: ` + jobImage + `
    container_name: ` + JobContainer + `
    restart: unless-stopped
    env_file: .env
    entrypoint: ["sh", "/job/backup.sh"]
    command: ["loop"]
    volumes:
      - /var/run/docker.sock:/var/run/docker.sock
      - ./backup.sh:/job/backup.sh:ro
      - staging:/job/backups/staging

volumes:
  staging:
    name: homeserver-backup-staging
`

// jobVolumes are the volumes the job makes by name.
var jobVolumes = []string{"homeserver-backup-staging", "homeserver-backup-cache"}

// jobFiles are the files of the job's folder on the server called place. Making them gives the
// server a new key for the repository (and takes away the one it had).
func (s *Service) jobFiles(place string) (files map[string]string, delivered func() error, err error) {
	job, err := s.Backup.ServerJob(place)
	if err != nil {
		return nil, nil, err
	}
	version := job.ResticVersion
	if version == "" {
		version = resticDefault
	}
	env := map[string]string{}
	var pass []string
	for k, v := range job.Env {
		env[k] = v
		pass = append(pass, k)
	}
	sort.Strings(pass)
	var apps, skip []string
	for _, app := range layout.Apps() {
		if layout.HomeOnly[app] == "" {
			apps = append(apps, app)
		}
	}
	for v := range layout.CacheVolumes {
		skip = append(skip, v)
	}
	sort.Strings(skip)
	user, db := "nextcloud", "nextcloud"
	if kv, err := envfile.Read(s.Repo.Path(layout.NextcloudFolder, ".env")); err == nil {
		if v := kv["POSTGRES_USER"]; v != "" {
			user = v
		}
		if v := kv["POSTGRES_DB"]; v != "" {
			db = v
		}
	}
	keep := strings.Join(job.Retention, " ")
	if keep != "" && !strings.Contains(keep, "--group-by") {
		keep += " --group-by tags"
	}
	at := jobHour * 3600 // seconds after midnight, UTC
	for k, v := range map[string]string{
		"BACKUP_PASS":  strings.Join(pass, " "),
		"BACKUP_HOST":  place,
		"BACKUP_APPS":  strings.Join(apps, " "),
		"BACKUP_SKIP":  strings.Join(skip, " "),
		"BACKUP_IMAGE": jobImage,
		"RESTIC_IMAGE": "restic/restic:" + version,
		"BACKUP_KEEP":  keep,
		"BACKUP_AT":    strconv.Itoa(at),
		"BACKUP_RETRY": retryLock(version),
		"NC_USER":      user,
		"NC_DB":        db,
		"NOTIFY_URL":   job.NotifyURL,
	} {
		env[k] = v
	}
	var names []string
	for k := range env {
		names = append(names, k)
	}
	sort.Strings(names)
	var b strings.Builder
	b.WriteString("# Written by hsctl. It holds this server's key for the backup repository: keep it private.\n")
	for _, k := range names {
		v := env[k]
		if strings.ContainsAny(v, "'\n") {
			return nil, nil, fmt.Errorf("%s in the backup's settings holds a quote or a line break, which the server's backup job can't be given", k)
		}
		fmt.Fprintf(&b, "%s='%s'\n", k, v)
	}
	return map[string]string{
		"docker-compose.yml": jobCompose,
		"backup.sh":          jobScript,
		".env":               b.String(),
		Marker:               s.marker("hsctl put this folder here: the nightly backup of the apps that run on this machine."),
	}, job.Delivered, nil
}

// retryLock is restic's flag for waiting on a repository another backup has locked, for the
// versions that have it (0.16 on): this box and the server write to one repository.
func retryLock(version string) string {
	if !backup.RetriesLock(version) {
		return ""
	}
	return "--retry-lock 30m"
}

// hasJob reports whether hsctl's backup job is on the server and running.
func (x *site) hasJob() bool {
	if !x.mine(folder(JobFolder)) {
		return false
	}
	up, err := x.running(JobContainer)
	return err == nil && up
}

// deployJob puts the backup job on the server, starts it, and has it open the repository: a
// server that can't reach the backups is found out now, not on the first night.
func (x *site) deployJob() error {
	if x.m == nil {
		return nil
	}
	if !x.mine(folder(JobFolder)) && x.exists(folder(JobFolder)) {
		return fmt.Errorf("%s has a folder ~/%s that hsctl didn't put there: the apps' own backup there would go into it. Move it away first",
			x.name, folder(JobFolder))
	}
	// A backup the job that is there is in the middle of is waited for, before anything of the
	// job is touched: made anew under it, the job would leave that run's restic going on its
	// own, beside whatever comes next, and a key can't be made while it prunes. The nightly run
	// is held meanwhile, so that none starts once the wait is over (the mark goes with the old
	// container). No job there, or one that isn't running: nothing to wait for, and both just fail.
	_ = x.m.Docker("", nil, io.Discard, io.Discard, "exec", JobContainer, "touch", holdMark)
	var waited bytes.Buffer
	if err := x.m.Docker("", nil, io.MultiWriter(&waited, x.s.Out), &waited, "exec", JobContainer, "sh", "/job/backup.sh", "wait"); err != nil &&
		strings.Contains(waited.String(), "FAILED") {
		_ = x.m.Docker("", nil, io.Discard, io.Discard, "exec", JobContainer, "rm", "-f", holdMark)
		return fmt.Errorf("a backup has been running on %s for two hours and didn't end: the job there isn't replaced under it. "+
			"Look at it (docker logs %s on that machine), and run this again once it is done", x.name, JobContainer)
	}
	files, delivered, err := x.s.jobFiles(x.name)
	if err != nil {
		return err
	}
	if err := x.m.Write(JobFolder, files); err != nil {
		return fmt.Errorf("copying the backup job to %s: %w", x.name, err)
	}
	if _, err := x.docker(JobFolder, "compose", "up", "-d", "--quiet-pull", "--force-recreate", "--remove-orphans"); err != nil {
		return fmt.Errorf("starting the backup job on %s: %w", x.name, err)
	}
	var out bytes.Buffer
	if err := x.m.Docker("", nil, &out, &out, "exec", JobContainer, "sh", "/job/backup.sh", "check"); err != nil {
		return fmt.Errorf("%s can't open the backup repository, so the apps couldn't be backed up there (%s). "+
			"The storage has to be one that server reaches too, not only this network", x.name, lastLine(out.String()))
	}
	if delivered != nil {
		// The job works with its new key. The earlier one is only a key too many, and goes the
		// next time the job is put here.
		if err := delivered(); err != nil {
			fmt.Fprintf(x.s.Err, "(%v. The backup on %s works with its new key; the earlier one is taken away the next time.)\n", err, x.name)
		}
	}
	return nil
}

// holdMark is the file in the job's container that makes a nightly run wait: for the length of
// a move, so that none takes the apps half moved or prunes the snapshot the move restores.
const holdMark = "/job/moving"

// holdJob makes the job's nightly run wait until releaseJob. (A run under way is waited for by
// the move's own backup; a mark nobody took away stops counting after six hours.)
func (x *site) holdJob() error {
	if x.m == nil {
		return nil
	}
	if _, err := x.docker("", "exec", JobContainer, "touch", holdMark); err != nil {
		return fmt.Errorf("holding the nightly backup on %s for the move: %w", x.name, err)
	}
	return nil
}

// releaseJob lets the nightly run go on.
func (x *site) releaseJob() {
	if x.m != nil && x.hasJob() {
		_ = x.m.Docker("", nil, io.Discard, io.Discard, "exec", JobContainer, "rm", "-f", holdMark)
	}
}

// firstBackup starts the server's first backup of the apps without waiting for it: what goes
// wrong with it is found out today (its log, and the failure notification), not tomorrow night.
func (x *site) firstBackup() {
	_ = x.m.Docker("", nil, io.Discard, io.Discard, "exec", "-d", JobContainer, "sh", "/job/backup.sh", "once")
}

// removeJob takes the backup job off the server, with what it kept there.
func (x *site) removeJob() error {
	if x.m == nil || !x.mine(folder(JobFolder)) {
		return nil
	}
	if _, err := x.docker(JobFolder, "compose", "down", "-v", "--remove-orphans"); err != nil {
		return err
	}
	for _, v := range jobVolumes {
		if x.m.Docker("", nil, io.Discard, io.Discard, "volume", "inspect", v) == nil {
			if _, err := x.docker("", "volume", "rm", v); err != nil {
				return err
			}
		}
	}
	var errb bytes.Buffer
	if err := x.m.Run("rm -rf "+quote(folder(JobFolder)), nil, io.Discard, &errb); err != nil {
		return fmt.Errorf("deleting ~/%s on %s: %w %s", folder(JobFolder), x.name, err, strings.TrimSpace(errb.String()))
	}
	return nil
}

// readyJob gets the server ready to take the move's backup, before the apps are stopped for it:
// a backup under way there is waited for, the nightly run is held, and the job is put there
// anew. The one that is there may be missing, or still have the repository or the storage's keys
// this box had when the apps went (they can be changed meanwhile), and the snapshot has to land
// in the repository this box reads it from.
func (x *site) readyJob() error {
	x.s.say("setting up the backup job on %s", x.name)
	if err := x.deployJob(); err != nil {
		return err
	}
	return x.holdJob()
}

// backUpNow has the server take a backup of the apps as they are now, and waits for it
// (readyJob first).
func (x *site) backUpNow() error {
	// Without the prune a nightly run ends with: the apps are stopped meanwhile, and a prune that
	// fails is no reason not to move them.
	if err := x.m.Docker("", nil, x.s.Out, x.s.Err, "exec", "-e", "BACKUP_KEEP=", JobContainer, "sh", "/job/backup.sh", "once"); err != nil {
		return fmt.Errorf("the backup %s takes of the apps failed (%w): see its output above", x.name, err)
	}
	return nil
}

// lastLine is the last line of s that says anything.
func lastLine(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	return strings.TrimSpace(lines[len(lines)-1])
}

// jobTime says when the job runs.
func jobTime() string { return time.Date(0, 1, 1, jobHour, 0, 0, 0, time.UTC).Format("15:04") + " UTC" }
