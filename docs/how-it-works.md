# How it works

The parts of the stack and how a request reaches an app, at home and over the VPN. Read this
if you want to know what runs on the server before you change or debug it.

## What runs

| Part | Image (pinned in the compose file) | Folder |
|---|---|---|
| Caddy, the HTTPS front door | `caddy:2.11.9-alpine` | `caddy/` |
| Vaultwarden | `vaultwarden/server:1.37.5` | `vaultwarden/` |
| Nextcloud, with Postgres and Redis | `nextcloud:35.0.3-apache`, `postgres:18.7-alpine`, `redis:8.10.4-alpine` | `nextcloud/` |
| Pi-hole | `pihole/pihole:2026.11.0` | `pihole/` |
| Stirling-PDF | `ghcr.io/stirling-tools/stirling-pdf:3.2.2` | `stirling/` |
| IT-Tools | `ghcr.io/corentinth/it-tools:2024.10.22-7ca5933` | `it-tools/` |
| Image tool (static pages on nginx) | `nginx:1.31.10-alpine` | `imagetools/` |
| The dashboard, `hsctl ui` | none: a process on the host | `hsctl/` |

Only with [remote access](remote-access.md) set up:

| Part | Image | Folder |
|---|---|---|
| This server's VPN client | `netbirdio/netbird:0.84.1` | `netbird-client/` |
| Caddy with the Cloudflare DNS module (replaces stock Caddy in VPN mode) | `ghcr.io/caddybuilds/caddy-cloudflare:2.11.9-alpine` | `caddy/` |
| NetBird's control plane, when you run it yourself | `netbirdio/netbird-server:0.84.1`, `netbirdio/dashboard:v2.100.0`, `caddy:2.11.9-alpine` | `controlplane/` |
| Terraform, run only while hsctl changes something outside this server | `hashicorp/terraform:1.17.3` | `infra/` |

Every image is pinned to an exact release, so an install, or a rebuild from a backup, runs
what was tested. Moving to a newer release is described in
[Everyday use](everyday-use.md#update-the-apps).

## On the home network

```mermaid
flowchart LR
    dev["Phone or laptop<br>trusts the server's CA"]
    subgraph server["Home server"]
        caddy["Caddy<br>443 and 8443 to 8448"]
        ui["hsctl ui<br>host process, root"]
        subgraph edge["homeserver-edge, an internal Docker network"]
            vw["vaultwarden"]
            nc["nextcloud-app"]
            ph["pihole"]
            tools["stirling-pdf, it-tools, imagetools"]
        end
    end
    dev -- "HTTPS" --> caddy
    caddy --> vw
    caddy --> nc
    caddy --> ph
    caddy --> tools
    caddy -- "host.docker.internal" --> ui
```

- **No app is published on the LAN.** Every app joins the Docker network `homeserver-edge`
  and Caddy reaches it by container name. Caddy's HTTPS is the only way in, and nothing
  serves plain HTTP. Two exceptions are deliberate: Pi-hole's DNS port `53`, and port `80`,
  which serves the CA certificate download and nothing else.
- **One HTTPS port per app**: the dashboard on `443`, the apps on `8443` to `8448`. There is
  no public domain, so Caddy runs a private certificate authority (CA) and issues each site a
  certificate for the server's IP address. A device trusts that CA once
  ([the per-device steps](../ONBOARDING.md)) and every padlock is genuine.
- **The dashboard runs on the host, not in a container.** It manages Docker and offers a root
  shell, so `hsctl ui` listens only on loopback and the Docker bridge gateway, never on the
  LAN. Caddy reaches it through `host.docker.internal`. If the bridge can't be detected it
  warns and falls back to all interfaces.
- **Start order is fixed**: apps first, Caddy last. `hsctl down` reverses it. The order is in
  [`hsctl/internal/layout/layout.go`](../hsctl/internal/layout/layout.go).
- **Everything comes back after a reboot.** The containers have `restart: unless-stopped`,
  and `sudo hsctl install` makes the dashboard a systemd service (`hsctl-ui`).

## Over the VPN

Remote access adds a second way in beside the first. Nothing above changes.

```mermaid
flowchart LR
    dev["Phone or laptop<br>NetBird app"]
    cp["NetBird control plane<br>this server, a VPS, or NetBird Cloud"]
    subgraph server["Home server"]
        nb["netbird-client<br>VPN address 100.x.y.z"]
        caddy["Caddy<br>*.home.example.com on 443<br>public certificate"]
        apps["apps and dashboard"]
    end
    dev -. "sign-in, keys, DNS" .-> cp
    nb -. "sign-in, keys" .-> cp
    dev == "WireGuard tunnel" ==> nb
    nb --> caddy
    caddy --> apps
```

- **The control plane** is the part of NetBird that devices sign in to. It tells them about
  each other and hands out the app names. App traffic never passes through it: that goes
  device to server, encrypted end to end.
- **Each app gets a name** under a domain you own: `dash.`, `vault.`, `cloud.`, `pihole.`,
  `pdf.`, `tools.` and `image.`, plus `netbird-admin.` when you run the control plane
  yourself. The names exist only in NetBird's DNS, never in public DNS.
- **Caddy drops anything that doesn't arrive from a NetBird address** (`VPN_RANGE`), so
  pointing one of the names at the server's LAN address gets nobody in.
- **The certificate is a public one.** Caddy gets one Let's Encrypt wildcard certificate for
  `*.<app domain>` through the DNS-01 challenge: it proves ownership by writing a temporary
  TXT record through your DNS provider's API, because the names can't be reached from the
  internet. Devices install nothing but the NetBird app, and the public certificate logs
  show the wildcard, never which apps you run.
- **This server's own DNS stays its own.** Its NetBird client runs with DNS switched off, so
  nothing on the server or the LAN depends on the VPN. A side effect: the app names don't
  resolve on the server itself. See
  [Troubleshooting](troubleshooting.md#the-app-names-dont-resolve-on-the-server-itself).

- **What lives outside this server is Terraform code** in `infra/`: the control plane's
  public DNS record (`dns`), NetBird's own configuration (`netbird`), and one folder per VPS
  provider under `providers/`. hsctl runs it on the pinned Terraform image, shows every plan
  in plain sentences, and never applies one that deletes or replaces something it didn't
  ask for without the name being typed.

Where the control plane can run, and what each choice needs: [Remote access](remote-access.md).

## One operation at a time

Commands that change things take a shared lock (`.hsctl.lock` in the repo, an `flock`). A
backup, a restore, a dashboard job and a terminal command never overlap: the second one says
what is running and stops. The nightly backup is the exception: it waits up to 30 minutes for
the lock.

The dashboard runs each command as a background job on the server. The job runs to the end
even if you close the page or your phone sleeps; reopen the page to see where it got to.

## Where things are kept

- **App data** is in Docker volumes, named `<folder>_<volume>`.
- **Settings and secrets** are files in the repo checkout, all ignored by git. The full list
  is in [Configuration](configuration.md#files).
- **Applied updates** are recorded in each app's `.env`, not in the tracked compose files,
  which declare `image: ${VAR:-default}`. The checkout stays clean.

---

See also: [Security](security.md) · [Configuration](configuration.md) ·
[Adding an app](adding-an-app.md) · [Docs index](README.md)
