# VictoriaMetrics Stack (`vmetrics`)

This stack runs VictoriaMetrics, VictoriaLogs, `vmalert`, Grafana, and a Tailscale sidecar in a rootless Podman pod managed by `podctl`.

## Components

- `vmetrics.pod`: Shared pod namespace for all five `vmetrics` containers.
- `vmetrics-ts.container`: Tailscale sidecar (`TS_HOSTNAME=vmetrics`, health check on `127.0.0.1:8080`).
- `vmetrics-db.container.tmpl`: VictoriaMetrics server (`docker.io/victoriametrics/victoria-metrics:latest`, port `8428`, 10-year retention).
- `vmetrics-logs.container`: VictoriaLogs server (`docker.io/victoriametrics/victoria-logs:latest`, port `9428`, 31-day retention).
- `vmetrics-alert.container`: `vmalert` alerting engine (`docker.io/victoriametrics/vmalert:latest`, port `8880`).
- `vmetrics-grafana.container`: Grafana dashboard server (`docker.io/grafana/grafana:latest`, port `3000`, proxy authentication on `X-WEBAUTH-USER`).
- `vmetrics-ts-state.volume`, `vmetrics-metrics-data.volume`, `vmetrics-logs-data.volume`, `vmetrics-rules-data.volume`, and `vmetrics-grafana-data.volume`: Persistent storage volumes for Tailscale, time-series metrics, logs, alert rules, and Grafana.
- `drops/vmetrics.caddy`: Caddy routes for `grafana`, `vlogs`, `vmalert`, and `vmetrics` dropped into `gw`.
- `drops/vmetrics-links.caddy`: Portal links for `authp/user` (Grafana) and `authp/admin` (Victoria Logs, Victoria Metrics, and VM Alert).

## Host-Only Files

Place one private file outside this repository before starting `vmetrics`:

- `/home/vmetrics/config/scrape-config.yaml` (`0644`, owned by `vmetrics:vmetrics`): Prometheus scrape configuration mounted read-only at `/scrape.yaml` inside `vmetrics-db`.

## Authentication and Network Isolation

`drops/vmetrics.caddy` protects all four endpoints with `gw` authorization policies:

| Route                     | LAN / Tailscale             | Internet                    | Application Auth                                                                 |
| ------------------------- | --------------------------- | --------------------------- | -------------------------------------------------------------------------------- |
| `grafana.{$SITE_DOMAIN}`  | Google auth (`google_auth`) | Google auth (`google_auth`) | Grafana auth proxy (`X-WEBAUTH-USER` from `X-Token-User-Email`, no auto sign-up) |
| `vlogs.{$SITE_DOMAIN}`    | No Caddy auth               | Google auth (`google_auth`) | None                                                                             |
| `vmalert.{$SITE_DOMAIN}`  | No Caddy auth               | Google auth (`google_auth`) | None                                                                             |
| `vmetrics.{$SITE_DOMAIN}` | No Caddy auth               | Google auth (`google_auth`) | None                                                                             |

> [!IMPORTANT]
> `vmetrics-ts.container` advertises `tag:vmetrics`.
> Restrict `tag:vmetrics:3000` strictly to `tag:gw` in your Tailscale ACL policy so tailnet peers cannot spoof `X-WEBAUTH-USER` directly to Grafana.
> Restrict `tag:vmetrics:8428`, `tag:vmetrics:8880`, and `tag:vmetrics:9428` to `tag:gw` and authorized metric or log shippers.

## Deployment

Apply `gw` first.
Stage `vmetrics` before starting it so you can place `scrape-config.yaml` and prepare volume data:

```bash
sudo podctl apply --no-start vmetrics
```

`podctl` prompts for `vmetrics_ts_authkey`, creates user `vmetrics`, and installs units and `gw` drops.

Copy `/home/vmetrics/config/scrape-config.yaml` with `vmetrics:vmetrics` ownership, then start the stack:

```bash
sudo podctl apply vmetrics
```

## Updates

`podctl update run vmetrics` applies 7-day delayed SemVer updates for `vmetrics-ts`, `vmetrics-db`, `vmetrics-logs`, `vmetrics-alert`, and `vmetrics-grafana`.

## Backups

When `restic-ops` is present, `podctl` writes `/etc/restic/conf.d/podctl-vmetrics.toml`.
The drop-in backs up `vmetrics-metrics-data`, `vmetrics-logs-data`, `vmetrics-rules-data`, `vmetrics-grafana-data`, `vmetrics-ts-state`, and `/home/vmetrics/config`.
It excludes live `grafana.db*` files and runs an online SQLite backup of `grafana.db` to `/var/local/podctl-backups/vmetrics` with 10-day retention.

> [!NOTE]
> `vmetrics-grafana.container` mounts `vmetrics-grafana-data.volume` with `:Z`.
> If SELinux is in `enforcing` mode on the host, the host `sqlite3` backup hook may require SELinux policy access to read the `:Z`-labeled database file.
