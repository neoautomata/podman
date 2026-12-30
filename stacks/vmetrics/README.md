# VictoriaMetrics Stack (`vmetrics`)

This stack runs VictoriaMetrics, an internet-isolated VictoriaLogs server, `vmalert`, Prometheus Alertmanager, Karma, `kthxbye`, Grafana, and a Tailscale sidecar managed by `podctl`.

## Components

- `vmetrics-internal.network`: Internal-only Podman network (`10.89.105.0/24`, `Internal=true`) with no internet route.
- `vmetrics.pod`: Shared pod namespace for `vmetrics-ts`, `vmetrics-db`, `vmetrics-alert`, `vmetrics-alertmanager`, `vmetrics-karma`, `vmetrics-kthxbye`, and `vmetrics-grafana`, attached to `podman` and `vmetrics-internal.network` (`10.89.105.2`).
- `vmetrics-ts.container.tmpl`: Tailscale sidecar (`TS_HOSTNAME=vmetrics`, health check on `127.0.0.1:8080`). It forwards Tailscale TCP port `9428` to `vmetrics-logs` using `TS_SERVE_CONFIG=/config/serve.json`.
- `templates/serve.json`: Tailscale Serve TCP forwarding config rendered to `~vmetrics/config/serve.json`.
- `templates/ts-resolv.conf`: Tailscale MagicDNS resolver (`nameserver 100.100.100.100`) mounted at `/etc/resolv.conf` inside `vmetrics-db` and `vmetrics-alertmanager` so they resolve `*.<tailnet_domain>` names without affecting `vmetrics-ts` bootstrap DNS.
- `vmetrics-db.container.tmpl`: VictoriaMetrics server (`docker.io/victoriametrics/victoria-metrics:latest`, port `8428`, 10-year retention).
- `vmetrics-logs.container`: VictoriaLogs server (`docker.io/victoriametrics/victoria-logs:latest`, `10.89.105.10`, port `9428`, 31-day retention) attached only to `vmetrics-internal.network`. Point Grafana's VictoriaLogs datasource to `http://10.89.105.10:9428`.
- `vmetrics-alert.container.tmpl`: `vmalert` alerting engine (`docker.io/victoriametrics/vmalert:latest`, port `8880`). It loads rules from `~vmetrics/config/alerts/{drops,templates,custom}/*.yml` and sends firing alerts to Alertmanager (`http://127.0.0.1:9093`).
- `vmetrics-alertmanager.container.tmpl`: Prometheus Alertmanager (`docker.io/prom/alertmanager:latest`, port `9093`). It routes alerts to the `notify` stack bridge (`http://notify.<tailnet_domain>:8082/?key=alerts`) and separates the always-firing `Watchdog` alert.
- `vmetrics-karma.container.tmpl`: Karma alert dashboard (`ghcr.io/prymitive/karma:latest`, port `8081`). It provides a web UI to view active alerts, create time-based silences, and acknowledge alerts.
- `vmetrics-kthxbye.container`: Headless acknowledgment daemon (`ghcr.io/prymitive/kthxbye:latest`). It extends `ACK!` silences created by Karma while matching alerts keep firing and lets them expire automatically when alerts resolve.
- `vmetrics-grafana.container.tmpl`: Grafana dashboard server (`docker.io/grafana/grafana:latest`, port `3000`, proxy authentication on `X-WEBAUTH-USER`). It sets `GF_AUTH_PROXY_WHITELIST` from the `gw_tailscale_ip` host variable.
- `vmetrics-ts-state.volume`, `vmetrics-metrics-data.volume`, `vmetrics-logs-data.volume`, `vmetrics-alertmanager-data.volume`, and `vmetrics-grafana-data.volume`: Persistent storage volumes for Tailscale, time-series metrics, logs, Alertmanager state, and Grafana.
- `drops/vmetrics.caddy`: Caddy HTTPS routes for `grafana`, `alerts` (Karma), `vlogs`, `vmalert`, and `vmetrics` dropped into `gw`.
- `drops/vmetrics-http.caddy`: LAN-only HTTP ingestion routes for `http://vlogs.{$SITE_DOMAIN}` and `http://vmetrics.{$SITE_DOMAIN}`, dropped into `gw`'s `http_services` slot.
- `drops/vmetrics-links.caddy`: Portal links for `authp/user` (Grafana) and `authp/admin` (Alerts (Karma), Victoria Logs, Victoria Metrics, and VM Alert).

