# Money Tracker Stack (`mt`)

This stack runs [moneytracker](https://github.com/neoautomata/moneytracker) in one rootless Podman container managed by `podctl`.
`moneytracker` embeds Tailscale `tsnet` directly in the server binary, so this stack uses no Tailscale sidecar and no `.pod` unit.

## Source Repository

Clone the `moneytracker` source repository to a host directory outside this repository:

```bash
git clone https://github.com/neoautomata/moneytracker.git /opt/src/moneytracker
```

Store that local path in `/etc/podctl/vars.toml` when `podctl` prompts for `moneytracker_repo`.

## Components

- `mt.container`: Runs `localhost/moneytracker:latest` built from `mt.containerfile`. It mounts `mt-data.volume` at `/data`, sets `MONEYTRACKER_*` variables for `tsnet`, and enables `/healthz` on `127.0.0.1:8081`. It trusts proxy headers from `tag:gw` and injects `TS_AUTHKEY` from `mt_ts_authkey`.
- `mt.containerfile`: Multi-stage build using `golang:1.27-alpine` with `gcc` and `musl-dev` for CGO SQLite3 support, copied into `alpine:3.25`. The container runs as non-root user `app` (`10001:10001`) with `/data` owned by `10001:10001`.
- `mt-data.volume`: Persistent storage volume for `moneytracker.sqlite` (with WAL files) and Tailscale `tsnet` state (`tailscale/`).
- `drops/mt.caddy`: HTTPS Caddy route for `mt.{$SITE_DOMAIN}`, dropped into `gw`'s `services` slot.
- `drops/mt-links.caddy`: Portal link `"Money Tracker"` for role `authp/user`.

## Host Variables and Secrets

`podctl apply mt` prompts for:

- `moneytracker_repo` (host variable in `/etc/podctl/vars.toml`): Absolute path to the local `moneytracker` repository.
- `mt_ts_authkey` (Podman secret): Tailscale auth key passed as `TS_AUTHKEY` for initial `tsnet` enrollment. When `tsnet` state already exists in `/data/tailscale`, `tsnet` reuses the existing node identity.

## Authentication and Network Isolation

`drops/mt.caddy` routes traffic over Tailscale (`mt:80`) with these rules:

| Sub-domain                                     | Portal Link Role | Allowed Roles (Caddy Policy)             | Local (LAN)                        | Tailscale                          | Internet                           |
| ---------------------------------------------- | ---------------- | ---------------------------------------- | ---------------------------------- | ---------------------------------- | ---------------------------------- |
| `https://mt.{$SITE_DOMAIN}/admin*`, `/update*` | `authp/user`     | `google_auth_parent` (`admin`, `parent`) | Google auth (`google_auth_parent`) | Google auth (`google_auth_parent`) | Google auth (`google_auth_parent`) |
| `https://mt.{$SITE_DOMAIN}` (other paths)      | `authp/user`     | `google_auth` (all users)                | None (read-only)                   | None (read-only)                   | Google auth (`google_auth`)        |

Authenticated routes set `X-WEBAUTH-USER` from `{header.X-Token-User-Email}`.
Unauthenticated LAN and Tailscale routes strip `X-WEBAUTH-USER` so clients cannot spoof gateway identity headers.

> [!IMPORTANT]
> `mt.container` sets `MONEYTRACKER_TRUSTED_PROXY_TAGS=tag:gw` so `moneytracker` accepts `X-WEBAUTH-USER` only from `gw`.
> Restrict `tag:mt:80` in your Tailscale ACL policy so only `tag:gw` and authorized tailnet peers can reach `mt`.

## Initial Deployment

Apply `gw` first. Next, stage the `mt` user, secret, host variable, Quadlet units, and `gw` drops without starting the container:

```bash
sudo podctl apply --no-start mt
```

Build the initial `localhost/moneytracker:latest` image from your local repository:

```bash
sudo podctl update run mt
```

Start the stack and check its status:

```bash
sudo podctl apply mt
sudo podctl status mt
```

Open `https://mt.<SITE_DOMAIN>/admin` to complete first-administrator setup.

## Updating `mt`

Pull and rebuild immediately when new commits exist in `moneytracker`:

```bash
sudo podctl update run mt
```

`podctl` pulls the `main` branch, streams the repository and `mt.containerfile` to `podman build`, and restarts `mt.service`.
If restart fails, `podctl` restores the previous image tag.

## Backups

When `restic-ops` is present, `podctl` writes `/etc/restic/conf.d/podctl-mt.toml`.
The drop-in backs up `mt-data` (including `tailscale/`), excludes live `mt-data:moneytracker.sqlite*` files, and runs an online SQLite snapshot hook (`moneytracker`) with 10-day retention.
