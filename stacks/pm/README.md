# PhoneMon Stack (`pm`)

This stack deploys the [PhoneMon](https://github.com/neoautomata/phone_mon) server and a Tailscale sidecar in a rootless Podman pod managed by `podctl`.

## Source Repository

Clone the PhoneMon source repository to a host directory outside this repository:

```bash
git clone https://github.com/neoautomata/phone_mon.git /opt/src/phone_mon
```

Store that local path in `/etc/podctl/vars.toml` when `podctl` prompts for `phone_mon_repo`.

## Components

- `pm.pod`: Shared pod namespace for `pm-ts` and `pm-pm`.
- `pm-ts.container`: Tailscale sidecar (`TS_HOSTNAME=pm`, health check on `127.0.0.1:9002`).
- `pm-pm.container`: PhoneMon server built from `pm-server.containerfile` (`0.0.0.0:8080`, SQLite DB at `/data/phonemon.db`).
- `pm-data.volume` and `pm-ts-state.volume`: Persistent storage volumes for SQLite data and Tailscale state.
- `drops/pm.caddy`: Caddy routes for `pm.{$SITE_DOMAIN}` dropped into `gw`.
- `drops/pm-links.caddy`: Portal link for role `authp/parent`.

## Authentication

`drops/pm.caddy` splits routes between client-certificate mTLS and Google OAuth2:

| Path                         | LAN / Tailscale                    | Internet                           |
| ---------------------------- | ---------------------------------- | ---------------------------------- |
| `/ingest/v1`, `/ingest/v1/*` | Client cert only (no Google auth)  | Client cert only (no Google auth)  |
| `/` and `/api/v1/*`          | Google auth (`google_auth_parent`) | Google auth (`google_auth_parent`) |

Ingest requests require a valid private-CA client certificate and forward `X-Client-Cert-CN` to `pm-pm`.
Web interface requests always require `google_auth_parent` (`authp/parent` or `authp/admin`) and strip `X-Client-Cert-CN`.

## Initial Deployment

Stage the user, host variable, secret, and Quadlet units first:

```bash
podctl apply --no-start pm
```

Build the initial `localhost/phonemon-server:latest` image from your local checkout:

```bash
podctl update run pm
```

Start the pod and reload `gw`:

```bash
podctl apply pm
podctl exec gw gw-caddy -- caddy reload --config /etc/caddy/Caddyfile
```

## Updating PhoneMon

Pull and rebuild immediately when new commits exist in `phone_mon`:

```bash
podctl update run pm
```

`podctl` pulls the `main` branch, streams `server/` and `pm-server.containerfile` to `podman build`, and restarts `pm-pm.service`.
If restart fails, `podctl` restores the previous image tag.

## Backups

When `restic-ops` is present, `podctl` writes `/etc/restic/conf.d/podctl-pm.toml`.
The drop-in backs up `pm-data` and `pm-ts-state` and runs an online SQLite backup of `phonemon.db` to `/var/local/podctl-backups/pm`.
