# podctl

`podctl` is a Go CLI tool that manages multiple rootless Podman Quadlet stacks on one Linux host.
It runs as `root` to orchestrate isolated, per-stack Linux users without storing sensitive host data in this public repository.

## Architecture

Each stack under `stacks/<name>/` defines a `stack.toml` manifest alongside its Quadlet units, Go templates, and cross-stack config drops.

```mermaid
flowchart TD
    Repo["Git / Jujutsu Repo"] --> Bin["podctl (root binary)"]
    Bin --> U1["User: gw (rootless, ports 80/443 via nftables)"]
    Bin --> U2["User: vw (rootless)"]
    Bin -. "Drops services and portal_links as gw" .-> U1
    U2 --> Pod["vw Pod (vw-ts and vw-vw)"]
```

Key design choices:

- **One rootless user per stack**: `podctl` creates missing accounts with a `nologin` shell, locked password, and `0700` home directory. It allocates `subuid`/`subgid` ranges and enables lingering and `user@<uid>.service`.
- **Unprivileged file writes**: `podctl` checks all ancestor path components for symlinks. It then streams file bytes over standard input to `runuser`, so `root` never writes inside a user-owned directory.
- **Zero secrets in the repo**: Secrets live in each user's Podman secret store, and non-secret host values live in `/etc/podctl/vars.toml` (`0600`).
- **Cross-stack config drops**: A stack can drop templated snippets into another stack's declared slot (such as `gw`'s `services` and `portal_links`). `podctl` runs `validate_cmd`, reverts changes on failure, and runs `reload_cmd` on success.
- **File-based `restic-ops` backups**: Stacks with `[backup]` generate `/etc/restic/conf.d/podctl-<stack>.toml` drop-ins that target volume `_data` directories directly. Each drop-in excludes ephemeral Podman storage and configures online SQLite snapshot hooks. Drop-ins do not target Podman secret stores or `/etc/podctl/vars.toml` directly. See the User Guide for host backup details.
- **Mixed-network topologies**: `podctl` supports both shared `.pod` stacks and multi-network stacks with `Internal=true` networks for internet-isolated containers.
- **Pure-Go delayed image updates**: `podctl update` queries OCI Registry v2 and `proxy.golang.org` in Go and selects the newest SemVer releases aged 7 days or more. It pulls images by immutable `@sha256:...` digest and rebuilds custom Containerfile images with pinned `--build-arg` versions. It bounds each pull and build with timeouts and reverts on restart failure. After a stack update succeeds, `podctl` prunes unused images (`--all --force` when all tracked services are active, `--force` otherwise). When invoked without stack arguments, `podctl update run` updates only installed stacks whose persisted `update_mode` is `delayed`. Source builds without `base_image` pass `--pull=newer` to `podman build`. A single host-wide `podctl-update.timer` unit installs in `/etc/systemd/system/`, so `podctl` runs as `root` and drops privileges per stack.

## Prerequisites

- Linux with systemd and Podman 5.0 or newer (Quadlet `.pod` units require Podman 5.0+).
- Go 1.27.5 or newer (to build `podctl` on the host).
- `/dev/net/tun` for Tailscale containers.
- `dbus-user-session` on minimal Debian or Ubuntu hosts for the systemd user bus (`/run/user/<uid>/bus`).

## Bootstrap Installation

Clone this repository and run `install.sh` as `root`:

```bash
sudo ./install.sh
```

`install.sh` runs `go test -race ./...`, compiles `./cmd/podctl`, installs `/usr/local/bin/podctl`, and writes `/etc/podctl/config.toml` pointing to this repository.
Re-running `install.sh` rebuilds the binary and preserves an existing `/etc/podctl/config.toml`.

Check host prerequisites. Next, explicitly apply the stacks you want on this host (for example `gw` and `vw`):

```bash
sudo podctl doctor
sudo podctl diff gw vw
sudo podctl apply gw vw
```

After initial installation, `sudo podctl apply` and `sudo podctl diff` with no stack names reconcile only stacks already installed on the host.

## Common Commands

List containers across all managed rootless users:

```bash
sudo podctl ps
sudo podctl --json ps
```

Check systemd units, stream logs, or restart a stack:

```bash
sudo podctl status
sudo podctl logs -f vw vw-vw
sudo podctl restart vw
```

Pull repository updates via `git` or `jj`, rebuild `podctl` if Go files changed, and reconcile stacks:

```bash
sudo podctl sync
```

Check or run 7-day delayed image updates, or prune unused images across all stacks:

```bash
sudo podctl update check
sudo podctl update run vw
sudo podctl image prune -a -f
```

Print the bash tab-completion script (`install.sh` installs it to `/etc/bash_completion.d/podctl` automatically):

```bash
podctl completion bash
```

Run the full unit and integration test suite:

```bash
./tests.sh
```

## Documentation

- [User Guide](docs/USER_GUIDE.md): Full CLI reference, `stack.toml` schema, templates, cross-stack drops, mixed networks, secrets, and troubleshooting.
- [Agent Guide](AGENTS.md): Repository map, package boundaries, testing commands, and engineering rules for AI coding agents.
- Stack Guides: [Gateway (`gw`)](stacks/gw/README.md), [Board (`brd`)](stacks/brd/README.md), [Forgejo (`fj`)](stacks/fj/README.md), [Immich (`immich`)](stacks/immich/README.md), [IoT (`iot`)](stacks/iot/README.md), [Money Tracker (`mt`)](stacks/mt/README.md), [Notification Hub (`notify`)](stacks/notify/README.md), [PhoneMon (`pm`)](stacks/pm/README.md), [VictoriaMetrics (`vmetrics`)](stacks/vmetrics/README.md), and [VaultWarden (`vw`)](stacks/vw/README.md).

## Gateway Authentication Options

Every internet-exposed HTTPS route through `gw` must require a verified mTLS client certificate or Google OAuth2.
The only exceptions are the `auth` OAuth2 portal itself and Layer 4 SSH endpoints that enforce SSH key authentication.
Unauthenticated Caddy routes are allowed only on `@localnet` or `@tailnet`.

Stacks exposed through `gw` combine four authentication patterns:

- **Trusted-network access**: Allow requests without Caddy authentication on `@localnet` or `@tailnet` only.
- **Client certificate (mTLS)**: Check a private-CA certificate from `/data/certs/private-ca.crt` and match `{http.request.tls.client.subject}` via `vars_regexp`.
- **Google OAuth2**: Require `google_auth` (all roles), `google_auth_parent` (`authp/admin` and `authp/parent`), or `google_auth_admin` (`authp/admin` only).
- **Combined rules**: Mix network matchers, path prefixes, mTLS bypasses, and Google OAuth2 policies per route. See each stack's `README.md` for its sub-domain access table.

## Security Model

- **Rootless isolation**: Stacks run under unprivileged user accounts by default. Installing a stack under `root` requires `rootful = true` in `stack.toml` and `--rootful` on the CLI.
- **Isolated `runuser` environment**: `podctl` runs per-stack commands via `runuser` with `env -i` and an allowlisted user and XDG environment. Root environment variables and secrets do not leak to stack users.
- **Symlink confinement**: `podctl` rejects symlink or non-directory ancestor paths before creating, updating, or removing files.
- **Secret streaming**: Secrets stream over standard input to `podman secret create` and never appear in process arguments or unit files.
- **Cross-stack trust boundary**: One stack user cannot read or write another stack user's home directory. `podctl` renders snippets from the trusted repository and writes them as the receiving user.
