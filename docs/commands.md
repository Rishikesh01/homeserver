# Command reference

Every `hsctl` command, subcommand and flag, checked against the binary's own `--help`. For
people who use the terminal. The same tasks, explained step by step, are in the
[guides](README.md); this page is the lookup.

Run commands from the repo checkout (`/opt/homeserver` after the installer), or set
`HOMESERVER_DIR` to it. Outside the repo, commands that need it refuse instead of working on
the current folder. `hsctl <command> --help` prints the same information, and
`hsctl --version` the version.

> [!NOTE]
> Commands that must be root say so and print the `sudo` line to use: `install`,
> `uninstall`, `backup run`, `backup verify`, `backup restore --into-volumes`,
> `controlplane move` and `apps move`. The other backup commands are shown with `sudo` because a repository
> on a local disk is written by root.

## The stack

| Command | What it does |
|---|---|
| `hsctl setup` | Ask for each setting, write `setup.conf` and every app's `.env`. Run again to apply changed settings |
| `hsctl up` | Start the stack: apps first, then Caddy. Carries on past an app that fails |
| `hsctl down` | Stop the stack |
| `hsctl restart` | Stop the apps and start the stack again. Caddy keeps running |
| `hsctl status` | Show each container's state, stopped ones included |
| `hsctl apps` | List the apps and whether each is on |
| `hsctl apps enable NAME` | Switch an app on and start it |
| `hsctl apps disable NAME` | Switch an app off and stop it. Its data is kept |
| `hsctl updates` | Check whether newer app images exist. Changes nothing without `--apply` |
| `hsctl images` | Check that every pinned image is published for the supported platforms |
| `hsctl get-ca` | Write `caddy-root-ca.crt`, the certificate to install on devices |

| Flag | On | Meaning |
|---|---|---|
| `--yes` | `setup` | Don't ask: use the defaults, `setup.conf` and the flags given |
| `--server-ip`, `--tz`, `--pihole-dns-bind` | `setup` | The server's LAN IP, the timezone, the address Pi-hole's port 53 binds to |
| `--vw-signups` | `setup` | Allow open Vaultwarden signups (default true; `--vw-signups=false` to close them) |
| `--disable-apps` | `setup` | Apps to switch off, comma-separated, e.g. `stirling,it-tools` |
| `--force` | `setup` | Generate new secrets. Asks you to type `REGENERATE`; keeps the ones existing data needs |
| `--keep-proxy` | `down` | Leave Caddy running, so the dashboard stays reachable |
| `--volumes` | `down` | Also delete the data volumes. **Destroys all app data.** With `--keep-proxy`, Caddy's certificate is kept |
| `--apply` | `updates` | Apply updates: a container name (repeatable), or `all` for every routine update |
| `--yes` | `updates` | Skip the confirmation |
| `--platforms` | `images` | The platforms every image must publish (default `linux/amd64,linux/arm64`) |

Notes:

- **`updates`** needs `docker buildx` (`sudo apt-get install -y docker-buildx-plugin`).
  `--apply` records the new version in the app's `.env`; the compose files are never edited.
- **`images`** talks HTTP to the registries only: no Docker, no image pull, so it also runs
  on a machine that has never started the stack. A pin whose tag or repository is gone
  fails the run. A registry that couldn't be reached is tolerated (Docker Hub rate-limits
  anonymous callers), unless none could be reached: then nothing was verified and the run
  fails. When everything is covered it also confirms the machine it ran on is in the set.
- **`setup`** reads any existing `.env`, so it stays consistent with a running stack.

## Install, dashboard, uninstall

| Command | What it does |
|---|---|
| `sudo hsctl install` | Run the dashboard as a systemd service and install the nightly backup timer. On a fresh machine it also starts Caddy, so the setup wizard is reachable. Safe to run again |
| `hsctl ui` | Serve the dashboard in the foreground |
| `sudo hsctl uninstall` | Remove the stack and `hsctl`. Keeps app data and backups unless told otherwise. See [Uninstalling](uninstall.md) |

