# Uninstalling

Removing the stack from a machine, and choosing how much of your data goes with it. For
whoever runs the server. It is done in a terminal on purpose: uninstalling removes the
dashboard itself.

## Before you start

> [!WARNING]
> Uninstall removes nothing outside this machine. If you set up remote access with a VPS, it
> keeps costing money, and the control plane's public DNS record stays. Tear those down
> **first**, while hsctl and its tokens are still here:
> [Tearing it down](remote-access-move.md#tearing-it-down). `sudo hsctl uninstall` lists the
> exact commands when there is something to remove.

## Choose what to keep

| Command | Removes | Keeps |
|---|---|---|
| `sudo hsctl uninstall` | The apps' containers and images, the Docker network, the dashboard service and backup timer, the test sandbox, the generated configuration and secrets, and `hsctl` itself | **Your app data** (the Docker volumes) **and the backups** (`backup.conf`, `.restic-password`, `.backup-env`, `backups/`) |
| `sudo hsctl uninstall --data` | All of the above, and the app data volumes | The backups |
| `sudo hsctl uninstall --all` | All of the above, and the backups in the repo | Nothing |

- The default asks you to type `YES` (`--yes` skips that).
- `--data` and `--all` ask you to type `DESTROY`, twice, on a terminal. No flag skips it.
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
`--data` and `--all`).

---

See also: [Restore](restore.md) · [Install and first setup](setup.md) ·
[Docs index](README.md)
