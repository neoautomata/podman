# Immich Stack (`immich`)

This stack runs Immich and a Tailscale sidecar in a rootless Podman pod managed by `podctl`.

## Components

- `immich.pod`: Shared pod namespace for all Immich containers over `127.0.0.1`.
- `immich-ts.container`: Tailscale sidecar (`TS_HOSTNAME=immich`, health check on `127.0.0.1:8080`).
- `immich-db.container`: PostgreSQL 19 with VectorChord (`ghcr.io/immich-app/postgres:19-vectorchord1.5.0`) on local volume `immich-db-data.volume`.
- `immich-valkey.container`: Valkey 9 (`docker.io/valkey/valkey:9`) cache and job queue.
- `immich-ml.container`: CPU-only Immich Machine Learning (`ghcr.io/immich-app/immich-machine-learning:v4`) with model cache volume `immich-ml-cache.volume`.
- `immich-server.container.tmpl`: Immich server (`ghcr.io/immich-app/immich-server:v4`) serving HTTP on port `2283` and mounting host `data_dir` at `/data`.
- `drops/immich.caddy.tmpl`: Caddy HTTPS route for `immich.{$SITE_DOMAIN}` dropped into `gw`.
- `drops/immich-links.caddy`: Portal link for role `authp/user`.

## Authentication and Network Isolation

`drops/immich.caddy.tmpl` renders `^CN=immich\.{{replace .HostVars.site_domain "." "\\."}}(,|$)` from `site_domain`.

| Endpoint                        | LAN / Tailscale | Internet with Client Cert             | Internet without Client Cert |
| ------------------------------- | --------------- | ------------------------------------- | ---------------------------- |
| `https://immich.{$SITE_DOMAIN}` | No `gw` auth    | `CN=immich.<site_domain>` (no OAuth2) | Google auth (`google_auth`)  |

Because `@external` requires a client certificate or `google_auth`, unauthenticated public `/share/*` links are blocked externally by default.

> [!IMPORTANT]
> `immich-ts.container` advertises `tag:immich`.
> Configure Tailscale ACLs to allow only `tag:gw` to access `tag:immich:2283` so tailnet peers cannot bypass `gw` authentication.

### Mobile App Client Certificate Setup

The Immich Android and iOS apps support mutual TLS via an in-app `.p12` or `.pfx` bundle:

1. Issue a client certificate signed by the `gw` private CA with `CN=immich.<site_domain>` and export it as a password-protected `.p12` bundle.
1. Transfer the `.p12` file to the mobile device.
1. Open the Immich app and go to **Settings -> Advanced -> SSL Client Certificate**.
1. Import the `.p12` file and enter its password.

## Host Media Storage (`data_dir`)

`immich-server.container.tmpl` bind-mounts the host path from `data_dir` at `/data` without `:Z` or `:z` so network-backed host mounts do not fail SELinux relabeling.
Inside the rootless user namespace, container UID `0` maps to the host `immich` user (`id immich`).
Ensure the host `immich` UID and GID have read and write access to `data_dir` before starting the stack.

Keep `immich-db-data.volume` on local host storage.
Do not place live PostgreSQL cluster files on network filesystems.

## Deployment

Apply `gw` first, then prepare `immich` without starting it so you can verify `data_dir` ownership for the new `immich` account:

```bash
sudo podctl apply gw
sudo podctl apply --no-start immich
id immich
```

After verifying `data_dir` permissions for `immich`, start the stack:

```bash
sudo podctl apply immich
```

`podctl` prompts for `immich_ts_authkey`, `immich_db_password`, `site_domain`, and `data_dir`, installs all units and `gw` drops, and reloads Caddy.

## Updates and Backups

`podctl update run immich` applies 7-day delayed SemVer updates for `immich-ts`, `immich-server`, `immich-ml`, and `immich-valkey`.
`tag_pattern` pins `immich-server` and `immich-ml` to major version `v4` (`^v4\.[0-9]+\.[0-9]+$`) and pins `immich-valkey` to major version `9` (`^9\.[0-9]+\.[0-9]+$`).
When a newer major release meets `min_age_days`, `podctl update` warns and prints the adopt command.
`immich-db` stays pinned explicitly in `immich-db.container` because PostgreSQL and VectorChord upgrades require manual review.

Immich writes automatic daily PostgreSQL dumps to `/data/backups/` inside `data_dir`.
Restores run directly through **Administration -> Maintenance -> Restore database backup** or `psql`.
When `restic-ops` is present, `podctl` writes `/etc/restic/conf.d/podctl-immich.toml` to back up `immich-ts-state` while excluding live `immich-db-data` and regenerable `immich-ml-cache`.