| Flag | On | Meaning |
|---|---|---|
| `--addr` | `ui` | Listen address, e.g. `127.0.0.1:8088`. Default: loopback and the Docker bridge gateway, on the dashboard port from setup |
| `--data` | `uninstall` | Also delete the app data volumes. Asks you to type `DESTROY` |
| `--all` | `uninstall` | Delete the app data volumes **and** the backups. Asks you to type `DESTROY` |
| `--yes` | `uninstall` | Skip the confirmation. Only for the default tier, which keeps data |
| `--leave-apps-elsewhere` | `uninstall` | Uninstall although apps are on other servers, leaving them there. Needed when nobody is at a terminal to confirm it |

## Logins

| Command | What it does |
|---|---|
| `hsctl secrets show` | Print the generated logins, read from the `.env` files, and the owner login of a NetBird control plane hsctl set up. hsctl's SSH key is shown as a fingerprint; `--ssh-key` prints the key itself, to save a copy |
| `hsctl secrets rotate-ssh-key` | Make a new SSH key for hsctl and bring the VPS and every registered server over to it. A server that is off keeps the old key until the command is run again |
| `hsctl secrets rotate-vw-admin` | Make a new Vaultwarden `/admin` token, store it hashed (Argon2), recreate the container |
| `hsctl secrets set-ui-password [password]` | Set the dashboard's admin password (random if none is given) and restart the dashboard |

## Backups

Guides: [Backups](backups.md), [Restore](restore.md).

| Command | What it does |
|---|---|
| `hsctl backup config` | Set the destination, retention, password and the other backup settings |
| `sudo hsctl backup init` | Create the encrypted repository. First time only |
| `sudo hsctl backup run` | Take a snapshot: database dump, data volumes, configuration |
| `hsctl backup list` | List the snapshots. Also `backup snapshots` |
| `sudo hsctl backup restore [snapshot]` | Extract a snapshot (default: the latest). With `--into-volumes`, put it back into the stack |
| `sudo hsctl backup verify` | Test backup and restore on throwaway volumes. Never touches live data. Also `backup selftest`, `backup test` |
| `sudo hsctl backup check` | Check the real repository: `restic check`, and re-read a sample of the data |
| `sudo hsctl backup forget` | Apply the retention policy and prune |
| `sudo hsctl backup replicate` | Copy every snapshot to the off-site replica |
| `sudo hsctl backup download [--to DIR] [--snapshot ID]...` | Copy the latest backup (or the snapshots you name) into a folder of your own, as a small encrypted repository |

| Flag | On | Meaning |
|---|---|---|
| `--repo` | `backup config` | The restic repository: a local path, `sftp:user@host:/path`, or `s3:…` |
| `--retention` | `backup config` | restic `--keep-*` options, e.g. `'--keep-daily 7 --keep-weekly 4 --keep-monthly 6'` |
| `--password` | `backup config` | Set or change the backup password. `-` reads it from stdin. Changing it re-keys the repository |
| `--require-mount` | `backup config` | Refuse backups unless this path is a mounted disk. An empty string switches it off |
| `--replica` | `backup config` | The off-site replica repository. An empty string switches it off |
| `--notify-url` | `backup config` | A URL that gets a POST when a backup fails. An empty string switches it off |
| `--pin-restic` | `backup config` | Record the installed restic version as the one to expect |
| `--wait` | `backup run` | If another hsctl operation is running, wait up to this long for it, e.g. `30m` |
| `--into-volumes` | `backup restore` | Stop the stack, restore every volume in place, start it again. **Overwrites live data** |
| `--target` | `backup restore` | Folder to extract into (default `backups/restore` in the repo) |
| `--yes` | `backup restore` | Skip the confirmation for `--into-volumes` |
| `--image` | `backup verify` | Container image for the test fixture (default: a local image) |
| `--keep` | `backup verify` | Keep the test volume and temporary repository afterwards, for debugging |
| `--read-data-subset` | `backup check` | How much stored data to re-read: `5%` (default), `1/10`, `100%` |

