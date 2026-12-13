# Troubleshooting

What to do when something doesn't work, by symptom. For whoever runs the server. Most of
hsctl's errors already say what to run; this page collects them and adds the cases where
nothing prints an error.

## Look first

```bash
hsctl status                  # every container, stopped ones included
docker logs <container>       # one app's own log, e.g. docker logs caddy
journalctl -u hsctl-ui        # the dashboard's log
hsctl controlplane status     # remote access: where it runs, and whether this server is connected
hsctl vpn                     # remote access: every app name's certificate, and public DNS
```

The dashboard's **Overview** page shows the same container list, and the last backup's
state.

## On the home network

### The browser warns about the certificate, or the Bitwarden or Nextcloud app won't connect

The device doesn't trust the server's certificate authority (CA) yet.

1. On that device, open `http://HOST/` (plain `http`) and download `homeserver-ca.crt`.
2. Install it as a trusted CA: [ONBOARDING.md](../ONBOARDING.md), step 1. On iPhone, also
   switch it on under *Certificate Trust Settings*. Firefox, and Chrome on Linux, keep their
   own list and need it imported there.

If it worked before and stopped:

| Cause | Fix |
|---|---|
| The server's IP address changed. The certificates are issued for the IP | `hsctl setup --server-ip <new IP>`, then `hsctl up` ([details](configuration.md#moving-to-a-new-ip-address)) |
| Caddy's data was deleted (`hsctl down --volumes` without `--keep-proxy`), so it made a new CA | Install the new certificate on each device |

### An app shows "This app isn't running right now"

Caddy is up but the app behind it isn't. It may be switched off (**Admin → Apps**), still
starting, or failing. Check `hsctl status`, then `docker logs <container>`. `hsctl up` starts
what is switched on and lists what didn't start.

### Pi-hole doesn't start (port 53)

`hsctl up` reports that Pi-hole didn't start and carries on with everything else. Something
else on the server already holds port 53: usually `systemd-resolved`'s stub, or a libvirt or
LXC `dnsmasq`.

```bash
sudo ss -tulpn | grep ':53 '                          # see what holds it
hsctl setup --pihole-dns-bind <the server's LAN IP>   # bind Pi-hole to the LAN address only
hsctl up
```

Or switch Pi-hole off: `hsctl apps disable pihole`. Nothing else depends on it; devices only
use it if you point them at it.

### Devices lost internet names (DNS) when the server went down

