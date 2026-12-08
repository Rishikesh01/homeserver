# Remote access

What remote access is, and how to choose where its control plane runs. Read this before you
set it up. It is for whoever runs the server; the people who only use the apps need
[ONBOARDING.md](../ONBOARDING.md), step 5.

![The Remote access page](screenshots/remote-access.png)

## What you get

Remote access makes every app reachable from anywhere over [NetBird](https://netbird.io), a
WireGuard VPN, without opening any app to the internet.

- **Each app gets its own name** under a domain you own, with a publicly trusted
  certificate: `https://vault.home.example.com`, `https://cloud.home.example.com`, and so
  on. The names are `dash.` (the dashboard), `vault.`, `cloud.`, `pihole.`, `pdf.`, `tools.`
  and `image.`, plus `netbird-admin.` when you run the control plane yourself.
- **The names work on any device with NetBird switched on**, at home or away. Those devices
  install no certificate.
- **The names exist only on the VPN.** They are never in public DNS, and Caddy drops
  anything that doesn't arrive from a NetBird address.
- **Access on the home network doesn't change.** `https://<server-ip>` and each app's port
  keep working as before, for devices with or without NetBird.
- **The apps and their data stay on this server unless you [move one](moving-apps.md).**

It is off until you set it up. How the pieces fit: [How it works](how-it-works.md#over-the-vpn).

## Choose where the control plane runs

The **control plane** is the part of NetBird that devices sign in to and that tells them
about each other. App traffic never passes through it. It can run in three places. You
choose at setup and can [change it later](remote-access-move.md).

| | On a VPS | On this server | NetBird Cloud |
|---|---|---|---|
| **What you need** | An account at a VPS provider. AWS Lightsail and DigitalOcean come with hsctl; you can [add your own](../infra/providers/README.md) | A public IPv4 address of your own, two forwarded ports, and a router that does NAT loopback | A NetBird account |
| **Cost** | From about $12 a month (a 2 GB server) | Nothing extra | Free plan, with limits on users and machines |
| **Opened to the internet at home** | Nothing | TCP 443 → `<server-ip>:8449` and UDP 3478 → `<server-ip>:3478` | Nothing |
| **Works behind CGNAT** | Yes | **No** | Yes |
| **NetBird's admin dashboard** | VPN-only, at `https://netbird-admin.<app domain>` | VPN-only, same name | NetBird's own, at their address |
| **Extra machine to look after** | The VPS (it installs its own security updates) | None | None |

**CGNAT** (carrier-grade NAT) means your internet provider shares one public address among
many customers, so nothing at home can be reached from outside. If your router's WAN address
differs from the address a "what is my IP" site shows, you are behind it.

With a VPS, hsctl creates the server, its fixed IP address and its firewall at the provider,
and copies the control plane onto it over SSH. The VPS gets no hsctl, no copy of this repo
and no tokens.

> [!NOTE]
> While the control plane runs on a VPS, its database is **not** in this server's backups.
> Losing the VPS then means setting remote access up again and every device joining again.
> It never affects the apps' data.

## What it needs in every case

- The home server set up and running.
- A domain whose DNS is hosted at Cloudflare, and a Cloudflare API token for that zone.
  Cloudflare is the only DNS provider supported so far.

## Not built yet

- **A dynamic home address.** With the control plane on this server, the public DNS record
  is set to the line's address at setup. If your internet provider changes it, run
  `hsctl controlplane setup` again.
- **Re-importing lost Terraform state.** If `infra/state/` is lost, the VPS and the DNS
  record keep running but hsctl no longer knows them. They have to be removed by hand at the
  VPS provider and at Cloudflare.
- **Using a server you already have** (one hsctl didn't make) as the control plane's VPS.
- **A break-glass way into NetBird's admin dashboard** when the VPN itself is down. Until
  then, it is reachable from the VPS's console at `http://127.0.0.1:8450`.

---

Next: [Set up remote access](remote-access-setup.md) · See also:
[Moving the control plane](remote-access-move.md) ·
[VPS providers](../infra/providers/README.md) ·
[Troubleshooting](troubleshooting.md#remote-access) · [Docs index](README.md)
