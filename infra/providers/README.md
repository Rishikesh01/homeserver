# VPS providers

How to use, write and add a VPS provider: the plug-in that makes the server NetBird's
control plane runs on and, for a provider that says so, servers apps can be moved to. For
people who want either at a cloud provider hsctl doesn't ship, and are comfortable with
Terraform. Choosing a VPS in the first place is in [Remote access](../../docs/remote-access.md);
a server for apps is in [Moving an app to another server](../../docs/moving-apps.md#a-server-hsctl-makes-at-a-vps-provider).

Each folder here is one provider. hsctl and the dashboard's Remote access page read whatever
folders exist: nothing about any one provider is in hsctl's code. `aws` (Lightsail) and
`digitalocean` come with the repo. Any other folder is yours and is ignored by git, so
updating the repo never touches it.

> [!WARNING]
> A provider's Terraform runs on the homeserver, as the repo's owner, with the keys you give
> it and nothing else: it doesn't see the Cloudflare token, the NetBird token or another
> provider's keys. It is still code you run with your cloud account. Add only code you wrote
> or have read.

## Using providers

| To | Dashboard (**Remote access → VPS providers**) | Terminal |
|---|---|---|
| List them, with their keys, regions and plans | The panel itself | `hsctl infra providers` |
| Add one of your own | **Add a provider of your own** | `hsctl infra provider add <folder>` |
| Store a provider's keys | The provider's key fields | `hsctl infra token <provider> --file <file>` |
| Change provider while a server exists | **Move to this provider** | `hsctl controlplane move --to vps --provider <name>` |
| Make a server for apps there | **Admin → Apps → Move the apps to another server → Make a server for apps at a VPS provider** | `hsctl server create <server> --provider <name> --region <region>` |

**Regions and plans are the provider's own.** hsctl asks the provider's API what it offers,
with the keys you stored: when they are saved, whenever the last answer is more than twelve
hours old and the Remote access page or `hsctl infra providers` is opened, and before a
setup or move that names a region the last answer doesn't have. So a region a provider
opens tomorrow can be chosen tomorrow, with no update to hsctl. Until the keys are stored,
and whenever the provider can't be reached, the list written in its `provider.json` is shown
instead. The **VPS providers** panel says which of the two you are looking at, and when it
was asked. `hsctl infra providers --refresh` asks again now.

## What a folder holds

| File | What it is |
|---|---|
| `provider.json` | The manifest: what the dashboard shows and asks for |
| `main.tf` | Terraform that makes the server |
| `.terraform.lock.hcl` | The plugin versions and hashes. Optional: hsctl records them on the first run if it's missing |
| anything else | Files `main.tf` reads, such as a first-boot script. The folder is flat: no sub-folders |

The folder's name is the provider's name: 2 to 31 lower-case letters, digits and dashes, starting
with a letter. It can't be `aws` or `digitalocean`, nor `dns`, `netbird`, `plugins`, `ssh`,
`none` or `servers` (hsctl uses those itself). A file may be at most 1 MB, and all of them together 4 MB when
added from the dashboard. Files ending in `.sh` are made executable.

## provider.json

```json
{
  "name": "Hetzner Cloud",
  "summary": "A small cloud server with 20 TB of traffic included.",
  "cost": "About 5 EUR a month",
  "keys_help": "In the Hetzner Console: Security → API tokens → Generate, with read and write access.",
  "keys": [
    { "env": "HCLOUD_TOKEN", "label": "API token", "hint": "64 characters", "pattern": "^[A-Za-z0-9]{64}$" }
  ],
  "regions": [
    { "id": "fsn1", "name": "Falkenstein" },
    { "id": "hel1", "name": "Helsinki" }
  ],
  "plans": [
    { "id": "cx22", "name": "2 vCPU, 4 GB memory" }
  ],
  "default_plan": "cx22",
  "server": "hcloud_server",
  "resources": {
    "hcloud_server": "server",
    "hcloud_primary_ip": "fixed IP address",
    "hcloud_firewall": "firewall",
    "hcloud_ssh_key": "SSH key"
  }
}
```

| Field | Required | Meaning |
|---|---|---|
| `name` | yes | What people call the provider |
| `summary`, `cost` | no | A line each for the dashboard's list |
| `keys` | yes | The credentials, at least one, each given to Terraform as the environment variable `env`. `label` is the field's name in the dashboard (both are required); `hint` is shown beside it; `pattern` (a regular expression) catches a mistyped key when it's saved; `"shown": true` marks a value that isn't secret (an access key's ID). A key's value can't hold a single quote or a line break |
| `keys_help` | no | Where to create the key, and the least it may be allowed |
| `regions` | no | The regions to offer until the provider itself has been asked (see `live`), and whenever it can't be. When a list is known, only its regions are accepted |
| `plans`, `default_plan` | no | The server sizes to offer, in the same way. Any other size can still be given with `--plan` |
| `live` | no | How to ask the provider's API for its current regions and plans, so the lists never go stale. See below |
| `server` | yes | The resource type that is the server itself. Deleting or replacing one loses what runs on it (the control plane, or apps), so hsctl only does that once the server's name (the resource's `name` attribute; the provider's folder name if it has none, or for a server for apps the name hsctl knows it by) has been typed. `main.tf` must declare a resource of this type |
| `app_servers` | no | `true` when `main.tf` can also make a server for apps: it then has to declare the variable `role` (see [Servers for apps](#servers-for-apps)). A provider without it is never offered for one |
| `resources` | no | Plain words for your resource types, used when hsctl previews a change ("Create the firewall …") |

### live: today's regions and plans

Without `live`, the dashboard offers what `regions` and `plans` list, for ever. With it, hsctl asks
the provider's API — with this provider's stored keys and nothing else — and offers what it
answers. `live` holds a `regions` and/or a `plans` entry, each one request:

```json
"live": {
  "regions": {
    "url": "https://api.example.com/v1/regions",
    "auth": { "type": "bearer", "token": "EXAMPLE_TOKEN" },
    "items": "regions",
    "id": "slug",
    "name": "{name}",
    "where": { "available": true }
  }
}
```

| Field | Meaning |
|---|---|
| `url` | The address to ask. It must be `https://`. Redirects aren't followed |
| `method`, `body`, `headers` | The request. `GET` unless there's a `body`, then `POST` |
| `auth` | `{"type": "bearer", "token": "<one of your keys' env>"}` sends that key as an `Authorization: Bearer` header. `{"type": "aws", "service": "…", "region": "…"}` signs the request the way AWS wants, with the keys `AWS_ACCESS_KEY_ID` and `AWS_SECRET_ACCESS_KEY` |
| `items` | The field of the JSON answer that holds the list |
| `id` | The field of each entry that is the value Terraform takes (the region's or plan's name at the provider) |
| `name` | What the dashboard shows beside it: text in which `{field}` is replaced by that field of the entry |
| `where` | Keeps only the entries whose fields have these values. A field that is itself a list matches when it contains the value |

The answer is kept in `infra/state/<provider>/options.json` and asked for again when it's twelve
hours old, when the keys are saved, and before a region the last answer lacks is refused. When the
request fails, the last answer (or the manifest's own list) is used and the reason is shown.

A key's `env` can be a provider plugin's own variable (`HCLOUD_TOKEN`) or `TF_VAR_<name>` to fill
a Terraform variable. It can't be one that changes how Terraform itself runs (`TF_CLI_ARGS`, …).

## main.tf

hsctl passes these variables:

| Variable | Type | Value |
|---|---|---|
| `region` | string | The region chosen |
| `plan` | string | The plan chosen, or `default_plan`. Give it a default too |
| `name` | string | The server's name: `homeserver-netbird`, or `homeserver-apps-<server>` for a server for apps |
| `ssh_public_key` | string | hsctl's public SSH key for this server (OpenSSH format) |
| `ssh_from` | list(string) | Who may SSH in: the homeserver's public address as a `/32` |
| `role` | string | Only for a provider with `"app_servers": true`, and then only `apps`, for a server for apps. Declare it with the default `control-plane`: the control plane's server is planned without it |

and reads these outputs:

| Output | Value |
|---|---|
| `ipv4` | The server's public IPv4 address: the control plane's DNS record points at it, and hsctl reaches a server for apps there over SSH. Use an address that survives the server being replaced (a static, reserved or floating IP) if the provider has one |
| `ssh_user` | The user `ssh_public_key` logs in as |
| `name` | The server's name: what is typed to confirm deleting it |

The server it makes has to be:

- **Debian 12 or newer with Docker and the compose plugin**, installed at first boot. `launch.sh`
  in the shipped providers does this through cloud-init (`user_data`); copy it. hsctl waits for
  `cloud-init status --wait` before it uses the server.
- **Reachable over SSH by `ssh_user` with `ssh_public_key`**, and that user must be able to run
  `docker` (root, or a member of the `docker` group).
- **Firewalled**: inbound 443/tcp and 3478/udp from anywhere, 22/tcp from `ssh_from` only, and
  nothing else. Never open 8450: the control plane's admin listener is reached over the VPN.
  A server for apps (`role = "apps"`) opens 22/tcp from `ssh_from` and nothing else at all.
- **IPv4**. At least 2 GB of memory.

And the code has to:

- declare `backend "local" {}` inside its `terraform` block (hsctl keeps the state on the
  homeserver, in `infra/state/<name>/`, and a server for apps' in
  `infra/state/servers/<name>/<server>/`);
- pin its plugin's version in `required_providers`;
- ignore changes that would replace the server for no reason (the first-boot script, the SSH key
  list), as the shipped providers do with `lifecycle { ignore_changes = […] }`.

## Servers for apps

A provider whose `provider.json` says `"app_servers": true` can also make servers that apps are
moved to (`hsctl server create`, or the Apps page). hsctl runs the same `main.tf` for each, with
`role = "apps"` and `name = "homeserver-apps-<server>"`, from a state of its own in
`infra/state/servers/<provider>/<server>/`. So several can stand at once, also at the provider
that holds the control plane's server, and each is planned and deleted without the others. They
all run with the provider's one set of stored keys.

With `role = "apps"` the code has to:

- **open nothing to the internet but 22/tcp from `ssh_from`**. Not 443, not 3478: the apps on it
  are reached over the VPN, which needs no inbound port;
- **make the same kind of server otherwise**: Debian with Docker and the compose plugin, logged in
  to as `ssh_user` with `ssh_public_key`, and the same three outputs;
- **name everything it makes after `var.name`**, or give it to that server alone. Each server is
  its own state, so anything two of them would share by name (an SSH key record, a tag) is made
  twice, or deleted with the first server that goes. DigitalOcean, for one, takes a public key
  only once per account: the shipped providers give a server for apps hsctl's key in its
  first-boot script (`apps-key.sh.tftpl`) instead of a key record, and DigitalOcean's tag is the
  server's own.

The default `role` must leave a control plane's server as it was before the variable existed.
Turning a resource into a conditional one (`count`) changes its address, and Terraform would then
delete and make it again: add a `moved` block from the old address to `[0]`, as the shipped
providers do.

`provider.tftest.hcl` can check both roles without an account: the shipped providers' tests make
a server with `role = "apps"` against a mocked plugin, in a state of its own, and check that SSH is
the only port open and that the server's names are its own.

## Trying it out

```sh
hsctl infra provider add ./hetzner          # checks the folder and copies it here
hsctl infra providers                       # it's listed, with what it needs
hsctl infra token hetzner --file token.txt  # its keys
hsctl controlplane setup --on vps --provider hetzner --region fsn1 …
hsctl infra plan                            # or only preview what it would create
hsctl server create media --provider hetzner --region fsn1   # with "app_servers": true
```

A `provider.tftest.hcl` with a mocked plugin, like the shipped providers have, lets you check the
firewall and the outputs without an account (`terraform test`).

To use a region a shipped provider doesn't list, copy its folder under another name, edit
`provider.json`, and add the copy. (A plan that isn't listed needs no copy: give it with `--plan`.)

## Changing or removing one

```sh
hsctl infra provider add ./hetzner --replace   # put a newer version of your folder in place
hsctl infra provider add ./my-folder --name hetzner   # when the folder isn't named after the provider
hsctl infra provider remove hetzner            # delete it, and its stored keys
```

The providers that come with the repo can't be replaced or removed. Yours can't be either while a
server it made is still standing: move the control plane off it and delete that server first
(`hsctl controlplane remove-old`, or `hsctl infra destroy <name>`), and delete each server for apps
it made (`hsctl server destroy <server>`).

---

See also: [Remote access](../../docs/remote-access.md) ·
[Set up remote access](../../docs/remote-access-setup.md) ·
[Moving the control plane](../../docs/remote-access-move.md) ·
[Moving an app to another server](../../docs/moving-apps.md) ·
[Docs index](../../docs/README.md)
