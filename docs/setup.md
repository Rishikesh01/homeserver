# Install and first setup

From a bare Linux machine to a running home server, for the person who will run it. It takes
two commands and a few clicks in a browser. `HOST` below is your server's LAN IP address.

## What you need

| | |
|---|---|
| **A 64-bit Linux machine that stays on** | A spare PC, mini-PC, NUC, or a Raspberry Pi 4/5. x86-64 and arm64 are both supported. 32-bit ARM is not (IT-Tools and Stirling-PDF publish arm64 images only), so on a Pi use the 64-bit Raspberry Pi OS. These steps assume Ubuntu or Debian. |
| **A user with `sudo`** | |
| **Docker Engine and Compose v2** | `curl -fsSL https://get.docker.com \| sh`, then check with `docker --version && docker compose version`. |
| **A fixed LAN IP for the server** | Give it a DHCP reservation (a static lease) in your router, so its address never changes. |

Optional:

| Package | Needed for |
|---|---|
| `restic` | [Backups](backups.md) |
| `docker-buildx-plugin` | Checking for app updates (`hsctl updates`) |
| `smartmontools` | Disk health on the dashboard's Overview page |

> [!NOTE]
> arm64 binaries ship with every release and every app image publishes arm64, but the stack
> hasn't been tested on real arm64 hardware yet. If you run it on a Pi, an issue saying how it
> went would be welcome.

## Install

```bash
# 1. Install hsctl and the stack it manages
curl -fsSL https://raw.githubusercontent.com/Rishikesh01/homeserver/main/install.sh | sh

# 2. Start the dashboard as a service (it starts again on every boot)
cd /opt/homeserver && sudo hsctl install
```

**Step 1** downloads the `hsctl` binary for your architecture, checks it against the
release's `checksums.txt`, installs it to `/usr/local/bin/hsctl`, and clones this repo at the
matching tag into `/opt/homeserver`, owned by your user. `hsctl` reads the compose files,
the Caddy configuration and the dashboard's assets from that checkout. The installer starts
nothing and writes no configuration. It runs once: on a machine that already has
`/opt/homeserver` it refuses.

**Step 2** prints the dashboard's address and the admin password. It:

- saves `setup.conf` with detected values (LAN IP, timezone, a free dashboard port);
- creates the dashboard's admin password in `.ui-password`, owned by you;
- starts Caddy alone, so `https://HOST/` already answers;
- installs and starts the `hsctl-ui` systemd service, and installs the nightly backup timer
  (switched on once you set up backups).

Run it with the system-wide binary. It refuses a binary your user could overwrite, because
the dashboard runs that binary as root.

<details>
<summary>Installer options, and building from source</summary>

<br>

`VERSION`, `HOMESERVER_DIR` and `PREFIX` choose the release, the checkout path and the
install prefix. Put them **before `sh`**; before `curl` they would only reach curl:

```bash
curl -fsSL https://raw.githubusercontent.com/Rishikesh01/homeserver/main/install.sh | VERSION=v1.8.0 sh
```

To build it yourself you need Go (the version in [`hsctl/go.mod`](../hsctl/go.mod)):

```bash
git clone https://github.com/Rishikesh01/homeserver.git && cd homeserver
make -C hsctl install
```

Already running from a source build? Keep it. The installer is for fresh machines; a newer
hsctl is `make -C hsctl install` from your checkout.

</details>

## Finish in the browser

Open **`https://HOST/`** from any phone or laptop on the network. The browser warns about
the certificate this first time, because the server made its own certificate authority. Click
through once, and sign in as `admin` with the printed password. The setup wizard opens:

1. **Settings.** The LAN IP, timezone, Pi-hole's DNS address, which apps to run, and whether
   Vaultwarden allows open signups, all pre-filled. Usually you just press *Continue*.

   ![The wizard's settings step](screenshots/setup-settings.png)

2. **Your logins.** The wizard writes `setup.conf` and every app's `.env`, and shows the
   generated admin logins **once**. Save them. The Vaultwarden admin token is stored hashed
   and can't be shown again; the rest are in *Command Center → Show logins*.

   ![The generated logins](screenshots/setup-logins.png)

3. **Start.** One button starts everything and shows the progress. The first start downloads
   the app images, so give it a few minutes. Progress stays available if the browser
   reconnects.
4. **Certificate.** Download `homeserver-ca.crt` and install it on this device (next
   section).

   ![Setup complete, and the certificate step](screenshots/setup-complete.png)

The wizard only appears while the apps are unconfigured. Afterwards `https://HOST/` is the
dashboard.

> [!WARNING]
> The generated secrets are plain text on disk, in each app's `.env`. The stack needs them
> there. Full-disk encryption is what protects them if the machine is stolen: see
> [Security](security.md#hardening-checklist).

## Trust the certificate on each device

Each phone and laptop must trust the server's certificate authority once. Without it,
browsers warn and the Bitwarden and Nextcloud apps refuse to connect.

1. On the device, open **`http://HOST/`** (plain `http`) and download `homeserver-ca.crt`.
2. Install it as a trusted certificate authority. The steps for Android, iPhone, Windows,
   macOS and Linux are in **[ONBOARDING.md](../ONBOARDING.md)**, which the dashboard also
   serves at **`https://HOST/help`**, so you can send someone that link.

On the server itself, `hsctl get-ca` writes the same certificate to `caddy-root-ca.crt`.

## Setting up from a terminal instead

The wizard and these commands do the same thing.

```bash
sudo usermod -aG docker $USER   # use Docker without sudo (log out and back in afterwards)
hsctl setup                     # press Enter to accept each suggested value
hsctl up                        # start everything
hsctl status                    # check it is all running
```

`hsctl setup` asks for the server's LAN IP, the timezone, the dashboard's port, Pi-hole's DNS
address, whether Vaultwarden allows open signups, and which apps to switch off. It writes
`setup.conf`, generates each app's secrets, and prints the logins once at the end.
`hsctl secrets show` prints them again, except the Vaultwarden admin token.

For an unattended run: `hsctl setup --yes`, with `--server-ip`, `--tz`,
`--pihole-dns-bind`, `--vw-signups=false` or `--disable-apps stirling,it-tools` as needed.
Every setting is described in [Configuration](configuration.md#main-settings-setupconf).

## What next

| To | Read |
|---|---|
| Add a family member or another device | [ONBOARDING.md](../ONBOARDING.md) |
| Set up backups (do this before you store anything that matters) | [Backups](backups.md) |
| Harden the server | [Security](security.md) |
| Use the apps away from home | [Remote access](remote-access.md) |
| Start, stop, update | [Everyday use](everyday-use.md) |

---

Next: [Everyday use](everyday-use.md) · [Docs index](README.md)
