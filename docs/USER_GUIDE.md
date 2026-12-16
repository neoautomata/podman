# podctl User Guide

This guide explains how to configure stacks, manage secrets and host variables, use templates and cross-stack drops, and operate `podctl` day to day.

## Host Files Outside the Repository

This repository is public and must contain zero real domains, IP addresses, or credentials.
`podctl` stores all host-local state outside the repository:

| Path                                 | Mode   | Purpose                                                        |
| ------------------------------------ | ------ | -------------------------------------------------------------- |
| `/usr/local/bin/podctl`              | `0755` | Compiled `podctl` binary                                       |
| `/etc/bash_completion.d/podctl`      | `0644` | Bash tab-completion script installed by `install.sh`           |
| `/etc/podctl/config.toml`            | `0644` | Host paths (`repo_path`, `state_dir`, `vars_path`, `bin_path`) |
| `/etc/podctl/vars.toml`              | `0600` | Host-specific template variables outside git                   |
| `/var/lib/podctl/state/<stack>.json` | `0600` | Managed file and cross-stack drop tracking per stack           |

## Stack Manifest (`stack.toml`)

Every stack lives in `stacks/<name>/stack.toml`.

### Core Fields

```toml
name = "gw"
description = "Caddy reverse proxy gateway"
user = "gw"                     # Optional. Defaults to stack name (or root when rootful = true).
rootful = false                 # Optional. Rootful stacks also require --rootful on apply.
primary_unit = "gw-pod.service" # Use primary_unit for pods, or start_units = [...] for non-pod stacks.
units = [
  "gw.pod",
  "caddy-custom.build.tmpl",    # .tmpl units render via Go text/template and install without .tmpl.
  "gw-caddy.container.tmpl",
]

[[port_redirects]]
protocol = "tcp"
from_port = 80
to_port = 8080

[[port_redirects]]
protocol = "tcp"
from_port = 443
to_port = 8443
```

Optional core fields in `stack.toml`:

| Field                   | Type                  | Default                                 | Behavior                                                                                                                                                          |
| ----------------------- | --------------------- | --------------------------------------- | ----------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `user`                  | String                | Stack name (`root` if `rootful = true`) | Linux account that owns the stack                                                                                                                                 |
| `rootful`               | Boolean               | `false`                                 | Runs the stack as `root`. Requires `--rootful` on `apply`, `diff`, and `sync`.                                                                                    |
| `min_unprivileged_port` | Integer (`0`–`65535`) | `0`                                     | When above `0` on rootless stacks, persists `net.ipv4.ip_unprivileged_port_start` in `/etc/sysctl.d/90-podctl-unprivileged-ports.conf` and runs `sysctl --system` |
| `[vars]`                | String map            | `{}`                                    | Repository-defined non-secret template defaults exposed as `.Vars.<key>`                                                                                          |

### Secrets and Host Variables

Declare Podman secrets under `[[secrets]]` and host-local template variables under `[[host_vars]]`:

```toml
[[secrets]]
name = "vw_domain"
prompt = "VaultWarden public URL"
sensitive = false
pattern = '^https?://[^[:space:]/]+(/[^[:space:]]*)?$'

[[host_vars]]
name = "public_host"
prompt = "Reverse proxy hostname"
sensitive = false
```

During `podctl apply`, `podctl` prompts interactively for any missing secret or host variable.
Secrets stream over standard input to the target user's Podman secret store.
Host variables save to `/etc/podctl/vars.toml` under `[stacks.<name>]` with mode `0600`.
You can also define shared variables under `[global]` in `/etc/podctl/vars.toml`.
`podctl` reads `[stacks.<name>]` first and falls back to `[global]`.

```toml
[global]
base_domain = "example.com"

[stacks.gw]
public_host = "gw.example.com"
```

### Templates

Declare Go `text/template` files under `[[templates]]`:

```toml
[[templates]]
src = "templates/Caddyfile.tmpl"
dest = "config/Caddyfile"
mode = "0644"
on_change = "restart" # restart | reload | none
```

Templates render with strict missing-key checking (`missingkey=error`).
Available template fields are `.Stack`, `.User`, `.UID`, `.GID`, `.Home`, `.Vars.<key>`, and `.HostVars.<key>`.
Templates support `replace` (for example, `{{replace .HostVars.site_domain "." "\\."}}`) and `systemdEnv` (for example, `{{systemdEnv .HostVars.admin_email}}`).
`systemdEnv` escapes `\`, `"`, and `%` for systemd double-quoted `Environment` lines and rejects newlines, carriage returns, and NUL bytes.

### Cross-Stack Config Drops (Central Reverse Proxy)

A receiver stack (such as `gw`) declares a drop slot under `[drop_slots.<name>]`:

