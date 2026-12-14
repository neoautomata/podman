# podctl User Guide

This guide explains how to configure stacks, manage secrets and host variables, use templates and cross-stack drops, and operate `podctl` day to day.

## Host Files Outside the Repository

This repository is public and must contain zero real domains, IP addresses, or credentials.
`podctl` stores all host-local state outside the repository:

| Path                                 | Mode   | Purpose                                                        |
| ------------------------------------ | ------ | -------------------------------------------------------------- |
| `/usr/local/bin/podctl`              | `0755` | Compiled `podctl` binary                                       |
| `/etc/podctl/config.toml`            | `0644` | Host paths (`repo_path`, `state_dir`, `vars_path`, `bin_path`) |
| `/etc/podctl/vars.toml`              | `0600` | Host-specific template variables outside git                   |
| `/var/lib/podctl/state/<stack>.json` | `0600` | Managed file and cross-stack drop tracking per stack           |

## Stack Manifest (`stack.toml`)

Every stack lives in `stacks/<name>/stack.toml`.

### Core Fields

```toml
name = "gw"
description = "Caddy reverse proxy gateway"
user = "gw"                     # Optional; defaults to stack name (or root when rootful = true)
rootful = false                 # Optional; rootful stacks also require --rootful on apply
primary_unit = "gw-pod.service" # Use primary_unit for pods, or start_units = [...] for non-pod stacks
units = [
  "gw.pod",
  "caddy-custom.build.tmpl",    # .tmpl units render via Go text/template and install without .tmpl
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
Host variables save to `/etc/podctl/vars.toml` with mode `0600`.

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
Templates also support the `replace` function (for example, `{{replace .HostVars.site_domain "." "\\."}}`).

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

Use `match role authp/user` for general portal links, `match role authp/parent` for parent links, and `match role authp/admin` for admin links inside `portal_links` snippets.
`gw` serves all subdomains under one wildcard certificate (`*.{$SITE_DOMAIN}`).
Each `services` drop defines a host matcher and `handle` block (for example, `@vw host vw.{$SITE_DOMAIN}`).

When `podctl apply` runs:

1. `podctl` orders `gw` before `vw`.
1. It renders `vw.caddy` and writes `vw.caddy` inside `gw`'s `config/services/` directory as user `gw`.
1. If any drop changed or `podctl` pruned a drop, `podctl` runs `validate_cmd`.
1. If validation fails, `podctl` restores the previous snippet and exits non-zero.
1. If validation passes, `podctl` runs `reload_cmd`.

### Gateway (`gw`) Port Redirects and Host-Only Files

To receive port `80` and `443` traffic in rootless mode without lowering `net.ipv4.ip_unprivileged_port_start` host-wide, `gw` publishes ports `8080` and `8443` and declares `[[port_redirects]]`.
`podctl` writes `/etc/nftables.d/podctl-gw.nft` and enables `/etc/systemd/system/podctl-nft-gw.service`.
The ruleset redirects both incoming network traffic (`prerouting`) and local host traffic (`output` with `fib daddr type local`) while leaving outbound internet traffic untouched.

The `gw` stack keeps two private host files outside this repository:

- `~gw/config/wg0.conf` (`0600`, owned by `gw:gw`): WireGuard client configuration for `gw-wg`.
- `/data/certs/private-ca.crt` inside the `gw-caddy-data` volume: Optional private CA certificate for mTLS client authentication.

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
min_age_days = 7

[[update.images]]
repo = "docker.io/vaultwarden/server"
local_image = "docker.io/vaultwarden/server:latest"
tag_pattern = '^[0-9]+\.[0-9]+\.[0-9]+$'
service = "vw-vw.service"
```

- **`delayed` (default)**: Installs `podctl-update-<stack>.timer` and `.service` in `/etc/systemd/system/` at the system level. Each run queries OCI Registry v2 directly in Go and selects the newest SemVer tag aged at least `min_age_days`. It pulls by immutable `@sha256:...` digest, retags locally, restarts the active service, and reverts on restart failure.
- **`podman`**: Injects `AutoUpdate=registry` into installed `.container` units. It disables `podctl-update-<stack>.timer` and enables the per-user `podman-auto-update.timer`.
- **`none`**: Disables `podctl-update-<stack>.timer`.

Override the mode for a single run with `podctl apply --update-mode <delayed|podman|none>`.

## CLI Reference

| Command                                                                             | Description                                                                                                |
| ----------------------------------------------------------------------------------- | ---------------------------------------------------------------------------------------------------------- |
| `podctl apply [stack...]`                                                           | Reconcile selected stacks (or all stacks). Flags: `--no-start`, `--dry-run`, `--rootful`, `--update-mode`. |
| `podctl diff [stack...]`                                                            | Preview pending file additions, updates, and orphan prunes.                                                |
| `podctl remove [--purge-user] <stack>`                                              | Stop services, remove managed files and cross-stack drops, reload affected receivers, and remove state.    |
| `podctl sync [--branch main] [--allow-dirty] [--skip-tests] [--rootful] [stack...]` | Pull via `git` or `jj`, rebuild `podctl` if Go source changed, and run `apply`.                            |
| `podctl self-build [--skip-tests]`                                                  | Run `go test -race ./...`, build `./cmd/podctl`, and replace the installed binary atomically.              |
| `podctl ps [stack...]`                                                              | Aggregate `podman ps --all` across all managed rootless users.                                             |
| `podctl status [stack...]`                                                          | Show systemd unit and update timer status across stacks.                                                   |
| `podctl logs [-f] [-n 100] [--since <t>] <stack> [container]`                       | Show `journalctl` logs for a stack or one container.                                                       |
| `podctl start\|stop\|restart <stack...>`                                            | Control stack systemd units.                                                                               |
| `podctl exec <stack> <container> -- <cmd...>`                                       | Execute a command inside a rootless container.                                                             |
| `podctl secret list <stack>`                                                        | Check which required secrets exist.                                                                        |
| `podctl secret set <stack> <name>`                                                  | Prompt and create or replace a Podman secret.                                                              |
| `podctl volume export\|import <stack> <vol> <file>`                                 | Export or import a Podman volume archive.                                                                  |
| `podctl update check\|run [--min-age-days N] [stack...]`                            | Check or apply delayed SemVer image updates.                                                               |
| `podctl doctor`                                                                     | Check host commands, Podman 5.0+, and `/dev/net/tun`.                                                      |
| `podctl version`                                                                    | Print the binary version.                                                                                  |

## Troubleshooting

- **User systemd manager unreachable**: On minimal Debian or Ubuntu hosts, install `dbus-user-session`. Check that `systemctl status user@<uid>.service` is active.
- **Missing secrets in non-interactive runs**: Run `sudo podctl secret set <stack> <name>` from a terminal before running automated `podctl sync` or `podctl apply`.
- **Inspecting JSON output**: Pass `--json` before the subcommand (for example, `sudo podctl --json ps`). `podctl` writes JSON to `stdout` and diagnostic `[INFO]` messages to `stderr`.
