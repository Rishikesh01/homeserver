# Moving the control plane

Changing where NetBird's control plane runs after setup, undoing that, and removing what
remote access made outside this server. For whoever runs the server, once
[remote access is set up](remote-access-setup.md).

## What can move where

| From | To | How |
|---|---|---|
| This server | A VPS | A move |
| A VPS | This server | A move |
| A VPS at one provider | A VPS at another provider | A move |
| A VPS | Another region or plan at the same provider | Not in one step: move to another provider or to this server, [delete the old server](#the-old-place-is-kept), and move back |
| NetBird Cloud | Your own control plane, or the reverse | [A rebuild](#between-netbird-cloud-and-your-own-a-rebuild), not a move |

## Move it

On the Remote access page, under **Move the control plane**: **Move to a VPS**, **Move to
this server** or **Move to this provider**. In a terminal:

```sh
sudo hsctl controlplane move --to vps --provider aws --region eu-central-1
sudo hsctl controlplane move --to homeserver
sudo hsctl controlplane move --to vps --provider digitalocean --region fra1   # from the VPS at aws
```

Before you start:

- **Backups must be set up** ([Backups](backups.md)). A move takes a backup first and
  doesn't start if that fails. That is also why the command needs `sudo`. The backup is of
  **this server**: a control plane that runs on a VPS is not in it. What protects that one
  during a move is that the old place is kept, with its data.
- `--provider` and `--region` are only needed when a new VPS is made.
- **Moving onto this server** needs the same router setup as running it here from the
  start: a public IPv4 address of your own, TCP 443 and UDP 3478 forwarded, and NAT
  loopback.

## What happens

```mermaid
sequenceDiagram
    participant H as hsctl
    participant O as Old place
    participant N as New place
    participant D as Public DNS
    H->>H: 1. Take a backup
    H->>N: 2. Create the VPS if needed, download the images
    H->>O: 3. Stop the control plane
    H->>N: Copy its data, start it
    H->>N: Check every device is still known
    H->>D: 4. Point the public name at the new place
    H->>N: Wait for a public certificate
    H->>H: 5. Update NetBird's configuration and Caddy's route
    Note over O: Kept, stopped, with its data as it was
```

The control plane's database, its encryption key and its certificate move with it, and its
public name stays the same. So users, devices, their VPN addresses, policies and the DNS
zone all carry over. **Nobody signs in again, and no device has to do anything.**

The control plane is unavailable from step 3 until each device has noticed the new address.
NetBird's app remembers the old one for about five minutes, so allow up to ten. Direct
connections that are already up keep working throughout. Connections that go through the
relay (devices that can't reach each other directly) drop until then.

**Ctrl-C** during a move doesn't cut it off inside a step. Before step 3 nothing was
stopped, and the move just ends. Between step 3 and 4 it finishes the step it is in, stops
the new place again and tells you to start the old one (`hsctl controlplane up`). After
step 4 the control plane runs at the new place; `hsctl controlplane setup` finishes the rest.

If a move made a new VPS and then failed, the error names the server: it costs money until
the move is run again or the server is deleted (`hsctl infra destroy <provider>`).

If a move stops part-way, the error says what to run:
[Troubleshooting](troubleshooting.md#a-move-stopped-half-way).

## The old place is kept

After a move the old place stays where it was, stopped, with its data as it was at the
move. You then do one of two things:

| | Dashboard | Terminal | Effect |
|---|---|---|---|
| **Undo** | **Undo the move** | `hsctl controlplane rollback` | Goes back to the old place as it was then. Anything that changed on the VPN since the move is lost: a device that joined since has to join again |
| **Delete** | **Delete the old control plane** | `hsctl controlplane remove-old` | Deletes it for good: the VPS and everything made with it at the provider, or the stopped copy on this server. Asks you to type the old place's name |

> [!WARNING]
> An old VPS keeps costing money until you delete it.

**If the VPS the control plane runs on is down or gone**, the ordinary undo can't stop it
first. Go back without it:

```sh
hsctl controlplane rollback --unreachable
```

(Dashboard: **Undo the move — the VPS can't be reached**.) The control plane starts from
the copy kept at the last move, and the VPS becomes the old place. If the VPS comes back,
don't leave its control plane running beside the one here: delete it with
`hsctl controlplane remove-old`. While a copy is kept, `hsctl infra destroy <provider>`
refuses to delete the VPS the control plane runs on, because that would leave the undo as
the only way back; it says so and names both commands.

Only one old place is kept. While it is there:

- The control plane can only move **back to it**. Unlike undoing, that takes today's data
  along.
- To move anywhere else, delete it first. hsctl says so and starts nothing.

In the same way, hsctl refuses to make a server at one provider while a server it made
earlier still stands, unused, at another. `hsctl infra destroy <provider>` removes that one.

## Between NetBird Cloud and your own: a rebuild

NetBird Cloud has no export, so nothing carries over. Every person signs each device in
again, and this server gets a new VPN address.

```sh
hsctl controlplane setup --on vps --rebuild …      # the new choice, with its usual flags
```

The control plane you leave is kept as the old place. If that is a VPS, it keeps costing
money until you delete it: `hsctl controlplane remove-old`. The rebuild says so when it ends.

## Tearing it down

`sudo hsctl uninstall` removes nothing outside this machine. Before uninstalling, or to
stop paying for a VPS, remove what remote access made:

```sh
hsctl infra destroy <provider>    # the VPS at that provider, with its address, firewall and key
hsctl infra destroy dns           # the control plane's public DNS record
hsctl infra destroy netbird       # the groups, policies, setup keys and the VPN-only DNS zone
```

Each asks for a name to confirm. This is terminal-only on purpose. To delete only the old
server after a move, use `hsctl controlplane remove-old` instead.

- Deleting the VPS the control plane runs on takes the control plane with it. hsctl says so
  before it asks. After a new setup, every person signs each device in again.
- `hsctl infra destroy netbird` needs the control plane to be running and reachable, so run
  it before the VPS is deleted. It keeps hsctl's own login to the control plane.

## After restoring a backup

Tokens, provider keys and Terraform's state are not in backups
([what is where](configuration.md#remote-access-files)). After restoring onto a new machine:

1. Enter the VPS provider's keys again, on the Remote access page or with
   `hsctl infra token`. The Cloudflare token comes back with `caddy/.env`, and hsctl copies
   it from there when it needs it.
2. Add any VPS provider of your own again (`hsctl infra provider add <folder>`).
3. With a control plane of your own, the NetBird token was one hsctl made for itself. Sign
   in to NetBird's admin dashboard as the owner, create an access token there, and store it
   with `hsctl infra token netbird --file <file>`.

---

Previous: [Set up remote access](remote-access-setup.md) · See also:
[VPS providers](../infra/providers/README.md) ·
[Troubleshooting](troubleshooting.md#remote-access) · [Docs index](README.md)
