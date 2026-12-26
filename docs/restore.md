# Restore and disaster recovery

Getting your data back from a backup: onto the same server, onto a new machine, or with
nothing but the `restic` program. For whoever runs the server, on a bad day. Setting backups
up is in [Backups](backups.md).

| Situation | Go to |
|---|---|
| The server works; roll everything back to a snapshot | [Restore the whole stack](#restore-the-whole-stack) |
| The server is gone; you have a new machine | [Onto a new machine](#onto-a-new-machine) |
| Look inside a snapshot, or restore part of it | [Restore by hand](#restore-by-hand) |
| No hsctl, no Docker, only the backup and its password | [With plain restic](#with-plain-restic) |
| Practise, without risk | [Rehearse a restore in the sandbox](#rehearse-a-restore-in-the-sandbox) |

You always need two things: **the backup destination** and **the password** from
`.restic-password`.

## Restore the whole stack

```bash
sudo hsctl backup restore latest --into-volumes     # or a snapshot ID from `hsctl backup list`
```

On the dashboard: **Backups → Restore from a backup…**, then type `RESTORE`.

> [!WARNING]
> This wipes every data volume of the apps that run **on this server** and replaces it with
> the snapshot's contents. Anything newer than the snapshot is lost. It asks for confirmation
> first (`--yes` skips that).

An app that was [moved to another server](moving-apps.md) is **not** part of this. It keeps
running there with the data it has, and the data it left on this server is left as it is
too. That data is as old as the move: nothing refreshes it and no backup takes it. The restore names each such app before anything is changed
(also from the dashboard, in the job's output) and again at the end. To roll such an app back
too, bring the apps home first, then restore here:

```bash
sudo hsctl apps move --to homeserver
```

What it does, in order:

1. Extracts the snapshot to `backups/restore/` in the repo.
2. Checks the snapshot **before anything is stopped**. One without volume data, with
   Vaultwarden's files but not its database, or with Nextcloud's database only in the
   pre-Postgres-18 volume `nextcloud_db-data`, is refused and the running stack is left
   alone. (For that last case, [restore by hand](#restore-by-hand).) So is one that records
   an app on another server while this server has no record of it: see
   [Onto a new machine](#onto-a-new-machine), step 4.
3. Writes `backups/restore-in-progress` and stops the stack.
4. Empties and refills each volume of the apps that run here. Vaultwarden's database comes
   from its staged copy, and Nextcloud's database is rebuilt from its dump. If Postgres won't
   start on the database files the snapshot copied while it ran, the dump goes into a new, empty
   database instead.
   Before Nextcloud starts, it gets a new data fingerprint, the same as
   `occ maintenance:data-fingerprint` (see [Nextcloud's phones and computers](#nextclouds-phones-and-computers)).
5. Removes `backups/restore-in-progress` and starts the stack.
6. Deletes the extracted copy, whether the restore worked or not. It was a plain-text copy
   of every secret and database; the snapshot still has everything.

It refuses to run unless the backup disk is mounted (the
[disk guard](backups.md#the-disk-guard)). If something fails part-way, it says which volumes
were and weren't put back, and starts Caddy so the dashboard is reachable.

### Nextcloud's phones and computers

A restore rolls Nextcloud back to the snapshot, but the phones and computers that sync with it
still have everything made or changed since. Left alone, their next sync treats the server as
right: it deletes from them every file the snapshot doesn't have, and overwrites newer edits with
the snapshot's. So the restore gives Nextcloud a new data fingerprint first. A client that sees it
uploads again the files the server lacks, and asks which copy to keep where the two differ. Expect
some of those questions after a restore.

If the restore says it couldn't do this, run it yourself as soon as Nextcloud is up, before
anything syncs:

```bash
docker exec -u www-data nextcloud-app php occ maintenance:data-fingerprint
```

A restore that broke off leaves `backups/restore-in-progress` behind: some volume may be
empty or half put back. While that file is there, `backup run` still takes its snapshot but
ends with a problem and prunes nothing, here or on the replica, and `backup forget` refuses:
the older snapshots are then the only good ones. Run the restore again once what stopped it
is fixed; a restore that goes through removes the file. If you put the volumes right by
hand instead, delete the file yourself.

From the dashboard, the restore runs as a background job. It restarts Caddy, so the page
loses the server for a few minutes. That is expected: the page keeps checking and picks the
output up again, and the restore runs to the end even if you close the page.

## Onto a new machine

The same restore, with one step before it: a snapshot's configuration files are extracted
but not put back for you, and the stack needs them to start.

1. On the new machine, install Docker, restic and hsctl
   ([Install](setup.md#install), the first command).
2. Attach or reach the backup destination, and point hsctl at it with the password you saved:

   ```bash
   hsctl backup config --repo /mnt/backup/restic
   hsctl backup config --password -
   ```

3. Extract the snapshot to look at it: `sudo hsctl backup restore latest --target ~/restore`.
4. Copy the configuration into the new checkout: each app's `.env`, `setup.conf` and the
   other files listed under [what a snapshot looks like](#what-a-snapshot-looks-like). They
   are under the old repo's path inside `~/restore`. If an app runs on another server, copy
   `infra/state/apps.json` too, before anything is started: without it the new homeserver
   takes every app for one that runs here. Step 5 checks this: it refuses a snapshot that
   records an app on another server when this server has no record of it, changes nothing,
   and prints the `cp` command that puts the snapshot's `apps.json` in place.
5. Put the data back and start the stack: `sudo hsctl backup restore latest --into-volumes`.
   Vaultwarden's staged database is found wherever the repo lived when the backup was
   taken, so a different folder or machine works the same.
6. Run `sudo hsctl install` for the dashboard service and the nightly backup timer, then
   delete the extraction: `sudo rm -rf ~/restore`.
7. If the new machine has a different LAN IP: `hsctl setup --server-ip <new IP>`, then
   `hsctl up`, and install the certificate again on each device if Caddy issued a new one.
8. If you used remote access, enter its tokens and keys again:
   [After restoring a backup](remote-access-move.md#after-restoring-a-backup).

## Restore by hand

For looking at the files first, or putting back only part of a snapshot.

```bash
# 1. Extract a snapshot to an empty folder on a disk with room for it. Not /tmp, which is
#    often kept in memory.
sudo hsctl backup restore latest --target ~/restore

# 2. Stop the stack
hsctl down

# 3. Put each volume's files back. Empty each volume first, or files deleted since the
#    backup come back. (If Docker keeps its data somewhere else, as `docker info -f
#    '{{.DockerRootDir}}'` says, use that instead of /var/lib/docker, here and below: on this
#    machine for the volumes, and on the old one for the extracted copy.)
for d in ~/restore/var/lib/docker/volumes/*/; do
  v=$(basename "$d")
  sudo find "/var/lib/docker/volumes/$v/_data" -mindepth 1 -delete
  sudo cp -a "$d/_data/." "/var/lib/docker/volumes/$v/_data/"
done

# 4. Vaultwarden's database is NOT in its volume backup. Copy it in from staging, or you
#    lose your passwords.
sudo cp -a "$(sudo find ~/restore -type d -path '*backups/staging/vaultwarden')"/db.sqlite3* \
           /var/lib/docker/volumes/vaultwarden_vw-data/_data/

# 5. Rebuild Nextcloud's database from its dump (the volume copy was taken while Postgres ran).
#    Check the dump first: once the database is dropped, the dump is the only copy of it.
dump="$(sudo find ~/restore -path '*backups/staging/nextcloud-db.sql')"
sudo tail -n 5 "$dump" | grep -q 'PostgreSQL database dump complete' \
  && echo "the dump is complete" || echo "STOP: no complete Nextcloud dump in this snapshot"
#    Go on only if it says the dump is complete. If it says STOP, leave the database alone
#    and extract another snapshot.
(cd nextcloud && docker compose up -d db)
docker exec nextcloud-db psql -U nextcloud -d postgres -c 'DROP DATABASE nextcloud WITH (FORCE)'
docker exec nextcloud-db psql -U nextcloud -d postgres -c 'CREATE DATABASE nextcloud OWNER nextcloud'
sudo cat "$dump" | docker exec -i nextcloud-db psql -v ON_ERROR_STOP=1 -U nextcloud -d nextcloud

# 6. Start everything
hsctl up

# 6b. Tell Nextcloud's phones and computers its data was rolled back, before they sync, or they
#     delete what the backup doesn't have (see "Nextcloud's phones and computers" above)
docker exec -u www-data nextcloud-app php occ maintenance:data-fingerprint

# 7. Delete the extraction: it is a plain-text copy of every secret and database.
sudo rm -rf ~/restore
```

### What a snapshot looks like

The extracted tree mirrors the original absolute paths. `<repo>` is the path the server
used, such as `/opt/homeserver`.

| Path under the target | What it is |
|---|---|
| `var/lib/docker/volumes/<name>/_data/` (under Docker's data folder, if that was elsewhere) | Every data volume: Nextcloud's files, the Postgres volume, Pi-hole's configuration, Caddy's certificates, Vaultwarden's attachments and keys |
| `<repo>/backups/staging/vaultwarden/db.sqlite3*` | Vaultwarden's database files (`db.sqlite3`, `-wal`, `-shm`). They are left out of the volume and live only here |
| `<repo>/backups/staging/nextcloud-db.sql` | The Postgres dump. Restore the database from this, not from the volume |
| `<repo>/*/.env`, `<repo>/setup.conf`, `<repo>/backup.conf`, … | Each app's configuration and hsctl's own |

## With plain restic

hsctl only wraps `restic`, and the repository is an ordinary restic repository. If the
server is gone, any machine with the `restic` program can decrypt and extract everything. No
hsctl, no Docker, no copy of this repo.

```bash
sudo apt install -y restic      # 0.14 or newer; ideally the RESTIC_VERSION in backup.conf

export RESTIC_REPOSITORY=/mnt/restic                    # your RESTIC_REPO, or sftp:…, s3:…
export RESTIC_PASSWORD_FILE=/path/to/.restic-password   # a file keeps it out of shell history

restic snapshots                               # lists every backup
restic restore latest --tag homeserver --target ~/restore       # or a snapshot ID from the list
```

No password file to hand? `read -rs RESTIC_PASSWORD; export RESTIC_PASSWORD` takes it
without showing it. For an `s3:` repository, also export `AWS_ACCESS_KEY_ID` and
`AWS_SECRET_ACCESS_KEY`. An `sftp:` repository uses your SSH key.

`--tag homeserver` picks the homeserver's own backups. If the apps ran on
[another server](moving-apps.md), that server's backups of them are tagged `apps`, and hold
only the apps' data: `restic snapshots --tag apps` lists them, and `latest --tag apps` is the
newest.

Then continue from step 2 of [Restore by hand](#restore-by-hand).

### Only need your passwords back

Vaultwarden's database is plain SQLite, so you don't have to start the stack. Point a fresh
Vaultwarden at the restored files, or read them directly. Take all three files, not just
`db.sqlite3`: the `-wal` file can hold recent entries, and SQLite only replays it if it sits
beside the main file under the matching name.

```bash
base=/opt/homeserver/backups/staging/vaultwarden/db.sqlite3     # <repo> as it was on the server
for suf in "" -wal -shm; do                 # -wal and -shm may be absent; that is fine
  restic dump latest --tag homeserver "$base$suf" > "vault.sqlite3$suf" 2>/dev/null || true
done
sqlite3 vault.sqlite3 'select name, email from users;'    # vault entries stay encrypted
```

### Look without extracting

```bash
restic ls latest --tag homeserver     # every path in the snapshot
restic dump latest --tag homeserver <path-from-ls>     # write one file to stdout
restic mount /mnt/snap                # browse all snapshots read-only (needs fuse3); Ctrl-C to stop
```

## Rehearse a restore in the sandbox

`hsctl backup verify` tests the mechanism on synthetic data. To see **your real data** come
back in the real apps without touching the live stack, restore into the sandbox, a throwaway
copy of the stack in its own nested Docker:

```bash
make sandbox BACKUP_DISK=LABEL=Backup REPO=/mnt/restic_v2
```

Then restore from the sandbox's dashboard (**Backups → Restore**), or run
`make sandbox-restore`.

> [!WARNING]
> restic writes a lock even to restore, so the repository is mounted read-write. Point the
> sandbox at a **copy** of your repository, never the one the live server backs up to.

The full procedure, and the addresses the restored apps answer at:
[sandbox/README.md](../sandbox/README.md#testing-a-restore-see-your-data).

---

Previous: [Backups](backups.md) · See also: [Troubleshooting](troubleshooting.md#backups) ·
[Docs index](README.md)
