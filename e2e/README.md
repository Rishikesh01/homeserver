# The end-to-end rig

A pretend world on one machine in which `hsctl` does remote access and app moves for real:
a homeserver, two other servers, a phone, and stand-ins for Cloudflare, Let's Encrypt,
AWS and S3 storage. For whoever changes `hsctl`, the compose files or the Terraform roots and wants to see
the whole thing work, without a cloud account, a domain or a second machine.

Everything is Docker containers, networks and volumes named `e2e-*` on this machine. Nothing
is installed on the host, and the host's network, resolver and firewall are not touched.

## Run it

You need Docker with compose, Go (the version `hsctl` builds with), git and make.

```sh
make e2e                      # build the rig from nothing, run every scenario
make e2e SCENARIO=move-app    # one scenario
make e2e-up                   # the rig only, nothing configured, to poke around
make e2e-down                 # stop it: containers and networks go, downloaded images stay
make e2e-purge                # remove everything it made
```

`make e2e` prints one line per check, stops at the first that fails, and ends with a summary.
It exits non-zero when a check failed. (A check whose failing doesn't keep a scenario from
showing the rest prints `NOT`, and the scenario fails for it at its end.) While a check waits for something it says what for
and for how long, every 15 seconds. The rig is left running either way, so a failure can be
looked at.

Each machine has its own Docker, and its downloaded images are kept in a volume
(`e2e-home-data`, `e2e-vps-data`, `e2e-vps2-data`) that `make e2e-down` leaves and
`make e2e-purge` deletes. `make e2e-up` on a rig that is up changes nothing and takes a
second. `make e2e KEEP=1 SCENARIO=…` runs a scenario on the rig that is up, as it is,
instead of building it again.

How long it takes, measured on a 12-core machine:

| Run | Time |
|---|---|
| `make e2e`, images cached (any run after the first, also after `make e2e-down`) | 13m45s: rig 13s, base 1m03s, `remote-access` 3m03s, `move-app` 9m22s |
| `make e2e` for the first time, or after `make e2e-purge` | about 17 minutes: the same, plus the downloads (base alone took 3m56s instead of 1m03s) |
| `make e2e KEEP=1 SCENARIO=move-app` | about 9m30s |
| `make e2e KEEP=1 SCENARIO=remote-access` | 1m45s on a rig where remote access is set up already |
| `make e2e SLOW=1` | `remote-access` takes 13m10s instead of 3m03s |

`make e2e SLOW=1` also waits for what takes minutes by nature: after the control plane
moves, the phone is told nothing and has to notice by itself. NetBird's client keeps the old
address for some minutes; by default the scenario turns the phone's VPN off and on instead,
as a person would.

If something on your machine is in the way:

| Variable | What it is | Default |
|---|---|---|
| `E2E_LAN_SUBNET` | The pretend home network, a /24 | `10.77.0.0/24` |
| `E2E_DASH_PORT` | The homeserver's dashboard on this machine's localhost; `none` for no port | `18089` |

The pretend internet is `203.0.113.0/24`, a range reserved for documentation. It can't be
changed: the pretend AWS hands out the VPS's address from it.

## What is in it

