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
- `stacks/fj/`: Forgejo Git server isolated on `fj-internal.network` with a Tailscale sidecar (`stack.toml`, `fj-internal.network`, `fj-ts.container.tmpl`, `fj-fj.container.tmpl`, `templates/serve.json`, and `drops/`).
- `stacks/gw/`: Caddy reverse proxy gateway stack (`stack.toml`, `caddy-custom.containerfile`, `gw-dns.containerfile`, CoreDNS, Tailscale, WireGuard, and `templates/Caddyfile.tmpl`/`templates/Corefile.tmpl`/`templates/caddy-resolv.conf`).
- `stacks/immich/`: Immich photo and video management server with `immich-front.network` and `immich-back.network` internal isolation (`stack.toml`, 10 Quadlet units, `templates/serve.json`, and `drops/`).
- `stacks/iot/`: Isolated Mosquitto MQTT broker with Zigbee2MQTT and Tailscale sidecar (`stack.toml`, `iot-internal.network`, `iot.pod`, `templates/mosquitto.conf`, `templates/serve.json`, and `drops/`).
- `stacks/mt/`: Money Tracker server stack (`stack.toml`, `mt.container`, `mt-data.volume`, `mt.containerfile`, `drops/mt.caddy`, and `drops/mt-links.caddy`) using embedded Tailscale `tsnet`.
- `stacks/notify/`: Self-hosted notification hub (`stack.toml`, `notify.pod`, Apprise API, Alertmanager webhook bridge `templates/bridge.py`, self-hosted `ntfy`, Tailscale sidecar, and `drops/`).
- `stacks/pm/`: PhoneMon server isolated on `pm-internal.network` with a Tailscale sidecar (`stack.toml`, `pm-internal.network`, `pm-ts.container.tmpl`, `pm-pm.container.tmpl`, `pm-server.containerfile`, `templates/serve.json`, and `drops/`).
- `stacks/vmetrics/`: VictoriaMetrics, isolated VictoriaLogs, `vmalert` (with `[drop_slots.alerts]`), Prometheus Alertmanager, Karma, `kthxbye`, Grafana, and Tailscale stack (`stack.toml`, `vmetrics-internal.network`, `vmetrics.pod`, `templates/`, and `drops/`).
- `stacks/vw/`: VaultWarden and Tailscale Quadlet stack (`stack.toml`, 5 Quadlet unit files, `drops/vw.caddy.tmpl`, and `drops/vw-links.caddy`).
- `install.sh`: Bootstrap script that tests, builds, and installs `podctl` and `/etc/podctl/config.toml`.
- `tests.sh`: Full unit (`go test -race -cover ./...`) and end-to-end integration test runner.

## Engineering Invariants

1. **Zero secrets or host-specific data in the repo**: This repository is public. Never commit real domains, IPs, auth keys, or tokens.
1. **No root writes inside user-owned directories**: Always check ancestor paths with `fsutil.ValidateNoSymlinkAncestors`. Write target-user files through `fsutil.WriteFileAsUser`, which streams bytes over stdin to `runuser`.
1. **Dependency injection over globals**: Accept `execx.Runner`, `oci.Selector`, `reconcile.Prompter`, `io.Writer`, and clocks as struct fields so all packages stay testable in isolation.
1. **Zero unexplained ignored errors**: Check every error, or add a comment explaining why ignoring it is safe.
1. **Internet route protection**: Require a verified mTLS client certificate or Google OAuth2 on every internet-exposed HTTPS route in `gw` (except the `auth` portal itself). Document each stack's sub-domains, roles, and per-network authentication rules in its `README.md`.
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
