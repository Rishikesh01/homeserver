# Setup

Getting from a bare Linux machine to a running homeserver, and the day-to-day commands
afterwards. `HOST` below = your server's LAN IP.

- [Prerequisites](#prerequisites)
- [Install](#install)
- [Install the certificate (once per device)](#install-the-certificate-once-per-device)
- [Switching apps on and off](#switching-apps-on-and-off)
- [Day-to-day](#day-to-day)
- [Keeping it updated](#keeping-it-updated)
- [Pi-hole / network-wide ad-blocking](#pi-hole--network-wide-ad-blocking)
- [Reaching the apps away from home](#reaching-the-apps-away-from-home)

---

## Prerequisites

You need, on the machine that will be the server:

1. **A 64-bit Linux machine that stays on** (a spare PC, mini-PC, NUC, or a Raspberry Pi
   4/5). Both **x86-64 and arm64** are supported — every image in the stack is published
   for both, though arm64 hasn't been tested on real hardware yet (reports welcome).
   32-bit ARM is not supported: IT-Tools and Stirling-PDF are arm64-only, so on a Pi use
   the **64-bit** Raspberry Pi OS. These steps assume Ubuntu/Debian; adjust package
   commands for other distros.
2. **A user account with `sudo`.**
3. **Docker Engine + Docker Compose v2:**
   ```bash
   curl -fsSL https://get.docker.com | sh
   docker --version && docker compose version    # both should print a version
   ```
4. **A fixed LAN IP for the server.** In your router, give the server a **DHCP reservation**
   (a.k.a. static lease) so its IP never changes. Note that IP — it's `HOST` everywhere below.

Optional, but recommended:

- **`restic`** — required for backups (`sudo apt install -y restic`). See
  [Backup & restore](backup-restore.md).
- **`docker-buildx-plugin`** — required by `hsctl updates`
  (`sudo apt-get install -y docker-buildx-plugin`).
- **`smartmontools`** — lets the admin dashboard report SMART disk health.

---

## Install

```bash
# 1. Install hsctl and the stack it manages
curl -fsSL https://raw.githubusercontent.com/Rishikesh01/homeserver/main/install.sh | sh

# 2. Start the dashboard as a service (auto-starts on every boot)
cd /opt/homeserver && sudo hsctl install
```

Step 1 downloads the `hsctl` binary built for your architecture, verifies it against the
release's `checksums.txt`, installs it to `/usr/local/bin/hsctl`, and clones this repo at
the matching tag into `/opt/homeserver`, owned by your user — `hsctl` reads the compose
files, Caddy config and dashboard assets from that checkout at runtime, and the everyday
commands write there without sudo. It starts nothing and writes no config, and it is
**one-time**: on a machine that already has `/opt/homeserver` it refuses rather than
touching an existing install. From then on, updates come from inside the stack —
`hsctl updates --apply` (or the dashboard) records new image pins in each app's
gitignored `.env`, never in the tracked compose files. Override with
`VERSION=v1.8.0`, `HOMESERVER_DIR=/srv/homeserver` or `PREFIX=/usr`, placed **before `sh`**:

```bash
curl -fsSL https://raw.githubusercontent.com/Rishikesh01/homeserver/main/install.sh | VERSION=v1.8.0 sh
```

(`VERSION=… curl … | sh` would set the variable for curl, not for the script.)

Already running homeserver from a source build (the `git clone` + `make -C hsctl
install` flow)? Keep it — the installer is for fresh machines only and refuses to touch
an existing install; building a newer hsctl stays `make -C hsctl install` from your
checkout.

Prefer to build it yourself? You'll need Go (version in [`hsctl/go.mod`](../hsctl/go.mod)):

```bash
git clone https://github.com/Rishikesh01/homeserver.git && cd homeserver
make -C hsctl install
```

`hsctl install` is the last thing you type. It:

- saves `setup.conf` with autodetected values (LAN IP, timezone, a free dashboard port),
- creates the dashboard admin password (`.ui-password`, owned by you even though the
  command runs under sudo — so you can read it later without root),
- starts **Caddy** on its own, so `https://HOST/` already answers,
- installs and starts the `hsctl-ui` systemd service, and installs the nightly backup timer
  (switched on once you set up backups).

Run it with the system-wide binary (`/usr/local/bin/hsctl`, which the installer and
`make -C hsctl install` put there): it refuses a binary your user could overwrite, since the
dashboard runs it as root.

Then open **`https://HOST/`** from any phone or laptop on the network. Your browser warns
about the certificate the first time (the server made its own CA) — click through once.
Log in as `admin` with the printed password and the dashboard opens the **setup wizard**:

1. **Settings** — the LAN IP, timezone, Pi-hole DNS bind, which apps to run
   (untick any you don't want) and whether Vaultwarden allows open signups, all pre-filled.
   Usually just press *Continue*.
2. **Your logins** — it writes `setup.conf` and every service's `.env` and shows the
   generated admin logins **once**. Save them (the Vaultwarden admin token is stored
   hashed and can't be shown again; the rest are in *Command Center → Show logins*).
3. **Start** — one button runs `hsctl up` and streams the progress live. The first start
   downloads the app images, so give it a few minutes.
4. **Certificate** — download `homeserver-ca.crt` and follow the per-device guide.

The wizard only appears while the apps are unconfigured; afterwards `https://HOST/` is the
normal dashboard. (If you'd rather not use a browser, the equivalent is `hsctl setup` then
`hsctl up` — see below.)

### The terminal route

```bash
sudo usermod -aG docker $USER   # run Docker without sudo (log out + back in afterwards)
hsctl setup                     # configure (press Enter to accept each suggested default)
hsctl up                        # start everything
```

**What `hsctl setup` asks:** your server's LAN IP, timezone, the dashboard
port, the Pi-hole DNS bind address, whether Vaultwarden allows open signups, and which apps
to switch off (none by default) — all
pre-filled with sensible autodetected values, so you can usually just press Enter through it.
(The apps themselves aren't published on the LAN — Caddy reaches them over an internal
network — so there are no per-app ports to set.) It writes the configuration to `setup.conf`
and generates each service's secrets. Run it non-interactively with `--yes` plus flags like
`--server-ip` / `--tz` (`--vw-signups=false` — true/false flags take their value after `=`).
Run it again any time to change a setting: it applies the change to the existing `.env` files
and lists what it changed (secrets are never touched) — then `hsctl up`.

**Your generated logins** are printed once at the end of `setup` — save them then.
(`WELCOME.txt` is a handout of the addresses only, no passwords.) You can see them again
anytime — `hsctl secrets show` reads them straight from the `.env` files:

```bash
hsctl secrets show     # Nextcloud / Pi-hole / dashboard passwords
# ... save those into Vaultwarden ...
# (The Vaultwarden /admin token is stored Argon2-hashed, so it can't be shown here —
#  rotate it with `hsctl secrets rotate-vw-admin` if you forget it.)
```

> **These secrets are plaintext on disk** (in each service's `.env` — the stack needs them
> there). **Full-disk encryption is what protects them at rest** — see
> [Security](security.md).

After `hsctl up`, check everything is running with `hsctl status`.

Every value written by setup is documented in the
[configuration reference](configuration.md).

---

## Install the certificate (once per device)

The server makes its own HTTPS certificate (there's no public domain). Each phone/laptop
must **trust that certificate once**, or browsers show a warning and the Bitwarden/Nextcloud
apps refuse to connect.

1. On the device, open **http://HOST/** in a browser and download **`homeserver-ca.crt`**.
2. Install it as a *trusted certificate authority*. Step-by-step per OS (Android, iPhone,
   Windows, macOS, Linux), plus the whole "add a family member" flow, is in
   **[ONBOARDING.md](../ONBOARDING.md)** — which the dashboard also serves as a rendered page
   at **https://HOST/help**, so you can just send someone that link.

Then open **https://HOST** — that's your dashboard, linking to every app.

On the server itself, `hsctl get-ca` writes `caddy-root-ca.crt` for you to copy around.

---

## Switching apps on and off

Don't need the PDF tools, or want to pause Nextcloud? **Admin → Apps** has a switch per app;
the same from a shell is `hsctl apps disable stirling` / `hsctl apps enable stirling`. Off
means the app's containers are stopped, `hsctl up` skips it and its tile leaves the home page
— its data volumes and `.env` are kept, so switching it back on is lossless. Anyone opening
the app's address meanwhile gets a "this app isn't running" page linking back to the
dashboard (served by Caddy, which — like the dashboard — can't be switched off). The choice
is saved as
`DISABLED_APPS` in `setup.conf`, and you can make it at first setup too (wizard checkboxes,
or `hsctl setup --disable-apps stirling,it-tools`).

## Day-to-day

```bash
hsctl up | down | status        # start / stop / show the stack (status includes stopped containers)
hsctl restart                   # stop the apps and start everything again (Caddy keeps running)
hsctl down --keep-proxy         # stop the apps but keep Caddy (and so the dashboard) up
hsctl updates                   # check whether newer app images are available (read-only)
hsctl updates --apply all       # apply the routine (non-major) updates; see "Keeping it updated"
hsctl ui                        # run the dashboard in the foreground (hsctl install runs it as a service)
hsctl get-ca                    # save caddy-root-ca.crt to hand to a new device
hsctl secrets show              # print the generated logins
hsctl apps                      # list apps; hsctl apps disable stirling switches one off (data kept)
hsctl backup run | list         # see docs/backup-restore.md
```

Almost all of this is also available without a terminal, from the dashboard's admin area
(sign in at `https://HOST/admin`): the **Overview** page has *Start all*, *Restart apps* and
*Stop apps*, and the **Command Center** at `/admin/commands` has a card per command. The
buttons run each command as a background job on
the server: the output appears in a panel at the bottom of the page, and the command runs to the
end even if you close the page or your phone sleeps (reopen the page to see where it got to). One state-changing
operation runs at a time — from the dashboard, a terminal or the nightly backup — and the
others say what's running instead of colliding with it. *Stop apps* and *Restart apps* never
stop Caddy, so the dashboard stays reachable to start them again.

`up` keeps going past an app that fails to start — Pi-hole unable to get port 53, say — so
the rest of the stack, and Caddy, still come up; it lists what didn't start at the end. Pi-hole
is optional: nothing on your network uses it until you point a device's DNS at it, and
`hsctl apps disable pihole` switches it off entirely.

The app containers restart automatically on reboot (`restart: unless-stopped`); `hsctl
install` does the same for the dashboard.

`hsctl` uses Cobra, so tab-completion works:

```bash
source <(hsctl completion bash)        # this session (or zsh / fish)
hsctl completion bash | sudo tee /etc/bash_completion.d/hsctl >/dev/null   # persistent
```

---

## Keeping it updated

```bash
hsctl updates          # read-only: compares each installed image against its registry
```

This needs `docker buildx` (`sudo apt-get install -y docker-buildx-plugin`). It downloads
nothing and restarts nothing — it just reports which services have a newer image available.

To take the updates:

```bash
hsctl updates --apply all           # every routine update (new patch or minor versions)
hsctl updates --apply nextcloud-app # one app, by container name — also for a major upgrade
```

Both ask before they change anything (`--yes` skips the question), download the new image and
restart that app. The new version is recorded in the app's gitignored `.env`; the tracked
`docker-compose.yml` files are never edited. `--apply all` skips major upgrades (a new
Nextcloud or Postgres generation) and lists them, so those are applied one at a time.

The dashboard's **Updates** page does the same: *Check for updates*, then *Update* next to an
app, or *Apply all routine updates*.

Try a major version in the [sandbox](../sandbox/README.md) first — `make sandbox`
runs a complete copy of the stack inside its own nested Docker daemon, so nothing it does can
reach your live containers or volumes.

Keep the OS patched too (`sudo apt update && sudo apt upgrade`). Note that `restic` is
deliberately pinned — see [Backup & restore](backup-restore.md#pin-restic).

---

## Pi-hole / network-wide ad-blocking

Pi-hole is a network-wide ad-blocker. To ad-block **every** device automatically, point your
router's DHCP **Primary DNS** at the server's IP (leave Secondary blank) and keep the server's
DHCP reservation.

> **Tradeoff:** Pi-hole then becomes the only DNS on the LAN — if the server is down, the LAN
> loses DNS until you clear that field (~30-second revert). Don't add a public "secondary"
> (devices query both at random, so blocking leaks). Or set it per device, or skip it.

**Port 53:** if another resolver already holds it (`systemd-resolved`'s loopback stub, or
libvirt/LXC dnsmasq), `hsctl setup` binds Pi-hole to the LAN IP so they don't clash. Check
with `sudo ss -tulpn | grep ':53 '`. If the server is on **WiFi**, disable "client/AP
isolation" on the router or other devices can't reach it.

---

## Reaching the apps away from home

Everything above works on the home network only, and nothing is opened to the internet. To use
the apps from anywhere, set up **remote access**: a VPN (NetBird) that gives every app its own
name with a publicly trusted certificate, while the home network keeps working as it is. It is
opt-in and needs a domain whose DNS is at Cloudflare. Start on the dashboard's **Remote access**
page, or read [Remote access](remote-access.md).
