# Set up remote access

Step by step: from a working home server to apps you can open from anywhere. For whoever
runs the server. Decide first where the control plane runs:
[Remote access](remote-access.md#choose-where-the-control-plane-runs).

## Before you start

1. **The home server is set up and running** ([Install and first setup](setup.md)).
2. **A domain whose DNS is at Cloudflare**, and two names under it:

   | Name | Example | Rule |
   |---|---|---|
   | The app base | `home.example.com` | A subdomain used for nothing else. It never goes into public DNS |
   | The control plane's public name (not for NetBird Cloud) | `netbird.example.com` | Outside the app base. It is the only name that goes into public DNS |

3. **A Cloudflare API token** with *Zone → Zone → Read* and *Zone → DNS → Edit* on that
   zone only.
4. **What your choice of control plane needs:**

   | Choice | Have ready |
   |---|---|
   | A VPS at AWS | The access key of an IAM user whose policy allows `lightsail:*` and nothing else |
   | A VPS at DigitalOcean | A personal access token with a custom scope: `droplet`, `reserved_ip`, `firewall`, `ssh_key` and `tag` |
   | A VPS elsewhere | A provider folder of your own: [VPS providers](../infra/providers/README.md) |
   | This server | On your router, forward TCP 443 to `<server-ip>:8449` and UDP 3478 to `<server-ip>:3478` |
   | NetBird Cloud | An access token from NetBird's dashboard. It starts with `nbp_` |

## In the dashboard

Open **Admin → Remote access**. The **Set it up** panel has three steps:

1. Choose where the control plane runs and, for a VPS, at which provider.
2. Save the tokens and keys.
3. Fill in the names, then press **Set up remote access**.

![The settings panel: where the control plane runs, keys, VPS providers](screenshots/remote-access-settings.png)

Afterwards the same panel is called **Settings and keys**, and its button **Apply
settings**.

## In a terminal

Store the tokens, then run setup. Tokens are read from a file or stdin (`--file -`), never
from the command line.

**A VPS at AWS:**

```sh
hsctl infra token cloudflare --file cf-token.txt
hsctl infra token aws --file aws-key.txt          # the key ID and the secret, on two lines
hsctl controlplane setup --on vps --provider aws --region eu-central-1 \
    --app-domain home.example.com --domain netbird.example.com --email you@example.org
```

**A VPS at DigitalOcean:**

```sh
hsctl infra token cloudflare --file cf-token.txt
hsctl infra token digitalocean --file do-token.txt
hsctl controlplane setup --on vps --provider digitalocean --region fra1 \
    --app-domain home.example.com --domain netbird.example.com --email you@example.org
```

**This server:**

```sh
hsctl infra token cloudflare --file cf-token.txt
hsctl controlplane setup --on homeserver --app-domain home.example.com \
    --domain netbird.example.com --email you@example.org
```

**NetBird Cloud:**

```sh
hsctl infra token cloudflare --file cf-token.txt
hsctl infra token netbird --file netbird-token.txt
hsctl controlplane setup --on cloud --app-domain home.example.com
```

- `hsctl infra providers` lists each provider's regions and plans. Without `--provider`, a
  VPS is made at `aws`. `--plan` picks a size other than the provider's default.
- `--zone` names the Cloudflare zone when it isn't the public name without its first part.
- `hsctl infra plan` previews what would be created outside this server, and applies
  nothing.

## What setup does

A first run takes several minutes. Setup creates what is missing and leaves alone what is
already right, so **if it stops half-way, run it again**. That also works days later.

Until a setup has got to the end once, you can also **choose another place** instead: run it
with a different `--on` (or pick another place on the page). A control plane that people
have signed in to is never switched that way; that one is [moved](remote-access-move.md).

- For a VPS, your Cloudflare token and zone are tried **before** the server is made, so a
  wrong token costs nothing.
- If a setup on a VPS fails after the server was made, the error says so. The server costs
  money until you finish the setup or delete it with `hsctl infra destroy <provider>`.
  Switching to another place is refused until it is deleted.
- `hsctl controlplane status` and the Remote access page say when a setup never finished,
  and name any server hsctl made that nothing uses.

> [!NOTE]
> For a control plane of your own, setup prints the owner's login. That login is for
> NetBird's admin dashboard and for signing devices in. `hsctl secrets show` (dashboard:
> **Run a command → Show logins**) prints it again. It is kept in
> `infra/state/netbird-owner.env`, readable by you only and not in backups. If you change
> the password in NetBird's dashboard, hsctl doesn't know the new one.

If a run would delete or replace something it didn't expect to, it stops and says which name
to type. In a terminal it asks for it. On the page, type it under **Rarely needed →
Confirmation name** and run it again; `--confirm <name>` does the same.

## Connect each device

On each phone and laptop:

1. Install the NetBird app.
2. Set its server to the address setup printed, such as `https://netbird.example.com`. With
   NetBird Cloud, leave the default.
3. Sign in. There is no certificate to install.
4. Open the apps at their names. In the Bitwarden and Nextcloud apps, use
   `https://vault.<app domain>` and `https://cloud.<app domain>` as the server address.

The Remote access page lists the names and these steps, with the server address to copy.

> [!IMPORTANT]
> With **NetBird Cloud**, also put each person's devices in the group `family` in NetBird's
> dashboard (*Team → Users → auto-assigned groups*). Only that group resolves the app names
> and may reach this server. hsctl leaves the rest of a NetBird Cloud account as it finds
> it, including NetBird's default policy that lets every device reach every other. Remove
> that policy yourself if you want only the access hsctl declares.

## Check that it works

The Remote access page shows the state at the top and rechecks it every 15 seconds while it
is open. "Remote access is on" means all of this is in order:

- a control plane on this server is running, or the VPS has its address;
- **this server's VPN client is connected to the control plane right now**, and how many
  devices have a tunnel up;
- the app names are served.

Otherwise the page says what needs attention. In a terminal:

```sh
hsctl controlplane status   # where it runs, this server's VPN address, its connection right now
hsctl vpn                   # every app name: a public certificate, and not in public DNS
```

The page's **Show details** and **Check the app names and certificates** buttons run these
two. A device with an idle connection isn't counted as having a tunnel up: NetBird opens
tunnels when they are used.

If something is wrong: [Troubleshooting](troubleshooting.md#remote-access).

## Switching it off

| To | Do |
|---|---|
| Stop serving the app names, keep everything else | **Stop serving the app names**, or `hsctl vpn disable`. The domain, token and NetBird setup are kept; `hsctl vpn enable` brings the names back |
| Stop a control plane of your own for a while | `hsctl controlplane down`. Devices keep the tunnels they have, but nothing new can connect until `hsctl controlplane up` |
| Remove what was made outside this server | [Tearing it down](remote-access-move.md#tearing-it-down) |

---

Previous: [Remote access](remote-access.md) · Next:
[Moving the control plane](remote-access-move.md) · [Docs index](README.md)
