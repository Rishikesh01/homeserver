# Remote access

![The Remote access page](screenshots/remote-access.png)

Remote access makes every app reachable from anywhere, over [NetBird](https://netbird.io) (a
WireGuard VPN), at its own name with a publicly trusted certificate:

- `https://vault.home.example.com`, `https://cloud.home.example.com`, … work on any device that has
  NetBird switched on, at home or away. No certificate has to be installed on those devices.
  The names are `dash.` (the dashboard), `vault.`, `cloud.`, `pihole.`, `pdf.`, `tools.` and
  `image.`, plus `netbird-admin.` when you run the control plane yourself.
- The names exist only on the VPN. They are never in public DNS, and Caddy drops anything that
  doesn't arrive from a NetBird address.
- **Access on the home network doesn't change.** `https://<server-ip>` and each app's port keep
  working exactly as before, for devices with or without NetBird.
- The apps and their data always stay on this server. Only NetBird's *control plane* (the part
  that tells devices about each other) can run somewhere else.

It is opt-in, and set up from **Admin → Remote access** in the dashboard or with
`hsctl controlplane setup`.

## Where the control plane runs

You choose this at setup, and can change it later.

| | On a VPS | On this server | NetBird Cloud |
|---|---|---|---|
| What you need | An account at a VPS provider (AWS and DigitalOcean come with hsctl; [add your own](#vps-providers)) | A public IPv4 address of your own (not CGNAT), two forwarded ports, a router that does NAT loopback | A NetBird account |
| Cost | From about $12 a month (a 2 GB server) | Nothing extra | Free plan, with limits on users and machines |
| Opened to the internet at home | Nothing | TCP 443 → `<server-ip>:8449` and UDP 3478 → `<server-ip>:3478` | Nothing |
| Works behind CGNAT | Yes | **No** | Yes |
| NetBird's admin dashboard | VPN-only, at `https://netbird-admin.<app domain>` | VPN-only, same name | NetBird's own, at their address |
| Extra machine to look after | The VPS (it installs its own security updates) | None | None |

With a VPS, hsctl creates the server, its fixed IP address and its firewall at the provider you
choose, and copies the control plane
onto it over SSH. The VPS gets no hsctl, no copy of this repo and no tokens.

## Before you start

1. **The home server itself set up and running** (the setup wizard, or `hsctl setup` and
   `hsctl up`). Remote access is added on top of it.
2. **A domain whose DNS is at Cloudflare**, and two names under it:
   - the app base, a subdomain used for nothing else, e.g. `home.example.com`;
   - for a control plane of your own, its public name, e.g. `netbird.example.com`. It must be
     outside the app base, and it's the only name that goes into public DNS.
3. **A Cloudflare API token** with Zone → Zone → Read and Zone → DNS → Edit on that zone only.
4. **For a VPS:** the provider's keys, allowed as little as possible.
   - AWS: the access key of an IAM user whose policy allows `lightsail:*` and nothing else.
   - DigitalOcean: a personal access token with a custom scope: `droplet`, `reserved_ip`,
     `firewall`, `ssh_key` and `tag`.
5. **For NetBird Cloud:** an access token from NetBird's dashboard (it starts with `nbp_`).
6. **For this server:** on your router, forward TCP 443 to `<server-ip>:8449` and UDP 3478 to
   `<server-ip>:3478`.

## Setting it up

In the dashboard, open **Admin → Remote access**. The **Set it up** panel has three steps:
choose where the control plane runs (and, for a VPS, at which provider), save the keys, fill in
the names, then click **Set up remote access**. Afterwards the same panel is called **Settings
and keys**, and its button **Apply settings**. The same in a terminal:

```sh
hsctl infra token cloudflare --file cf-token.txt
hsctl infra token aws --file aws-key.txt          # the key ID and the secret, on two lines (VPS only)
hsctl controlplane setup --on vps --provider aws --region eu-central-1 \
    --app-domain home.example.com --domain netbird.example.com --email you@example.org
```

At DigitalOcean instead:

```sh
hsctl infra token digitalocean --file do-token.txt
hsctl controlplane setup --on vps --provider digitalocean --region fra1 \
    --app-domain home.example.com --domain netbird.example.com --email you@example.org
```

For the other two choices:

```sh
hsctl controlplane setup --on homeserver --app-domain home.example.com \
    --domain netbird.example.com --email you@example.org

hsctl infra token netbird --file netbird-token.txt
hsctl controlplane setup --on cloud --app-domain home.example.com
```

`--zone` names the Cloudflare zone when it isn't the public name without its first part, and
`--plan` picks a server size other than the provider's default; `hsctl infra providers` lists each
provider's regions and plans. Without `--provider`, a VPS is made at `aws`.

Setup creates what's missing and leaves alone what's already right, so if it stops half-way, run
it again. A first run takes several minutes. For a control plane of your own it prints the owner's
login once: save it. That login is for NetBird's admin dashboard and for signing devices in.

If a run would delete or replace something it didn't expect to, it stops and says which name to
type. In a terminal it asks for it; on the page, type it under **Rarely needed → Confirmation
name** (or pass `--confirm <name>`) and run it again.

Then, on each phone and laptop: install the NetBird app, set the server to the address setup
printed (`https://netbird.example.com`, or leave NetBird Cloud's default) and sign in.

With **NetBird Cloud**, also put each person's devices in the group `family` in NetBird's dashboard
(Team → Users → auto-assigned groups). Only that group resolves the app names and may reach this
server. hsctl leaves the rest of a NetBird Cloud account as it finds it, including NetBird's
default policy that lets every device reach every other; remove that policy yourself if you want
only the access hsctl declares.

## Checking that it works

The Remote access page shows the state at the top and rechecks it every 15 seconds while the page
is open (it says when it last checked): whether a control plane on this server is running, the
VPS's address, whether **this server's VPN client is connected to the control plane right now**
and how many devices have a tunnel up, and whether the app names are served. "Remote access is on"
means all of that is in order; otherwise the page says what needs attention. The Overview page
refreshes its own figures the same way.

In a terminal:

```sh
hsctl controlplane status   # where it runs, this server's VPN address, its connection right now
hsctl vpn                   # every app name: a public certificate, and not in public DNS
```

The page's **Show details** and **Check the app names and certificates** buttons run these two.
A device with an idle connection isn't counted as having a tunnel up: NetBird opens tunnels when
they are used.

`hsctl up` also starts this server's VPN client, and the control plane when it runs here.
`hsctl down` stops them along with everything else, so devices away from home lose access until
`hsctl up`. The dashboard's *Stop apps* and `hsctl down --keep-proxy` leave them running.

## Moving the control plane

From this server to a VPS, from a VPS to this server, or from a VPS at one provider straight to a
VPS at another: on the Remote access page under **Move the control plane** (**Move to a VPS**,
**Move to this server** or **Move to this provider**), or

```sh
sudo hsctl controlplane move --to vps --provider aws --region eu-central-1
sudo hsctl controlplane move --to homeserver
sudo hsctl controlplane move --to vps --provider digitalocean --region fra1   # from the VPS at aws
```

A move takes a backup first and doesn't start if that fails. So backups have to be set up
([Backup & restore](backup-restore.md)), and in a terminal the move needs `sudo`, as
`hsctl backup run` does. `--provider` and `--region` are only needed when a new VPS is made.

The control plane's database, its encryption key and its certificate move with it, and its public
name stays the same. So users, devices, their VPN addresses, policies and the DNS zone all carry
over, and no device has to do anything.

1. A backup is taken.
2. The destination is prepared (a new VPS is created) and the images are downloaded there.
3. The control plane is stopped where it is, its data copied over, and started at the destination.
   hsctl checks that every device is still known.
4. The public DNS record is pointed at the destination, and hsctl waits until the name answers
   there with a public certificate.
5. NetBird's configuration and Caddy's route to the admin dashboard follow.

The control plane is unavailable from step 3 until each device has noticed the new address:
NetBird's app remembers the old one for about five minutes, so allow up to ten. Nobody has to sign
in again, and connections that are already up keep working throughout.

**The old place is kept**, stopped, with its data as it was:

- `hsctl controlplane rollback` (or **Undo the move**) goes back to it. Anything that changed on the
  VPN since the move is lost.
- `hsctl controlplane remove-old` (or **Delete the old control plane**) deletes it for good: the
  VPS and everything made with it at the provider, or the stopped copy on this server. It only
  goes ahead once you type the old place's name. An old VPS keeps costing money until you do this.

Only one old place is kept. While it is there, the control plane can only move back to it (which,
unlike undoing, takes today's data along). To move anywhere else, delete it first: hsctl says so
and starts nothing. In the same way, hsctl refuses to make a server at one provider while a server
it made earlier still stands, unused, at another: `hsctl infra destroy <provider>` removes that one.

A VPS can't be moved to another region or plan of the same provider in one step: move it to another
provider or to this server, delete the old server, and move back.

Moving onto this server needs the same router setup as running it here from the start. On a line
behind CGNAT the move stops with an explanation, and the control plane can be started again where
it was (`hsctl controlplane up`).

**NetBird Cloud ↔ your own control plane is a rebuild, not a move.** NetBird Cloud has no export,
so nothing carries over: every person signs each device in again, and this server gets a new VPN
address. Run setup with the new choice and `--rebuild`.

## Commands

| Command | What it does |
|---|---|
| `hsctl controlplane` (or `controlplane status`) | Where the control plane runs, this server's place on the VPN, and whether its client is connected right now |
| `hsctl controlplane setup` | Set remote access up, or finish or repair a setup |
| `hsctl controlplane move --to homeserver\|vps` | Move the control plane |
| `hsctl controlplane rollback` | Undo the last move |
| `hsctl controlplane remove-old` | Delete the control plane's old place after a move |
| `hsctl controlplane up` / `down` | Start or stop a control plane of your own |
| `hsctl infra token cloudflare\|netbird\|<provider> --file F` | Store a token, or a VPS provider's keys (`--file -` reads stdin) |
| `hsctl infra providers [--refresh]` | The VPS providers, and the keys, regions and plans of each (`--refresh`: ask the providers again now) |
| `hsctl infra provider add <folder>` / `remove <name>` | Add or remove a VPS provider of your own |
| `hsctl infra plan` | Preview what the settings would change outside this server |
| `hsctl infra destroy <provider>\|dns\|netbird` | Tear down everything one part made (asks for its name) |
| `hsctl vpn` | Check every app name: its certificate, and that it stays out of public DNS |
| `hsctl vpn enable` / `disable` | Serve the app names, or stop (NetBird and the home network are untouched) |
| `hsctl vpn join` | Give this server a new place on the VPN |

Every one of these is on the Remote access page or in the Command Center, except `infra destroy`,
which is terminal-only. `hsctl remote` is another name for `hsctl controlplane`.

**Before uninstalling:** `sudo hsctl uninstall` removes nothing outside this machine. Run
`hsctl infra destroy <provider>` and `hsctl infra destroy dns` first, or the VPS keeps costing
money and the DNS record stays.

## What is kept where

| What | Where | In backups |
|---|---|---|
| The choices (where, names, region) | `setup.conf` | Yes |
| Tokens (Cloudflare, NetBird) | `infra/.env`, readable by its owner only | **No**: enter them again after a restore |
| The Cloudflare token, second copy | `caddy/.env` (Caddy proves the certificates with it) | Yes. hsctl copies it back into `infra/.env` when it needs it |
| A VPS provider's keys | `infra/state/<provider>/keys.env`, readable by its owner only | **No**: enter them again after a restore |
| VPS providers you added | `infra/providers/<name>/` (not in git) | **No**: add them again after a restore |
| Terraform's record of the VPS, the DNS record and NetBird's configuration; where the VPS is and where the control plane was before a move (`access.json`) | `infra/state/` | **No** |
| hsctl's SSH key for the VPS | `infra/state/ssh/` | **No**: without it, use the provider's browser console |
| The control plane's secrets (its database key) | `controlplane/.env`, also when it runs on a VPS | Yes |
| The control plane's database | A Docker volume here, or on the VPS | Only while it runs on this server |
| This server's identity on the VPN | A Docker volume | Yes |

After restoring a backup onto a new machine, enter the tokens and keys again. With a control plane
of your own, the NetBird token was one hsctl made for itself: sign in to NetBird's admin dashboard
as the owner, create an access token there, and store it with `hsctl infra token netbird`.

While the control plane runs on a VPS, its database is **not** in this server's backups. Losing
the VPS then means setting remote access up again and every device joining again. It never
affects the apps' data.

The Terraform code is in `infra/` (`dns`, `netbird`, and one folder per VPS provider under
`providers/`). hsctl runs it on the pinned
`hashicorp/terraform` image, shows every plan in plain sentences, and never applies one that
deletes or replaces something it didn't ask for without the name being typed.

## VPS providers

Where the control plane's server is made is a plug-in: a folder under `infra/providers/` holding
the Terraform code that makes the server and a short `provider.json` that names the provider's
keys, regions and plans. hsctl and the dashboard read whatever folders are there; nothing about
any one provider is in hsctl itself. **AWS Lightsail** and **DigitalOcean** come with the repo.

To use another cloud (Hetzner, Google Cloud, Vultr, …), write such a folder —
[`infra/providers/README.md`](../infra/providers/README.md) has the contract, and the two shipped
providers are examples to copy — then add it on the Remote access page under **VPS providers**, or
with `hsctl infra provider add <folder>`. It then appears in the list of providers with its own
key fields, regions and plans, and everything else (setup, moving, undoing, deleting the old
server) works as for the shipped ones.

A provider's code runs on this server, as you, with the keys you give it and nothing else: not the
Cloudflare token, not another provider's keys. Add only code you wrote or have read.

**Regions and plans are the provider's own.** Each shipped provider's description says how to ask
its API what it offers; hsctl does that with the keys you stored — when they're saved, whenever the
last answer is more than twelve hours old and the Remote access page or `hsctl infra providers` is
opened, and before a setup or move that names a region the last answer doesn't have. So a region a
provider opens tomorrow can be chosen tomorrow, with no update to hsctl. Until the keys are stored,
and whenever the provider can't be reached, the list written in its description is shown instead;
the **VPS providers** panel says which of the two you're looking at, and when it was asked.
`hsctl infra providers --refresh` asks again now.

To change provider while a server exists, move the control plane straight there: **Move to this
provider**, or `hsctl controlplane move --to vps --provider <name>`.

## Not built yet

- **A dynamic home address.** With the control plane on this server, the public record is set to
  the line's address at setup. If your provider changes it, run `hsctl controlplane setup` again.
- **Re-importing lost Terraform state.** If `infra/state/` is lost, the VPS and the DNS record keep
  running but hsctl no longer knows them; they have to be removed by hand at the VPS provider and at Cloudflare.
- **Using a server you already have** (one hsctl didn't make) as the control plane's VPS.
- **A break-glass way into the admin dashboard** when the VPN itself is down. Until then, the
  dashboard is reachable from the VPS's console at `http://127.0.0.1:8450`.
