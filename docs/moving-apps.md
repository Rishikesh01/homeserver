# Moving an app to another server

How to run apps on another machine and bring them back. Any app but Pi-hole can move to a
machine of your own, to a server hsctl makes for it at a VPS provider, or to the control
plane's VPS: one app, several, or all of them in one go. It needs [remote access](remote-access.md) set up first, with NetBird
Cloud or a control plane of your own: a moved app is reached at its VPN name only.

Every command and flag is in the [command reference](commands.md#moving-an-app-to-another-server).

All of it can be done in the dashboard too, on **Admin → Apps**, in the panel **Move an app
to another server**: store the token, add and check a machine, make a server at a VPS
provider and delete it again, move apps there and back (tick several, or **All of them**),
and delete an old copy. Each button
runs the command shown on this page. Only
[a server that is gone](#when-the-other-server-is-gone) needs the terminal (`--source-gone`,
`--latest`, `--unreachable`).

![The Apps page: Passwords runs on another machine, and its row says where](screenshots/apps-moved.png)

## What a move does

1. Stops the app where it runs, so nothing is written to it on the way.
2. Takes a backup and restores that app's part of the snapshot on the destination.
   Every volume is then read back there and compared with the snapshot file by file
   (SHA-256). A copy that differs is not used: the move is undone.
3. Starts the app there and waits until it answers.
4. Points the app's VPN name at the new server.

If any step fails, the app is started again where it was and what was half-made on the
destination is removed.

Afterwards:

- **The app is reached at its VPN name**, for example `https://vault.home.example.com`, from
  any device with NetBird on. This keeps working while the homeserver is switched off:
  nothing passes through it.
- **Its address on the home network shows a page** that says where the app went. The
  dashboard's tile leads to the VPN name.
- **The old copy is kept**, stopped, where the app ran before. Moving the app back undoes
  the move. Delete the copy with `hsctl apps remove-old` once you are sure.
- **Ctrl-C during a move undoes it.** The move finishes the step it is in (copying a large
  app can take a while), removes what it made at the new place and starts the app again
  where it was. Don't close the terminal before it says so.
- **Updates don't reach it.** `hsctl updates` and the Updates page check and update only
  the apps on the homeserver, and say which apps they skip. An app on another server keeps
  the image versions it was moved with. To update it: move it back, update it, move it
  there again.
- **Backups keep covering it.** See [Backups](#backups).

## Before the first move

### 1. Store a Cloudflare token for the other servers

Each server gets a certificate for the app names by itself, and proves it owns them through
Cloudflare. It needs a token for that. Make a second one: the token this server already
uses never leaves this server.

In Cloudflare, under My Profile → API Tokens → Create Token → Custom token, give it:

- Zone → DNS → Edit
- Zone → Zone → Read
- Zone Resources → Include → Specific zone → the zone your app names are in

Save it to a file and store it:

```
hsctl infra token cloudflare-servers --file token.txt
```

A move to another server is refused until this token is stored. Revoking it in Cloudflare
takes nothing away from the homeserver.

### 2. A place to move to

- **The control plane's VPS** needs nothing more, while the control plane runs on one hsctl
  made. It is called `vps`.
- **A server hsctl makes at a VPS provider** takes one command:
  see [below](#a-server-hsctl-makes-at-a-vps-provider).
- **A machine of your own** is registered once:

```
hsctl server add nas ops@nas.example.net
```

This prints a public key. Put it in `~/.ssh/authorized_keys` of that user on the machine.
It also prints the fingerprint of the machine's SSH host key, which hsctl pins from then on,
and the command that shows the same fingerprint on the machine itself. Then check the
machine is fit:

```
hsctl server check nas
```

The machine needs Linux, Docker with the compose plugin usable by the login user, and tar.
hsctl installs nothing of itself there. It must not already be on a NetBird network through
a client of its own.

## A server hsctl makes at a VPS provider

hsctl can rent the server as well: a VPS made only to run apps, at a provider whose keys are
stored. It doesn't depend on where the control plane runs (NetBird Cloud, this server or a VPS),
and it can stand beside the control plane's VPS at the same provider.

```
hsctl server create media --provider digitalocean --region fra1
```

`--plan` picks another size than the provider's default; `hsctl infra providers` lists the
regions and plans. Store the provider's keys first, on the **Remote access** page under **VPS
providers**, or with `hsctl infra token <provider> --file <file>`. AWS Lightsail and
DigitalOcean can make one, and a provider of your own if its `provider.json` says so (see
[VPS providers](../infra/providers/README.md#servers-for-apps)). Remote access needn't be set up
to make the server, only to move an app there.

In the dashboard: **Move an app to another server → Make a server for apps at a VPS provider**,
with its name, provider, region and plan. A provider whose keys aren't stored is shown, but
can't be picked.

What you get:

- **A Debian server with Docker**, called `homeserver-apps-media` at the provider. The provider
  charges for it from the moment it is made until it is deleted.
- **Nothing open to the internet but SSH from this line's public address**: not 443 or 3478,
  as on the control plane's VPS, because the apps on it are reached over the VPN only. (On AWS,
  Lightsail's browser console can reach SSH too, the way in when the homeserver is down.) It
  takes SSH keys only, no passwords.
- **hsctl's key on it, and its SSH host key pinned** at the first login, as for the control
  plane's VPS.
- **A place to move apps to.** hsctl waits until it answers with Docker installed, then lists
  it: `hsctl server list` says where it was made. Move apps there as to any machine:
  `sudo hsctl apps move vaultwarden --to media`, or every app that can go with
  `sudo hsctl apps move --all --to media`.
- **A Terraform state of its own**, in `infra/state/servers/<provider>/media/`, so several such
  servers can stand at once.

If the command stops before the server is ready (still installing Docker, say), run it again:
it waits for the same server. Run it again too when your home line's public address has changed
and the server no longer answers: that tells its firewall the new address. The provider, region
and plan are remembered; `--plan` changes the size. A change that makes the server anew (another
region, and on AWS Lightsail another plan) is refused while anything of an app is on it, and
otherwise asks you to type its name at the provider first.

### Deleting it

```
hsctl server destroy media
```

deletes the server at its provider, with its address and firewall, and forgets it. It asks for
the server's name first. In the dashboard, open **Delete media at …** under the server's row and
type its name. A server hsctl made has no **Remove**: forgotten, it would keep running, and
costing money.

The deletion is refused while an app runs there, an app's old copy is kept there, or a move
there is unfinished. Move the apps home and delete their old copies first, or force it:

```
sudo hsctl server destroy media --force
```

(the **Force** box in the dashboard). First, each app on the server is brought home with its
data as it is there, or back to the server its old copy is kept on, if that is another one: a
move goes back only there. Only if the server doesn't answer is an app brought back from its
newest snapshot instead, and what was written to it there since that backup is lost. If the
server answers but an app can't be brought back, it stops there and the server is kept, and
so it is when you press Ctrl-C. Old copies on the server are deleted (or forgotten, if the
server doesn't answer), so that app's last move can't be undone any more, and an unfinished
move there is given up: the app stays where it runs, and is started again if that move had
stopped it. Only then is the server deleted.

While a server for apps stands, the provider of your own that made it can't be replaced or
removed, and `hsctl uninstall` names it with the command that deletes it.

If `infra/state/` was lost (a homeserver rebuilt from the backups, say), hsctl still knows the
server from `infra/state/apps.json`, but has no Terraform state to delete it with.
`hsctl server destroy` then only forgets it, and says so: delete `homeserver-apps-<name>` in the
provider's console, with its address and firewall.

## Move an app

```
sudo hsctl apps move vaultwarden --to nas
```

Use `--to vps` for the control plane's VPS. `hsctl apps where` shows where each app runs
and where its name leads.

### Several apps at once

```
sudo hsctl apps move vaultwarden nextcloud --to nas
sudo hsctl apps move --all --to nas
```

`--all` takes every app that can go there. Pi-hole stays at home, and an app that is
switched off, or whose old copy is kept on another server, is left out and the output says
why. In the dashboard, choose the place, then tick the apps, or **All of them**: an app that
can't go to that place is greyed out.

The apps are moved one after the other, each exactly as a move of one app: stopped, backed
up, restored and started at the new place before the next one begins, so each app is down
only during its own move. Before the first one moves, every app is checked against what
hsctl knows (switched off, an old copy kept elsewhere, remote access missing): if one fails
that, nothing is moved. If a move fails on the way, that app is started again where it was,
the apps before it stay moved, and the ones after it aren't started. Run the same command
again to move the rest: an app that is there already is passed over.

`sudo hsctl apps move --all --to homeserver` brings every app home. `--source-gone` doesn't
go with `--all`: name the apps that were on the server that is gone.

What hsctl puts on the other machine, all under `~/homeserver-apps`:

| Folder | What it is |
|---|---|
| `<app>` | The app's compose folder. Its port is published on `127.0.0.1` only |
| `front-door` | A Caddy that serves the VPN names of the apps on that machine, on the machine's NetBird address, port 443, to NetBird addresses only. It runs on the machine's own network and listens on nothing else |
| `netbird-client` | The NetBird client that puts the machine on the VPN. Not on the VPS, which is on it already |

After the machine restarts, the app, the NetBird client and the front door start again by
themselves. The front door waits for the NetBird client, so the name answers a few seconds
after the rest.

Nothing is opened to the internet. To reach the app without the VPN, forward its port:

```
ssh -L 8443:127.0.0.1:8443 ops@nas.example.net
```

then open `http://localhost:8443`. The move prints the exact line.

On the VPS, the control plane's own port 443 is narrowed to the VPS's public addresses
while an app is there, so the front door can have 443 on the NetBird address. Devices keep
their connection while the control plane's proxy restarts.

## Bring it back

```
sudo hsctl apps move vaultwarden --to homeserver
```

The app is stopped on the server, its data as it is today is fetched and backed up, and the
app is restored from that snapshot at home. The server keeps a stopped copy until
`hsctl apps remove-old vaultwarden`.

When the last app leaves a server, hsctl removes the front door from it and, on a machine of
your own, the NetBird client and the machine's place on the VPN.

## Backups

The backup repository and its password stay on the homeserver. `hsctl backup run` and the
nightly run fetch the data of an app on another server over SSH into the volumes the app has
on the homeserver, then back those up. A snapshot so looks the same wherever the app ran,
and every [restore](restore.md) works on it.

- Vaultwarden is stopped on its server for about a second while its database is copied.
  Nextcloud's database is dumped there. This is the same care as at home, in the same order:
  the database first, then the files.
- Each volume is sent whole every night. That suits apps of a few gigabytes. A Nextcloud
  with hundreds of gigabytes of files takes as long as copying them all, every night.
- The homeserver needs disk for one copy of the app's data, and for a second one while a
  backup runs.
- **If the server can't be reached**, the backup still saves everything else, but ends with
  an error that says the app is NOT freshly backed up. The snapshot then holds that app as
  of the last backup that reached it, and no old snapshot is pruned.
- **If the data arrives but can't be put into the copy at home** (a full disk, say), that
  copy is part old, part new, and the app is left out of the snapshot until a backup fills
  the copy again. The backup ends with an error that says so. Everything else is saved, the
  earlier snapshots hold the app, and no old snapshot is pruned.
- **If Vaultwarden can't be started again on its server** after its one-second stop, its
  data is still saved and the backup ends with an error that says it is down there.
- **If an app isn't running on its server**, its data is copied as it lies and every backup
  ends with an error that says so, until it is started there.
- **If the server can't say whether the app runs**, or one of the app's volumes is missing
  there, nothing is fetched and the backup ends with an error: the app is not taken for
  stopped, and the copy at home is not passed off as today's data.
- **If the app also runs on the homeserver** (started by hand, say), the fetch is refused:
  it would replace the data under the running app. The snapshot takes the copy that runs at
  home the way it takes any app at home, its database dumped or copied during a brief stop,
  and keeps every old snapshot. The backup ends with an error that says so.
- Deleting the copy at home with `apps remove-old` frees the space only until the next
  backup, which fetches the data again.

## Move with older data

`--snapshot ID` restores an older snapshot instead of the app as it is now. The app then
keeps running until it answers at the new place, and whatever changed since that snapshot
is not moved. Where that newer data stays depends on where the app runs:

- **From the homeserver**, it is in the backup the move takes first, and what is written
  between that backup and the moment the app is stopped at home is in a second backup the
  move takes of the copy it leaves, for as long as your retention keeps those snapshots. If
  that second backup fails, the move is undone. The move prints that snapshot's id. With
  the default retention (one snapshot kept per day) a later backup on the same day drops
  both, so bring the data back from that snapshot soon if you need it. The old copy at home
  has the data too, but only until the next backup, which replaces that copy with the app's
  data from the other server.
- **From another server**, no backup is taken. It stays only in the old copy on that
  server. hsctl remembers that: `apps remove-old` deletes it for good, and **moving the app
  back to that server replaces the copy with a snapshot's data**. Both say so and ask you to
  type the app's name first (`--confirm APP`; the dashboard has a field for it). If you need
  that data, copy it off the server's Docker volumes by hand before either.

`--latest` is for bringing an app back from another server as the newest snapshot has it.
For an app that runs on the homeserver it is refused: name the snapshot.

Nextcloud moved with older data (`--snapshot`, `--latest`, `--source-gone`) gets a new data
fingerprint, as a [restore](restore.md#nextclouds-phones-and-computers) does: its phones and
computers then upload again what they have that the snapshot doesn't, instead of deleting it.

The backup a move takes never prunes old snapshots, so the one you chose can't be dropped
by the retention policy on the way. The nightly backup prunes as usual.

## When the other server is gone

If the server an app runs on can't be reached any more, bring the app home from a snapshot:

```
sudo hsctl apps move vaultwarden --to homeserver --source-gone --latest
```

The app comes back as the last backup that reached it has it. Anything written on the
server after that backup is lost. Use `--snapshot ID` to choose another snapshot.

If the server is one hsctl made, `sudo hsctl server destroy NAME --force` does all of this for
every app on it, and then deletes what is left of the server at its provider (see
[Deleting it](#deleting-it)).

If only an app's old copy is on a server that is gone:

```
hsctl apps remove-old vaultwarden --unreachable --confirm vaultwarden
```

This forgets the copy. Nothing is deleted on that machine.

If such a server comes back later, the copy on it is still there, and hsctl has no record of
it. A move of the app to that server does not clear it unasked: it says that the copy may
hold data no backup has, and goes ahead only with `--confirm APP`. Copy the data off the
server's Docker volumes by hand first if you need it. The same holds for any copy hsctl put
on a server and has no record of, for instance after the homeserver was rebuilt without its
`infra/state/apps.json`.

## When a server stops answering during a move

hsctl asks the other server for a sign of life every 15 seconds. A server that freezes,
loses power or drops off the network during a move is given up on after about a minute:
the move fails, the app is started again where it was, and its name keeps leading there.
Run the move again once the server is back; it clears what the broken move left.

## When a move is cut off

A move that fails or is stopped with Ctrl-C undoes itself. A move that is cut off (the
power goes, the process is killed) can't. hsctl writes down that a move started before it
touches the new place, and again before the app's name is pointed there, so the next run
knows what it finds:

- **Cut off before the app's name led to the new place**: the app is still where it was
  (`sudo hsctl up` starts it if the move had stopped it at home). Run the move again; it
  clears the half-made copy and starts over.
- **Cut off after that**: the app may already be in use at the new place. `hsctl apps
  where` says so. Run the same move again: it finishes from where it stopped and restores
  nothing over the copy at the new place. Until then the copy at home is not started beside
  it, no backup fetches over either copy, and every backup ends with an error that says the
  move is unfinished and keeps every old snapshot. When the homeserver is one end of that
  move, the snapshot takes the copy at home the way it takes any app at home. Moving the app anywhere else instead asks for `--confirm APP`, because
  that gives up whatever was written at the new place: the copy there is stopped and its
  name cleared first, then the move you asked for starts from the app as it is where it was.
  Anything that move deletes or replaces is asked for again.

An app counts as moved only once the move is recorded as finished. Until then:

- `hsctl apps remove-old` deletes no copy the unfinished move went to: that copy may be the
  one in use.
- If the copy at the new place is gone (the server was reinstalled), running the move again
  says so and starts over from the app as it is where it was.
- If the new place is gone for good, give the move up: move the app to the place `hsctl apps
  where` lists it on, with `--confirm APP` (for an app that was leaving home: `sudo hsctl
  apps move APP --to homeserver --confirm APP`). The app is started there and its name
  pointed back. A copy at the new place that can still be reached is stopped, never deleted.
- If the move that is given up was bringing the app to this server, the copy here is
  backed up first, stopped, and the output names the snapshot. The next backup replaces
  that copy with the app's data from its server, so anything written to it here is only in
  that snapshot, for as long as your retention keeps it.
- A server an unfinished move went to counts as holding the app: `hsctl infra destroy`
  refuses to delete the VPS until the move is finished or given up.
- `sudo hsctl down` also stops an app that a cut-off move left running on this server.

In the dashboard, the move form has a **Confirmation name** field for every `--confirm APP`
a move asks for. Leave it empty unless a move stopped and asked: then type the app's name
there and move again. It takes no name but that of the app being moved.

## Limits

- Pi-hole stays on the home network.
- One old copy is kept per app. Delete it before moving the app to a third place.
- The control plane can't leave its VPS, and the VPS can't be deleted, while an app is on it.
- A server hsctl made is deleted (`server destroy`), never only removed.
  Switching between NetBird Cloud and your own control plane is refused while any app is
  away.
- `hsctl down --volumes` doesn't delete the copy of an away app's data at home.
  `hsctl uninstall --data` does, and neither removes anything on the other servers: bring
  the apps home first.
