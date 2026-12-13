# Configuration reference

Every setting hsctl reads: which file it lives in, what it means, and what writes it. A
lookup page for whoever runs the server. You rarely edit these files by hand; each section
names the command or dashboard page that does it.

## Files

All are in the repo checkout. Except for `services.json`, they are ignored by git: only the
`*.example` templates are tracked.

| File | Mode | Holds | Written by | In backups |
|---|---|---|---|---|
| `setup.conf` | `0600` | The main settings (IP, timezone, apps, remote access choices). Not secrets | `hsctl setup`, the setup wizard | Yes |
| `<app>/.env` | `0600` | Each app's generated secrets, and applied image updates | `hsctl setup` | Yes |
| `caddy/.env` | `0600` | Caddy's settings: server IP, HTTPS ports; in VPN mode also the Cloudflare token | `hsctl setup`, `hsctl vpn enable` | Yes |
| `services.json` | | The dashboard's tiles | by hand | Yes |
| `pihole/custom.list` | | Pi-hole's local DNS records. Empty unless you add some | `hsctl setup` creates it; edit by hand | Yes |
| `backup.conf` | `0600` | Backup destination, retention, replica, guards | `hsctl backup config`, the Backups page | Yes |
| `.restic-password` | `0600` | **The backup encryption password** | `hsctl backup init`, `hsctl backup config --password` | **No**: keep a copy elsewhere |
| `.backup-env` | `0600` | Cloud credentials for an `s3:` repository or replica | by hand | Yes |
| `.ui-password` | `0600` | The dashboard's admin password | `sudo hsctl install`, `hsctl secrets set-ui-password` | Yes |
| `WELCOME.txt` | `0644` | A handout of the addresses. No secrets | `hsctl setup` | No |
| `caddy-root-ca.crt` | | The CA certificate, for installing on devices | `hsctl get-ca` | No (the CA itself is in Caddy's volume, which is) |

Files hsctl writes stay **owned by the repo's owner**, even when root writes them (`sudo
hsctl …`, the dashboard, the nightly backup). So you can always read and edit your own
configuration, and `docker compose` keeps working as you. If an older hsctl left some of
them root-owned, any `sudo hsctl …` command gives them back.

### Remote access files

These exist only once [remote access](remote-access.md) is set up.

| What | Where | In backups |
|---|---|---|
| The choices (where, names, region) | `setup.conf` | Yes |
| Tokens (Cloudflare, NetBird) | `infra/.env`, mode `0600` | **No**: enter them again after a restore |
| The Cloudflare token, second copy | `caddy/.env` (Caddy proves the certificates with it) | Yes. hsctl copies it back into `infra/.env` when it needs it |
| A VPS provider's keys | `infra/state/<provider>/keys.env` | **No**: enter them again after a restore |
| The owner login of a control plane hsctl set up (`hsctl secrets show` prints it) | `infra/state/netbird-owner.env`, mode `0600` | **No**: note it down somewhere safe |
| VPS providers you added | `infra/providers/<name>/` (not in git) | **No**: add them again after a restore |
| Terraform's record of the VPS, the DNS record and NetBird's configuration; where the VPS is and where the control plane was before a move (`access.json`) | `infra/state/`, mode `0700` | **No** |
| hsctl's SSH key for the VPS and the servers apps move to | `infra/state/ssh/` | **No**: save a copy (`hsctl secrets show --ssh-key`, in a terminal; the dashboard shows only its fingerprint) and put it back with `hsctl infra ssh-key`. Without one, use the provider's browser console |
| The setup key this server joined the VPN with (used once) | `netbird-client/.env`, mode `0600` | Yes |
| This server's identity on the VPN | A Docker volume | Yes |
| The control plane's secrets, among them its database key | `controlplane/.env`, also when it runs on a VPS. `controlplane/config.yaml` beside it holds settings only | Yes |
| The control plane's database | A Docker volume here, or on the VPS | Only while it runs on this server |

What to do after a restore:
[Moving the control plane](remote-access-move.md#after-restoring-a-backup).

## Main settings: `setup.conf`

Written by `hsctl setup`, by the setup wizard, or without questions by
`hsctl setup --yes --server-ip … --tz …`, which refuses invalid values. To pre-seed an
unattended setup, copy [`setup.conf.example`](../setup.conf.example) to `setup.conf`. Keep
comments on their own lines.

| Key | Meaning | `hsctl setup` flag |
|---|---|---|
| `SERVER_IP` | The server's LAN IP. Certificates are issued for it | `--server-ip` |
| `TZ_VAL` | Timezone, e.g. `Asia/Kolkata` | `--tz` |
| `UI_PORT` | The dashboard's port on the host. Default: the first free port from `8088`. Asked by interactive `hsctl setup` | none |
| `PIHOLE_DNS_BIND` | The address Pi-hole's port 53 binds to: `0.0.0.0`, or the LAN IP | `--pihole-dns-bind` |
| `VW_SIGNUPS_ALLOWED` | Open Vaultwarden signups (`true` or `false`) | `--vw-signups` |
| `DISABLED_APPS` | Apps switched off, comma-separated folder names, e.g. `stirling,it-tools` | `--disable-apps` |
| `ACME_EMAIL` | Contact email for Let's Encrypt's expiry notices, and the owner login of a control plane of your own. Unused without remote access | none: `hsctl controlplane setup --email` |

The remaining keys belong to remote access. They have no `hsctl setup` flag: the Remote
access page and these commands write them. They are only checked once they are in use.

| Key | Meaning | Written by |
|---|---|---|
| `VPN` | VPN mode (`true` or `false`): every app also gets a name under `APP_DOMAIN` | `hsctl vpn enable`, `hsctl vpn disable`, `hsctl controlplane setup` |
| `APP_DOMAIN` | The base the app names live under, e.g. `home.example.com`. Never in public DNS | `--app-domain` on `vpn enable` and `controlplane setup` |
| `DNS_PROVIDER` | Where `APP_DOMAIN`'s zone is hosted. `cloudflare` is the only one so far | |
| `VPN_RANGE` | Where NetBird gives devices their addresses (default `100.64.0.0/10`). The app names drop anything else | `hsctl vpn enable --vpn-range` |
| `CONTROL_PLANE` | Where the control plane runs: `homeserver`, `vps` or `cloud`. Empty while remote access isn't set up | `controlplane setup --on`, `controlplane move --to` |
| `NETBIRD_DOMAIN` | A control plane of your own: its public name. It must be outside `APP_DOMAIN` | `controlplane setup --domain` |
| `DNS_ZONE` | The zone that holds that name (default: the name without its first part) | `controlplane setup --zone` |
| `VPS_PROVIDER` | The provider the VPS is made at: a folder under `infra/providers/` (default `aws`) | `--provider` on `controlplane setup` and `move` |
| `VPS_REGION`, `VPS_PLAN` | One of the provider's regions, and the server's size (empty: the provider's default) | `--region`, `--plan` |
| `NETBIRD_URL` | The management address of a control plane you don't run (default NetBird Cloud's `https://api.netbird.io`) | `controlplane setup --url` |

### Changing a setting

1. Run `hsctl setup` again, or edit `setup.conf` and run `hsctl setup --yes`. On the
   dashboard: *Command Center → Apply settings / generate missing configs*.
2. Run `hsctl up` (*Start all services*).

Setup writes the changed settings into the existing `.env` files and lists each change.
Secrets are never touched.

### Moving to a new IP address

`hsctl setup --server-ip <new IP>`, then `hsctl up`. This updates Caddy's certificate
address, Vaultwarden's `VW_DOMAIN` and Nextcloud's trusted domains, and re-derives a Pi-hole
DNS address that followed the old IP. Install the certificate again on each device if Caddy
issued a new one.

### Regenerating secrets

`hsctl setup --force` generates a new Vaultwarden admin token and new Pi-hole and Redis
passwords, in place, and prints them. It asks you to type `REGENERATE` (`--yes` skips
that). Nextcloud's database and admin passwords are **kept** while Nextcloud has data:
Postgres and Nextcloud only read them when they first initialise, so new ones would lock
Nextcloud out of its own database.

## Ports: `caddy/.env`

| Key | Default | What |
|---|---|---|
| `HOME_HTTPS` | `443` | The dashboard |
| `VAULT_HTTPS` | `8443` | Vaultwarden |
| `CLOUD_HTTPS` | `8444` | Nextcloud |
| `PIHOLE_HTTPS` | `8445` | Pi-hole's admin page |
| `STIRLING_HTTPS` | `8446` | Stirling-PDF |
| `ITTOOLS_HTTPS` | `8447` | IT-Tools |
| `IMAGETOOLS_HTTPS` | `8448` | Image tool |
| `HOME_UPSTREAM` | `host.docker.internal:<UI_PORT>` | Where Caddy reaches the dashboard |

Ports `8449` and `8450` are taken by NetBird's control plane when it runs on this server.

**To change an app's HTTPS port**, edit it in two places so they agree: `caddy/.env` and the
app's tile in `services.json`. Then `cd caddy && docker compose up -d --force-recreate`.
After changing Vaultwarden's port, also run `hsctl setup --yes` and `hsctl up` so its
`VW_DOMAIN` follows.

**To change the dashboard's own port**, change `UI_PORT` with `hsctl setup`, then
`hsctl up` and `sudo systemctl restart hsctl-ui`.

**Upstreams** (`VAULT_UPSTREAM=vaultwarden:80`, `CLOUD_UPSTREAM=nextcloud-app:80`, …) are
container names, set as defaults in `caddy/docker-compose.yml`. Override one in `caddy/.env`
only if you rename a service. Why the apps have no host ports:
[How it works](how-it-works.md#on-the-home-network).

## VPN mode: `caddy/.env`

VPN mode is the part of [remote access](remote-access.md) that serves the app names from
Caddy. `hsctl controlplane setup` switches it on for you. It runs
`ghcr.io/caddybuilds/caddy-cloudflare`, the same Caddy release with the Cloudflare DNS
module compiled in, because stock Caddy can't do the DNS-01 challenge at Cloudflare.

| Key in `caddy/.env` | Meaning |
|---|---|
| `COMPOSE_FILE` | `docker-compose.yml:docker-compose.vpn.yml`. This one line switches VPN mode on, by layering the VPN overlay on Caddy. Absent in LAN mode |
| `APP_DOMAIN`, `VPN_RANGE` | Copied from `setup.conf` |
| `CF_API_TOKEN` | A Cloudflare API token with *Zone → Zone → Read* and *Zone → DNS → Edit* on `APP_DOMAIN`'s zone. Caddy reads the zone to find its ID, then writes only the temporary `_acme-challenge` TXT record |
| `CADDY_DNS_IMAGE` | Only after `hsctl updates --apply caddy`: the newer pin of the VPN image |
| `NETBIRD_ADMIN_UPSTREAM` | Only with a control plane of your own: where its admin listener answers, for `netbird-admin.<APP_DOMAIN>`. `host.docker.internal:8450` on this server, or the VPS's VPN address and port `8450` |

- **Have a `caddy/docker-compose.override.yml`?** Compose only merges it by itself while
  `COMPOSE_FILE` is unset, so VPN mode lists it there too. If you add one later, run
  `hsctl vpn enable` again.
- **Switching VPN mode off** removes `COMPOSE_FILE` and moves Vaultwarden's `VW_DOMAIN` back
  to its LAN address. The domain, range and token stay.
- **In VPN mode** `VW_DOMAIN` is `https://vault.<APP_DOMAIN>`, the origin Vaultwarden's
  passkeys are bound to, and Nextcloud also trusts `cloud.<APP_DOMAIN>`.

How `vpn enable` protects the LAN sites while it switches:
[Troubleshooting](troubleshooting.md#vpn-enable-failed).

## Dashboard tiles: `services.json`

A JSON array. Each entry is a tile on the home page.

```json
{ "key": "vault", "name": "Passwords", "icon": "🔑", "desc": "Vaultwarden", "https_port": 8443, "dir": "vaultwarden" }
```

| Field | Meaning |
|---|---|
| `key`, `name`, `icon`, `desc` | The tile's identifier and what it shows |
| `https_port` | The app's HTTPS port. Must match `caddy/.env` |
| `dir` | The app's folder. The tile is hidden while that app is switched off |
| `path` | Optional path to open, e.g. `"/admin"` for Pi-hole |

Adding a tile for a new app: [Adding an app](adding-an-app.md).

## App secrets: `<app>/.env`

Generated by `hsctl setup`: database and Redis passwords, admin passwords, the hash of the
Vaultwarden admin token. `hsctl secrets show` prints the logins. Changing them afterwards:
[Security](security.md#changing-passwords).

## Dashboard password: `.ui-password`

Generated by `sudo hsctl install`, which prints it. `hsctl secrets show` prints it again.

```bash
hsctl secrets set-ui-password 'your-new-password'   # or no argument for a random one
```

That writes the file and restarts the dashboard, which reads it only at startup.
`HSCTL_UI_PASSWORD` overrides the file for a dashboard you run by hand with `hsctl ui`; the
systemd service doesn't see your shell's environment.

## Backups: `backup.conf`

Written by `hsctl backup config` and the Backups page. Only `RESTIC_REPO` is required. See
[`backup.conf.example`](../backup.conf.example).

| Key | Meaning | `hsctl backup config` flag |
|---|---|---|
| `RESTIC_REPO` | Where backups go: a local path, `sftp:user@host:/path`, or `s3:…` | `--repo` |
| `RETENTION` | restic `--keep-*` options (and `--group-by`), applied by `backup run` and `backup forget`. Default `--keep-daily 7 --keep-weekly 4 --keep-monthly 6`. Snapshots are grouped by tag unless you add `--group-by` | `--retention` |
| `REQUIRE_MOUNT` | The disk guard: a path that must be on a mounted backup disk before any backup or restore runs. Set by itself for a repository under `/mnt/…` or `/media/…` | `--require-mount` |
| `RESTIC_VERSION` | The restic version to expect. `backup verify` fails if the installed one differs | `--pin-restic` |
| `REPLICA_REPO` | A second repository every backup copies itself to | `--replica` |
| `NOTIFY_URL` | A URL that gets a plain-text POST when a backup run fails | `--notify-url` |

Two more files sit beside it: `.restic-password` (the repository's password) and
`.backup-env` (S3 keys, one `KEY=VALUE` per line). What each setting does in practice:
[Backups](backups.md).

---

See also: [Command reference](commands.md) · [Security](security.md) ·
[How it works](how-it-works.md) · [Docs index](README.md)