Your router hands out the server as the only DNS server
([Pi-hole for the whole network](everyday-use.md#pi-hole-for-the-whole-network)). Clear the
router's Primary DNS field until the server is back. On a single device, set DNS back to
automatic.

### Other devices can't reach the server at all

- The server is on Wi-Fi and the router has "client isolation" or "AP isolation" on.
  Switch it off, or use a cable.
- The server's address changed. Give it a DHCP reservation in the router.

### Docker isn't usable

hsctl prints one of these and stops:

| Message | Fix |
|---|---|
| `Docker isn't installed` | `curl -fsSL https://get.docker.com \| sh` |
| `Docker isn't running` | `sudo systemctl start docker` |
| `Docker refused this user` | The message says which: add yourself to the `docker` group (`sudo usermod -aG docker $USER`) and log out and back in, or, if you are already in it, just log out and back in |

### "another hsctl operation is running"

One state-changing operation runs at a time: a backup, a restore, a dashboard job or a
terminal command. The message names what is running. Try again once it finishes.

### hsctl says it can't read one of its files

An older hsctl run as root left the file owned by root. hsctl names the file and the `chown`
that fixes it. Any `sudo hsctl …` command also hands such files back to the repo's owner.

### You lost the dashboard password

On the server: `hsctl secrets show` prints it, and `hsctl secrets set-ui-password` sets a new
one. After a few wrong tries in a row the sign-in locks that client out for a while, up to
15 minutes.

## Backups

### The dashboard says the backup is overdue

The last completed backup is more than 36 hours old. The Backups page shows the last failed
attempt and its error. Run one by hand to see it happen: `sudo hsctl backup run`. The usual
causes are the next three.

### "backup disk is NOT mounted" or "backup disk path … is missing"

The [disk guard](backups.md#the-disk-guard) stopped the backup from landing on the system
disk. Mount the disk: the dashboard's **Drives** page has a *Mount for backups* button, or
`sudo mount /dev/<disk> <path>`. Mounts made on the Drives page last until reboot; to mount
at boot, add an `/etc/fstab` line for the disk with the `nofail` option.

### "a backup repository already exists … but .restic-password is missing"

hsctl won't make a new password that can't open your backups. Put the saved one back:
`hsctl backup config --password -`, or the Backups page's **Backup password**.

If the message is instead that the password "doesn't open the backups", it isn't the one
they were made with.

### "there's no backup repository … yet"

Create it once: `sudo hsctl backup init`.

### "needs root"

`backup run`, `backup verify` and `backup restore --into-volumes` read or write Docker's
volume files. Run them with `sudo`.

### `backup verify` fails on the restic version

The installed restic differs from the one recorded with `--pin-restic`, usually after a
system upgrade. If the change is one you want, record the new version with
`sudo hsctl backup config --pin-restic` and run `verify` again. To stop restic changing:
`sudo apt-mark hold restic`.

### The replica can't be opened

`can't open the replica …` means the off-site copy exists but the host is unreachable or
the password differs. It is never re-created. For `sftp:`, check **root's** SSH access:
`sudo ssh user@nas` ([credentials](backups.md#credentials-for-a-remote-destination)).

### A restore failed part-way

The output says which volumes were and weren't put back, and Caddy is started so the
dashboard is reachable. The snapshot is untouched: fix the cause and run the restore again.
If the dashboard's progress page stops updating for several minutes, check on the server:
`hsctl status` and `journalctl -u hsctl-ui`.

## Remote access

Start with the Remote access page, which says what needs attention, or with
`hsctl controlplane status` and `hsctl vpn`.

### The app names don't resolve on a phone or laptop

The page won't load and the browser says the site can't be found. The names exist only in
NetBird's DNS, so work through these on the device:

| Check | Why |
|---|---|
| NetBird is switched on and connected | Off the VPN the names don't exist at all |
| The person is in the group `family` | Only that group is given the app names and allowed to reach the server. The owner login hsctl created is in it. At NetBird Cloud you add people yourself: *Team → Users → auto-assigned groups* |
| **Android: Private DNS** is set to *Automatic* or *Off* | With a provider hostname set there, Android sends every lookup to that provider and never asks NetBird |
| No other VPN app is active | Phones run one VPN at a time. Another one being on means NetBird isn't |
| The app names are being served | `hsctl vpn` on the server. "VPN mode is off" means run `hsctl vpn enable` |

### The app names don't resolve on the server itself

This is by design. The server's NetBird client runs with DNS switched off
(`NB_DISABLE_DNS`), so the server's own name lookups never depend on the VPN. `curl
https://cloud.home.example.com` on the server fails to resolve even when everything works.

To test a name from the server, tell `curl` the address instead of looking it up. Use this
server's VPN address from `hsctl controlplane status`:

```bash
curl -sS -o /dev/null -w '%{http_code}\n' \
  --resolve cloud.home.example.com:443:100.x.y.z https://cloud.home.example.com/
```

`hsctl vpn` checks every name's certificate the same way, without DNS.

### A name resolves but the certificate is wrong or missing

`hsctl vpn` prints one line per name:

| It says | Meaning and fix |
|---|---|
| `no certificate yet … Caddy may still be getting it` | The first certificate takes a minute or two. If it stays, read `docker logs caddy`: usually the Cloudflare token lacks *Zone → Zone → Read* or *Zone → DNS → Edit* on the zone |
| `not from a public CA` | Caddy is serving its own CA's certificate for the name. Devices won't trust it. Read `docker logs caddy` |
| `EXPIRES in N days` | Caddy renews 30 days ahead, so renewal is failing. Read `docker logs caddy` |
| `LEAKS: <addresses>` | Public DNS answers for the name, which gives away what runs here. Remove the record. Often a wildcard (`*.example.com`) in the parent zone is what answers |

### The server shows "NOT connected"

`hsctl controlplane status` and the Remote access page say why:

| It says | Fix |
|---|---|
| `the control plane doesn't answer` | A control plane of your own is stopped or unreachable. Start it: `hsctl controlplane up`. On a VPS, check the VPS is running at the provider |
| `unknown (its client didn't answer)` | This server's VPN client isn't running. `hsctl up` starts it; `docker logs netbird-client` says why it stopped |
| The server was removed in NetBird's dashboard, or lost its identity | `hsctl vpn join` gives it a new place on the VPN. The apps are unreachable from outside for a minute, and its VPN address may change |

`hsctl down` stops the VPN client and a control plane on this server along with everything
else. `hsctl up` brings them back.

### The control plane can't be reached from the internet (on this server)

Setup or a move ends with `<name> doesn't answer from the internet with a public
certificate`. The control plane runs here, but the outside world can't get to it.

1. On the router, forward TCP 443 to `<server-ip>:8449` and UDP 3478 to `<server-ip>:3478`.
2. Make sure the router lets the server reach its own public address (NAT loopback).
3. Run `hsctl controlplane setup` again.

If your internet provider puts you behind CGNAT (no public IPv4 address of your own), the
control plane can't run on this server. Use a VPS or NetBird Cloud instead.

### "public DNS still doesn't give … for …"

The public record for the control plane's name hasn't appeared. Check the record at
Cloudflare, then finish with `hsctl controlplane setup`.

### Setup stopped half-way

Run `hsctl controlplane setup` again. It creates what is missing and leaves alone what is
already right. Until a setup has finished once you can also choose another place for the
control plane: run it with a different `--on`. `hsctl controlplane status` says when a setup
never finished. Specific stops:

| Message | Fix |
|---|---|
| `missing: the keys for …` or `missing: …` | Store what it names: the Remote access page, or `hsctl infra token <name> --file <file>` |
| `VPS_REGION … isn't one of …'s regions` | Pick one from the list it prints (`hsctl infra providers`) |
| It stops and names something to type | The run would delete or replace something. Type the name when asked, or pass `--confirm <name>` |
| `this control plane already has an owner, and hsctl has no token that it accepts` | Sign in to NetBird's admin dashboard as the owner (`hsctl secrets show` prints that login), create an access token and store it: `hsctl infra token netbird --file <file>`. A setup that never finished doesn't stop here: it starts the control plane afresh by itself |
| It asks you to type `rename-control-plane` | The control plane's public name (`--domain`, or the name field in the dashboard) differs from the one it was set up with. Under a new name every phone and laptop loses the VPN until its NetBird client is given the new address by hand. If that is what you want, pass `--confirm rename-control-plane`; hsctl re-points this server and the VPS. Apps on other servers have to be brought home first |
| It asks you to type `delete-control-plane` | A setup that never finished is about to start the control plane afresh, which deletes its database: every device, user and key. If devices have joined it, don't: sign in as the owner, create an access token and store it with `hsctl infra token netbird --file <file>`, then run setup again. If nothing has joined, pass `--confirm delete-control-plane` |
| `… isn't changed in one step` | The region or plan of a server that stands can't be changed: it would replace the server and everything on it. Move the control plane to this server or another provider, delete the old server, then move back (see [Move the control plane](remote-access-move.md)) |
| It refuses because the control plane's encryption key is missing | `controlplane/.env` is gone (an uninstall, a fresh checkout) while the control plane's database is still there. A new key would make that database unreadable. Put `controlplane/.env` back from a backup, or for a control plane on a VPS copy it from `~/homeserver/controlplane/.env` on that server |
| `the server at … still holds an app` during setup, up, down or a move | The change would replace or delete the VPS while an app runs on it or left its old copy there. Bring the app home (`sudo hsctl apps move <app> --to homeserver`) and delete its old copy first |
| `… couldn't be planned in the zone …, so no server was made` | The Cloudflare token or the zone is wrong. Nothing was created. Fix what the message names and run setup again |
| `The setup didn't finish … A server was made at …` | The server costs money while it stands. Fix what the error names and run setup again, or delete the server: `hsctl infra destroy <provider>` |
| `the setup on a VPS at … never finished, but a server was made there` | You chose another place while that server still stands. Delete it first: `hsctl infra destroy <provider>` |
| `This line's public address changed from … to …` (a backup's problem, `hsctl controlplane status`, the Remote access page) | Your internet provider gave your line another address, and the VPS only accepts SSH from the old one. Run `hsctl controlplane setup`: it tells the server's firewall the new address and changes nothing else. Until then the control plane on the VPS is not freshly backed up |
| It waits at `reaching the server at … over SSH` and then fails | The server only accepts SSH from your home line's public address. If your internet provider changed that address, run `hsctl controlplane setup`: it brings the server's firewall up to date |
| `… got no VPN address within …` | The server's client didn't join. Read `docker logs netbird-client`, then run setup again |
| `a server hsctl made earlier still stands at …, and nothing uses it` | Delete it first: `hsctl infra destroy <provider>` |

### `vpn enable` failed

`hsctl vpn enable` downloads VPN mode's Caddy and has it check the new configuration
**before** Caddy restarts, because Caddy refuses a configuration it can't fully load and
would take the LAN sites down with it. If anything fails, every file goes back as it was
and the message ends with `nothing was changed: LAN access is as it was`.

- `VPN mode needs a Cloudflare API token …`: give one with `--token-file`, with *Zone →
  Zone → Read* and *Zone → DNS → Edit* on the zone.
- `Caddy can't load the VPN configuration: …`: the lines after it are Caddy's own error.
- `Caddy didn't restart … went back to LAN mode`: the LAN sites are back as they were. Read
  `docker logs caddy` for the reason.

### A move stopped half-way

What to do depends on where it stopped. The error says which.

| It stopped | State | Do |
|---|---|---|
| `the backup before the move failed, so nothing was moved` | Nothing changed | Fix the backup ([above](#backups)), then move again |
| `the control plane isn't answering where it runs now` | Nothing changed | Start it (`hsctl controlplane up`), then move again |
| `the control plane's old copy from the last move is still kept` | Nothing changed | Delete the old copy with the command it prints (`hsctl controlplane remove-old --confirm <name>`), or move back to it |
| An error followed by `The control plane is stopped. Its data on … is untouched` | The control plane is down. The old place still has everything | Run `hsctl controlplane up` to start it where it was. The move can be run again once it is up |
| `interrupted`, after Ctrl-C | Before the control plane was stopped: nothing changed. After: the new place was stopped again and the message ends like the row above. Run `hsctl controlplane up` |
| The VPS can't be reached (`If that server is gone or stays out of reach …`) | Go back to the copy kept from the last move without it: `hsctl controlplane rollback --unreachable`. With no copy kept, the control plane is lost with the server: `hsctl infra destroy <provider>`, then set up again |
| The error ends with `A server was made at …` | A new VPS exists and costs money. Run the move again to use it, or delete it: `hsctl infra destroy <provider>` |
| `A move of the control plane was cut off while it was being recorded` (any command, after the power failed or hsctl was killed at the end of a move) | The control plane had already started at the new place. hsctl finished the record by itself: the settings name the new place, and the old place is kept as the old copy | Run `hsctl controlplane setup` to finish what was left (the public DNS record, NetBird's configuration, Caddy's route). To go back instead: `hsctl controlplane rollback` |
| After the switch: `public DNS still doesn't give …`, or `… doesn't answer … with a public certificate` | The control plane runs at the new place and the settings say so. The old place is still kept | Fix what the message names, then run `hsctl controlplane setup` to finish. If it can't be fixed (this server is behind CGNAT), go back to the old place: `hsctl controlplane rollback` |

Devices keep the direct tunnels they already have during all of this. New connections wait,
and connections that go through the relay drop until the control plane is back.

### A VPS is still costing money

- After a move, or a rebuild to NetBird Cloud, the old VPS is kept until you delete it:
  `hsctl controlplane remove-old`.
- A setup or a move that failed after making a server leaves it standing.
  `hsctl controlplane status` names a server nothing uses: `hsctl infra destroy <provider>`.
- Before uninstalling: `hsctl infra destroy <provider>` and `hsctl infra destroy dns`
  ([Tearing it down](remote-access-move.md#tearing-it-down)).
- If `infra/state/` was lost, hsctl no longer knows the VPS. Delete it at the provider, and
  the DNS record at Cloudflare, by hand.

---

See also: [How it works](how-it-works.md) · [Command reference](commands.md) ·
[Docs index](README.md)