```toml
[drop_slots.services]
dir = "config/services"
file_mode = "0644"
validate_cmd = ["podman", "exec", "gw-caddy", "caddy", "validate", "--config", "/etc/caddy/Caddyfile"]
reload_cmd = ["podman", "exec", "gw-caddy", "caddy", "reload", "--config", "/etc/caddy/Caddyfile"]
```

A provider stack (such as `vw`) drops a templated snippet into that slot under `[[drops]]`:

```toml
[[drops]]
target_stack = "gw"
slot = "services"
filename = "vw.caddy"
src = "drops/vw.caddy"

[[drops]]
target_stack = "gw"
slot = "portal_links"
filename = "vw.caddy"
src = "drops/vw-links.caddy"
```

Inside `portal_links` snippets, use `match role` with `authp/user`, `authp/parent`, `authp/kid`, or `authp/admin`.
`gw` serves all subdomains under one wildcard certificate (`*.{$SITE_DOMAIN}`).
Each `services` drop defines a host matcher and `handle` block (for example, `@vw host vw.{$SITE_DOMAIN}`).

When `podctl apply` runs:

1. `podctl` orders `gw` before `vw`.
1. It renders each drop template and writes the file inside `gw`'s drop-slot directory as user `gw`.
1. If any drop changed or `podctl` pruned a drop, `podctl` runs `validate_cmd`.
1. If validation fails, `podctl` restores the previous snippet and exits non-zero.
1. If validation passes, `podctl` runs `reload_cmd`.

### Gateway (`gw`) Port Redirects and Host-Only Files

To receive port `80` and `443` traffic in rootless mode without lowering `net.ipv4.ip_unprivileged_port_start` host-wide, `gw` publishes ports `8080` and `8443` and declares `[[port_redirects]]`.
`podctl` writes `/etc/nftables.d/podctl-gw.nft` and enables `/etc/systemd/system/podctl-nft-gw.service`.
The ruleset redirects both incoming network traffic (`prerouting`) and local host traffic (`output` with `fib daddr type local`) while leaving outbound internet traffic untouched.

The `gw-caddy` container builds `localhost/caddy-cloudflare:latest` from `stacks/gw/caddy-custom.containerfile` via `caddy-custom.build.tmpl` and uses `AutoUpdate=local`.
Its `stacks/gw/templates/Caddyfile` configures Google OAuth2, `portal_links`, `services`, and optional mTLS client authentication.
The `gw` stack keeps two private host files outside this repository:

- `~gw/config/wg0.conf` (`0600`, owned by `gw:gw`): WireGuard client configuration for `gw-wg`.
- `/data/certs/private-ca.crt` inside the `gw-caddy-data` volume: Private CA certificate for mTLS client authentication. The default `Caddyfile` requires this file unless you remove `import client_cert` from `stacks/gw/templates/Caddyfile`.

Place both files before starting `gw-pod.service` (use `sudo podctl apply --no-start gw` on a fresh host).

### Mixed-Network Stacks (Internet vs. Internal-Only)

Podman pods share one network namespace across all containers in the pod.
To allow a gateway container (such as Tailscale) internet access while blocking an app container from the internet:

1. Omit the `.pod` file and declare `start_units = ["vw-ts.service", "vw-vw.service"]`.
1. Add an `Internal=true` Quadlet `.network` unit (for example, `vw-internal.network`).
1. Attach the app container only to `vw-internal.network` with a static `IP=`.
1. Attach the gateway container to both `podman` and `vw-internal.network:ip=...`.
1. `podctl` checks for undeclared `.network` units, invalid top-level `IP=` with multiple networks, and duplicate static IPs before applying.

### Image Updates

Configure updates under `[update]`:

```toml
[update]
mode = "delayed"  # delayed | podman | none
min_age_days = 7  # Range: 0 to 36500 (defaults to 7 when mode = "delayed")

[[update.images]]
repo = "docker.io/vaultwarden/server"
local_image = "docker.io/vaultwarden/server:latest"
tag_pattern = '^[0-9]+\.[0-9]+\.[0-9]+$'
service = "vw-vw.service"

[[update.builds]]
containerfile = "caddy-custom.containerfile"
local_image = "localhost/caddy-cloudflare:latest"
service = "gw-caddy.service"

[update.builds.base_image]
repo = "docker.io/caddy"
tag_pattern = '^[0-9]+\.[0-9]+\.[0-9]+$'
build_arg = "CADDY_VERSION"

[[update.builds.go_modules]]
module = "github.com/caddy-dns/cloudflare"
build_arg = "CF_DNS_VERSION"
```

