# VaultWarden Stack (`vw`)

This stack runs VaultWarden and a Tailscale sidecar in a rootless Podman pod managed by `podctl`.

## Components

- `vw.pod`: Shared pod namespace for `vw-ts` and `vw-vw`.
- `vw-ts.container`: Tailscale sidecar (`TS_HOSTNAME=vw`, health check on `127.0.0.1:8080`).
- `vw-vw.container`: VaultWarden server (`docker.io/vaultwarden/server:latest`, `SIGNUPS_ALLOWED=false`).
- `vw-data.volume` and `vw-ts-state.volume`: Persistent storage volumes for VaultWarden data and Tailscale state.
- `drops/vw.caddy`: Caddy route for `vw.{$SITE_DOMAIN}` dropped into `gw`.
- `drops/vw-links.caddy`: Portal link for role `authp/user`.

## Access Control

`drops/vw.caddy` applies three access rules:

- Clients presenting a valid private-CA certificate with `CN=vw.{$SITE_DOMAIN}` bypass Google OAuth2 so mobile and desktop sync clients work from the internet.
- Local LAN and Tailscale traffic connects directly to `vw` on port `80`.
- Internet requests without a matching client certificate require `google_auth`.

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