## Remote access

Guides: [Remote access](remote-access.md), [setting it up](remote-access-setup.md),
[moving the control plane](remote-access-move.md).

### `hsctl controlplane` (also `hsctl remote`)

| Command | What it does |
|---|---|
| `hsctl controlplane` | Same as `controlplane status` |
| `hsctl controlplane status` | Where the control plane runs, this server's VPN address, and whether its client is connected now |
| `hsctl controlplane setup` | Set remote access up, or finish a setup that stopped half-way. Until one has finished, another `--on` starts over at that place |
| `sudo hsctl controlplane move` | Move the control plane to a VPS, to this server, or to a VPS at another provider |
| `hsctl controlplane rollback` | Undo the last move: back to where the control plane was, as it was then. With `--unreachable`, without stopping it on a VPS that is down or gone |
| `hsctl controlplane restore` | Put a control plane on a VPS back from a backup, onto its server or a new one. Nobody signs in again. `--snapshot ID` picks the snapshot. Needs `sudo` |
| `hsctl controlplane remove-old` | Delete the control plane's old place after a move or a rebuild. Once the control plane is NetBird Cloud's, its public DNS record goes too |
| `hsctl controlplane up` | Start a control plane of your own where it runs |
| `hsctl controlplane down` | Stop it. Its data is kept, and devices keep the direct tunnels they have (relayed ones drop) |

| Flag | On | Meaning |
|---|---|---|
| `--on` | `setup` | Where the control plane runs: `homeserver`, `vps` or `cloud` |
| `--app-domain` | `setup` | The base the app names live under, e.g. `home.example.com` |
| `--domain` | `setup` | The control plane's public name, e.g. `netbird.example.com` (`homeserver` or `vps`) |
| `--zone` | `setup` | The DNS zone that holds that name (default: the name without its first part) |
| `--email` | `setup` | Your email: the control plane's owner login and the certificates' contact (`homeserver` or `vps`) |
| `--provider` | `setup`, `move` | The VPS provider (default `aws` at setup). The choices: `hsctl infra providers` |
| `--region` | `setup`, `move` | The VPS's region at that provider |
| `--plan` | `setup`, `move` | The VPS's size (default: the provider's own default) |
| `--url` | `setup` | The management address of a control plane you don't run (default NetBird Cloud's) (`cloud`) |
| `--rebuild` | `setup` | Switch between NetBird Cloud and your own control plane. Every device signs in again |
| `--to` | `move` | Where to: `homeserver` or `vps` |
| `--unreachable` | `rollback` | The VPS the control plane runs on can't be reached: go back to the kept copy without it. The VPS becomes the old place |
| `--confirm` | `setup`, `move`, `rollback`, `remove-old` | The name to type for a step that deletes or replaces something |

### `hsctl infra`

What remote access keeps outside this server: the VPS, the public DNS record and NetBird's
configuration, as Terraform code in `infra/`.

| Command | What it does |
|---|---|
| `hsctl infra token {cloudflare\|netbird\|<provider>} --file F` | Store a token, or a VPS provider's keys. `--file -` reads stdin. Never shown again |
| `hsctl infra providers` | List the VPS providers and the keys, regions and plans of each |
| `hsctl infra provider add <folder>` | Add a VPS provider of your own. See [VPS providers](../infra/providers/README.md) |
| `hsctl infra provider remove <name>` | Remove a provider you added, and its stored keys |
| `hsctl infra plan` | Preview what the current settings would change outside this server. Applies nothing |
| `hsctl infra ssh-key --file F` | Put a saved copy of hsctl's SSH key back, on a rebuilt homeserver |
| `hsctl infra destroy {<provider>\|dns\|netbird}` | Tear down everything one part made. Asks for its name. For `netbird`, hsctl's own login and the group people's devices are in stay, and the control plane has to be running. Deleting the VPS the control plane runs on is said before it asks, and refused while a copy from the last move is kept |

