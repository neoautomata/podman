# Immich Stack (`immich`)

This stack runs Immich with isolated internal networks and a Tailscale sidecar managed by `podctl`.

## Components

- `immich-front.network`: Internal-only frontend network (`10.89.102.0/24`, `Internal=true`) linking `immich-ts` (`10.89.102.2`) and `immich-server` (`10.89.102.10`).
- `immich-back.network`: Internal-only backend network (`10.89.106.0/24`, `Internal=true`) linking `immich-server` (`10.89.106.10`) to `immich-db`, `immich-valkey`, and `immich-ml` without Tailscale exposure.
- `immich-ts.container.tmpl`: Dual-homed Tailscale sidecar (`TS_HOSTNAME=immich`, `10.89.102.2`, health check on `127.0.0.1:8080`). It forwards Tailscale TCP port `2283` to `immich-server` using `TS_SERVE_CONFIG=/config/serve.json`.
- `templates/serve.json`: Tailscale Serve TCP forwarding config rendered to `~immich/config/serve.json`.
- `immich-db.container`: PostgreSQL 19 with VectorChord (`ghcr.io/immich-app/postgres:19-vectorchord1.5.0`, `10.89.106.20`) attached only to `immich-back.network` on local volume `immich-db-data.volume`.
- `immich-valkey.container`: Valkey 9 (`docker.io/valkey/valkey:9`, `10.89.106.21`) attached only to `immich-back.network`.
- `immich-ml.container`: CPU-only Immich Machine Learning (`ghcr.io/immich-app/immich-machine-learning:v4`, `10.89.106.22`) attached to `podman` (for model downloads) and `immich-back.network` (with no Tailscale access).
- `immich-server.container.tmpl`: Immich server (`ghcr.io/immich-app/immich-server:v4`) attached only to `immich-front.network` and `immich-back.network` with no internet access. It serves HTTP on port `2283` and mounts host `data_dir` at `/data`.
- `drops/immich.caddy.tmpl`: Caddy HTTPS route for `immich.{$SITE_DOMAIN}` dropped into `gw`.
- `drops/immich-links.caddy`: Portal link for role `authp/user`.

## Authentication and Network Isolation

`drops/immich.caddy.tmpl` renders `^CN=immich\.{{replace .HostVars.site_domain "." "\\."}}(,|$)` from `site_domain`.

| Sub-domain                      | Portal Link Role | Allowed Roles (Caddy Policy)           | Local (LAN)                 | Tailscale                   | Internet                                                                          |
| ------------------------------- | ---------------- | -------------------------------------- | --------------------------- | --------------------------- | --------------------------------------------------------------------------------- |
| `https://immich.{$SITE_DOMAIN}` | `authp/user`     | `google_auth` (all users) or mTLS cert | None at Caddy (Immich auth) | None at Caddy (Immich auth) | mTLS (`CN=immich.<site_domain>`) or Google auth (`google_auth`), plus Immich auth |

Because `@external` requires a client certificate or `google_auth`, `gw` blocks unauthenticated public `/share/*` links externally by default.

> [!IMPORTANT]
> `immich-ts.container` advertises `tag:immich`.
> Configure Tailscale ACLs to allow only `tag:gw` to access `tag:immich:2283` so tailnet peers cannot bypass `gw` authentication.

### Mobile App Client Certificate Setup

The Immich mobile app supports mutual TLS using a `.p12` or `.pfx` client certificate bundle.
On Android, the app selects the certificate from the Android system credential store.

1. Issue a client certificate signed by the `gw` private CA with `CN=immich.<site_domain>`.
1. Export the certificate and key as a password-protected `.p12` bundle.
1. Transfer the `.p12` file to the mobile device.
1. On Android, install the `.p12` file into the system user credentials.
1. Open **Settings -> Advanced -> SSL Client Certificate** in the Immich app.
1. Select the installed certificate on Android, or import the `.p12` file on iOS.

## Host Media Storage (`data_dir`)

`immich-server.container.tmpl` bind-mounts the host path from `data_dir` at `/data` without `:Z` or `:z` so network-backed host mounts do not fail SELinux relabeling.
Inside the rootless user namespace, container UID `0` maps to the host `immich` user (`id immich`).
Grant the host `immich` UID and GID read and write access to `data_dir` before starting the stack.

Keep `immich-db-data.volume` on local host storage.
Do not place live PostgreSQL cluster files on network filesystems.

## Deployment

Apply `gw` first. Prepare `immich` without starting it so you can check `data_dir` ownership for the new `immich` account:

```bash
sudo podctl apply gw
sudo podctl apply --no-start immich
id immich
```

After checking `data_dir` permissions for `immich`, start the stack:

```bash
sudo podctl apply immich
```

`podctl` prompts for `immich_ts_authkey`, `immich_db_password`, `site_domain`, and `data_dir`, installs all units and `gw` drops, and reloads Caddy.

## Example: Shared External Library on NFS (TrueNAS SCALE)

Mount the share at `/mnt/photos` and point `data_dir` at `/mnt/photos/immich`. This indexes existing photos without duplicating files while storing new Immich uploads on the same share.

### 1. TrueNAS SCALE Permissions and NFS Export

When an existing SMB share contains files with mixed owners:

1. Create a dedicated TrueNAS user (for example `immich-nfs`) and add it to the shared SMB group.
1. Edit the dataset ACL so the shared group (or `immich-nfs`) receives inherited **Read** access across existing files. Keep current file owners unchanged.
1. Create an `immich` directory inside the share root owned by `immich-nfs`. Grant `immich-nfs` **Full Control** and grant the SMB group **Read-only** so SMB clients do not modify Immich-managed files.
1. Export the share over NFSv4 with **Read Only** unchecked. Set **Mapall User** to `immich-nfs` and **Mapall Group** to the shared SMB group. Restrict **Authorized Hosts** to the Podman host IP.

### 2. Host Systemd Mount and Automount Units

Install the NFS client and lock the empty mountpoint so Immich cannot write to the local root disk if NFS is unavailable:

```bash
sudo apt-get update && sudo apt-get install -y nfs-common
sudo mkdir -p /mnt/photos
sudo chmod 000 /mnt/photos
sudo chattr +i /mnt/photos
```

Create `/etc/systemd/system/mnt-photos.mount` (replace `<truenas-host>` and `/mnt/<pool>/<photos-share>`):

```ini
[Unit]
Description=TrueNAS Photos NFSv4 Share
After=network-online.target
Wants=network-online.target

[Mount]
What=<truenas-host>:/mnt/<pool>/<photos-share>
Where=/mnt/photos
Type=nfs4
Options=rw,noatime,nodiratime,nconnect=8,rsize=1048576,wsize=1048576,hard,timeo=600,retrans=3
TimeoutSec=30

[Install]
WantedBy=multi-user.target
```

Create `/etc/systemd/system/mnt-photos.automount`:

```ini
[Unit]
Description=Automount TrueNAS Photos NFSv4 Share
After=network-online.target
Wants=network-online.target

[Automount]
Where=/mnt/photos
TimeoutIdleSec=0

[Install]
WantedBy=multi-user.target
```

Enable the automount and check read and write access as the `immich` user:

```bash
sudo systemctl daemon-reload
sudo systemctl enable --now mnt-photos.automount
findmnt -T /mnt/photos
sudo runuser -u immich -- ls /mnt/photos
sudo runuser -u immich -- touch /mnt/photos/immich/.write-test
sudo runuser -u immich -- rm /mnt/photos/immich/.write-test
```

Set `data_dir` to `/mnt/photos/immich` when applying the stack.

### 3. Host-Local Quadlet Drop-In for the Read-Only External Library

Mount `/mnt/photos` read-only into `immich-server` using a host-local Quadlet drop-in outside this repository:

```bash
sudo runuser -u immich -- mkdir -p /home/immich/.config/containers/systemd/immich-server.container.d
sudo runuser -u immich -- tee /home/immich/.config/containers/systemd/immich-server.container.d/external-library.conf >/dev/null <<'EOF'
[Container]
Volume=/mnt/photos:/external-library:ro
EOF

sudo systemctl --machine=immich@.host --user daemon-reload
sudo podctl restart immich
sudo podctl exec immich immich-server -- ls /external-library
```

### 4. External Library Setup in a Single Shared Account

1. Sign into the shared Immich account. Under **Administration -> Settings -> Storage Template**, enable **Storage Template** (for example `{{y}}/{{MM}}/{{filename}}`). New uploads then land in readable folders under `/mnt/photos/immich/library/`.
1. Open **Administration -> External Libraries**, create a library owned by the shared account, and add `/external-library` under **Edit Import Paths**.
1. Add these patterns under **Edit Exclusion Patterns** before scanning so Immich skips its own `/data` tree and ZFS snapshot directories:
   - `**/immich/**`
   - `**/.zfs/**`
1. Start the initial scan from the External Library menu.
1. Immich only allows pausing a job queue after items enter that queue. Once the scan starts queuing work, open **Administration -> Jobs**. Pause `Smart Search`, `Face Detection`, `Facial Recognition`, `Video Conversion`, and `Duplicate Detection` so metadata extraction and thumbnails finish first.
1. Resume `Video Conversion` (concurrency `1–2`) next, then resume ML jobs (`Face Detection`, `Facial Recognition`, and `Smart Search`) overnight.
1. Enable **Periodic Scanning** (for example `0 3 * * *`) under **Administration -> Settings -> Library**. Do not use filesystem watching because `inotify` events do not propagate across NFS for remote SMB edits.

## Updates and Backups

`podctl update run immich` applies 7-day delayed SemVer updates for `immich-ts`, `immich-server`, `immich-ml`, and `immich-valkey`.
`immich-server` and `immich-ml` set `github_repo = "immich-app/immich"` so `podctl` reads release tags from GitHub Releases instead of paginating GHCR's commit tag catalog. `podctl` still checks digests and creation times against GHCR.
`tag_pattern` pins `immich-server` and `immich-ml` to major version `v4` (`^v4\.[0-9]+\.[0-9]+$`) and pins `immich-valkey` to major version `9` (`^9\.[0-9]+\.[0-9]+$`).
When a newer major release meets `min_age_days`, `podctl update` warns and prints the adopt command.
`immich-db` stays pinned explicitly in `immich-db.container` because PostgreSQL and VectorChord upgrades require manual review.

Immich writes automatic daily PostgreSQL dumps to `/data/backups/` inside `data_dir`.
Restores run directly through **Administration -> Maintenance -> Restore database backup** or `psql`.
When `restic-ops` is present, `podctl` writes `/etc/restic/conf.d/podctl-immich.toml` to back up `immich-ts-state` while excluding live `immich-db-data` and regenerable `immich-ml-cache`.