## Alert Rule Management

`vmalert` loads rules from three directories under `/home/vmetrics/config/alerts/`:

- `drops/*.yml`: Managed by `[drop_slots.alerts]` (`render = false`). Any stack can drop Prometheus/vmalert YAML rules into `vmetrics` using `[[drops]]`:

  ```toml
  [[drops]]
  target_stack = "vmetrics"
  slot = "alerts"
  filename = "mystack.yml"
  src = "drops/mystack-alerts.yml"
  ```

  `podctl apply` checks all rules with `vmalert -dryRun`, reverts on error, and reloads `vmalert` via `POST /-/reload`.

- `templates/*.yml`: Managed by `[[templates]]` in `stacks/vmetrics/stack.toml`. Includes `watchdog.yml` (pipeline heartbeat) and `host.yml.tmpl` (disk space, memory, and target-down rules parameterized by `[vars]`).

- `custom/*.yml`: Unmanaged host-local directory for private or ad-hoc alert rules outside this repository. Place `.yml` files owned by `vmetrics:vmetrics` here and reload `vmalert` (`sudo podctl exec vmetrics vmetrics-alert wget -qO- --post-data= http://127.0.0.1:8880/-/reload`).

### VPS Dead Man's Switch

`templates/alerts/watchdog.yml` fires a continuous `Watchdog` alert that Karma monitors via `healthcheck.filters`.
To alert from a secondary VPS when the primary host stops responding, add a `webhook_configs` URL under the `watchdog` receiver in `templates/alertmanager.yml.tmpl`.
Point that URL to a self-hosted Healthchecks or Uptime Kuma push endpoint on the VPS.

## Scrape Configuration Management

`vmetrics-db` loads `/home/vmetrics/config/scrape/scrape.yml` (managed by this repository).
That file defines internal scrape jobs (`vmetrics-logs`, `vmetrics-alert`, `vmetrics-alertmanager`, `vmetrics-karma`, `vmetrics-kthxbye`, and `grafana`) and imports two modular directories via `scrape_config_files`:

- `drops/*.yml`: Managed by `[drop_slots.scrape]` (`render = false`). Any stack can drop scrape jobs into `vmetrics` using `[[drops]]` with `slot = "scrape"`. `podctl apply` checks the config with `victoria-metrics-prod -promscrape.config.dryRun` and reloads `vmetrics-db` via `POST /-/reload`.
- `custom/*.yml`: Unmanaged host-local directory for private scrape targets (such as `node_exporter` hosts) outside this repository. Place `.yml` files owned by `vmetrics:vmetrics` here and reload `vmetrics-db` (`podctl exec vmetrics vmetrics-db wget -qO- --post-data= http://127.0.0.1:8428/-/reload`).

> [!NOTE]
> Files inside `drops/*.yml` and `custom/*.yml` must contain a top-level YAML list of jobs (`- job_name: ...`) without a `scrape_configs:` wrapper.

## Host Variables and Secrets

`podctl apply vmetrics` prompts for:

- `gw_tailscale_ip` (host variable in `/etc/podctl/vars.toml`): Gateway Tailscale IPv4 address used in `GF_AUTH_PROXY_WHITELIST` for Grafana.
- `site_domain` (host variable in `/etc/podctl/vars.toml`): Primary site domain used for `vmalert` and Alertmanager external URLs.
- `tailnet_domain` (host variable in `/etc/podctl/vars.toml`): Tailscale MagicDNS suffix used to reach `notify.<tailnet_domain>:8082`.
- `vmetrics_ts_authkey` (Podman secret): Tailscale auth key for `vmetrics`.

## Authentication and Network Isolation

`drops/vmetrics.caddy` protects all five endpoints with `gw` authorization policies:

