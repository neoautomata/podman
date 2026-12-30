# Forgejo Stack (`fj`)

This stack runs Forgejo on an internet-isolated internal network with a Tailscale sidecar managed by `podctl`.

## Components

- `fj-internal.network`: Internal-only Podman network (`10.89.101.0/24`, `Internal=true`) with no internet route.
- `fj-ts.container.tmpl`: Dual-homed Tailscale sidecar (`TS_HOSTNAME=fj`, `10.89.101.2`, health check on `127.0.0.1:8080`). It reads `/config/serve.json` via `TS_SERVE_CONFIG` and forwards Tailscale TCP ports `3000` and `3522` to `fj-fj`.
- `fj-fj.container.tmpl`: Rootless Forgejo server (`codeberg.org/forgejo/forgejo:17-rootless`, `10.89.101.10`) attached only to `fj-internal.network`. It serves HTTP on port `3000` and built-in SSH on port `3522`.
- `templates/serve.json`: Tailscale Serve TCP forwarding config rendered to `~fj/config/serve.json`.
- `fj-data.volume`, `fj-config.volume`, and `fj-ts-state.volume`: Persistent storage volumes for repositories, config, and Tailscale state.
- `drops/fj.caddy`: Caddy HTTPS route for `fj.{$SITE_DOMAIN}` dropped into `gw`.
- `drops/fj-l4.caddy`: Caddy Layer 4 SSH proxy on port `3522` dropped into `gw`.
- `drops/fj-pod.conf`: Quadlet drop-in publishing `3522:3522` on `gw.pod` only when you install `fj`.
- `drops/fj-links.caddy`: Portal link for role `authp/user`.

## Authentication and Network Isolation

`drops/fj.caddy` protects the web UI with `gw` authentication on external networks, and `drops/fj-l4.caddy` forwards Git SSH on port `3522`:

| Sub-domain                     | Portal Link Role | Allowed Roles (Caddy Policy) | Local (LAN)                  | Tailscale                    | Internet                                   |
| ------------------------------ | ---------------- | ---------------------------- | ---------------------------- | ---------------------------- | ------------------------------------------ |
| `https://fj.{$SITE_DOMAIN}`    | `authp/user`     | `google_auth` (all users)    | None at Caddy (Forgejo auth) | None at Caddy (Forgejo auth) | Google auth (`google_auth`) + Forgejo auth |
| `ssh://fj.{$SITE_DOMAIN}:3522` | None             | SSH key only (Layer 4)       | SSH key only                 | SSH key only                 | SSH key only                               |

Forgejo's built-in Go SSH server (`START_SSH_SERVER=true`) accepts only SSH public keys registered in Forgejo and denies interactive shell access.
To accept Git SSH over the internet, forward TCP port `3522` from the WireGuard VPS to `gw-wg` on port `3522`.

> [!IMPORTANT]
> `fj-ts.container` advertises `tag:fj`.
> Configure Tailscale ACLs to allow only `tag:gw` to access `tag:fj:3000` and `tag:fj:3522` so tailnet peers cannot bypass `gw` authentication.

## Deployment and First-Time Admin Setup

Apply `gw` first, then apply `fj`:

```bash
sudo podctl apply gw
sudo podctl apply fj
```

`podctl` prompts for `fj_ts_authkey` and `site_domain`, installs units and `gw` drops, restarts `gw-pod.service` to publish port `3522`, and reloads Caddy.

Because `DISABLE_REGISTRATION=true` and `INSTALL_LOCK=true` disable the web installer, create the initial admin account with `podctl exec`:

```bash
sudo podctl exec fj fj-fj -- forgejo admin user create \
  --admin \
  --username admin \
  --email admin@example.com \
  --random-password \
  --must-change-password
```

Sign in at `https://fj.<site_domain>` with the generated password and set a new password when prompted.
Add your SSH public key under **Settings -> SSH / GPG Keys**, then test Git SSH access:

```bash
ssh -T -p 3522 git@fj.<site_domain>
```

## Updates and Backups

`podctl update run fj` applies 7-day delayed SemVer updates for `fj-ts` and `fj-fj`.
`tag_pattern` pins Forgejo to major version `17` (`^17\.[0-9]+\.[0-9]+-rootless$`).
When a newer Forgejo major release meets `min_age_days`, `podctl update` warns and prints the adopt command.

When `restic-ops` is present, `podctl` writes `/etc/restic/conf.d/podctl-fj.toml`.
The drop-in backs up `fj-data`, `fj-config`, and `fj-ts-state`, excludes live `forgejo.db*`, `queues`, `tmp`, and `indexers`, and runs an online SQLite backup to `/var/local/podctl-backups/fj`.
