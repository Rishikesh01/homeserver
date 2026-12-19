# The dashboard

A tour of the web dashboard: what each page is for and what its buttons do. For whoever runs
the server and would rather click than type. The dashboard is `hsctl ui`, reached through
Caddy at `https://HOST/` (`HOST` is the server's LAN IP).

## Pages anyone on the network can open

| Address | What it is |
|---|---|
| `/` | The home page: a tile for every app that is switched on, and the certificate download. Built from [`services.json`](../services.json) |
| `/help` | The setup guide for a new person or device: [ONBOARDING.md](../ONBOARDING.md) with the server's address filled in. Send someone this link |
| `/root.crt` | The CA certificate download |
| `/login` | The admin sign-in: user `admin`, password from `.ui-password`. It is a form, so a password manager can fill it |

![The home page](screenshots/portal.png)

Everything under `/admin` needs the sign-in. Wrong passwords are throttled: after a few in a
row, each further one locks that client out for longer, up to 15 minutes. Changing the
password: [Security](security.md#changing-passwords).

## The admin area

| Page | Address | What you do there |
|---|---|---|
| **Overview** | `/admin` | See the server's health and the containers; start, restart and stop the apps; shut the server down |
| **Apps** | `/admin/apps` | Switch an app off or on. Its data is kept. Move an app to another server and back |
| **Updates** | `/admin/updates` | Check for newer app versions and apply them |
| **Backups** | `/admin/backup` | Set up backups, run and check them, restore |
| **Drives** | `/admin/devices` | See attached disks, mount one for backups, eject |
| **Remote access** | `/admin/remote` | Set up, check and change access from anywhere |
| **Command Center** | `/admin/commands` | Run any `hsctl` command from a card |
| **Terminal** | `/admin/terminal` | A shell on the server |

### Overview

![The Overview page](screenshots/admin.png)

CPU, memory, system and backup disk space, per-disk SMART status (if `smartmontools` is
installed), how long ago the last backup ran, and the table of containers. This part of the
page rechecks itself every 15 seconds while it is open. The backup figure is flagged when
the last backup is more than 36 hours old.

Buttons: **Start all**, **Restart apps**, **Stop apps**, and **Shut down server**, a graceful
power-off. The apps start again on the next boot unless you stopped them first.

### Apps and Updates

One switch per app, and one *Update* button per app with a newer version. Both are described
in [Everyday use](everyday-use.md#switch-an-app-on-or-off).

The Apps page also moves an app to another server. An app that runs elsewhere says so in
its row, with its VPN address, and its switch is off limits until it is back. The rest is
in the panel **Move an app to another server**, closed until you open it:

- **The move form**: where to, the apps to move (tick several, or **All of them**), and the
  data to move with: a fresh backup taken now, or an older snapshot. It offers only the
  moves that can work: an app that can't go to the place chosen is greyed out. Several apps
  are moved one after the other. What is missing is said above it: remote access, the
  Cloudflare token for the other servers, or a machine.
- **Servers**: the machines you registered, the servers this server made, and what is on
  each, with **Check** and **Remove** (for a server it made, **Delete**, at its provider).
  **Make a server for apps at a VPS provider** rents one with a provider's stored keys.
  **Add a machine** shows the key line the machine has to accept and the fingerprint of its
  SSH host key.
- **Cloudflare token for the other servers**: stored here, never shown again.

![The Apps page with an app on another server, its old copy, and the move panel](screenshots/apps-move.png)

While an app's old copy is kept, the page has an **Old copies** panel. Deleting a copy asks
you to type a word first. See [Moving an app to another server](moving-apps.md).

### Backups

![The Backups page](screenshots/backups.png)

The last backup, the nightly timer and the off-site replica at a glance; then the
destination, disk guard, retention, failure alert and repository size. Buttons: **Back up
now**, **Initialize repo**, **List snapshots**, **Self-test backups**, **Check backups**,
**Copy off-site**, **Prune old snapshots**. Below them are the settings form, the backup
password form, and **Restore from a backup…**, which asks you to type `RESTORE`. See
[Backups](backups.md) and [Restore](restore.md).

### Drives

![The Drives page](screenshots/drives.png)

Lists the attached disks and mounts one with a click. The mount folder is pre-filled with a
suggestion under `/mnt`, which you can edit. Mounts made here last until the next reboot:
nothing is written to `/etc/fstab`. To mount a backup disk at boot, add an `/etc/fstab` line
for it with the `nofail` option.

### Remote access

![The Remote access page](screenshots/remote-access.png)

The live state (rechecked every 15 seconds), the apps' names, how to add a device, moving
the control plane, tokens and keys, and VPS providers. See
[Remote access](remote-access.md).

### Command Center

![The Command Center](screenshots/commands.png)

The `hsctl` commands as cards, each with an explanation, a Run button and a search box. The
output appears in a panel at the bottom of the page, and the command keeps running if you
leave. Cards that can lose data are red and confirm first.

Each card runs a fixed command: the browser sends only the card's name, never arguments.
What has no card is listed in the [command reference](commands.md#in-the-dashboard).

### Terminal

![The Terminal page](screenshots/terminal.png)

A real shell on the server, running as root, behind the admin sign-in. Treat the admin
password accordingly.

## Running the dashboard

`sudo hsctl install` runs it as the systemd service `hsctl-ui`, started on every boot. Its
log is `journalctl -u hsctl-ui`. To run it by hand instead: `hsctl ui`.

---

See also: [Everyday use](everyday-use.md) · [Command reference](commands.md) ·
[Docs index](README.md)
