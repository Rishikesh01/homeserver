# Documentation

Every page, grouped by what you are trying to do. Each page has one job; where two pages
touch the same fact, one of them holds it and the other links to it.

New here? Start with the [project README](../README.md), then
[Install and first setup](setup.md).

## Get started

| Page | Open it when |
|---|---|
| [Install and first setup](setup.md) | You have a Linux machine and want a running home server |
| [ONBOARDING.md](../ONBOARDING.md) | You are adding a person or a device. The dashboard serves the same page at `/help` |
| [How it works](how-it-works.md) | You want to know what runs on the server and how requests reach an app |

## Everyday use

| Page | Open it when |
|---|---|
| [Everyday use](everyday-use.md) | You want to start or stop things, switch an app off, update the apps, or use Pi-hole network-wide |
| [The dashboard](dashboard.md) | You want to know what a dashboard page or button does |
| [Security](security.md) | You are hardening the server or changing a password |
| [Uninstalling](uninstall.md) | You are removing the stack and deciding what data to keep |

## Backups

| Page | Open it when |
|---|---|
| [Backups](backups.md) | You are setting up backups, the nightly run, an off-site copy, or checking they work |
| [Restore and disaster recovery](restore.md) | You need data back: on this server, on a new machine, or with plain restic |

## Remote access

| Page | Open it when |
|---|---|
| [Remote access](remote-access.md) | You want the apps away from home and need to choose where the control plane runs |
| [Set up remote access](remote-access-setup.md) | You have chosen and want the steps |
| [Moving the control plane](remote-access-move.md) | You want to move it, undo a move, switch to or from NetBird Cloud, or tear it down |
| [Moving the apps to another server](moving-apps.md) | You want the apps to run on another machine of yours or on the VPS, stay reachable when this server is off, or come back |
| [VPS providers](../infra/providers/README.md) | You want the control plane at a cloud provider hsctl doesn't ship |

## Reference

| Page | Open it when |
|---|---|
| [Command reference](commands.md) | You need a command, a subcommand or a flag |
| [Configuration reference](configuration.md) | You need to know what a file or a setting is |

## Troubleshooting

| Page | Open it when |
|---|---|
| [Troubleshooting](troubleshooting.md) | Something doesn't work: certificate warnings, Pi-hole and port 53, overdue backups, app names that don't resolve, a move that stopped |

## Extending and contributing

| Page | Open it when |
|---|---|
| [Adding an app](adding-an-app.md) | You want your own service in the stack and on the dashboard |
| [The test sandbox](../sandbox/README.md) | You want to try an update, a change or a restore without touching the live stack |
| [The end-to-end rig](../e2e/README.md) | You changed remote access or moving apps and want to see them work, with a pretend VPS, second server and phone on your own machine |
| [hsctl](../hsctl/README.md) | You are building `hsctl` from source or reading its code |
| [CONTRIBUTING.md](../CONTRIBUTING.md) | You are sending a change |
