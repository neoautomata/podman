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

- `mt.container`: Runs `localhost/moneytracker:latest` built from `mt.containerfile`. It mounts `mt-data.volume` at `/data`, sets `MONEYTRACKER_*` environment variables for `tsnet` mode, trusts proxy headers from `tag:gw`, and injects `TS_AUTHKEY` from the `mt_ts_authkey` secret.
- `mt.containerfile`: Multi-stage build using `golang:1.27-alpine` with `gcc` and `musl-dev` for CGO SQLite3 support, copied into `alpine:3.21` with `ca-certificates`.
- `mt-data.volume`: Persistent storage volume for `moneytracker.sqlite` (with WAL files) and Tailscale `tsnet` state (`tailscale/`).
- `drops/mt.caddy`: HTTPS Caddy route for `mt.{$SITE_DOMAIN}`, dropped into `gw`'s `services` slot.
- `drops/mt-links.caddy`: Portal link `"Money Tracker"` for role `authp/user`.

## Host Variables and Secrets

`podctl apply mt` prompts for:

- `moneytracker_repo` (host variable in `/etc/podctl/vars.toml`): Absolute path to the local `moneytracker` repository.
- `mt_ts_authkey` (Podman secret): Tailscale auth key passed as `TS_AUTHKEY` for initial `tsnet` enrollment. When migrated `tsnet` state already exists in `/data/tailscale`, `tsnet` reuses the existing node identity.

## Authentication and Network Isolation

`drops/mt.caddy` routes traffic over Tailscale (`mt:80`) with these rules:

| Route                                          | LAN / Tailscale                    | Internet                           | Upstream Header                                                                                   |
| ---------------------------------------------- | ---------------------------------- | ---------------------------------- | ------------------------------------------------------------------------------------------------- |
| `https://mt.{$SITE_DOMAIN}/admin*`, `/update*` | Google auth (`google_auth_parent`) | Google auth (`google_auth_parent`) | `X-WEBAUTH-USER` set from `{header.X-Token-User-Email}`                                           |
| `https://mt.{$SITE_DOMAIN}` (other paths)      | No Caddy auth                      | Google auth (`google_auth`)        | Strips `X-WEBAUTH-USER` on LAN and Tailscale, sets from `{header.X-Token-User-Email}` on Internet |

> [!IMPORTANT]
> `mt.container` sets `MONEYTRACKER_TRUSTED_PROXY_TAGS=tag:gw` so `moneytracker` accepts `X-WEBAUTH-USER` only from `gw`.
> Restrict `tag:mt:80` in your Tailscale ACL policy so only `tag:gw` and authorized tailnet peers can reach `mt`.

## Migrating from `/root/moneytracker`

Complete these steps on the host to migrate an existing `/root/moneytracker` Docker instance to `podctl`:

1. Stop and disable the legacy `moneytracker` container so SQLite finishes pending writes and the `tsnet` node name does not conflict.
1. Apply `gw` first if it is not installed yet.
1. Stage the `mt` user, secret, host variable, Quadlet units, and `gw` drops without starting the container:

```bash
sudo podctl apply --no-start mt
```

1. Build the initial `localhost/moneytracker:latest` image from your local repository:

```bash
sudo podctl update run mt
```

1. Archive the SQLite database files and `tailscale/` state from `/root/moneytracker`, excluding the legacy binary and `.bak` file, and import them into `mt-data.volume`:

```bash
sudo tar -C /root/moneytracker --exclude='./moneytracker' --exclude='./moneytracker.sqlite.bak' -cf /tmp/mt-data.tar .
sudo podctl volume import mt mt-data /tmp/mt-data.tar
sudo rm -f /tmp/mt-data.tar
```

1. Start the `mt` container and check its status and logs:

```bash
sudo podctl apply mt
sudo podctl status mt
sudo podctl logs -f mt mt
```

`moneytracker` preserves permissions on the existing `moneytracker.sqlite` file and reuses the `tsnet` node state in `/data/tailscale`.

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
