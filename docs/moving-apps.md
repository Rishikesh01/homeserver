# Moving the apps to another server

How to run the apps on another machine and bring them back. They move together: every app
that is switched on, except Pi-hole, which answers the home network and stays on it. They can
go to a machine of your own, to a server hsctl makes for them at a VPS provider, or to the
control plane's VPS. It needs [remote access](remote-access.md) set up first, with NetBird
Cloud or a control plane of your own: a moved app is reached at its VPN name only.

Every command and flag is in the [command reference](commands.md#moving-the-apps-to-another-server).

All of it can be done in the dashboard too, on **Admin → Apps**, in the panel **Move the apps
to another server**: store the token, add and check a machine, make a server at a VPS
provider and delete it again, and move the apps there and back. Each button runs the command
shown on this page.

![The Apps page: an app that runs on another machine says where in its row](screenshots/apps-moved.png)

## What a move does

1. Checks everything that could refuse the move, before anything is touched.
2. Stops the apps where they run, so nothing is written to them on the way, and takes one
   backup of them as they are at that moment.
3. Restores each app's part of that snapshot on the destination and starts it there. Every
   volume is read back and compared with the snapshot file by file (SHA-256). A copy that
   differs is not used.
4. Writes down that the apps now run at the new place. This one write is the move.
5. Points the apps' VPN names at the new place and removes what is left of them at the old
   one.

**Before step 4** the apps are where they were. If anything fails, or you press Ctrl-C, what
was made at the new place is removed and the apps are started again where they ran. Ctrl-C
finishes the step it is in first (copying a large app can take a while): don't close the
terminal before it says how it ended.

**After step 4** the apps are at the new place. If something stops step 5 (the power, the
connection), run the same command again: it sees the apps on record there, finishes what is
left and moves nothing a second time. See [When a move is cut off](#when-a-move-is-cut-off).

Afterwards:

- **The apps are reached at their VPN names**, for example `https://vault.home.example.com`,
  from any device with NetBird on. This keeps working while the homeserver is switched off:
  nothing passes through it.
- **Their addresses on the home network show a page** that says where they went. The
  dashboard's tiles lead to the VPN names.
- **Nothing of them is kept on a server they leave.** Their folders, containers and volumes
  there are removed. On the homeserver the data they left stays, stopped. Nothing uses it
  and no backup takes it: it is replaced when they come back.
- **Updates don't reach them.** `hsctl updates` and the Updates page check and update only
  the apps on the homeserver, and say which apps they skip. Apps on another server keep the
  image versions they were moved with. To update them: move them back, update, move them
  there again.
- **Backups keep covering them.** See [Backups](#backups).

## Before the first move

### 0. Keep the backups in S3 storage

On another server the apps are backed up by that server, every night, also while the
homeserver is switched off. It writes to the same backup repository as the homeserver, so
the repository has to be somewhere both can reach: S3 storage, from any S3-compatible
provider. A repository on a disk of the homeserver, or behind SFTP on the home network,
can't be reached from a server elsewhere, and a move to one is refused until this is done:

```
# the storage's keys, one per line, in .backup-env in the repo (mode 0600):
#   AWS_ACCESS_KEY_ID=…
#   AWS_SECRET_ACCESS_KEY=…
hsctl backup config --repo s3:https://<endpoint>/<bucket>/homeserver
sudo hsctl backup init
sudo hsctl backup run
```

In the dashboard, all on the **Backups** page: set the destination under **Settings**, store
the keys under **S3 storage keys**, then **Initialize repo** and **Back up now**. Until that
is done the Apps page says so, and offers no server to move to.

The snapshots in the old place stay there. Keep it until you no longer need them. See
[Backups](backups.md) for the settings.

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
to make the server, only to move the apps there.

In the dashboard: **Move the apps to another server → Make a server for apps at a VPS provider**,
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
  it: `hsctl server list` says where it was made. Move the apps there as to any machine:
  `sudo hsctl apps move --to media`.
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

The deletion is refused while the apps run there, and nothing forces it. Bring them home
first:

```
sudo hsctl apps move --to homeserver
```

If the server no longer answers, see
[When the other server is gone](#when-the-other-server-is-gone). In the dashboard, a server
that still holds the apps says so, in place of the form that deletes it.

While a server for apps stands, the provider of your own that made it can't be replaced or
removed, and `hsctl uninstall` names it with the command that deletes it.

A server that is registered a second time under another name counts as the same machine: it
isn't deleted while an app is on it under either name.

If `infra/state/` was lost (a homeserver rebuilt from the backups, say), hsctl still knows the
server from `infra/state/apps.json`, but has no Terraform state to change or delete it with.
`hsctl server create` for that name is refused, since it would make a second server: if the
server's firewall has to learn this line's new address, change it in the provider's console.
`hsctl server destroy` then only forgets it, and says so: delete `homeserver-apps-<name>` in the
provider's console, with its address and firewall.

## Move the apps

```
sudo hsctl apps move --to nas          # a machine you registered, or a server hsctl made
sudo hsctl apps move --to vps          # the control plane's VPS
hsctl apps where                       # where they run, and where each name leads
```

In the dashboard: **Admin → Apps → Move the apps to another server**, choose the place, press
**Move the apps**.

The apps are stopped until they run at the new place. How long that takes depends on how
much data they hold: it is backed up, copied over and checked.

An app that is switched off doesn't move, and can't be switched on at home while the others
are away: bring them home, switch it on, and move them again.

Between two servers the apps go by way of the homeserver: bring them home, then move them
to the other one.

## Bring them back

```
sudo hsctl apps move --to homeserver
```

The apps are stopped on the server, backed up as they are there, restored at home and
started. What is on the server is then removed.

## Backups

While the apps run on another server, **that server backs them up itself**, every night at
01:00 UTC, into the same repository the homeserver uses. The
homeserver can be off: nothing about it waits for the homeserver.

- A move puts a small backup job on the server (`docker logs homeserver-backup` there shows
  its runs) and has it open the repository before anything is stopped. A server that can't
  reach the storage is refused as a place to move to.
- The databases get the same care as at home: Vaultwarden is stopped for about a second
  while its database is copied, and Nextcloud's database is dumped.
- Its snapshots look like the homeserver's own and are listed by `hsctl backup list`. Every
  restore of an app and every move works on them. They are a series of their own, kept by
  the same retention policy, which the server applies itself. Once the apps are home again,
  the homeserver's own pruning takes care of what is left of that series.
- **A backup that could not copy a database safely is marked.** If Vaultwarden could not be
  stopped for the copy, or Nextcloud's dump failed, the snapshot is saved with the tag
  `problems`, the server sends the failure notification, and the homeserver's next backup
  ends with an error that says so. A move from that server stops and undoes itself when its
  backup comes out that way: the apps keep running where they were.
- While a move is under way, the server's nightly run waits for it.
- The first backup starts right after the move, so a problem shows the same day.
- **If a backup fails there**, the failure notification (`hsctl backup config --notify-url`)
  is sent from the server, with the server's name in its title.
- The homeserver's own backup leaves these apps out. When it runs and the newest backup
  from the server is more than a day and a half old, it ends with an error that says so,
  and nothing is pruned, by the nightly run or by hand, until that is put right.
- The server opens the repository with a key of its own. The key is taken away when the
  apps leave the server, and when you declare the server gone, so a server that turns up
  again later can't add to the backups. The server also holds the storage's own keys: if a
  server is lost to someone else, change those at your storage provider.
- To set the job up again with the backup settings as they are now (a changed retention or
  notification address), run the move to where the apps are: `sudo hsctl apps move --to <server>`.
- If you change where the backups go while the apps are away, run the move to where they
  are afterwards, so that the server learns of it.

## The data left on the homeserver

After a move away, the apps' data as it was at the move stays in their Docker volumes on the
homeserver. Nothing uses it and no backup takes it. A move home replaces it.

hsctl never deletes it for you. To free the room, once you have seen the apps work at the new
place and the server's first backup has gone through (`hsctl backup list` shows a snapshot
from the server's name):

```
docker volume ls -q | grep -E '^(vaultwarden|nextcloud|stirling|it-tools|imagetools)_'    # look first
docker volume rm <the volumes you want gone>
```

Leave Pi-hole's and Caddy's volumes alone: those run on the homeserver.

## When the other server is gone

If the server the apps run on can't be reached any more and won't come back:

```
sudo hsctl apps move --to homeserver --source-gone
```

Nothing is stopped or backed up there. The apps come home as the last backup that server
took whole has them (or, if it never took one, as the snapshot they were moved there with).
A backup it saved with problems is passed over, and the move says so. **Whatever was written to
them after that snapshot is lost**, so the move says so and asks you to type the server's
name first. In the dashboard: tick **… is gone for good**, move, then type the name it asks
for into **Confirmation word** and move again.

To bring them back as an older snapshot instead, name it from `hsctl backup list`:

```
sudo hsctl apps move --to homeserver --source-gone --snapshot <id>
```

Afterwards the server can be removed or deleted (`hsctl server remove`, `hsctl server
destroy`). Keep it registered if it might come back: when it answers again, the apps may
still be running on it, without their names, and `sudo hsctl apps move --to homeserver`
removes what is left there. Once it is removed, hsctl no longer knows the machine: wipe it
yourself (the folders under `~/homeserver-apps`, one of which holds the storage's keys, and
the apps' Docker volumes).

If the server is only out of reach for now, don't use `--source-gone`: wait, and move the
apps home normally, with their data as it is.

## When a move is cut off

A move that fails or is interrupted with Ctrl-C undoes itself. This section is for a move
that never got to say how it ended: the power went, the terminal was closed, the homeserver
restarted.

`hsctl apps where` says where the apps are on record. That is where they are.

```
sudo hsctl apps move --to <that place>
```

makes everything match the record: it starts the apps there if they are stopped, points
their names there, and removes what the cut-off move left anywhere else. It takes no backup
and restores nothing, and can be run as often as it takes.

- **Cut off before the move was written down**: the apps are on record where they were,
  possibly stopped, and part of them may stand at the new place. Run the command for the
  place they were at to put that back, or simply run the move again: it clears what the
  first attempt left and starts over.
- **Cut off after the move was written down**: the apps are on record at the new place and
  run there. Run the command for the new place to finish the names and the cleaning up.

hsctl only ever removes, on another machine, what it put there itself. A folder, container
or volume with an app's name that hsctl didn't make stops a move before anything is touched.

## Limits

- Pi-hole stays on the home network.
- The apps are all on the homeserver or all on one other machine, never spread out.
- No snapshot can be chosen for a move, except with `--source-gone`: it always takes the
  apps as they are now. Older data
  comes from a [restore](restore.md) on the homeserver.
- The control plane can't leave its VPS, and the VPS can't be deleted, while an app is on it.
- A server hsctl made is deleted (`server destroy`), never only removed.
  Switching between NetBird Cloud and your own control plane is refused while any app is
  away.
- Setting a server's backup job up again (any `apps move`, also one to where the apps
  already are) holds that server's nightly backup while it does. Two things follow:
  - If the setup fails, the job that was there keeps waiting, for up to six hours. Run the
    same command again once the cause is fixed; it lets the backup go on.
  - If the setup runs across 01:00 UTC, that night's backup on the server is skipped, and
    the next one is the night after. To take one right away, on that server:
    `docker exec homeserver-backup sh /job/backup.sh once`.
- `hsctl down --volumes` doesn't delete the copy of an away app's data at home.
  `hsctl uninstall --data` does, and neither removes anything on the other servers: bring
  the apps home first.
