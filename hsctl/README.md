# hsctl

The source of `hsctl`, the single Go binary that configures, runs and backs up the stack
and serves its web dashboard. This page is for people building it or reading its code. To
**use** it, see the [command reference](../docs/commands.md) and
[the dashboard](../docs/dashboard.md).

## Build and install

You need the Go version in [`go.mod`](go.mod). The Makefile uses `go` from your `PATH` and
falls back to `~/sdk/go/bin/go` for a hand-unpacked toolchain; override with
`make build GO=…`.

| Command (in `hsctl/`) | What it does |
|---|---|
| `make build` | Build `./hsctl`, with the version from the git tag |
| `make install` | Build and install to `/usr/local/bin/hsctl` (uses `sudo`); restarts `hsctl-ui` if it is running |
| `make install-services` | The above, then `sudo hsctl install` from the repo: the dashboard service and the nightly backup timer |
| `make vet` | `go vet`, the integration tests included |
| `make test` | The integration tests, in a throwaway Docker-in-Docker container |
| `make dist` | Cross-compile the release archives and `checksums.txt` into `dist/`, as the release workflow does |

So the dashboard and your shell can use Docker without password prompts, add yourself to
the `docker` group once: `sudo usermod -aG docker $USER`, then log out and back in.

### The version

`make build` and `make install` stamp `hsctl --version` from the git tag through
`-ldflags`: `v1.1.0` on a tag, `v1.1.0-3-gabc123` past one. A bare `go build .` reports
`dev`. That is fine for local work; use `make` for anything you install.

## How the code is laid out

- `main.go` and the `cli_*.go` files define the Cobra commands. `app.go` wires the services
  together. Nothing else lives in `package main`.
- `internal/` has one package per service (`backup`, `stack`, `web`, …). Each is a struct
  built with `New`, taking what it depends on as interfaces. The package table is in
  [CONTRIBUTING.md](../CONTRIBUTING.md#where-the-code-lives).
- `internal/install/systemd/` holds the unit files `hsctl install` writes, with the repo's
  path and the binary's filled in.
- The tests are table-driven integration tests against real dependencies:
  [CONTRIBUTING.md](../CONTRIBUTING.md#the-tests).

## Where the rest is documented

| Topic | Page |
|---|---|
| Every command and flag | [Command reference](../docs/commands.md) |
| The dashboard's pages | [The dashboard](../docs/dashboard.md) |
| The files hsctl creates, and every setting | [Configuration](../docs/configuration.md#files) |
| The operation lock, the start order, the network | [How it works](../docs/how-it-works.md) |
| Everything else | [Docs index](../docs/README.md) |
