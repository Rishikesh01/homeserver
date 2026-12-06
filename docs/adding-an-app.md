# Adding an app to the dashboard

The stack is deliberately simple to extend: a service is a folder with a compose file, a Caddy
block on a new HTTPS port, and a tile in `services.json`.

## 1. The service

Create `myapp/docker-compose.yml` with `container_name: myapp` and the shared edge network.
Copy the network stanza from an existing service — e.g. [`it-tools/docker-compose.yml`](../it-tools/docker-compose.yml),
which is the smallest one:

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

Do **not** publish its HTTP port. Caddy reaches it by container name over `homeserver-edge`,
so it never touches the LAN — that's what keeps every app HTTPS-only.

## 2. The Caddy block

In [`caddy/Caddyfile`](../caddy/Caddyfile), add an HTTPS site on a new port, following the
pattern of the existing blocks:

```caddyfile
{$SERVER_IP}:{$MYAPP_HTTPS} {
	bind 0.0.0.0
	tls internal
	import app_offline
	reverse_proxy {$MYAPP_UPSTREAM}
}
```

Then, in [`caddy/docker-compose.yml`](../caddy/docker-compose.yml):

- publish the port — `"${MYAPP_HTTPS:-8451}:${MYAPP_HTTPS:-8451}"`,
- add the upstream default — `MYAPP_UPSTREAM: ${MYAPP_UPSTREAM:-myapp:80}`,
- add the port variable — `MYAPP_HTTPS: ${MYAPP_HTTPS:-8451}`.

Pick a port nothing else uses: `8443`–`8448` are the shipped apps, and `8449` and `8450` belong
to NetBird's control plane when [remote access](remote-access.md) runs it on this server.
`import app_offline` shows the "this app isn't running" page while the app is switched off or
still starting.

Finally add the new `MYAPP_HTTPS` line to the `caddy/.env` defaults in
[`hsctl/internal/provision/provision.go`](../hsctl/internal/provision/provision.go) so a fresh
`hsctl setup` writes it into `caddy/.env` too.

## 3. The tile

Add an entry to [`services.json`](../services.json) with that `https_port`:

```json
{ "key": "myapp", "name": "My app", "icon": "🧩", "desc": "What it does", "https_port": 8451, "dir": "myapp" }
```

Fields: `key`, `name`, `icon`, `desc`, `https_port`, `dir` (the app's folder, which ties the tile
to the app's on/off switch), and an optional `path` (Pi-hole uses `"path": "/admin"`). The dashboard reads this file on each load, so the tile appears without
a rebuild.

## 4. Start it

```bash
hsctl up
```

`hsctl up` brings up every service directory it knows about, then Caddy last. The start order
lives in [`hsctl/internal/layout/layout.go`](../hsctl/internal/layout/layout.go) — add your
service's folder to `Services` there so it starts before the proxy. That also makes it an app
you can switch on and off, and puts its volumes in the backups. Add its container name to
`ContainerFilters` and `Containers`, and its folder to `ComposeProjects`, in the same file so
`hsctl status`, the dashboard's Overview and `hsctl uninstall` know it. Then rebuild hsctl (`make -C hsctl install`).

The app is now on the home network. It gets no name under [remote access](remote-access.md) by
itself: for that, add a `handle` block for it to [`caddy/vpn.caddy`](../caddy/vpn.caddy) and its
name to `VPNHosts` in `layout.go`.

## Try it in the sandbox first

```bash
make sandbox     # an isolated copy of the whole stack, nested Docker, nothing shared with live
```

See [sandbox/README.md](../sandbox/README.md).

---

Related: [configuration.md](configuration.md) for what each config file controls, and
[CONTRIBUTING.md](../CONTRIBUTING.md) if you want to send the app upstream.
