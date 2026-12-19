# Uninstalling

Removing the stack from a machine, and choosing how much of your data goes with it. For
whoever runs the server. It is done in a terminal on purpose: uninstalling removes the
dashboard itself.

## Before you start

> [!WARNING]
> Uninstall removes nothing outside this machine. If you set up remote access with a VPS, it
> keeps costing money, and the control plane's public DNS record stays. Tear those down
> **first**, while hsctl and its tokens are still here:
> [Tearing it down](remote-access-move.md#tearing-it-down). A server for apps that hsctl made
> at a VPS provider costs money too: delete it with `hsctl server destroy <name>`
> ([Deleting it](moving-apps.md#deleting-it)). `sudo hsctl uninstall` lists the exact commands
> when there is something to remove.

> [!WARNING]
> Apps you moved to another server stay there, and with hsctl gone nothing brings them back.
> Bring them home first (`sudo hsctl apps move <app> --to homeserver`). The uninstall names
> them and asks before it goes on, also with `--yes`. Run without a terminal (a script, cron)
> it refuses, unless you add `--leave-apps-elsewhere`. It also refuses while
> `infra/state/apps.json`, the record of where the apps are, can't be read.

## Choose what to keep

| Command | Removes | Keeps |
|---|---|---|
| `sudo hsctl uninstall` | The apps' containers and images, the Docker network, the dashboard service and backup timer, the test sandbox, the generated configuration and secrets, and `hsctl` itself | **Your app data** (the Docker volumes) **and the backups** (`backup.conf`, `.restic-password`, `.backup-env`, `backups/`) |
| `sudo hsctl uninstall --data` | All of the above, and the app data volumes | The backups |
| `sudo hsctl uninstall --all` | All of the above, and the backups in the repo | Nothing |

- The default asks you to type `YES` (`--yes` skips that).
- `--data` and `--all` ask you to type `DESTROY`, twice, on a terminal. No flag skips it.
  Before it asks, it names what goes beyond the apps' own data, when there is any: the old
  copy of a moved app that holds data no backup has, the NetBird control plane's database
  (or the copy kept from before its last move), and this server's identity on the VPN.
- The default keeps `controlplane/.env` while the control plane's database volume is there:
  it holds the key that database is encrypted with. `--data` deletes both.
- Only what belongs to this checkout is removed. A container or volume of another compose
  project that happens to have the same name (a folder called `nextcloud` or `infra`
  somewhere else on the machine) is left alone, and the output says so.
- With `--all`, a backup repository that lives elsewhere (`sftp:`, `s3:`) is not touched.
  Delete it there too if you want it gone.

## What is left afterwards

- **Docker** is not removed.
- **The repo checkout** is kept: it may hold your backups. The last line of the output
  prints the command that removes it.
- `infra/state/`, the only record of anything remote access made outside this machine, is
  kept either way.

After the default uninstall, installing again picks the kept data and backups straight up.

From a source checkout, `make uninstall` runs the same command (`DATA=yes` and `ALL=yes` add
`--data` and `--all`, `CONFIRM=yes` adds `--yes`, `LEAVE_APPS=yes` adds
`--leave-apps-elsewhere`).

---

See also: [Restore](restore.md) · [Install and first setup](setup.md) ·
[Docs index](README.md)
