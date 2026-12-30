# Notification Stack (`notify`)

This stack runs a self-hosted notification hub with Apprise API, an Alertmanager webhook bridge, a self-hosted `ntfy` push server, and a Tailscale sidecar managed by `podctl`.

## Components

- `notify.pod`: Shared pod namespace for `notify-ts`, `notify-ntfy`, `notify-apprise`, and `notify-bridge`.
- `notify-ts.container`: Tailscale sidecar (`TS_HOSTNAME=notify`, health check on `127.0.0.1:8080`).
- `notify-ntfy.container.tmpl`: Self-hosted `ntfy` push server (`docker.io/binwiederhier/ntfy:latest`, port `8081`, `auth-default-access: deny-all`).
- `notify-apprise.container`: Apprise notification API (`docker.io/caronc/apprise:latest`, port `8000`, `APPRISE_STATEFUL_MODE=simple`).
- `notify-bridge.container.tmpl`: Python stdlib HTTP bridge (`docker.io/library/python:3-alpine`, port `8082`) that converts Alertmanager webhooks into Apprise `/notify/<key>` JSON payloads with a link to Karma (`https://alerts.<site_domain>`).
- `templates/ntfy-server.yml.tmpl`: `ntfy` server configuration rendered to `~notify/config/ntfy-server.yml`.
- `templates/bridge.py`: Alertmanager-to-Apprise bridge script copied verbatim (`render = false`) to `~notify/config/bridge.py`.
- `notify-ts-state.volume`, `notify-apprise-config.volume`, `notify-ntfy-cache.volume`, and `notify-ntfy-auth.volume`: Persistent storage volumes for Tailscale, Apprise configurations, `ntfy` message cache, and `ntfy` user authentication.
- `drops/notify.caddy.tmpl`: Caddy HTTPS route template for `ntfy.{$SITE_DOMAIN}` and `apprise.{$SITE_DOMAIN}` dropped into `gw`.
- `drops/notify-links.caddy`: Admin portal links for Apprise and `ntfy`.

## Host Variables and Secrets

`podctl apply notify` prompts for:

- `site_domain` (host variable in `/etc/podctl/vars.toml`): Primary site domain used for `ntfy` `base-url` and Karma dashboard links.
- `notify_ts_authkey` (Podman secret): Tailscale auth key for `notify`.

## Authentication and Network Isolation

`drops/notify.caddy.tmpl` renders `(^|,)CN=ntfy\.{{replace .HostVars.site_domain "." "\\."}}(,|$)` from `site_domain`.

| Sub-domain                                                  | Portal Link Role | Allowed Roles (Caddy Policy)               | Local (LAN)                                | Tailscale                                  | Internet                                                                              |
| ----------------------------------------------------------- | ---------------- | ------------------------------------------ | ------------------------------------------ | ------------------------------------------ | ------------------------------------------------------------------------------------- |
| `ntfy.{$SITE_DOMAIN}`                                       | `authp/admin`    | `google_auth_admin` (`admin`) or mTLS cert | None at Caddy (`ntfy` user and token auth) | None at Caddy (`ntfy` user and token auth) | mTLS (`CN=ntfy.<site_domain>`) or Google auth (`google_auth_admin`), plus `ntfy` auth |
| `apprise.{$SITE_DOMAIN}` (`POST /notify`, `POST /notify/*`) | `authp/admin`    | `google_auth_admin` (`admin`)              | None at Caddy (Apprise config key)         | None at Caddy (Apprise config key)         | Google auth (`google_auth_admin`) + Apprise config key                                |
| `apprise.{$SITE_DOMAIN}` (other paths and Web UI)           | `authp/admin`    | `google_auth_admin` (`admin`)              | Google auth (`google_auth_admin`)          | Google auth (`google_auth_admin`)          | Google auth (`google_auth_admin`)                                                     |

### Mobile App Client Certificate Setup

The `ntfy` Android app supports mutual TLS via a `.p12` (PKCS#12) client certificate bundle:

1. Issue a client certificate signed by the `gw` private CA with `CN=ntfy.<site_domain>` and export it as a password-protected `.p12` bundle.
1. Transfer the `.p12` file to the mobile device.
1. Open the `ntfy` app and go to **Settings -> Advanced -> Manage certificates -> Add client certificates**.
1. Import the `.p12` file and enter its password.

> [!IMPORTANT]
> `notify-ts.container` advertises `tag:notify`.
> Restrict `tag:notify:8000` and `tag:notify:8081` to `tag:gw` (and trusted LAN/Tailscale callers such as Home Assistant).
> Restrict `tag:notify:8082` strictly to `tag:vmetrics` so only Alertmanager can call the webhook bridge.

## Initial Setup

1. Apply `gw` first, then apply `notify`:

   ```bash
   sudo podctl apply notify
   ```

1. Create an `ntfy` user, topic access rule, and token for Apprise and your phone:

   ```bash
   sudo podctl exec notify notify-ntfy ntfy user add --role=admin admin
   sudo podctl exec notify notify-ntfy ntfy token add admin
   ```

1. Open `https://apprise.<site_domain>` in your browser, create a configuration with key `alerts`, and add your targets (one per line):

   ```text
   ntfy://<ntfy_token>@127.0.0.1:8081/alerts
   tgram://<bot_token>/<chat_id>
   ```

1. Connect Home Assistant (optional) using its native `apprise` integration pointed at `https://apprise.<site_domain>/notify/<key>` (or over Tailscale at `http://notify.<tailnet_domain>:8000/notify/<key>`).

## Updates

`podctl update run notify` applies 7-day delayed SemVer updates for `notify-ts`, `notify-ntfy`, `notify-apprise`, and `notify-bridge`.

## Backups

When `restic-ops` is present, `podctl` writes `/etc/restic/conf.d/podctl-notify.toml`.
The drop-in backs up `notify-apprise-config`, `notify-ntfy-auth`, `notify-ts-state`, and `/home/notify/config`.
It excludes live `user.db*` files and runs an online SQLite backup of `user.db` to `/var/local/podctl-backups/notify` with 10-day retention.
