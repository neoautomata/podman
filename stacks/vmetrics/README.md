# VictoriaMetrics Stack (`vmetrics`)

This stack runs VictoriaMetrics, an internet-isolated VictoriaLogs server, `vmalert`, Grafana, and a Tailscale sidecar managed by `podctl`.

## Components

- `vmetrics-internal.network`: Internal-only Podman network (`10.89.105.0/24`, `Internal=true`) with no internet route.
- `vmetrics.pod`: Shared pod namespace for `vmetrics-ts`, `vmetrics-db`, `vmetrics-alert`, and `vmetrics-grafana`, attached to `podman` and `vmetrics-internal.network` (`10.89.105.2`).
- `vmetrics-ts.container.tmpl`: Tailscale sidecar (`TS_HOSTNAME=vmetrics`, health check on `127.0.0.1:8080`). It forwards Tailscale TCP port `9428` to `vmetrics-logs` using `TS_SERVE_CONFIG=/config/serve.json`.
- `templates/serve.json`: Tailscale Serve TCP forwarding config rendered to `~vmetrics/config/serve.json`.
- `vmetrics-db.container.tmpl`: VictoriaMetrics server (`docker.io/victoriametrics/victoria-metrics:latest`, port `8428`, 10-year retention).
- `vmetrics-logs.container`: VictoriaLogs server (`docker.io/victoriametrics/victoria-logs:latest`, `10.89.105.10`, port `9428`, 31-day retention) attached only to `vmetrics-internal.network`. Point Grafana's VictoriaLogs datasource to `http://10.89.105.10:9428`.
- `vmetrics-alert.container`: `vmalert` alerting engine (`docker.io/victoriametrics/vmalert:latest`, port `8880`).
- `vmetrics-grafana.container.tmpl`: Grafana dashboard server (`docker.io/grafana/grafana:latest`, port `3000`, proxy authentication on `X-WEBAUTH-USER`). It sets `GF_AUTH_PROXY_WHITELIST` from the `gw_tailscale_ip` host variable.
- `vmetrics-ts-state.volume`, `vmetrics-metrics-data.volume`, `vmetrics-logs-data.volume`, `vmetrics-rules-data.volume`, and `vmetrics-grafana-data.volume`: Persistent storage volumes for Tailscale, time-series metrics, logs, alert rules, and Grafana.
- `drops/vmetrics.caddy`: Caddy HTTPS routes for `grafana`, `vlogs`, `vmalert`, and `vmetrics` dropped into `gw`.
- `drops/vmetrics-http.caddy`: LAN-only HTTP ingestion routes for `http://vlogs.{$SITE_DOMAIN}` and `http://vmetrics.{$SITE_DOMAIN}`, dropped into `gw`'s `http_services` slot.
- `drops/vmetrics-links.caddy`: Portal links for `authp/user` (Grafana) and `authp/admin` (Victoria Logs, Victoria Metrics, and VM Alert).

## Host Variables, Secrets, and Host-Only Files

`podctl apply vmetrics` prompts for:

- `gw_tailscale_ip` (host variable in `/etc/podctl/vars.toml`): Gateway Tailscale IPv4 address used in `GF_AUTH_PROXY_WHITELIST` for Grafana.
- `vmetrics_ts_authkey` (Podman secret): Tailscale auth key for `vmetrics`.

Place one private file outside this repository before starting `vmetrics`:

- `/home/vmetrics/config/scrape-config.yaml` (`0644`, owned by `vmetrics:vmetrics`): Prometheus scrape configuration mounted read-only at `/scrape.yaml` inside `vmetrics-db`.

## Authentication and Network Isolation

`drops/vmetrics.caddy` protects all four endpoints with `gw` authorization policies:

