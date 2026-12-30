# Gateway Stack (`gw`)

This stack runs the central Caddy reverse proxy, CoreDNS, Tailscale, and WireGuard containers in a rootless Podman pod managed by `podctl`.

## Components

- `gw.pod`: Shared pod publishing ports `8080:80` and `8443:443`.
- `caddy-custom.containerfile`: Builds `localhost/caddy-cloudflare:latest` with Cloudflare DNS, `caddy-security`, and `caddy-l4` during `podctl update run gw`.
- `gw-caddy.container.tmpl`: Reverse proxy serving a single wildcard certificate for `*.{$SITE_DOMAIN}` with Google OAuth2 and optional mTLS client authentication.
- `gw-dns.containerfile`: Builds `localhost/gw-dns:latest` by wrapping the official CoreDNS binary in Alpine so Podman can probe `127.0.0.1:8088/health`.
- `gw-dns.container.tmpl`: CoreDNS server resolving `*.{$SITE_DOMAIN}` to the gateway Tailscale IP. It also forwards loopback-only queries for `gw-caddy` (`*.{$TAILNET_DOMAIN}` to `100.100.100.100`, public queries to `/etc/resolv.conf`) and exposes `/health` on `127.0.0.1:8088`.
- `gw-ts.container`: Tailscale sidecar (`TS_HOSTNAME=gw`).
- `gw-wg.container.tmpl`: WireGuard client connecting to the public VPS tunnel.
- `gw-caddy-data.volume`, `gw-caddy-config.volume`, and `gw-ts-state.volume`: Persistent storage volumes.

## Port Redirects

`podctl` writes `/etc/nftables.d/podctl-gw.nft` and enables `podctl-nft-gw.service`.
The ruleset redirects TCP ports `80` to `8080` and `443` to `8443` for incoming and local host traffic.

## Host-Only Files

Place two private files outside this repository before starting `gw`:

1. `/home/gw/config/wg0.conf` (`0600`, owned by `gw:gw`): WireGuard client config. Set `MTU = 1420` under `[Interface]` so packets do not inherit rootless Podman's `65520` MTU.
1. `/data/certs/private-ca.crt` inside the `gw-caddy-data` volume: Private CA certificate for mTLS client verification.

## Drop Slots

Other stacks drop snippets into five slots under `/home/gw/`:

- `services` (`config/services/*.caddy`): Host-matcher route blocks imported inside `*.{$SITE_DOMAIN}`.
- `http_services` (`config/http-services/*.caddy`): Top-level `http://` site blocks.
- `portal_links` (`config/portal-links/*.caddy`): `transform user` portal UI link blocks.
- `l4_services` (`config/l4-services/*.caddy`): Layer 4 TCP/UDP listener blocks imported inside global `layer4`.
- `pod_dropins` (`.config/containers/systemd/gw.pod.d/*.conf`): Quadlet drop-ins that publish extra pod ports on demand and restart `gw-pod.service` and `gw-caddy.service`.

## Authentication and Authorization Policies

Every internet-exposed HTTPS route through `gw` must require a verified private-CA client certificate or Google OAuth2.
The only exceptions are the `auth` OAuth2 portal itself and Layer 4 SSH endpoints that enforce SSH key authentication.
Plaintext HTTP routes must redirect to HTTPS on Tailscale and the internet.

`templates/Caddyfile.tmpl` defines three `caddy-security` policies for use in service routes:

- `google_auth`: Allows `authp/admin`, `authp/user`, `authp/parent`, and `authp/kid`.
- `google_auth_parent`: Allows `authp/admin` and `authp/parent`.
- `google_auth_admin`: Allows `authp/admin` only.

`google_portal` grants `authp/user` only to accounts matching `ADMIN_EMAIL`, `PARENT_EMAILS_REGEX`, or `KID_EMAILS_REGEX`.
A final `transform user` rule (`no match role authp/user` with `block`) rejects every other Google account before issuing a portal token.

Built-in `gw` sub-domains use these access rules:

| Sub-domain            | Portal Link Role  | Allowed Roles (Caddy Policy)                                              | Local (LAN)   | Tailscale     | Internet                    |
| --------------------- | ----------------- | ------------------------------------------------------------------------- | ------------- | ------------- | --------------------------- |
| `auth.{$SITE_DOMAIN}` | Built-in portal   | `ADMIN_EMAIL`, `PARENT_EMAILS_REGEX`, `KID_EMAILS_REGEX` (others blocked) | Google portal | Google portal | Google portal               |
| `gw.{$SITE_DOMAIN}`   | All authenticated | `google_auth` (all users)                                                 | None          | None          | Google auth (`google_auth`) |

On `auth.{$SITE_DOMAIN}`, `templates/Caddyfile.tmpl` validates `redirect_url` and the `post_auth_redirect` cookie with `{{replace .HostVars.site_domain "." "\\."}}`.
Escaping literal dots in `site_domain` prevents lookalike domains from matching the open-redirect regex.
`post_auth_redirect` is a host-only `HttpOnly; Secure; SameSite=Lax` cookie (`Max-Age=300`) with no `Domain` attribute.

> [!IMPORTANT]
> `gw-ts.container` advertises `tag:gw`.
> Allow `tag:gw` to reach each installed backend stack's upstream ports in your Tailscale ACL policy (see each stack's `README.md` for exact ports).
> Allow authorized tailnet peers to reach `tag:gw:80`, `tag:gw:443`, and `tag:gw:53` (if using `gw-dns` for split DNS).

## Deployment and Updates

Stage users, host variables, secrets, and units first:

```bash
sudo podctl apply --no-start gw
```

Build the initial `localhost/gw-dns:latest` and `localhost/caddy-cloudflare:latest` images:

```bash
sudo podctl update run gw
```

Copy `wg0.conf` and `/data/certs/private-ca.crt`, then start the stack:

```bash
sudo podctl apply gw
```

`podctl update run gw` applies 7-day delayed SemVer updates for `gw-ts`, `gw-dns`, `gw-wg`, and custom Caddy builds.

## Backups

When `restic-ops` is present, `podctl` writes `/etc/restic/conf.d/podctl-gw.toml`.
The drop-in backs up `gw-caddy-data`, `gw-ts-state`, and `/home/gw/config`, and excludes `gw-caddy-config` and Caddy lock files.
