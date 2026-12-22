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
- `pm-ts.container`: Tailscale sidecar (`TS_HOSTNAME=pm`, `tag:pm`, `TS_AUTH_ONCE=true`, health check on `127.0.0.1:9002`). It reads `pm_ts_authkey` via `TS_AUTHKEY=file:/run/secrets/pm_ts_authkey`.
- `pm-pm.container.tmpl`: PhoneMon server built from `pm-server.containerfile` (`0.0.0.0:8080`, SQLite DB at `/data/phonemon.db`). The container runs as non-root user `app` (`10001:10001`) with `/data` owned by `10001:10001`. It sets `PHONEMON_TRUSTED_PROXIES=127.0.0.1/32,<gw_tailscale_ip>/32` from `gw_tailscale_ip` and checks `/healthz` (`HealthOnFailure=kill`).
- `pm-data.volume` and `pm-ts-state.volume`: Persistent storage volumes for SQLite data and Tailscale state.
- `drops/pm.caddy.tmpl`: Caddy route template for `pm.{$SITE_DOMAIN}`, rendered into `pm.caddy` and dropped into `gw`.
- `drops/pm-links.caddy`: Portal link for role `authp/parent`.

## Host Variables

`podctl apply pm` prompts for four variables in `/etc/podctl/vars.toml`:

- `phone_mon_repo`: Absolute path to the local `phone_mon` repository checkout.
- `android_keystore_path`: Absolute path to the Android release keystore file (`.jks` or `.keystore`) mounted via `podman build --secret` during builds.
- `gw_tailscale_ip`: Tailscale IPv4 address of the `gw` host (used in `PHONEMON_TRUSTED_PROXIES`).
- `site_domain`: Primary site domain (used to render the expected client-certificate CN in `drops/pm.caddy.tmpl`).

It also prompts for four Podman secrets:

- `pm_ts_authkey`: Tailscale auth key for `pm`.
- `pm_android_keystore_pass`: Password for the Android release keystore.
- `pm_android_key_alias`: Key alias inside the Android release keystore.
- `pm_android_key_pass`: Password for the Android release signing key.

## Authentication and Network Isolation

`drops/pm.caddy.tmpl` renders into `pm.caddy` via `[[drops]]` and splits routes between client-certificate mTLS and Google OAuth2:

| Path                         | LAN / Tailscale                    | Internet                           |
| ---------------------------- | ---------------------------------- | ---------------------------------- |
| `/ingest/v1`, `/ingest/v1/*` | Client cert only (no Google auth)  | Client cert only (no Google auth)  |
| `/` and `/api/v1/*`          | Google auth (`google_auth_parent`) | Google auth (`google_auth_parent`) |

Ingest requests require a verified private-CA client certificate matching `CN=pm.<site_domain>`.
`drops/pm.caddy.tmpl` renders `(^|,)CN=pm\.{{replace .HostVars.site_domain "." "\\."}}(,|$)` from the `site_domain` host variable.
Because `gw` shares one private-CA trust pool across `*.{$SITE_DOMAIN}`, escaping literal dots blocks VaultWarden certificates (`CN=vw.<site_domain>`) and lookalike domains.
Caddy forwards the verified subject in `X-Client-Cert-CN` to `pm-pm`.
Web interface requests require `google_auth_parent` (`authp/parent` or `authp/admin`) and strip `X-Client-Cert-CN`.

> [!IMPORTANT]
> Restrict `tag:pm:8080` strictly to `tag:gw` in your Tailscale ACL policy.
> `pm-pm.container.tmpl` sets `PHONEMON_TRUSTED_PROXIES=127.0.0.1/32,<gw_tailscale_ip>/32` so `phone_mon` rejects requests from untrusted peers, and Tailscale ACLs block direct tailnet bypass attempts.

## Initial Deployment

Stage the user, host variable, secret, and Quadlet units first:

```bash
sudo podctl apply --no-start pm
```

Build the initial `localhost/phonemon-server:latest` image from your local checkout:

```bash
sudo podctl update run pm
```

Start the pod and reload `gw` automatically:

```bash
sudo podctl apply pm
```

## Updating PhoneMon

Pull and rebuild immediately when new commits exist in `phone_mon`:

```bash
sudo podctl update run pm
```

`podctl` pulls the `main` branch and streams `phone_mon` and `pm-server.containerfile` to `podman build` with `BUILD_VERSION`, `SOURCE_COMMIT`, and build secrets.
The build packages the server, desktop binaries, desktop install bundles, and signed Android APK into `/opt/phonemon/updates`.
`podctl` then restarts `pm-pm.service`.
If restart fails, `podctl` restores the previous image tag.

## Backups

When `restic-ops` is present, `podctl` writes `/etc/restic/conf.d/podctl-pm.toml`.
The drop-in backs up `pm-data`, `pm-ts-state`, and `/var/local/podctl-backups/pm`, while excluding live `phonemon.db*` files (`phonemon.db`, `phonemon.db-wal`, `phonemon.db-shm`).
Because `phone_mon` uses SQLite WAL mode, `restic-ops` runs an online `sqlite3 .backup` snapshot to `/var/local/podctl-backups/pm` with 10-day retention.
Both `source_db` and `backup_dir` require symlink-free paths.

> [!NOTE]
> `pm-pm.container.tmpl` mounts `pm-data.volume` with `:Z`.
> If SELinux is in `enforcing` mode on the host, the host `sqlite3` backup hook may require SELinux policy access to read the `:Z`-labeled database file.
