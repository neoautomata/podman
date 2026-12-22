# Agent Guide (`AGENTS.md`)

This document describes the architecture, conventions, and verification steps for AI coding agents working in this repository.

## Repository Layout

- `cmd/podctl/main.go`: Minimal CLI entrypoint with `SIGINT`/`SIGTERM`/`SIGHUP` context cancellation.
- `internal/execx/`: Subprocess `Runner` interface, `OSRunner`, and `runuser` target-user argument builder with XDG and `TMPDIR` isolation.
- `internal/fsutil/`: Ancestor-symlink validation, target-home checks, SHA-256 hashing, atomic direct writes, and unprivileged streaming writes via `runuser`.
- `internal/config/`: Strict TOML loaders for `/etc/podctl/config.toml`, `/etc/podctl/vars.toml`, and `stacks/<name>/stack.toml`, plus mixed-network static IP checks and drop topological sorting.
- `internal/state/`: Per-stack JSON manifest store (`/var/lib/podctl/state/<stack>.json`) and orphan detection.
- `internal/sysuser/`: Idempotent Linux user creation, hardening (`nologin`, `passwd -l`, `0700` home), `subuid`/`subgid` allocation, lingering, and `user@<uid>.service`.
- `internal/templatex/`: Strict Go `text/template` rendering (`missingkey=error`), `systemdEnv` escaping, and `AutoUpdate=registry` injection.
- `internal/oci/`: Pure-Go OCI Registry v2 client (Bearer auth, tag pagination, SemVer sorting, multi-arch manifest lists, config blob `created` parsing).
- `internal/gomod/`: Pure-Go `proxy.golang.org` client for delayed SemVer Go module release selection.
- `internal/updater/`: Delayed image and Containerfile build updater with immutable `@sha256:...` pulls, `--build-arg` builds, local retagging, state tracking, rollback on restart failure, and post-update image pruning.
- `internal/vcs/`: `git` and `jj` detection, clean-tree check, pull/fetch, Go source diff detection, and `self-build`.
- `internal/reconcile/`: Full stack `Apply`, `Diff`, and `Remove` engine (secrets, host vars, units, templates, cross-stack drop checks, reverts, reloads, orphan pruning, and timers).
- `internal/fleet/`: Cross-user `ps`, `status`, `logs`, `start`/`stop`/`restart`, `exec`, `container` (`inspect`, `stats`, `top`, `port`, `cp`, `diff`, `healthcheck`, single-container control), `secret`, `volume`, `image`, `network`, `pod`, `system`, and `doctor`.
- `internal/cli/`: Flag parsing, subcommand routing, TTY-safe secret prompting, and table/JSON output.
- `stacks/brd/`: E-paper wall display server stack (`stack.toml`, `brd.container.tmpl`, `brd-data.volume`, `brd.containerfile`, `drops/brd.caddy`, `drops/brd-http.caddy`, and `drops/brd-links.caddy`) using embedded Tailscale `tsnet`.
- `stacks/fj/`: Forgejo Git server and Tailscale Quadlet stack (`stack.toml`, 6 Quadlet unit files including `fj-fj.container.tmpl`, `drops/fj.caddy`, `drops/fj-l4.caddy`, `drops/fj-pod.conf`, and `drops/fj-links.caddy`).
- `stacks/gw/`: Caddy reverse proxy gateway stack (`stack.toml`, `caddy-custom.build.tmpl`, `caddy-custom.containerfile`, CoreDNS, Tailscale, WireGuard, and `templates/Caddyfile.tmpl`/`templates/Corefile.tmpl`/`templates/caddy-resolv.conf`).
- `stacks/immich/`: Immich photo and video management server and Tailscale Quadlet stack (`stack.toml`, 9 Quadlet unit files including `immich-server.container.tmpl`, `drops/immich.caddy.tmpl`, and `drops/immich-links.caddy`).
- `stacks/iot/`: Mosquitto MQTT, Zigbee2MQTT, and Tailscale Quadlet stack (`stack.toml`, 7 Quadlet unit files, `templates/mosquitto.conf`, `drops/iot.caddy`, and `drops/iot-links.caddy`).
- `stacks/mt/`: Money Tracker server stack (`stack.toml`, `mt.container`, `mt-data.volume`, `mt.containerfile`, `drops/mt.caddy`, and `drops/mt-links.caddy`) using embedded Tailscale `tsnet`.
- `stacks/pm/`: PhoneMon server and Tailscale Quadlet stack (`stack.toml`, 5 Quadlet unit files including `pm-pm.container.tmpl`, `pm-server.containerfile`, `drops/pm.caddy.tmpl`, and `drops/pm-links.caddy`).
- `stacks/vmetrics/`: VictoriaMetrics, VictoriaLogs, `vmalert`, Grafana, and Tailscale Quadlet stack (`stack.toml`, 11 Quadlet units including `vmetrics-db.container.tmpl` and `vmetrics-grafana.container.tmpl`, `templates/.keep`, and `drops/`).
- `stacks/vw/`: VaultWarden and Tailscale Quadlet stack (`stack.toml`, 5 Quadlet unit files, `drops/vw.caddy.tmpl`, and `drops/vw-links.caddy`).
- `install.sh`: Bootstrap script that tests, builds, and installs `podctl` and `/etc/podctl/config.toml`.
- `tests.sh`: Full unit (`go test -race -cover ./...`) and end-to-end integration test runner.

## Engineering Invariants

1. **Zero secrets or host-specific data in the repo**: This repository is public. Never commit real domains, IPs, auth keys, or tokens.
1. **No root writes inside user-owned directories**: Always check ancestor paths with `fsutil.ValidateNoSymlinkAncestors`. Write target-user files through `fsutil.WriteFileAsUser`, which streams bytes over stdin to `runuser`.
1. **Dependency injection over globals**: Accept `execx.Runner`, `oci.Selector`, `reconcile.Prompter`, `io.Writer`, and clocks as struct fields so all packages stay testable in isolation.
1. **Zero unexplained ignored errors**: Check every error, or add a comment explaining why ignoring it is safe.
1. **Controlled Technical English (ASD-STE100)**: Keep comments, errors, help text, and documentation short, active-voice, and free of semicolons and marketing adjectives.

## Required Verification Before Finishing

Run these commands after any change:

```bash
gofmt -w ./cmd ./internal
go vet ./...
./tests.sh
shellcheck -x install.sh tests.sh
mdformat README.md AGENTS.md docs/USER_GUIDE.md stacks/*/README.md
```
