# VaultWarden Stack (`vw`)

This stack runs VaultWarden and a Tailscale sidecar in a rootless Podman pod managed by `podctl`.

## Components

- `vw.pod`: Shared pod namespace for `vw-ts` and `vw-vw`.
- `vw-ts.container`: Tailscale sidecar (`TS_HOSTNAME=vw`, health check on `127.0.0.1:8080`).
- `vw-vw.container`: VaultWarden server (`docker.io/vaultwarden/server:latest`, `SIGNUPS_ALLOWED=false`).
- `vw-data.volume` and `vw-ts-state.volume`: Persistent storage volumes for VaultWarden data and Tailscale state.
- `drops/vw.caddy.tmpl`: Caddy route template for `vw.{$SITE_DOMAIN}` dropped into `gw`.
- `drops/vw-links.caddy`: Portal link for role `authp/user`.

## Authentication and Network Isolation

`drops/vw.caddy.tmpl` combines network checks, mTLS client certificates, and Google OAuth2:

| Sub-domain          | Portal Link Role | Allowed Roles (Caddy Policy)           | Local (LAN)                      | Tailscale                        | Internet                                                                           |
| ------------------- | ---------------- | -------------------------------------- | -------------------------------- | -------------------------------- | ---------------------------------------------------------------------------------- |
| `vw.{$SITE_DOMAIN}` | `authp/user`     | `google_auth` (all users) or mTLS cert | None at Caddy (VaultWarden auth) | None at Caddy (VaultWarden auth) | mTLS (`CN=vw.<site_domain>`) or Google auth (`google_auth`), plus VaultWarden auth |

Mobile and desktop sync clients present a private-CA certificate with `CN=vw.<site_domain>` so they sync over the internet without Google OAuth2 redirects.
`drops/vw.caddy.tmpl` renders `^CN=vw\.{{replace .HostVars.site_domain "." "\\."}}(,|$)` from the `site_domain` host variable.
Escaping literal dots in `site_domain` rejects lookalike certificate CNs.

> [!IMPORTANT]
> `vw-ts.container` advertises `tag:vw`.
> Configure Tailscale ACLs to allow only `tag:gw` to access `tag:vw:80` so tailnet peers cannot bypass `gw` authentication.

## Deployment and Updates

Apply `gw` first, then apply `vw`:

```bash
sudo podctl apply vw
```

`podctl` prompts for `vw_ts_authkey`, `vw_admin_token`, `vw_domain`, and `site_domain`, installs units and `gw` drops, and reloads Caddy.
`podctl update run vw` applies 7-day delayed SemVer updates for `vw-ts` and `vw-vw`.

## Backups

When `restic-ops` is present, `podctl` writes `/etc/restic/conf.d/podctl-vw.toml`.
The drop-in backs up `vw-data` and `vw-ts-state`, excludes `icon_cache`, `tmp`, and live `db.sqlite3*` files, and runs an online SQLite backup to `/var/local/podctl-backups/vw`.