| Route                                                                                                                                                                        | LAN / Tailscale (`@localnet`, `@tailnet`) | Internet                          | Application Auth                                                                                            |
| ---------------------------------------------------------------------------------------------------------------------------------------------------------------------------- | ----------------------------------------- | --------------------------------- | ----------------------------------------------------------------------------------------------------------- |
| `grafana.{$SITE_DOMAIN}`                                                                                                                                                     | Google auth (`google_auth`)               | Google auth (`google_auth`)       | Grafana auth proxy (`X-WEBAUTH-USER` from `X-Token-User-Email`, no auto sign-up, `GF_AUTH_PROXY_WHITELIST`) |
| `alerts.{$SITE_DOMAIN}`                                                                                                                                                      | Google auth (`google_auth_admin`)         | Google auth (`google_auth_admin`) | None                                                                                                        |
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

- VictoriaMetrics, VictoriaLogs, `vmalert`, and Karma have no built-in authentication. Every UI, admin endpoint, and external path requires `google_auth_admin`.
- Unauthenticated HTTPS on `@localnet` and `@tailnet` allows only writes, read-only PromQL queries (such as `brd` battery checks), and snapshot calls.
- Snapshot calls cover `/snapshot/*` for VictoriaMetrics and `/internal/partition/snapshot/*` for VictoriaLogs.
- Plaintext HTTP on `@localnet` exists only for constrained LAN devices (such as ESPHome nodes) pushing metrics or logs. It excludes snapshot, query, and UI paths.
- Grafana requires `google_auth` on all networks and trusts `X-WEBAUTH-USER` only from `gw_tailscale_ip` via `GF_AUTH_PROXY_WHITELIST`.

> [!IMPORTANT]
> `vmetrics-ts.container.tmpl` advertises `tag:vmetrics`.
> Restrict `tag:vmetrics:3000` strictly to `tag:gw` in your Tailscale ACL policy so tailnet peers cannot spoof `X-WEBAUTH-USER` directly to Grafana.
> Restrict `tag:vmetrics:8081`, `tag:vmetrics:8428`, `tag:vmetrics:8880`, and `tag:vmetrics:9428` to `tag:gw` and authorized metric or log shippers.
> Allow `tag:vmetrics` to reach `tag:notify:8082` for Alertmanager webhook delivery.

## Deployment

Apply `gw` and `notify` first, then apply `vmetrics`:

```bash
podctl apply vmetrics
```

`podctl` prompts for `vmetrics_ts_authkey`, `gw_tailscale_ip`, `site_domain`, and `tailnet_domain`, creates user `vmetrics`, installs units, alert rules, scrape config, and `gw` drops, and starts the stack.

Add any private host scrape jobs (such as `node_exporter` targets) under `/home/vmetrics/config/scrape/custom/*.yml` owned by `vmetrics:vmetrics`, then reload `vmetrics-db`.

## Updates

`podctl update run vmetrics` applies 7-day delayed SemVer updates for `vmetrics-ts`, `vmetrics-db`, `vmetrics-logs`, `vmetrics-alert`, `vmetrics-alertmanager`, `vmetrics-karma`, `vmetrics-kthxbye`, and `vmetrics-grafana`.

## Backups

When `restic-ops` is present, `podctl` writes `/etc/restic/conf.d/podctl-vmetrics.toml`.
The drop-in backs up `vmetrics-metrics-data`, `vmetrics-logs-data`, `vmetrics-alertmanager-data`, `vmetrics-grafana-data`, `vmetrics-ts-state`, and `/home/vmetrics/config` (including all alert rules under `config/alerts`).
It excludes live `grafana.db*` files and runs an online SQLite backup of `grafana.db` to `/var/local/podctl-backups/vmetrics` with 10-day retention.

> [!NOTE]
> `vmetrics-grafana.container.tmpl` mounts `vmetrics-grafana-data.volume` with `:Z`.
> If SELinux is in `enforcing` mode on the host, the host `sqlite3` backup hook may require SELinux policy access to read the `:Z`-labeled database file.
