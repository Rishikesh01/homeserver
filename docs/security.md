# Security

What the design protects against, what you should do to harden the server, and how to
change each password. For whoever runs the server. This stack stores your passwords and
files, so treat the machine like a safe.

## Threat model

What the design assumes:

- **The LAN is the trust boundary.** Nothing is meant to face the public internet, and out
  of the box there is no access from outside.
- **Remote access, if you switch it on, widens that boundary to your VPN.** Devices signed
  in to your NetBird network and placed in its `family` group reach this server on port 443
  (the apps and the dashboard's login, each at its own name) and nothing else. Whoever can
  add a device to that group can reach them, so look after the NetBird owner login like the
  dashboard password. At NetBird Cloud that limit only holds once you remove its default
  policy, which lets every device reach every other.
- **Anyone with the disk has everything.** The apps store data unencrypted on disk.
- **The dashboard is a root shell.** `/admin/terminal` is a real terminal running as root.
  That is why `hsctl ui` listens only on loopback and the Docker bridge gateway, and why
  every admin page sits behind a login.

What it does **not** protect against: a hostile device already on your LAN, a compromised
browser on a trusted device, or someone with physical access to an unlocked, running
machine.

## Hardening checklist

| Do | Why and how |
|---|---|
| **Encrypt the server's disk.** The most important one | Anyone who takes the drive can read your passwords and files. Use full-disk encryption (LUKS): the easiest way is to tick *Encrypt the new installation* when installing Ubuntu. It is also what protects the generated secrets, which are plain text on disk |
| **Don't port-forward the apps** | The stack is built for the home network. For access from outside, use [remote access](remote-access.md), which exposes no app |
| **Back up the backup password** | `.restic-password` encrypts your backups. Keep a copy off the server ([Backups](backups.md#set-it-up)) |
| **Save the logins setup prints** | They are shown once. All but the Vaultwarden admin token can be shown again with `hsctl secrets show` |
| **Use strong, unique passwords and 2FA** | Above all the Vaultwarden master password, which nobody can reset for you, and the Nextcloud and Pi-hole admin logins |
| **Keep it updated** | The apps ([Everyday use](everyday-use.md#update-the-apps)) and the OS (`sudo apt update && sudo apt upgrade`) |
| Firewall (optional) | With `ufw`: `sudo ufw allow 80,443,8443,8444,8445,8446,8447,8448,53/tcp && sudo ufw allow 53/udp`. The dashboard's own port (`UI_PORT`) needs no rule: it isn't on the LAN |
| Encrypt Nextcloud (optional) | Server-side encryption is off by default. Enable it in *Nextcloud → Admin → Settings → Security* if you want it on top of disk encryption |

### With remote access

The apps stay unexposed. The only thing on the internet is NetBird's control plane:

- **On a VPS or at NetBird Cloud**, nothing at home is opened at all.
- **On this server**, it needs exactly two forwarded ports (TCP 443 → 8449, UDP 3478) that
  reach NetBird's public listener and nothing else. Never forward the apps' own ports.

Whichever you choose, keep NetBird updated: it is then the most exposed part.

## Where the secrets are

Every file hsctl generates is ignored by git and readable by you and root only. The full
list, with modes and what is in backups, is in [Configuration](configuration.md#files).
Three things are worth knowing here:

- **Each app's `.env`** holds its secrets in plain text; the stack needs them there. The
  Vaultwarden admin token is the exception: only its Argon2 hash is stored.
- **The CA's private key** is in the `caddy-data` Docker volume. Anyone with it could
  impersonate your sites. It is in backups and shouldn't leak.
- **`infra/state/`** (remote access) holds Terraform's state, which contains setup keys,
  each VPS provider's keys, and hsctl's SSH key. It is never in backups.
- **hsctl's SSH key** (`infra/state/ssh/id_ed25519`) logs in to the VPS and to every
  server an app was moved to. `hsctl secrets show` prints it. Save it in Vaultwarden and in
  one place off this server: if the homeserver's disk dies, Vaultwarden's copy is inside
  the backup you are about to restore. On a rebuilt homeserver, `hsctl infra ssh-key
  --file <file>` puts it back. `hsctl secrets rotate-ssh-key` replaces it: on each server
  the new key is added and tried before the old one is removed, and a server that is off
  keeps the old key until the command is run again. After a key was put back over another
  one with `infra ssh-key`, a rotation first brings every server to the key that was put
  back and only then makes the new one; while a server can't be reached it says that no new
  key was made yet.
- **The VPS accepts SSH keys only**, no passwords, from your home line's public address
  only. hsctl sets this at the server's first boot and checks it at every connection.

## Changing passwords

The logins hsctl generates are for getting started. `hsctl secrets show` prints them. For
the human logins, the value in `.env` only creates the account: once you change the
password in the app, the `.env` value is stale.

| Password | How to change it |
|---|---|
| **Vaultwarden master password** | In the web vault: *Account settings → Master password*. It is never in `.env` |
| **Vaultwarden `/admin` token** | `hsctl secrets rotate-vw-admin`. It makes a new token, prints it once, stores the hash and recreates the container |
| **Nextcloud admin** | In the web UI (*Personal → Security*), or the command below. `NC_ADMIN_PASSWORD` in `.env` is only used on first install; afterwards you can blank it |
| **Pi-hole admin** | Edit `PIHOLE_PASSWORD` in `pihole/.env`, then `cd pihole && docker compose up -d --force-recreate`. It is applied from the file on each start |
| **Dashboard admin** | `hsctl secrets set-ui-password ['new-password']`. Restarts the dashboard |
| **Backup password** | `hsctl backup config --password -`, or the Backups page ([Backups](backups.md#the-password)) |
| **Postgres and Redis** | Leave them: nobody types them, and they are long random values. See below if you must |

```bash
# Nextcloud admin, from a shell
docker compose -f nextcloud/docker-compose.yml exec -u www-data app php occ user:resetpassword admin
```

**Several at once.** `hsctl setup --force` makes a new Vaultwarden admin token and new
Pi-hole and Redis passwords in place, and prints them
([details](configuration.md#regenerating-secrets)). For a completely fresh start, delete
the data first with `hsctl down --volumes`.

**The Postgres password** is a coordinated change. `POSTGRES_PASSWORD` only sets the
password when the database is first created; changing it in `.env` later does nothing.

```bash
docker exec -it nextcloud-db psql -U nextcloud -c "ALTER USER nextcloud PASSWORD 'NEW';"
# then set the same value as POSTGRES_PASSWORD in nextcloud/.env, and recreate the app:
cd nextcloud && docker compose up -d --force-recreate
```

**A placeholder password.** If `hsctl secrets show` flags a login as a placeholder from a
`.env.example`, that file was copied by hand and still has the example's password. Set a
real one with the steps above.

---

See also: [How it works](how-it-works.md) · [Configuration](configuration.md) ·
[Backups](backups.md) · [Docs index](README.md)
