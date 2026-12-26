# Backups

Setting up encrypted backups, running them every night, and proving they restore. For
whoever runs the server. Getting data back is on its own page: [Restore](restore.md).

Backups use [restic](https://restic.net). They are encrypted on the server before they
leave it, so the destination only ever holds ciphertext. Everything here is also on the
dashboard's **Backups** page (`/admin/backup`).

![The Backups page](screenshots/backups.png)

## Set it up

1. **Install restic and hold its version.**

   ```bash
   sudo apt install -y restic      # restic 0.14 or newer (the repository is format v2)
   sudo apt-mark hold restic       # apt upgrade won't change it; undo with apt-mark unhold
   ```

2. **Choose a destination off the server.** A backup on the same disk protects against
   mistakes, not against disk failure or theft.

   | Destination | `--repo` value |
   |---|---|
   | External USB drive | `/mnt/backup/restic` |
   | Another machine (a NAS, a Pi) over SSH | `sftp:user@nas:/backups` |
   | S3-compatible cloud storage | `s3:s3.region.amazonaws.com/your-bucket` |

   ```bash
   hsctl backup config --repo /mnt/backup/restic
   ```

3. **Create the repository and take the first snapshot.**

   ```bash
   sudo hsctl backup init      # creates the repository, and its password if you set none
   sudo hsctl backup run
   sudo hsctl backup list
   ```

4. **Save the password somewhere else.** `hsctl secrets show` prints it.

> [!WARNING]
> The password in `.restic-password` encrypts every backup. Without it the backups can't be
> read by anyone. Keep a copy off the server: on paper, or in a password manager that isn't
> only on this machine.

From now on a backup runs every night ([below](#the-nightly-backup)).

## What a snapshot holds

| What | How it is captured |
|---|---|
| Every data volume | Copied live. Only Nextcloud's Redis cache is skipped |
| Vaultwarden's database | Vaultwarden is stopped for about a second while its SQLite files (`db.sqlite3`, `-wal`, `-shm`) are copied to `backups/staging/vaultwarden/`, then started again. Attachments and keys are copied live with the volume |
| Nextcloud's database | Dumped with `pg_dump` while Nextcloud runs. The dump is only kept once `pg_dump` finished, so a snapshot never carries a truncated one |
| Configuration | Each app's `.env`, `setup.conf`, `backup.conf`, `.backup-env`, `.ui-password`, `pihole/custom.list`, `services.json`, and `infra/state/apps.json`, the record of which apps run on another server |
| Remote access, if set up | This server's identity on the VPN, and the control plane's settings and databases while it runs on this server. The control plane is stopped for a second or two while its SQLite files (`store.db`, `idp.db`, `events.db`, `access_logs.db`) are copied to `backups/staging/netbird/`, then started again: devices connected to each other stay connected |
| The control plane on a VPS | Fetched over SSH into `backups/staging/controlplane/`: its databases and its certificate, copied while it is stopped there for a few seconds. See [Backing up a control plane on a VPS](remote-access.md#backing-up-a-control-plane-on-a-vps) |

If a copy of a database that should be consistent fails (Vaultwarden or the control plane couldn't
be stopped for its moment, Nextcloud's dump failed), the snapshot still takes the database as it
lies, which may not open after a restore. The backup then ends with that problem, and prunes no
older snapshot until a backup has a consistent copy again.

Not in a snapshot: `.restic-password`, and remote access's tokens, provider keys and
Terraform state (`infra/.env`, and `infra/state/` apart from `apps.json`). The full list is in
[Configuration](configuration.md#files).

`backup run` needs `sudo` because Docker's volume files belong to root. Without it, it
refuses instead of saving a snapshot that misses every file it couldn't read.

## The disk guard

The guard keeps a backup from landing on the system disk when the external disk isn't
attached. With a guard set, every backup and restore refuses to run unless that path is on a
different disk from `/`, the homeserver folder and Docker's data.

- A destination under `/mnt/…` or `/media/…` gets a guard by itself:
  `/mnt/backup/restic` is guarded by `/mnt/backup`.
- Set or change it: `hsctl backup config --require-mount /mnt/backup`. An empty string
  (`--require-mount ""`) switches it off.
- The dashboard's **Drives** page mounts a disk with one click. Those mounts last until
  reboot; to mount at boot, add an `/etc/fstab` line for the disk with the `nofail` option.

## The password

Only `backup init` ever generates a password. If `.restic-password` goes missing later, every
other backup command stops and asks for your saved password, instead of making a new one
that can't open your backups.

To set your own, use the Backups page (**Backup password**) or:

```bash
hsctl backup config --password -     # reads it from stdin, so it stays out of shell history
```

What happens depends on the repository:

| Situation | Result |
|---|---|
| No repository yet | The password is saved, and `backup init` creates the repository with it. At least 12 characters |
| It opens the existing repository (a new machine, a reinstall) | You are putting your saved password back. It is saved |
| The saved password opens the repository | This is a change. The repository's own password is changed, on the off-site replica too, and then the file is updated. Every snapshot stays readable with the new password; the old one stops working |
| Neither password opens it | Refused. Nothing changes |

## How long snapshots are kept

The default keeps 7 daily, 4 weekly and 6 monthly snapshots. Older ones are pruned after
each backup. Change it with the Backups page's daily, weekly and monthly boxes, or:

```bash
hsctl backup config --retention '--keep-daily 14 --keep-weekly 8 --keep-monthly 12'
sudo hsctl backup forget      # apply it now
```

Nothing is pruned, after a backup or by `backup forget`, while a
[restore broke off](restore.md#restore-the-whole-stack). A backup also prunes nothing when
a database couldn't be copied safely, or while the backups of apps on another server have
stopped arriving: the older snapshots may then be the only good ones. The backup
says so, and what ends it.

Only restic's `--keep-*` options and `--group-by` are accepted. Anything else is refused,
because restic would read a stray word as a snapshot ID to delete.

## The nightly backup

`sudo hsctl install` installs `hsctl-backup.timer`, and it is switched on as soon as backups
are configured. It runs at **03:30 every day**. A run missed while the server was off
happens after the next boot, and if another operation is running at 03:30 it waits up to 30
minutes for it.

Every run is recorded, whatever started it and however early it failed. The dashboard shows
how long ago the last backup completed, flags it **overdue after 36 hours**, and shows the
last failed attempt and its error.

To hear about a failure without opening the dashboard, give it a URL that gets a plain-text
POST, such as an [ntfy](https://ntfy.sh) topic:

```bash
hsctl backup config --notify-url https://ntfy.sh/your-secret-topic    # "" switches it off
```

## Prove it works

Two different checks. Run both once after setup, and the first after any restic upgrade.

```bash
sudo hsctl backup config --pin-restic    # once: record the restic version you tested with
sudo hsctl backup verify                 # test the mechanism, on throwaway data
sudo hsctl backup check                  # check the real repository
```

**`backup verify`** never touches your live stack or repository. It makes throwaway volumes,
containers and a temporary repository, and runs five checks:

| # | Check | What it proves |
|---|---|---|
| 1 | restic round trip | A token written to a volume survives backup, wipe and restore |
| 2 | Put-back | The primitive behind `restore --into-volumes` removes stale data and leaves the snapshot's data in place |
| 3 | Vaultwarden | A real Vaultwarden image writes its database; after the real backup path and a restore, the database is byte-identical, an attachment survived, and a fresh Vaultwarden starts on it |
| 4 | Vaultwarden WAL | A row left only in the `-wal` file is lost by copying the main file alone and kept by copying all three files. A regression test for a real data-loss bug |
| 5 | Nextcloud database | A row dumped with the backup's own `pg_dump` and pushed through restic comes back in a brand-new Postgres |

A check that can't run (the stack isn't up, so the real images are unknown; `sqlite3` isn't
installed) is reported as **SKIPPED**, never as a pass. `verify` also fails if the installed
restic differs from the version recorded with `--pin-restic`, so a system upgrade that swaps
restic is caught.

**`backup check`** runs `restic check` on the repository you would actually restore from and
re-reads 5% of the stored data. `--read-data-subset 100%` re-reads all of it, slowly.

To see your real data come back in the real apps, without touching the live stack, restore a
snapshot into the sandbox: [Restore](restore.md#rehearse-a-restore-in-the-sandbox).

## A copy to keep yourself

The latest backup as something you can put on a USB disk or your own computer.

```bash
sudo hsctl backup download --to /mnt/usb       # a folder homeserver-backup-<date> on that disk
sudo hsctl backup download --snapshot 1a2b3c4d # that snapshot instead of the latest (ids: hsctl backup list; several times for several)
```

Or in the dashboard: **Backups → Prepare download**, then **Save …tar**. That way it is made
on the homeserver first, which needs room for one copy of your data, and then sent to your
browser as one file.

- It is a small restic repository that holds only the newest snapshot. While the apps run on
  another server, the newest snapshot that server took of them goes in as well.
- It is encrypted like the repository it comes from, and opens with the same backup
  password. Keep the password with it, somewhere other than the homeserver.
- To restore from it: unpack the tar file if it is one, then
  `hsctl backup config --repo <the folder>` and [restore](restore.md) as from any repository.
- In `--to` a folder that is there already is never written over. The dashboard keeps only
  its newest copy.

## An off-site replica

A second copy somewhere the house isn't, against fire and theft.

```bash
hsctl backup config --replica sftp:user@nas:/backups    # or s3:s3.region.amazonaws.com/bucket
sudo hsctl backup replicate                             # copy every snapshot there now
```

- Every backup copies itself to the replica afterwards, the nightly one included.
  `replicate` does it on demand. The Backups page shows when it last got a copy.
- The first copy creates the replica. Later ones move only new data.
- The replica uses the same password, and the same retention policy is applied to it.
- If the replica exists but can't be opened (wrong password, host unreachable), you get that
  error. It is never re-created.
- The primary repository must be reachable: `replicate` copies from it.

### Credentials for a remote destination

| Destination | What it needs |
|---|---|
| Local path | Nothing |
| `sftp:` | **Root's** SSH key and `known_hosts`, because backups run as root. Once: `sudo ssh-keygen` if root has no key, copy `/root/.ssh/id_*.pub` to the remote user's `authorized_keys`, then `sudo ssh user@nas` to accept the host key. Nobody is there to answer that prompt at 03:30 |
| `s3:` | The storage's two keys, and a region if the provider asks for one. Store them in the dashboard under **Backups → S3 storage keys**, or put them in `.backup-env` in the repo yourself, one `KEY=VALUE` per line, mode `0600`. The dashboard shows the access key's ID and never the secret |

```bash
# .backup-env
AWS_ACCESS_KEY_ID=…
AWS_SECRET_ACCESS_KEY=…
AWS_DEFAULT_REGION=…     # only if the provider asks for one
```

Every setting on this page is a key in `backup.conf`:
[Configuration](configuration.md#backups-backupconf).

---

Next: [Restore](restore.md) · See also: [Troubleshooting](troubleshooting.md#backups) ·
[Docs index](README.md)
