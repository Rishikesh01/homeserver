# Adding an app

How to add your own service to the stack: a compose folder, a Caddy site on a new HTTPS
port, and a tile on the dashboard. For people comfortable editing compose files and
rebuilding `hsctl`. Try it in the [sandbox](../sandbox/README.md) before a live server
(`make sandbox`).

The example adds an app called `myapp` on port `8451`.

## 1. The service

Create `myapp/docker-compose.yml`. Copy the network stanza from an existing service;
[`it-tools/docker-compose.yml`](../it-tools/docker-compose.yml) is the smallest.

```yaml
services:
  myapp:
    image: vendor/myapp:1.2.3     # pin an exact version
    container_name: myapp
    restart: unless-stopped
    # No published port: Caddy reaches it over the shared "edge" network as myapp:80.
    networks:
      - edge

networks:
  edge:
    external: true
    name: homeserver-edge
```

> [!WARNING]
> Do **not** publish the app's HTTP port. Caddy reaches it by container name over
> `homeserver-edge`, which is what keeps every app HTTPS-only and off the LAN.

## 2. The Caddy site

In [`caddy/Caddyfile`](../caddy/Caddyfile), add an HTTPS site on a new port, following the
existing blocks:

```caddyfile
{$SERVER_IP}:{$MYAPP_HTTPS} {
	bind 0.0.0.0
	tls internal
	import app_offline
	reverse_proxy {$MYAPP_UPSTREAM}
}
```

`import app_offline` shows the "this app isn't running" page while the app is switched off
or still starting.

Then, in [`caddy/docker-compose.yml`](../caddy/docker-compose.yml):

| Add | Line |
|---|---|
| The published port | `"${MYAPP_HTTPS:-8451}:${MYAPP_HTTPS:-8451}"` |
| The upstream's default | `MYAPP_UPSTREAM: ${MYAPP_UPSTREAM:-myapp:80}` |
| The port variable | `MYAPP_HTTPS: ${MYAPP_HTTPS:-8451}` |

Pick a port nothing else uses: `8443` to `8448` are the shipped apps, and `8449` and `8450`
belong to NetBird's control plane when [remote access](remote-access.md) runs it on this
server.

Finally, add the `MYAPP_HTTPS` line to the `caddy/.env` defaults in
[`hsctl/internal/provision/provision.go`](../hsctl/internal/provision/provision.go), so a
fresh `hsctl setup` writes it too.

## 3. The tile

Add an entry to [`services.json`](../services.json) with that port:

```json
{ "key": "myapp", "name": "My app", "icon": "🧩", "desc": "What it does", "https_port": 8451, "dir": "myapp" }
```

The dashboard reads this file on each load, so the tile appears without a rebuild. The
fields are described in [Configuration](configuration.md#dashboard-tiles-servicesjson).

## 4. Tell hsctl about it

In [`hsctl/internal/layout/layout.go`](../hsctl/internal/layout/layout.go):

| Add | To | So that |
|---|---|---|
| The app's folder | `Services`, before `caddy` | `hsctl up` starts it before the proxy, it can be switched on and off, and its volumes are in the backups |
| Its container name | `ContainerFilters` and `Containers` | `hsctl status`, the Overview page and `hsctl uninstall` know it |
| Its folder | `ComposeProjects` | Its volumes are recognised |

Then rebuild and start:

```bash
make -C hsctl install
hsctl up
```

## 5. Optional: a name over the VPN

The app is now on the home network. It gets no name under
[remote access](remote-access.md) by itself. For that, add a `handle` block for it to
[`caddy/vpn.caddy`](../caddy/vpn.caddy) and its name to `VPNHosts` in `layout.go`.

---

See also: [How it works](how-it-works.md) · [Configuration](configuration.md) ·
[CONTRIBUTING.md](../CONTRIBUTING.md) to send the app upstream · [Docs index](README.md)