| Flag | On | Meaning |
|---|---|---|
| `--refresh` | `infra providers` | Ask every provider for its regions and plans now |
| `--name` | `infra provider add` | The provider's name (default: the folder's) |
| `--replace` | `infra provider add` | Replace a provider of yours that has this name |
| `--confirm` | `infra destroy` | The name to type to confirm |

A VPS provider's keys go in the order `hsctl infra providers` lists them, separated by a
space or on separate lines, or as `NAME=value` lines.

### `hsctl vpn`

VPN mode is the part of remote access that serves the apps' names from Caddy.
`hsctl controlplane setup` switches it on for you; these commands act on that part alone.

| Command | What it does |
|---|---|
| `hsctl vpn` | Same as `vpn status` |
| `hsctl vpn status` | Check every app name: a certificate from a public CA, and kept out of public DNS. Exits non-zero when a name needs attention |
| `hsctl vpn enable` | Serve the app names, or apply new values. LAN access stays as it is |
| `hsctl vpn disable` | Stop serving them. The domain and token are kept |
| `hsctl vpn join` | Give this server a new place on the VPN, after its client lost its identity or was removed in NetBird |

| Flag | On | Meaning |
|---|---|---|
| `--app-domain` | `vpn enable` | The base the app names live under |
| `--token-file` | `vpn enable` | A file holding the Cloudflare API token, or `-` for stdin. Never the token itself as an argument |
| `--vpn-range` | `vpn enable` | Where NetBird gives devices their addresses (default `100.64.0.0/10`) |
| `--confirm` | `vpn join` | The name to type for a step that deletes or replaces something |

## Moving the apps to another server

The apps, all but Pi-hole, can run together on a machine of your own, on a server hsctl makes
for them at a VPS provider, or on the control plane's VPS, and come back. The steps and what
to expect: [Moving the apps to another server](moving-apps.md).

| Command | What it does |
|---|---|
| `hsctl server add NAME USER@HOST [--port N]` | Register a machine. Prints the key it has to accept and pins its SSH host key |
| `hsctl server check NAME` | Log in and check it can run an app: Linux, Docker with compose, tar, free disk and memory |
| `hsctl server create NAME --provider P --region R` | Make a server for apps at a VPS provider, wait until it answers with Docker, pin its SSH host key and list it as a place to move apps to. Its firewall opens only SSH from this line. Run it again to tell the firewall this line's new address, or to change the plan. Needs the provider's keys |
| `hsctl server list` | The registered machines, the servers hsctl made (and where), and what is on each |
| `hsctl server remove NAME` | Forget a machine. Refused while the apps run on it, and for a server hsctl made: forgotten, it would keep running |
| `hsctl server destroy NAME` | Delete a server hsctl made, at its provider, and forget it. Asks for its name. Refused while the apps run on it: bring them home first |
| `hsctl infra token cloudflare-servers --file FILE` | Store the Cloudflare token the other servers get certificates with. Needed once, before the first move away |
| `hsctl apps where` | Where the apps run, their VPN names and where each name leads |
| `sudo hsctl apps move --to NAME` | Move the apps, all together, to a registered machine, to `vps`, or back with `--to homeserver`. With the apps there already, it finishes a move that was cut off |

