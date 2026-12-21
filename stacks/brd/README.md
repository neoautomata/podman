# Board Stack (`brd`)

This stack runs the [brd](https://github.com/neoautomata/brd) e-paper wall display server in a single rootless Podman container managed by `podctl`.
`brd` embeds Tailscale `tsnet` directly in the server binary, so this stack uses no Tailscale sidecar and no `.pod` unit.

## Source Repository

Clone the `brd` source repository to a host directory outside this repository:

```bash
git clone https://github.com/neoautomata/brd.git /opt/src/brd
```

Store that local path in `/etc/podctl/vars.toml` when `podctl` prompts for `brd_repo`.

## Components

- `brd.container.tmpl`: `brd` server built from `brd.containerfile` (`localhost/brd:latest`). It mounts `~brd/config/config.json` read-only at `/config/config.json`, mounts `brd-data.volume` at `/data`, sets `ShmSize=256m` for headless Chromium, and injects `TS_AUTHKEY` from the `brd_ts_authkey` Podman secret.
- `brd.containerfile`: Multi-stage build using `golang:1.27-alpine` and `alpine:3.21` with `chromium`, `ca-certificates`, `tzdata`, `font-dejavu`, `font-noto`, and `font-noto-emoji`.
- `brd-data.volume`: Persistent storage volume for notes (`contents/`), Google OAuth2 files (`client_secret.json`, `token.json`), Tailscale `tsnet` state (`tailscale/`), and rendered display files (`screenshots/`, `imgs/`).
- `drops/brd.caddy`: HTTPS Caddy route for `brd.{$SITE_DOMAIN}`, dropped into `gw`'s `services` slot.
- `drops/brd-http.caddy`: LAN-only HTTP Caddy route for `http://brd.{$SITE_DOMAIN}`, dropped into `gw`'s `http_services` slot for the ESP32 display.
- `drops/brd-links.caddy`: Portal link `"Board"` for role `authp/user`.

## Host Variables and Secrets

`podctl apply brd` prompts for:

- `brd_repo` (host variable in `/etc/podctl/vars.toml`): Absolute path to the local `brd` repository checkout.
- `brd_ts_authkey` (Podman secret): Tailscale auth key passed as `TS_AUTHKEY` for initial `tsnet` enrollment. When migrated `tsnet` state already exists in `/data/tailscale`, `tsnet` reuses the existing node identity.

## Authentication and Network Isolation

`drops/brd.caddy` and `drops/brd-http.caddy` route traffic over Tailscale (`brd:80`) with these rules:

| Route                                                                       | LAN / Tailscale                    | Internet                           | Upstream Header                                                                                   |
| --------------------------------------------------------------------------- | ---------------------------------- | ---------------------------------- | ------------------------------------------------------------------------------------------------- |
| `https://brd.{$SITE_DOMAIN}/edit*`, `/update*`, `/newtoken*`, `/savetoken*` | Google auth (`google_auth_parent`) | Google auth (`google_auth_parent`) | `X-WEBAUTH-USER` set from `{header.X-Token-User-Email}`                                           |
| `https://brd.{$SITE_DOMAIN}` (other paths)                                  | No Caddy auth                      | Google auth (`google_auth`)        | Strips `X-WEBAUTH-USER` on LAN and Tailscale, sets from `{header.X-Token-User-Email}` on Internet |
| `http://brd.{$SITE_DOMAIN}`                                                 | No Caddy auth (`@localnet` only)   | Permanent redirect to HTTPS        | Strips `X-WEBAUTH-USER`                                                                           |

> [!IMPORTANT]
> In `~brd/config/config.json`, set `"trust_webauth_header": true` and `"trusted_proxy_tags": ["tag:gw"]`.
> Restrict `tag:brd:80` in your Tailscale ACL policy so only `tag:gw` and authorized tailnet peers can reach `brd`.

## Host Configuration File (`config.json`)

`brd` keeps its host-specific JSON configuration outside this repository at `~brd/config/config.json` with mode `0600` and owner `brd:brd`.
Adjust these fields for containerized execution:

- `"data_dir": "/data"`
- `"local_addr": "127.0.0.1:1234"` (required by the container health check on `/ckengine5.css`)
- `"chrome_path": ""` (auto-detects Chromium inside the container)
- `"chrome_no_sandbox": true` (required inside a rootless container with `DropCapability=ALL`)
- `"trust_webauth_header": true`
- `"trusted_proxy_tags": ["tag:gw"]`

## Migrating from `/root/brd`

Complete these steps on the host to migrate an existing `/root/brd` installation to `podctl`:

1. Stop and disable the legacy `/root/brd` service so it does not conflict with the `tsnet` node name.
1. Apply `gw` first if it is not installed yet.
1. Stage the `brd` user, secret, host variable, Quadlet units, and `gw` drops without starting the container:

```bash
sudo podctl apply --no-start brd
```

1. Build the initial `localhost/brd:latest` image from your local checkout:

```bash
sudo podctl update run brd
```

1. Copy `/root/brd/config.json` into `~brd/config/config.json`, fix ownership and permissions, and update the container fields listed above:

```bash
sudo install -d -m 0700 -o brd -g brd ~brd/config
sudo install -m 0600 -o brd -g brd /root/brd/config.json ~brd/config/config.json
sudo "$EDITOR" ~brd/config/config.json
```

1. Archive your existing `brd` data directory (the `data_dir` path from your legacy `/root/brd/config.json`) and import it into `brd-data.volume`:

```bash
sudo tar -C /path/to/legacy-data-dir -cf /tmp/brd-data.tar .
sudo podctl volume import brd brd-data /tmp/brd-data.tar
sudo rm -f /tmp/brd-data.tar
```

1. Start the `brd` container and verify its status and logs:

```bash
sudo podctl apply brd
sudo podctl status brd
sudo podctl logs -f brd brd
```

`brd` sets mode `0700` on `/data` and its subdirectories on startup.

## Updating `brd`

Pull and rebuild immediately when new commits exist in `brd`:

```bash
sudo podctl update run brd
```

`podctl` pulls the `main` branch, streams the repository and `brd.containerfile` to `podman build`, and restarts `brd.service`.
If restart fails, `podctl` restores the previous image tag.

## Backups

When `restic-ops` is present, `podctl` writes `/etc/restic/conf.d/podctl-brd.toml`.
The drop-in backs up `brd-data` and `~brd/config` (`config.json`), while excluding regenerated display files (`brd-data:screenshots/**` and `brd-data:imgs/**`).
