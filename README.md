<div align="center">

# 🏠 Homeserver

### Your passwords, files and photos, on a machine you own.

A self-hosted stack for a home network: a password manager, cloud storage, a network
ad-blocker and a few web tools, all behind HTTPS. One Go binary, **`hsctl`**, sets it up,
runs it, backs it up and serves a web dashboard, so the people you share it with never touch
a terminal. When you want the apps away from home too, it sets up a private VPN
([NetBird](https://netbird.io)) for them without opening anything to the internet.

[![License: MIT](https://img.shields.io/badge/License-MIT-blue.svg)](LICENSE)
[![CI](https://github.com/Rishikesh01/homeserver/actions/workflows/ci.yml/badge.svg)](https://github.com/Rishikesh01/homeserver/actions/workflows/ci.yml)
[![Release](https://img.shields.io/github/v/tag/Rishikesh01/homeserver?label=release&sort=semver)](https://github.com/Rishikesh01/homeserver/tags)
[![Go](https://img.shields.io/github/go-mod/go-version/Rishikesh01/homeserver?filename=hsctl%2Fgo.mod)](hsctl/go.mod)
[![Platforms](https://img.shields.io/badge/platforms-amd64%20%7C%20arm64-blue)](docs/setup.md#what-you-need)

**[Quick start](#-quick-start)** ·
**[What you get](#-what-you-get)** ·
**[From anywhere](#-from-anywhere-optional)** ·
**[Documentation](#-documentation)**

<img src="docs/screenshots/portal.png" alt="The dashboard's home page: a tile for every app" width="820">

</div>

## 📦 What you get

| App | What it is | At home |
|---|---|---|
| **Dashboard** | Home page with a tile per app, and the admin area | `https://HOST` |
| Vaultwarden | Password manager. Works with the Bitwarden apps | `https://HOST:8443` |
| Nextcloud | Files, photos, calendar | `https://HOST:8444` |
| Pi-hole | Network ad-blocker (optional per device) | `https://HOST:8445/admin` |
| Stirling-PDF | Compress, merge, split and convert PDFs | `https://HOST:8446` |
| IT-Tools | Converters, QR codes, hashes | `https://HOST:8447` |
| Image tool | Resize, compress to a size, convert, in your browser | `https://HOST:8448` |

`HOST` is your server's LAN IP address. Around the apps:

- **Real HTTPS with no public domain.** Caddy runs a private certificate authority. Install
  its certificate once per device and every padlock is genuine, which is what lets the
  Bitwarden and Nextcloud mobile apps connect.
- **A dashboard instead of a shell.** Tiles for each app, a setup guide to send to family,
  and an admin area with system health, apps, updates, backups, drives and a terminal.
- **Backups that are tested.** Encrypted [restic](https://restic.net) snapshots every night,
  a five-check restore drill that never touches live data, and one command to restore.
- **Remote access without exposure.** Optional: every app at its own name with a public
  certificate, reachable only over a NetBird VPN.
- **Updates on your schedule.** Every image is pinned. You check and apply updates from the
  dashboard; nothing changes under you.
- **One command in, one command out.** A prebuilt binary for x86-64 and arm64, and
  `sudo hsctl uninstall` removes everything except your data and backups.

## 🚀 Quick start

You need a 64-bit Linux machine that stays on (x86-64, or arm64 such as a Raspberry Pi 4/5
on a 64-bit OS), a user with `sudo`, Docker Engine with Compose v2, and a fixed LAN IP for
the server. Details: [what you need](docs/setup.md#what-you-need).

```bash
# 1. Install hsctl and the stack (a prebuilt binary; no Go toolchain needed)
curl -fsSL https://raw.githubusercontent.com/Rishikesh01/homeserver/main/install.sh | sh

# 2. Start the dashboard as a service. It prints the address and your admin password
cd /opt/homeserver && sudo hsctl install
```

What happens next:

1. Open **`https://HOST/`** from any device on your network and sign in.
2. The **setup wizard** shows the detected address and timezone and the apps to run,
   generates every login (shown once: save them), and starts everything.
3. On each device, open `http://HOST/`, download `homeserver-ca.crt` and trust it. The
   per-device steps are in [ONBOARDING.md](ONBOARDING.md), which the dashboard also serves
   at `https://HOST/help`.

Then [set up backups](docs/backups.md). The full walkthrough, the terminal route
(`hsctl setup`, `hsctl up`) and building from source: **[docs/setup.md](docs/setup.md)**.

> [!NOTE]
> arm64 binaries ship with every release and every app image publishes arm64, but the stack
> hasn't been tested on real arm64 hardware yet. Reports are welcome.

## 🌍 From anywhere (optional)

Remote access is off until you set it up, on the dashboard's **Remote access** page or with
`hsctl controlplane setup`. It adds a second way in beside the home network and replaces
nothing.

- Each app gets a name such as `https://cloud.home.example.com`, with a publicly trusted
  certificate. Phones and laptops install the NetBird app and nothing else.
- The names exist only on the VPN. No app is port-forwarded, and no tunnel service sits in
  the middle.
- You choose where NetBird's **control plane** runs (the part devices sign in to): on this
  server, on a small VPS that hsctl creates, or at NetBird Cloud. It can **move later with
  its data**, so no device signs in again.
- VPS providers are plug-ins. AWS Lightsail and DigitalOcean ship; you can add your own.
- The apps can **move to another server**, all together: a machine of your own, or a VPS.
  They keep their names and certificates, are backed up every night by that server, and
  work while the homeserver is off. They come back the same way.

It needs a domain whose DNS is at Cloudflare. What each choice needs and costs:
**[docs/remote-access.md](docs/remote-access.md)**.

## 📸 A look around

Recorded in the [end-to-end rig](e2e/README.md), a pretend homeserver with stand-ins for the
cloud, so the names and logins in them are throwaway ones.

**First login**: the setup wizard configures every app and starts them.

<img src="docs/screenshots/setup.gif" alt="The setup wizard: settings, the generated logins, every app starting" width="820">

**Remote access**: two tokens and a few names in, the VPN's control plane on a VPS out.

<img src="docs/screenshots/remote-access-setup.gif" alt="Setting up remote access from the dashboard, ending at 'Remote access is on'" width="820">

**Moving the apps**: add a machine, check it, and move them there. (The recording is of an earlier version, which moved one app at a time.)

<img src="docs/screenshots/app-move.gif" alt="Backups set up, a machine added and checked, Vaultwarden moved to it from the Apps page" width="820">

<details>
<summary><b>Screenshots</b>: install, the admin area, backups, remote access</summary>

<br>

| | |
|---|---|
| **Install**: `hsctl install` prints the first-login details | **Overview**: health, disks, backup freshness, containers |
| <img src="docs/screenshots/install.png" alt="hsctl install output"> | <img src="docs/screenshots/admin.png" alt="The Overview page"> |
| **Apps**: switch any app on or off; its data is kept | **Updates**: newer versions at a glance |
| <img src="docs/screenshots/apps-enable-disable.png" alt="The Apps page"> | <img src="docs/screenshots/updates.png" alt="The Updates page"> |
| **Backups**: destination, retention, replica, snapshots | **Remote access**: live status, the apps' names |
| <img src="docs/screenshots/backups.png" alt="The Backups page"> | <img src="docs/screenshots/remote-access.png" alt="The Remote access page"> |
| **Command Center**: every command as an explained card | **Setup guide**: the page you send to a new user |
| <img src="docs/screenshots/commands.png" alt="The Command Center"> | <img src="docs/screenshots/setup-guide.png" alt="The setup guide"> |

More, page by page: [The dashboard](docs/dashboard.md).

</details>

## 📚 Documentation

The full index, by task: **[docs/README.md](docs/README.md)**.

| I want to | Read |
|---|---|
| Install it | [Install and first setup](docs/setup.md) |
| Add a family member or a device | [ONBOARDING.md](ONBOARDING.md) |
| Start, stop, update, switch apps off | [Everyday use](docs/everyday-use.md) · [The dashboard](docs/dashboard.md) |
| Back up, and get data back | [Backups](docs/backups.md) · [Restore](docs/restore.md) |
| Use the apps away from home | [Remote access](docs/remote-access.md) · [Set it up](docs/remote-access-setup.md) · [Move the control plane](docs/remote-access-move.md) · [Move an app](docs/moving-apps.md) · [VPS providers](infra/providers/README.md) |
| Understand and harden it | [How it works](docs/how-it-works.md) · [Security](docs/security.md) |
| Look something up | [Commands](docs/commands.md) · [Configuration](docs/configuration.md) |
| Fix a problem | [Troubleshooting](docs/troubleshooting.md) |
| Try a change or a major update safely | [The test sandbox](sandbox/README.md) |
| Add an app, or contribute | [Adding an app](docs/adding-an-app.md) · [CONTRIBUTING.md](CONTRIBUTING.md) |
| Remove it | [Uninstalling](docs/uninstall.md) |

## 🔒 Security

> [!WARNING]
> The stack is built for a home network. Don't port-forward the apps. To reach them from
> outside, use the built-in [remote access](docs/remote-access.md). The threat model and
> the hardening checklist are in [docs/security.md](docs/security.md).

## 🤝 Contributing

Contributions are welcome: see **[CONTRIBUTING.md](CONTRIBUTING.md)**.

```bash
make -C hsctl build     # build
make -C hsctl vet       # go vet, the integration tests included
make -C hsctl test      # integration tests, in a throwaway Docker-in-Docker container
make sandbox            # an isolated copy of the whole stack to try changes in
make e2e                # remote access and app moves end to end, against a pretend VPS and phone
```

---

<div align="center">

[MIT](LICENSE) © Rishikesh

The applications this stack runs (Vaultwarden, Nextcloud, Pi-hole, Stirling-PDF, IT-Tools,
Caddy, NetBird) are separate projects under their own licenses.

</div>
