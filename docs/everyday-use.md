# Everyday use

Starting and stopping the stack, switching apps on and off, updating them, and using Pi-hole
for the whole network. For whoever runs the server, after
[setup](setup.md). Every task here can be done in the dashboard or in a terminal; both do
the same thing.

## Start, stop, check

| To | Dashboard | Terminal |
|---|---|---|
| See what is running | **Overview** | `hsctl status` |
| Start everything | Overview → **Start all** | `hsctl up` |
| Restart the apps | Overview → **Restart apps** | `hsctl restart` |
| Stop the apps, keep the dashboard reachable | Overview → **Stop apps** | `hsctl down --keep-proxy` |
| Stop everything, Caddy included | — | `hsctl down` |
| Power the server off | Overview → **Shut down server** | — |

- `hsctl up` carries on past an app that fails to start, so the rest of the stack and Caddy
  still come up. It lists what didn't start at the end.
- *Stop apps* and *Restart apps* never stop Caddy, so the dashboard stays reachable to start
  them again. Stopped apps stay stopped, even after a reboot, until you start them.
- After a reboot, everything that was running starts again by itself.
- `hsctl down` also stops this server's VPN client and a control plane that runs here, so
  devices away from home lose access until `hsctl up`. *Stop apps* leaves both running.

## Switch an app on or off

**Admin → Apps** has a switch per app. In a terminal:

```bash
hsctl apps                     # list the apps and their state
hsctl apps disable stirling    # stop it and hide its tile
hsctl apps enable stirling     # start it again
```

![The Apps page](screenshots/apps-enable-disable.png)

Off means the app's containers are stopped, `hsctl up` skips it, and its tile leaves the home
page. Its data and its `.env` are kept, so switching it back on loses nothing. Anyone opening
its address meanwhile gets a "this app isn't running" page that links back to the dashboard.
Caddy and the dashboard can't be switched off.

The names are the app folders: `vaultwarden`, `nextcloud`, `pihole`, `stirling`, `it-tools`,
`imagetools`. The choice is saved as `DISABLED_APPS` in `setup.conf`.

## See the logins again

```bash
hsctl secrets show     # the Nextcloud, Pi-hole and dashboard logins, and the backup password
```

The same is in **Command Center → Show logins**. The Vaultwarden admin token is stored only
as a hash and can't be shown; make a new one with `hsctl secrets rotate-vw-admin`. Changing
passwords: [Security](security.md#changing-passwords).

## Update the apps

Updates are yours to schedule. Nothing changes until you apply it.

1. **Check.** Open **Admin → Updates** and press *Check for updates*, or run `hsctl updates`.
   Each app's installed image is compared with its registry. Nothing is downloaded or
   restarted. This needs `docker buildx` (`sudo apt-get install -y docker-buildx-plugin`).
2. **Apply the routine ones.** Press *Apply all routine updates*, or:

   ```bash
   hsctl updates --apply all             # every new patch or minor version
   hsctl updates --apply nextcloud-app   # one app, by container name
   ```

   Both ask first (`--yes` skips the question), download the new image and restart that app.
3. **Apply a major upgrade one app at a time.** A new Nextcloud or Postgres generation is
   never part of "all": it is listed, and applied with its own *Update* button or
   `hsctl updates --apply <container>`. Try it in the [sandbox](../sandbox/README.md) first,
   and take a [backup](backups.md).

![The Updates page](screenshots/updates.png)

> [!WARNING]
> A Postgres major version needs its data migrated. Don't apply one in place: hsctl marks it
> as a major upgrade and asks, but doesn't refuse.

The new version is recorded in that app's `.env`; the tracked compose files are never edited.

Also:

- **`hsctl images`** (the *Check app compatibility* card) asks each registry which processor
  types every pinned image publishes, and confirms the whole stack runs on both amd64 and
  arm64, this machine included. It downloads nothing.
- **Keep the OS patched**: `sudo apt update && sudo apt upgrade`. `restic` is best held at
  one version: see [Backups](backups.md#prove-it-works).
- **hsctl itself**, on a source checkout: `make -C hsctl install` builds and installs the
  newer version and restarts the dashboard.

## Pi-hole for the whole network

Pi-hole blocks ads for any device that uses it as its DNS server. It is optional: nothing on
your network uses it until you point a device at it.

| Scope | How |
|---|---|
| One device | Set that device's DNS server to `HOST` ([ONBOARDING.md](../ONBOARDING.md), step 4) |
| Every device | In the router's DHCP settings, set **Primary DNS** to `HOST` and leave Secondary blank. Keep the server's DHCP reservation |

> [!WARNING]
> With the router pointing at it, Pi-hole is the only DNS on the LAN. If the server is down,
> the LAN loses DNS until you clear that field. Don't add a public "secondary": devices query
> both at random, so blocking leaks.

If the server is on Wi-Fi, switch off "client isolation" or "AP isolation" on the router, or
other devices can't reach it. Port 53 already in use:
[Troubleshooting](troubleshooting.md#pi-hole-doesnt-start-port-53).

## Tab completion

```bash
source <(hsctl completion bash)        # this session (also zsh, fish)
hsctl completion bash | sudo tee /etc/bash_completion.d/hsctl >/dev/null   # for good
```

---

See also: [The dashboard](dashboard.md) · [Command reference](commands.md) ·
[Uninstalling](uninstall.md) · [Docs index](README.md)