- **`delayed` (default)**: Installs a single host-wide `podctl-update.timer` and `podctl-update.service` in `/etc/systemd/system/` whenever at least one stack uses delayed updates. Each run queries OCI Registry v2 and `proxy.golang.org` directly in Go and selects the newest SemVer releases aged at least `min_age_days`. For `[[update.images]]`, it pulls by immutable `@sha256:...` digest with a per-pull timeout (default `5m`) and retags locally. For `[[update.builds]]`, it runs `podman build` with pinned `--build-arg` values and a per-build timeout (default `15m`). Both paths restart active services and revert the local image tag on restart failure.
- **`podman`**: Injects `AutoUpdate=registry` into installed `.container` units and enables the per-user `podman-auto-update.timer`. Removes `podctl-update.timer` when no installed stack uses `delayed`.
- **`none`**: Skips update timers for the stack. Removes `podctl-update.timer` when no installed stack uses `delayed`.

Override the mode for a single run with `podctl apply --update-mode <delayed|podman|none>`.

## CLI Reference

Pass global flags before `<command>`. All subcommands also support `-h` and `--help`.

### Global Flags

| Flag                 | Default                                 | Description                      |
| -------------------- | --------------------------------------- | -------------------------------- |
| `--config <path>`    | `/etc/podctl/config.toml`               | Path to host `config.toml`       |
| `--repo <path>`      | From `config.toml` or working directory | Path to the stack repository     |
| `--state-dir <path>` | `/var/lib/podctl/state`                 | Path to `podctl` state directory |
| `--vars <path>`      | `/etc/podctl/vars.toml`                 | Path to host `vars.toml`         |
| `--json`             | `false`                                 | Emit JSON output to `stdout`     |

### Commands

| Command                                                                                             | Description                                                                                                                                                                                                              |
| --------------------------------------------------------------------------------------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------ |
| `podctl apply [stack...]`                                                                           | Reconcile selected stacks (or all stacks). Flags: `--no-start`, `--dry-run`, `--rootful`, `--update-mode <delayed\|podman\|none>`.                                                                                       |
| `podctl diff [stack...]`                                                                            | Preview pending file additions, updates, and orphan prunes. Accepts the same flags as `apply`.                                                                                                                           |
| `podctl remove [--purge-user] <stack>`                                                              | Stop services, remove managed files and drops, reload affected receivers, and remove state. With `--purge-user`, also stop `user@<uid>.service`, disable lingering, and remove non-rootful users via `userdel --remove`. |
| `podctl sync [--branch main] [--allow-dirty] [--skip-tests] [--rootful] [stack...]`                 | Pull via `git` or `jj`, rebuild `podctl` if Go source changed, and run `apply`.                                                                                                                                          |
| `podctl self-build [--skip-tests]`                                                                  | Run `go test -race ./...`, build `./cmd/podctl`, and replace the installed binary atomically.                                                                                                                            |
| `podctl ps [stack...]`                                                                              | Aggregate `podman ps --all` across managed users.                                                                                                                                                                        |
| `podctl status [stack...]`                                                                          | Show systemd unit and update timer status across stacks.                                                                                                                                                                 |
| `podctl logs [-f] [-n 100] [--since <t>] <stack> [container]`                                       | Show `journalctl` logs for a stack or one container.                                                                                                                                                                     |
| `podctl start\|stop\|restart <stack...>`                                                            | Control stack systemd units.                                                                                                                                                                                             |
| `podctl exec <stack> <container> -- <cmd...>`                                                       | Run a command inside a container.                                                                                                                                                                                        |
| `podctl secret list <stack>`                                                                        | Check which required Podman secrets exist.                                                                                                                                                                               |
| `podctl secret set <stack> <name>`                                                                  | Prompt and create or replace a Podman secret.                                                                                                                                                                            |
| `podctl volume export\|import <stack> <vol> <file>`                                                 | Export or import a Podman volume archive.                                                                                                                                                                                |
| `podctl update check\|run [--min-age-days N] [--pull-timeout DUR] [--build-timeout DUR] [stack...]` | Check or apply delayed SemVer image and Containerfile build updates (`N` from `0` to `36500`, defaults `5m` pull and `15m` build).                                                                                       |
| `podctl doctor`                                                                                     | Check host commands, Podman 5+, and `/dev/net/tun`.                                                                                                                                                                      |
| `podctl version`                                                                                    | Print the binary version.                                                                                                                                                                                                |

## Troubleshooting

- **User systemd manager unreachable**: On minimal Debian or Ubuntu hosts, install `dbus-user-session`. Check that `systemctl status user@<uid>.service` is active.
- **Missing secrets in non-interactive runs**: Run `sudo podctl secret set <stack> <name>` from a terminal before running automated `podctl sync` or `podctl apply`.
- **Inspecting JSON output**: Pass `--json` before the subcommand (for example, `sudo podctl --json ps`). `podctl` writes JSON to `stdout` and diagnostic `[INFO]` messages to `stderr`.