| Container | Address | What it is |
|---|---|---|
| `e2e-home` | `10.77.0.5`, `203.0.113.10` | The homeserver: the repo's sandbox image with the working tree's `hsctl`, its own Docker, a disk to copy a backup to at `/mnt/backup` |
| `e2e-vps` | `203.0.113.101` | The VPS the pretend AWS "creates": a machine with SSH (user `ubuntu`) and Docker |
| `e2e-vps2` | `203.0.113.102` | "mybox", a machine of the operator's own, the same kind |
| `e2e-phone` | `203.0.113.50` | NetBird's own client, joined as a person's device |
| `e2e-stub` | `203.0.113.53` | Public DNS for the zone `homelab.test`, a pretend Cloudflare API, Let's Encrypt's names in front of Pebble, AWS's names in front of floci ([tools/stub](tools/stub/main.go)). Also "anyone on the internet": a machine that is not on the VPN |
| `e2e-pebble` | `203.0.113.14` | [Pebble](https://github.com/letsencrypt/pebble), Let's Encrypt's test ACME server |
| `e2e-floci` | `203.0.113.66` | floci, a pretend AWS (Lightsail) |
| `e2e-s3` | `203.0.113.67` | S3 storage for the backups, which the homeserver and both servers reach: floci again (the same image), keeping what it is given on its disk. The repository is `s3:http://203.0.113.67:4566/e2e-backups/homeserver` |

The control plane is `netbird.homelab.test`; the apps are `vault.home.homelab.test`,
`cloud.home.homelab.test` and so on.

How the pretending is done, all inside the containers:

- Each machine sends the public resolvers, and `1.1.1.1`'s "what is my address" page, to the
  stub ([conf/hijack.sh](conf/hijack.sh)).
- The containers that talk to Let's Encrypt or Cloudflare are handed a CA bundle with the
  test roots, through compose overrides ([conf/overrides](conf/overrides)). `hsctl` and the
  compose files it runs are the unchanged ones.
- Credentials are random, made at the start of a run into `e2e/_run/secrets.env`. The stub
  accepts any token.

## The scenarios

Scripts in [scenarios/](scenarios), made of checks ([lib.sh](lib.sh)): a command that has to
succeed, to fail, or to say something. Before them, [base.sh](base.sh) brings the stack up,
puts fake data in Vaultwarden, Nextcloud and Pi-hole, and sets up backups in the S3 storage.

| Scenario | What it shows |
|---|---|
| `everyday` | The ordinary life of an install, with nothing going wrong: remote access set up, a phone joins, the apps move together to a machine of your own, are used from the phone and backed up by that machine itself, the latest backup is copied to a disk, the apps come home with what was written while away, the same to the VPS and back, a snapshot is put back, the control plane moves home and back. After every step the apps' names lead to where they run, the phone opens them with everything written so far, and the homeserver's own backup passes |
| `remote-access` | The control plane set up on the VPS. The phone joins and opens the apps at their VPN names with a trusted certificate. The control plane moves to the homeserver and back, and the phone keeps its place |
| `move-app` | The apps move to "mybox" and to the VPS, and back; Pi-hole stays. What a move needs (a registered server, the backups in S3 storage, a token for other servers) and what is refused, who can reach what, what is refused while the apps are away, the same command again when they are there already, the homeserver off while the server goes on backing them up, a server that reboots |
| `move-safety` | What a move must not cost when it is cut off or its server is lost: a move killed before it was written down (the apps are put back, or the same move again goes through) and after (the same command finishes it, to the server and home); a server's backup that couldn't copy a database safely is marked and no move rests on it; with the server gone the apps come home as its last whole backup has them (`--source-gone`), its key for the backups is taken away, and what is left on it when it turns up again is removed |
| `controlplane-backup` | A backup fetches the control plane's database from the VPS; the VPS loses it and `controlplane restore` puts it back without the phone joining again; a backup that can't reach the VPS keeps the last copy; hsctl's SSH key is shown, rotated (with one server off) and put back |

The data check logs in to the vault as a Bitwarden client does and decrypts every login, so
it shows the data arrived whole, not just that a page loads
([tools/probe](tools/probe/main.go)).

A scenario can be run again on a rig that was used: it finds what earlier runs left and
carries on.

## What it cannot prove

- That the real Cloudflare, Let's Encrypt, AWS or DigitalOcean accept what `hsctl` sends
  them. The stand-ins accept any credential and implement only what is used.
- Anything about a real network: NAT, CGNAT, a home router's port forward, a provider's
  firewall. Every machine here reaches every other directly.
- NetBird's apps on a real phone, or signing in as a person: the phone joins with a setup key.
- Real reboots. A server "reboots" by its container being restarted.
- A night passing. A server's nightly backup is run by hand, and nothing shows the
  homeserver's backup complaining after 36 hours without one.
- A real S3 provider: the storage accepts any key.
- Timing. Certificates arrive in seconds here; the real ones take a minute or two.

## Look inside

```sh
docker exec -it -w /repo e2e-home bash        # the homeserver; hsctl is on the PATH
docker exec -it e2e-vps2 sh                   # mybox; `docker ps` shows what hsctl put there
docker exec e2e-vps2 docker logs homeserver-backup   # its own backup of the apps, while they run there
docker exec -it e2e-vps sh                    # the VPS
docker exec e2e-phone netbird status          # the phone
docker exec e2e-phone /e2e-bin/probe http https://vault.home.homelab.test/
```

The dashboard is at `http://127.0.0.1:18089/`, user `admin`; the password is `UI_PASS` in
`e2e/_run/secrets.env`.

With the rig up, `e2e/deploy.sh` builds `hsctl` again and puts it, and the repo's files, into
the homeserver.

Each part's output is in `e2e/_run/logs/<part>.log`, and the full output of each long `hsctl`
command in `e2e/_run/logs/<scenario>/`.

## Clean up

```sh
make e2e-down
make e2e-purge
```

`make e2e-down` removes every container and network that carries the rig's label. `make e2e-purge` also
removes its volumes, the image it built, and `e2e/_run`. Nothing else on the machine is
touched.

## Files

| Path | What it is |
|---|---|
| `run.sh`, `up.sh`, `down.sh`, `base.sh`, `deploy.sh` | What the make targets run |
| `lib.sh` | Names, addresses, and the checks |
| `scenarios/` | One script per scenario; `_remote.sh` and `_moves.sh` are shared steps |
| `conf/` | What is mounted into the machines: their start scripts, Pebble's settings, the compose overrides |
| `tools/` | A Go module of its own: the stub and the probe. Not part of `hsctl` |
| `_run/` | Made by a run, git-ignored: built tools, credentials, logs |