| Route                                                                                                                                                                        | LAN / Tailscale (`@localnet`, `@tailnet`) | Internet                          | Application Auth                                                                                            |
| ---------------------------------------------------------------------------------------------------------------------------------------------------------------------------- | ----------------------------------------- | --------------------------------- | ----------------------------------------------------------------------------------------------------------- |
| `grafana.{$SITE_DOMAIN}`                                                                                                                                                     | Google auth (`google_auth`)               | Google auth (`google_auth`)       | Grafana auth proxy (`X-WEBAUTH-USER` from `X-Token-User-Email`, no auto sign-up, `GF_AUTH_PROXY_WHITELIST`) |
| `vlogs.{$SITE_DOMAIN}` (`/insert/*`, `/internal/partition/snapshot/*`)                                                                                                       | No Caddy auth                             | Google auth (`google_auth_admin`) | None                                                                                                        |
| `vlogs.{$SITE_DOMAIN}` (other paths)                                                                                                                                         | Google auth (`google_auth_admin`)         | Google auth (`google_auth_admin`) | None                                                                                                        |
| `vmalert.{$SITE_DOMAIN}`                                                                                                                                                     | Google auth (`google_auth_admin`)         | Google auth (`google_auth_admin`) | None                                                                                                        |
| `vmetrics.{$SITE_DOMAIN}` (`/api/v1/write`, `/api/v1/import*`, `/write`, `/influx/write`, `/prometheus/api/v1/write`, `/api/v1/query`, `/api/v1/query_range`, `/snapshot/*`) | No Caddy auth                             | Google auth (`google_auth_admin`) | None                                                                                                        |
| `vmetrics.{$SITE_DOMAIN}` (other paths)                                                                                                                                      | Google auth (`google_auth_admin`)         | Google auth (`google_auth_admin`) | None                                                                                                        |
| `http://vlogs.{$SITE_DOMAIN}` (`/insert/*`)                                                                                                                                  | No Caddy auth (`@localnet` only)          | Permanent redirect to HTTPS       | None                                                                                                        |
| `http://vlogs.{$SITE_DOMAIN}` (other paths, including `/internal/partition/snapshot/*`)                                                                                      | Permanent redirect to HTTPS               | Permanent redirect to HTTPS       | None                                                                                                        |
| `http://vmetrics.{$SITE_DOMAIN}` (`/api/v1/write`, `/api/v1/import*`, `/write`, `/influx/write`, `/prometheus/api/v1/write`)                                                 | No Caddy auth (`@localnet` only)          | Permanent redirect to HTTPS       | None                                                                                                        |
| `http://vmetrics.{$SITE_DOMAIN}` (other paths, including `/snapshot/*`)                                                                                                      | Permanent redirect to HTTPS               | Permanent redirect to HTTPS       | None                                                                                                        |

ACL intent:

- VictoriaMetrics, VictoriaLogs, and `vmalert` have no built-in authentication. Every UI, admin endpoint, and external path requires `google_auth_admin`.
- Unauthenticated HTTPS on `@localnet` and `@tailnet` allows only writes, read-only PromQL queries (such as `brd` battery checks), and host backup snapshot calls. Snapshot calls cover `/snapshot/*` for VictoriaMetrics and `/internal/partition/snapshot/*` for VictoriaLogs.
- Plaintext HTTP on `@localnet` exists only for constrained LAN devices (such as ESPHome nodes) pushing metrics or logs. It excludes snapshot, query, and UI paths.
- Grafana requires `google_auth` on all networks and trusts `X-WEBAUTH-USER` only from `gw_tailscale_ip` via `GF_AUTH_PROXY_WHITELIST`.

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

`podctl` prompts for `vmetrics_ts_authkey` and `gw_tailscale_ip`, creates user `vmetrics`, and installs units and `gw` drops.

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
> `vmetrics-grafana.container.tmpl` mounts `vmetrics-grafana-data.volume` with `:Z`.
> If SELinux is in `enforcing` mode on the host, the host `sqlite3` backup hook may require SELinux policy access to read the `:Z`-labeled database file.
