# VaultWarden Stack (`vw`)

This stack runs VaultWarden and a Tailscale sidecar in a rootless Podman pod managed by `podctl`.

## Components

- `vw.pod`: Shared pod namespace for `vw-ts` and `vw-vw`.
- `vw-ts.container`: Tailscale sidecar (`TS_HOSTNAME=vw`, health check on `127.0.0.1:8080`).
- `vw-vw.container`: VaultWarden server (`docker.io/vaultwarden/server:latest`, `SIGNUPS_ALLOWED=false`).
- `vw-data.volume` and `vw-ts-state.volume`: Persistent storage volumes for VaultWarden data and Tailscale state.
- `drops/vw.caddy`: Caddy route for `vw.{$SITE_DOMAIN}` dropped into `gw`.
- `drops/vw-links.caddy`: Portal link for role `authp/user`.

## Authentication

`drops/vw.caddy` combines network checks, mTLS client certificates, and Google OAuth2:

| Route               | LAN / Tailscale | Internet (with `CN=vw.{$SITE_DOMAIN}` cert) | Internet (no matching cert) |
| ------------------- | --------------- | ------------------------------------------- | --------------------------- |
| `vw.{$SITE_DOMAIN}` | No auth         | Client cert only (bypasses Google auth)     | Google auth (`google_auth`) |

Mobile and desktop sync clients present a private-CA certificate with `CN=vw.{$SITE_DOMAIN}` so they sync over the internet without Google OAuth2 redirects.

## Deployment and Updates

Apply `gw` first, then apply `vw`:

```bash
podctl apply vw
```

`podctl` prompts for `vw_ts_authkey`, `vw_admin_token`, and `vw_domain`, installs units and `gw` drops, and reloads Caddy.
`podctl update run vw` applies 7-day delayed SemVer updates for `vw-ts` and `vw-vw`.

## Backups

When `restic-ops` is present, `podctl` writes `/etc/restic/conf.d/podctl-vw.toml`.
The drop-in backs up `vw-data` and `vw-ts-state`, excludes `icon_cache`, `tmp`, and live `db.sqlite3*` files, and runs an online SQLite backup to `/var/local/podctl-backups/vw`.