| Flag | On | Meaning |
|---|---|---|
| `--snapshot ID` | `apps move` | Only with `--source-gone`: the snapshot the apps come back as, when it isn't to be the newest (ids: `hsctl backup list`) |
| `--source-gone` | `apps move` | With `--to homeserver`: the server the apps run on can't be reached any more. Nothing is stopped or backed up there, and the apps come back as the newest snapshot has them. Asks first |
| `--confirm WORD` | `apps move` | The word a move asks for when it gives data up: the lost server's name with `--source-gone` |
| `--provider`, `--region` | `server create` | The VPS provider (one whose manifest says `app_servers`: `hsctl infra providers`) and its region. Both may be left out when the server was made before |
| `--plan` | `server create` | The server's size (default: the provider's own default) |
| `--confirm` | `server create`, `server destroy` | The name to type: for `create`, when Terraform would make the server anew; for `destroy`, the server's name |

- The apps move together: every app that is switched on, but Pi-hole. A move stops them
  where they run, backs them up once, restores that snapshot at the new place and starts them
  there, then writes the move down. If any step before that fails, or you press Ctrl-C, the
  apps are started again where they were and what was made at the new place is removed.
- Once the move is written down, the same command again finishes whatever was cut off (the
  names, the cleaning up) and moves nothing a second time.
- `hsctl updates` doesn't check or update an app on another server.
- After a move away the app is reached at its VPN name only, also while this server is off.
  Its port is published on the other machine's `127.0.0.1` too, for `ssh -L`. Nothing is
  opened to the internet.
- Nothing of the apps is kept on a server they leave. On this server the data they left stays, unused, until they come back.
- `vps` is a destination only while the control plane runs on a VPS that hsctl made. That
  VPS can't be deleted, and the control plane can't leave it, while an app is on it.
- A server made with `server create` doesn't depend on where the control plane runs: it works
  with NetBird Cloud as well. It costs what the provider charges until `server destroy`.
- A move to another server needs the backups in S3 storage: that server backs the apps up
  itself, every night, into the same repository. `hsctl backup run` on the homeserver leaves
  them out, and says so when the server's backups stop arriving.

## Shell completion

`hsctl completion bash|zsh|fish|powershell` prints a completion script. See
[Everyday use](everyday-use.md#tab-completion).

## In the dashboard

Almost every command is in the dashboard too: as a card in the Command Center, or on the
page it belongs to.

| Where | Commands |
|---|---|
| Command Center | `up`, `down --keep-proxy`, `down --volumes --keep-proxy`, `restart`, `status`, `updates`, `updates --apply all`, `images`, `setup --yes`, `setup --yes --force`, `get-ca`, `install`, the `backup` commands except `config` and `restore`, `controlplane status\|up\|down\|rollback`, `vpn status\|enable\|disable\|join`, `infra plan`, `secrets show`, `secrets rotate-vw-admin`, `apps where`, `server list` |
| Apps page | `apps enable\|disable`, `apps move` (with `--source-gone`), `server add\|check\|remove\|create\|destroy`, `infra token cloudflare-servers` |
| Updates page | `updates --apply` |
| Backups page | `backup config`, `backup restore --into-volumes` |
| Remote access page | `controlplane setup\|move\|remove-old`, `infra token`, `infra provider add\|remove` |
| Terminal only | `uninstall`, `secrets set-ui-password`, `infra destroy`, `ui` |

## `make` targets

For a source checkout. From the repo root:

| Target | What it does |
|---|---|
| `make -C hsctl build` | Build `hsctl/hsctl`, with the version from the git tag |
| `make -C hsctl install` | Build and install to `/usr/local/bin/hsctl`; restarts the dashboard service if it runs |
| `make -C hsctl install-services` | The above, then `sudo hsctl install` |
| `make -C hsctl vet`, `make -C hsctl test` | For contributors: see [CONTRIBUTING.md](../CONTRIBUTING.md) |
| `make sandbox` and friends | The test sandbox: see [sandbox/README.md](../sandbox/README.md) |
| `make uninstall` | Runs `sudo hsctl uninstall`. `DATA=yes` and `ALL=yes` add `--data` and `--all` |

---

See also: [The dashboard](dashboard.md) · [Configuration](configuration.md) ·
[Docs index](README.md)
