<div align="center">

# 🏠 Homeserver

### **Your passwords, files and photos — on a machine you own, in a room you're standing in.**

A self-hosted stack for a home network: a password manager, cloud storage, a network
ad-blocker and a few web tools, all behind HTTPS. One Go binary — **`hsctl`** — sets it up,
runs it, backs it up, and serves a web dashboard, so the people you share it with never have
to touch a terminal. When you want the apps away from home too, it sets up a private VPN
([NetBird](https://netbird.io)) for them, without opening anything to the internet.

[![License: MIT](https://img.shields.io/badge/License-MIT-blue.svg)](LICENSE)
[![CI](https://github.com/Rishikesh01/homeserver/actions/workflows/ci.yml/badge.svg)](https://github.com/Rishikesh01/homeserver/actions/workflows/ci.yml)
[![Release](https://img.shields.io/github/v/tag/Rishikesh01/homeserver?label=release&sort=semver)](https://github.com/Rishikesh01/homeserver/tags)
[![Go](https://img.shields.io/github/go-mod/go-version/Rishikesh01/homeserver?filename=hsctl%2Fgo.mod)](hsctl/go.mod)
[![Platforms](https://img.shields.io/badge/platforms-amd64%20%7C%20arm64-blue)](docs/setup.md)

**[Quick start](#-quick-start)** ·
**[What you get](#-what-you-get)** ·
**[How it works](#-how-it-works)** ·
**[From anywhere](#-from-anywhere-optional)** ·
**[Backups](#-backups)** ·
**[Documentation](#-documentation)**

<img src="docs/screenshots/portal.png" alt="The homeserver dashboard — tiles for every app" width="820">

</div>

---

## ✨ Why

Most self-hosting guides leave you with a pile of `docker-compose.yml` files and no answer for
the parts that actually matter: how does a family member get on it, is HTTPS real, and *does
the backup actually restore?*

<table>
<tr>
<td width="50%" valign="top">

### 🔐 HTTPS that's real

Everything runs over HTTPS **on your LAN, with no public domain**. Caddy runs a private CA
and issues real certificates for the server's IP. Install the root cert once per device and
the browser padlock is genuine — which is what makes the Bitwarden and Nextcloud mobile apps
agree to connect at all.

</td>
<td width="50%" valign="top">

### 🖥️ A dashboard, not a shell

Non-technical users get **tiles for each app**, a rendered setup guide they can follow
themselves, and an admin area with system health, drives, backups, a command center and a
real terminal.

</td>
</tr>
<tr>
<td width="50%" valign="top">

### 💾 Backups that are tested, not hoped for

`hsctl backup verify` runs a **five-check restore drill** — including booting a real
Vaultwarden image and proving a byte-identical SQLite round-trip, plus a WAL-loss
regression test — against throwaway volumes, never your live data.

</td>
<td width="50%" valign="top">

### ⚡ One command in, one command out

A **prebuilt `hsctl`** installs on x86-64 or arm64 (a Pi 4/5 on a 64-bit OS) with no
toolchain — and `sudo hsctl uninstall` removes everything **except your data and backups**.

</td>
</tr>
<tr>
<td width="50%" valign="top">

### 🌍 From anywhere, without exposing anything

Optional remote access puts every app at its own name (`cloud.home.example.com`) with a
**publicly trusted certificate**, reachable only over a NetBird VPN. No port-forwarded apps,
no tunnel service in the middle, and access at home stays exactly as it was.

</td>
<td width="50%" valign="top">

### 🧳 Not tied to one place

The VPN's control plane runs on the server, on a small VPS, or at NetBird Cloud — and **moves
between them with its data**, so no device signs in again. VPS providers are plug-ins: AWS
Lightsail and DigitalOcean ship, and you can add your own.

</td>
</tr>
</table>

---

## 📦 What you get

| Tile | What it is | Folder | URL |
|------|-----------|--------|-----|
| 🏠 **Dashboard** | Home page — links to everything | `hsctl/` | **https://HOST** |
| 🔑 Vaultwarden | Password manager (works with the Bitwarden apps) | `vaultwarden/` | https://HOST:8443 |
| ☁️ Nextcloud | Cloud file storage / photos / calendar | `nextcloud/` | https://HOST:8444 |
| 🛡️ Pi-hole | Network ad-blocker (admin) | `pihole/` | https://HOST:8445/admin |
| 📄 Stirling-PDF | Compress / merge / split / convert PDFs | `stirling/` | https://HOST:8446 |
| 🧰 IT-Tools | Converters, QR codes, hashes, image↔base64 | `it-tools/` | https://HOST:8447 |
| 🖼️ Image tool | Resize / compress-to-KB / convert (in your browser) | `imagetools/` | https://HOST:8448 |
| 🚪 Caddy | The HTTPS front door — one cert per app | `caddy/` | — |

`HOST` = your server's LAN IP. The dashboard is built from
[`services.json`](services.json), so adding or removing an app updates it automatically.

With [remote access](#-from-anywhere-optional) set up, each app also answers at its own name on
the VPN: `dash.`, `vault.`, `cloud.`, `pihole.`, `pdf.`, `tools.` and `image.` under the domain
you choose, for example `https://cloud.home.example.com`.

<details>
<summary><b>📸 More screenshots</b> — install, setup wizard, logins, admin, apps, updates, commands, backups, drives, terminal, remote access</summary>

<br>

| | |
|---|---|
| **Install** — `hsctl install` starts the HTTPS dashboard and prints the first-login details | **Settings** — check the detected address and timezone, and pick the apps to run |
| <img src="docs/screenshots/install.png" alt="hsctl install output"> | <img src="docs/screenshots/setup-settings.png" alt="Setup wizard settings"> |
| **Your logins** — save the generated app logins, then start everything | **Start and certificate** — live startup progress, then the certificate for each device |
| <img src="docs/screenshots/setup-logins.png" alt="Generated app logins"> | <img src="docs/screenshots/setup-complete.png" alt="Setup complete and certificate step"> |
| **Overview** (the admin area's first page) — CPU/RAM/disk, SMART health, backup freshness, container control | **Command Center** — every `hsctl` command as an explained card |
| <img src="docs/screenshots/admin.png" alt="Admin dashboard"> | <img src="docs/screenshots/commands.png" alt="Command Center"> |
| **Apps** — switch any app on or off; its data is kept, so switching back on is instant | **Updates** — newer app versions at a glance, routine ones applied in one click |
| <img src="docs/screenshots/apps-enable-disable.png" alt="Apps page"> | <img src="docs/screenshots/updates.png" alt="Updates page"> |
| **Backups** — destination, retention, off-site replica, snapshots | **Drives** — attached disks, one-click mount for backups |
| <img src="docs/screenshots/backups.png" alt="Backups page"> | <img src="docs/screenshots/drives.png" alt="Drives page"> |
| **Terminal** — a real shell on the server, admin-gated | **Setup guide** — the onboarding page you hand to a new user |
| <img src="docs/screenshots/terminal.png" alt="Terminal"> | <img src="docs/screenshots/setup-guide.png" alt="Setup guide"> |
| **Remote access** — live status, the apps' names, moving the control plane | **Remote access settings** — where the control plane runs, keys, VPS providers |
| <img src="docs/screenshots/remote-access.png" alt="Remote access page"> | <img src="docs/screenshots/remote-access-settings.png" alt="Remote access settings and VPS providers"> |

</details>

---

## 🚀 Quick start

**You'll need:**

- 🖥️ a **64-bit Linux machine that stays on** — x86-64 or arm64: a mini-PC, a NUC, or a
  Raspberry Pi 4/5 on 64-bit Raspberry Pi OS (Ubuntu/Debian assumed)
- 👤 a user with `sudo`
- 🐳 **Docker Engine + Compose v2** — `curl -fsSL https://get.docker.com | sh`
- 📡 a **fixed LAN IP** for the server (a DHCP reservation in your router)
- ➕ optional: `restic` for backups, `docker-buildx-plugin` for `hsctl updates`,
  `smartmontools` for disk health
- 🌍 optional, for remote access: a domain whose DNS is at Cloudflare (hsctl needs an API token
  for that zone), and one of: a public IPv4 address at home, a cloud account for a small VPS,
  or a NetBird Cloud account

> [!NOTE]
> arm64 binaries ship with every release and every app image publishes arm64, but the
> stack hasn't been tested on real arm64 hardware yet. If you run it on a Pi, an issue
> saying how it went — either way — would be very welcome.

```bash
# 1. Install hsctl + the stack (prebuilt binary, no Go toolchain needed)
curl -fsSL https://raw.githubusercontent.com/Rishikesh01/homeserver/main/install.sh | sh

# 2. Start the dashboard as a service — it prints the URL and your admin password
cd /opt/homeserver && sudo hsctl install
```

<details>
<summary>What the installer does — and building from source instead</summary>

<br>

It downloads the `hsctl` release binary for your architecture, checks it against the
release's `checksums.txt`, installs it to `/usr/local/bin`, and clones this repo at the
matching tag into `/opt/homeserver`, owned by your user (`hsctl` reads the compose files
from there at runtime). It starts nothing, writes no config, and runs **once** — it refuses
to touch an existing install; after that, app updates come from `hsctl updates` and the
dashboard. `VERSION=`, `HOMESERVER_DIR=` and `PREFIX=` override the release, the checkout
path and the install prefix — place them **before `sh`**
(`curl -fsSL … | VERSION=v1.8.0 sh`); before `curl` they'd only reach curl.

To build it yourself instead — needs Go, see [`hsctl/go.mod`](hsctl/go.mod) for the version:

```bash
git clone https://github.com/Rishikesh01/homeserver.git && cd homeserver
make -C hsctl install     # version stamped from the git tag
```

</details>

`sudo hsctl install` is the last thing you type. It brings up Caddy (the HTTPS front door)
and the dashboard, then tells you to open **`https://HOST/`** from any device on your
network. The first visit lands in a **setup wizard**: confirm the autodetected IP,
timezone, Pi-hole DNS address, and enabled apps; it generates every app's logins (shown
once — save them), then press **Start everything**. Startup progress remains available if
the browser briefly reconnects while images download, and the wizard finishes by walking
you through installing the certificate.

> [!TIP]
> Prefer a shell? `hsctl setup` → `hsctl up` does the same — see [docs/setup.md](docs/setup.md).

> [!IMPORTANT]
> Then, **once per device**: open `http://HOST/`, download `homeserver-ca.crt`, and trust it as a
> certificate authority — otherwise browsers warn and the mobile apps refuse to connect. The
> per-OS steps live in [ONBOARDING.md](ONBOARDING.md), which the dashboard also serves at
> `https://HOST/help` so you can just send someone the link.

Full walkthrough: **[docs/setup.md](docs/setup.md)**.

---

## 🧭 How it works

```
                    ┌─────────────────────────── your LAN ────────────────────────────┐
                    │                                                                 │
   phone / laptop ──┼──► :443  ┌───────┐                                              │
    (trusts the     │   :8443… │ Caddy │──► homeserver-edge (internal docker network) │
     private CA)    │          └───────┘        │                                     │
                    │              │            ├─ vaultwarden  ├─ stirling-pdf       │
                    │              │            ├─ nextcloud-app├─ it-tools           │
                    │              │            ├─ pihole       └─ imagetools         │
                    │              ▼                                                  │
                    │      host.docker.internal ──► hsctl ui  (host process, root)    │
                    └─────────────────────────────────────────────────────────────────┘
```

- **No app is published on the LAN.** Every service joins the external `homeserver-edge`
  Docker network and Caddy reaches it by container name, so Caddy's HTTPS is the only way in
  and nothing serves plaintext HTTP. The exceptions are deliberate: Pi-hole's `:53` (that's
  the point of Pi-hole) and port `:80`, which serves the CA certificate download only.
- **One HTTPS port per app** (`8443`–`8448`, dashboard on `443`), each with a `tls internal`
  certificate carrying the server's IP in its SAN.
- **The dashboard runs on the host, not in a container** — it manages Docker and offers a root
  shell, so `hsctl ui` binds only to loopback and the Docker bridge gateway, not the LAN
  (if the bridge can't be detected it warns and falls back to all interfaces). Caddy reaches
  it through `host.docker.internal`.
- **Start order** is fixed in [`hsctl/internal/layout/layout.go`](hsctl/internal/layout/layout.go): apps first, Caddy
  last; `hsctl down` reverses it.

More on the security posture: **[docs/security.md](docs/security.md)**.

---

## 🌍 From anywhere (optional)

Remote access is off until you set it up, on the dashboard's **Remote access** page or with
`hsctl controlplane setup`. It adds a second way in beside the LAN one; it replaces nothing.

```
   phone / laptop                      ┌──────────── your LAN ────────────┐
   with the NetBird app                │                                  │
        │   WireGuard tunnel           │  netbird-client ─► Caddy ─► apps │
        └──────────────────────────────┼──►  (100.x.y.z)   *.home.example.com
                                       │                   public certificate
        ▲ sign-in, keys, DNS           └──────────────────────────────────┘
        │
   NetBird control plane: on this server, on a VPS, or NetBird Cloud
```

- **Each app gets a name, and the names exist only on the VPN.** They are never in public
  DNS, and Caddy drops anything that doesn't arrive from a NetBird address.
- **Certificates are public ones** (Let's Encrypt, proven through your DNS provider's API), so
  phones and laptops install nothing but the NetBird app. One wildcard certificate covers every
  app, so the certificate logs never list which apps you run.
- **You choose where the control plane runs** — the piece devices sign in to. On this server
  it needs a public IPv4 address and two forwarded ports; on a VPS it works on any line,
  including behind CGNAT; NetBird Cloud means nothing to host. App traffic never passes through
  it: it goes device to server, encrypted end to end.
- **It can move later.** `hsctl controlplane move` takes the control plane, with its accounts
  and devices, between this server and a VPS, or from one provider to another. The old place is
  kept, stopped, until you delete it by name, so a move can be undone.
- **VPS providers are plug-ins**: a folder with Terraform and a manifest. hsctl creates the
  server, its firewall and its fixed address, and asks the provider for its current regions
  and sizes.
- **Access at home doesn't change.** `https://HOST` and the app ports keep working with the
  VPN off, and Pi-hole stays optional.

What it costs, what each choice needs, and the step-by-step:
**[docs/remote-access.md](docs/remote-access.md)**. Adding a provider:
**[infra/providers/README.md](infra/providers/README.md)**.

---

## 🧰 `hsctl`

```
sudo hsctl install                Dashboard as a systemd service (+ first-install bootstrap → setup wizard)
hsctl setup                       Configure and generate each service's .env (interactive)
hsctl up | down | status          Start / stop / inspect the stack
hsctl restart                     Stop the apps and start the stack again (Caddy keeps running)
hsctl updates                     Check whether newer app images are available (read-only)
hsctl images                      Check every app image runs on amd64 and arm64 — this machine included
hsctl get-ca                      Write caddy-root-ca.crt to install on devices
hsctl ui                          Serve the web dashboard
hsctl secrets show                Print the generated logins (read from the .env files)
hsctl apps [enable|disable NAME]  List apps / switch one on or off (data kept; also Admin → Apps)
hsctl secrets rotate-vw-admin     Generate a new Vaultwarden /admin token
hsctl backup config | init | run  Configure / create / write to the encrypted repo
hsctl backup list | forget        List snapshots / apply retention and prune
hsctl backup verify               Self-test backup+restore on throwaway volumes
hsctl backup replicate            Copy every snapshot to the off-site replica
hsctl backup check                Check the real backup repository is intact
hsctl backup restore [snapshot]   Extract a snapshot (--into-volumes = one-command DR)
hsctl controlplane setup | status Remote access over NetBird: set it up / see how it's doing
hsctl controlplane move | rollback | remove-old   Move its control plane, undo that, delete the old place
hsctl infra token | providers     Remote access: store tokens and keys, list VPS providers
hsctl infra plan | destroy        Preview what would change outside this machine / delete it
hsctl vpn [enable|disable|join]   Remote access: check, serve or stop serving the apps' VPN names
sudo hsctl uninstall              Remove everything EXCEPT your data (--data / --all delete more)
```

Almost all of these are in the dashboard too: most as a card in the Command Center, with an
explanation and a Run button, and the rest on their own page (Apps, Updates, Backups, Remote
access). `uninstall`, `secrets set-ui-password` and `infra destroy` stay terminal-only,
deliberately. Full reference: **[hsctl/README.md](hsctl/README.md)**.

---

## 🔄 Updating — and uninstalling

Updates are pull-based and yours to schedule; nothing changes under you:

- **Check and apply from the dashboard's Updates page** (or `hsctl updates`). Every app is
  compared against its registry; routine updates apply in one click. Major upgrades (a new
  Nextcloud or Postgres generation) are deliberately skipped there — try those in the
  [sandbox](sandbox/README.md) first, then apply them one at a time.
- **Applied updates live outside git.** The compose files pin images as
  `image: ${VAR:-default}`; applying an update records the new pin in that app's gitignored
  `.env`. Your checkout stays pristine — no local drift, nothing to stash, nothing to commit.
- **Compatibility is checked, not assumed.** The "Check app compatibility" card
  (`hsctl images`) asks each registry which processor types every pin publishes and confirms
  the whole stack runs on both amd64 and arm64 — including the machine it just ran on.

And if you're done, leaving is as safe as staying: **`sudo hsctl uninstall`** removes the
apps, their images, the services, the test sandbox, the generated secrets and `hsctl`
itself — but keeps your **app data volumes and backups**. Deleting those too is explicit
(`--data` for the volumes, `--all` for the backups as well) and always sits behind a typed
double confirmation. If you set up [remote access](docs/remote-access.md), uninstall does **not**
remove what that made outside this machine — a VPS (which keeps costing money) and a public DNS
record. Tear those down first with `hsctl infra destroy`; uninstall lists the exact commands.

---

## 💾 Backups

Encrypted, deduplicated [restic](https://restic.net) snapshots — the destination only ever
sees ciphertext. A snapshot holds a consistent Postgres dump, a consistent Vaultwarden SQLite
fileset, every data volume, and your config. Vaultwarden pauses for about a second so its
database is captured cleanly; nothing else goes offline.

```bash
hsctl backup config --repo /mnt/restic     # off the box: also sftp:, s3:
sudo hsctl backup init && sudo hsctl backup run
sudo hsctl backup verify                   # prove it restores — five checks, never touches live data
sudo hsctl backup restore latest --into-volumes    # one-command disaster recovery
```

`sudo hsctl install` also installs a nightly timer, switched on once backups are set up; the
dashboard shows the last run, flags a backup overdue after 36 hours, and can send a failure
alert. The repo is a **vanilla restic
repository**, so you can recover from any machine with the `restic` binary and the password —
no hsctl, no Docker, no this repo.

Details: **[docs/backup-restore.md](docs/backup-restore.md)**.

---

## 📚 Documentation

| Doc | What's in it |
|-----|--------------|
| [docs/setup.md](docs/setup.md) | Prerequisites, install, certificates, day-to-day, Pi-hole DNS |
| [docs/security.md](docs/security.md) | Threat model, hardening, where secrets live, rotating passwords |
| [docs/backup-restore.md](docs/backup-restore.md) | Backups, the verify drill, off-site replica, disaster recovery |
| [docs/configuration.md](docs/configuration.md) | Every configurable value, in one place |
| [docs/remote-access.md](docs/remote-access.md) | Reaching the apps from anywhere over NetBird (opt-in) |
| [infra/providers/README.md](infra/providers/README.md) | Adding a VPS provider of your own for remote access |
| [docs/adding-an-app.md](docs/adding-an-app.md) | Add your own service to the stack and dashboard |
| [ONBOARDING.md](ONBOARDING.md) | The page you hand to a new person or device |
| [hsctl/README.md](hsctl/README.md) | `hsctl` command reference and the web admin pages |
| [sandbox/README.md](sandbox/README.md) | The throwaway test sandbox (try updates and restores safely) |

---

## 🤝 Contributing

Contributions are welcome. The short version:

```bash
make -C hsctl build     # build
make -C hsctl vet       # go vet, the integration tests included
make -C hsctl test      # integration tests, in a throwaway Docker-in-Docker container
make sandbox            # try changes in an isolated copy of the whole stack
```

See **[CONTRIBUTING.md](CONTRIBUTING.md)** for the details, and
[docs/adding-an-app.md](docs/adding-an-app.md) if you're adding a service.

## 🔒 Security

> [!WARNING]
> This is designed for a **LAN only** — don't port-forward it. The threat model and
> hardening checklist are in **[docs/security.md](docs/security.md)**. To reach the apps from
> outside, use the built-in VPN setup instead: **[docs/remote-access.md](docs/remote-access.md)**.

---

<div align="center">

[MIT](LICENSE) © Rishikesh

The applications this stack runs (Vaultwarden, Nextcloud, Pi-hole, Stirling-PDF, IT-Tools,
Caddy, NetBird) are separate projects under their own licenses.

</div>
