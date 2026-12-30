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

- `brd.container.tmpl`: `brd` server built from `brd.containerfile` (`localhost/brd:latest`). It sets `UserNS=keep-id:uid=10001,gid=10001` so container UID `10001` maps to host user `brd` and reads `0600` `~brd/config/config.json`. It mounts `~brd/config/config.json` read-only at `/config/config.json` and `brd-data.volume` at `/data`. It sets `ShmSize=256m` for headless Chromium and injects `TS_AUTHKEY` from `brd_ts_authkey`.
- `brd.containerfile`: Multi-stage build using `golang:1.27-alpine` and `alpine:3.25` with Chromium and fonts. The container runs as non-root user `app` (`10001:10001`) with `/data` owned by `10001:10001`.
- `brd-data.volume`: Persistent storage volume for notes (`contents/`), Google OAuth2 files (`client_secret.json`, `token.json`), Tailscale `tsnet` state (`tailscale/`), and rendered display files (`screenshots/`, `imgs/`).
- `drops/brd.caddy`: HTTPS Caddy route for `brd.{$SITE_DOMAIN}`, dropped into `gw`'s `services` slot.
- `drops/brd-http.caddy`: LAN-only HTTP Caddy route for `http://brd.{$SITE_DOMAIN}`, dropped into `gw`'s `http_services` slot. On `@localnet`, it serves only `/img`, `/img.sha`, `/img2`, and `/img2.sha` and redirects all other paths to HTTPS.
- `drops/brd-links.caddy`: Portal link `"Board"` for role `authp/user`.

## Host Variables and Secrets

`podctl apply brd` prompts for:

- `brd_repo` (host variable in `/etc/podctl/vars.toml`): Absolute path to the local `brd` repository checkout.
- `brd_ts_authkey` (Podman secret): Tailscale auth key passed as `TS_AUTHKEY` for initial `tsnet` enrollment. When `tsnet` state already exists in `/data/tailscale`, `tsnet` reuses the existing node identity.

## Authentication and Network Isolation

`drops/brd.caddy` and `drops/brd-http.caddy` route traffic over Tailscale (`brd:80`) with these rules:

| Route                                                                       | LAN / Tailscale                    | Internet                           | Upstream Header                                                                                   |
| --------------------------------------------------------------------------- | ---------------------------------- | ---------------------------------- | ------------------------------------------------------------------------------------------------- |
| `https://brd.{$SITE_DOMAIN}/edit*`, `/update*`, `/newtoken*`, `/savetoken*` | Google auth (`google_auth_parent`) | Google auth (`google_auth_parent`) | `X-WEBAUTH-USER` set from `{header.X-Token-User-Email}`                                           |
| `https://brd.{$SITE_DOMAIN}` (other paths)                                  | No Caddy auth                      | Google auth (`google_auth`)        | Strips `X-WEBAUTH-USER` on LAN and Tailscale, sets from `{header.X-Token-User-Email}` on Internet |
| `http://brd.{$SITE_DOMAIN}/img`, `/img.sha`, `/img2`, `/img2.sha`           | No Caddy auth (`@localnet` only)   | Permanent redirect to HTTPS        | Strips `X-WEBAUTH-USER`                                                                           |
| `http://brd.{$SITE_DOMAIN}` (other paths)                                   | Permanent redirect to HTTPS        | Permanent redirect to HTTPS        | None                                                                                              |

ACL intent:

- Plaintext HTTP serves only the four e-paper display image and hash endpoints on `@localnet`. All other paths and non-LAN traffic redirect to HTTPS.
- Editing and token endpoints (`/edit*`, `/update*`, `/newtoken*`, `/savetoken*`) require `google_auth_parent` on every network to prevent unauthorized changes.
- Unauthenticated LAN and Tailscale routes strip `X-WEBAUTH-USER` so clients cannot spoof gateway identity headers.

> [!IMPORTANT]
> In `~brd/config/config.json`, set `"trust_webauth_header": true` and `"trusted_proxy_tags": ["tag:gw"]`.
> Restrict `tag:brd:80` in your Tailscale ACL policy so only `tag:gw` and authorized tailnet peers can reach `brd`.

## Host Configuration File (`config.json`)

`brd` keeps its host-specific JSON configuration outside this repository at `~brd/config/config.json` with mode `0600` and owner `brd:brd`.
Adjust these fields for containerized execution:

- `"data_dir": "/data"`
- `"local_addr": "127.0.0.1:1234"` (required by the container health check on `/healthz`)
- `"chrome_path": ""` (auto-detects Chromium inside the container)
- `"chrome_no_sandbox": true` (required inside a rootless container with `DropCapability=ALL`)
- `"trust_webauth_header": true`
- `"trusted_proxy_tags": ["tag:gw"]`

## Initial Deployment

Apply `gw` first. Next, stage the `brd` user, secret, host variable, Quadlet units, and `gw` drops without starting the container:

```bash
sudo podctl apply --no-start brd
```

Build the initial `localhost/brd:latest` image from your local repository:

```bash
sudo podctl update run brd
```

Create `~brd/config/config.json` with mode `0600` and owner `brd:brd` using the container settings listed above:

```bash
sudo install -d -m 0700 -o brd -g brd ~brd/config
sudo install -m 0600 -o brd -g brd /dev/null ~brd/config/config.json
sudo "$EDITOR" ~brd/config/config.json
```

Start the stack and check its status:

```bash
sudo podctl apply brd
sudo podctl status brd
```

> [!NOTE]
> If `brd-data.volume` ran previously without `UserNS=keep-id`, reset its ownership to `brd:brd` (`0:0` in `podman unshare`) once before starting `brd`:
>
> ```bash
> sudo runuser -u brd -- podman unshare chown -R 0:0 "$(sudo runuser -u brd -- podman volume inspect brd-data --format '{{.Mountpoint}}')"
> ```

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
