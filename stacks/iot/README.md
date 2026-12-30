# IoT Stack (`iot`)

This stack runs an internet-isolated Eclipse Mosquitto broker with Zigbee2MQTT and a Tailscale sidecar managed by `podctl`.

## Components

- `iot-internal.network`: Internal-only Podman network (`10.89.103.0/24`, `Internal=true`) with no internet route.
- `iot.pod`: Shared pod namespace for `iot-ts` and `iot-z2m`, attached to `podman` and `iot-internal.network` (`10.89.103.2`).
- `iot-ts.container.tmpl`: Tailscale sidecar (`TS_HOSTNAME=iot`, health check on `127.0.0.1:8080`). It forwards Tailscale TCP ports `1883` and `9001` to `iot-mqtt` using `TS_SERVE_CONFIG=/config/serve.json`.
- `iot-mqtt.container.tmpl`: Eclipse Mosquitto broker (`docker.io/library/eclipse-mosquitto:2`, `10.89.103.10`) attached only to `iot-internal.network` with MQTT on `1883` and WebSockets on `9001`.
- `iot-z2m.container.tmpl`: Zigbee2MQTT server (`ghcr.io/koenkk/zigbee2mqtt:latest`) in `iot.pod` (web frontend on `8085`, USB adapter at `/dev/ttyUSB0`). It connects to `iot-mqtt` at `mqtt://10.89.103.10:1883`.
- `iot-ts-state.volume`, `iot-mqtt-data.volume`, and `iot-z2m-data.volume`: Persistent storage volumes for Tailscale state, Mosquitto data and passwords, and Zigbee2MQTT data.
- `templates/mosquitto.conf`: Read-only Mosquitto configuration mounted at `/mosquitto/config/mosquitto.conf`.
- `templates/serve.json`: Tailscale Serve TCP forwarding config rendered to `~iot/config/serve.json`.
- `drops/iot.caddy`: Caddy routes for `mqtt.{$SITE_DOMAIN}` and `z2m.{$SITE_DOMAIN}` dropped into `gw`.
- `drops/iot-links.caddy`: Portal link for role `authp/admin`.

## USB Serial Device Access

`stack.toml` declares `[[udev_devices]]` for `zigbee_device` under subsystem `tty`.
During `podctl apply iot`, `podctl` writes `/etc/udev/rules.d/90-podctl-iot.rules` to set `OWNER="iot"` and `MODE="0660"` on only that adapter, then reloads udev.
This works with both `runc` and `crun` without adding `iot` to the host `dialout` group.
Store the host adapter path (for example `/dev/serial/by-id/usb-...`) when `podctl` prompts for `zigbee_device`.

## Authentication

`drops/iot.caddy` protects both endpoints with `gw` authorization policies:

| Sub-domain            | Portal Link Role | Allowed Roles (Caddy Policy)  | Local (LAN)                       | Tailscale                         | Internet                                           |
| --------------------- | ---------------- | ----------------------------- | --------------------------------- | --------------------------------- | -------------------------------------------------- |
| `mqtt.{$SITE_DOMAIN}` | None             | `google_auth_admin` (`admin`) | None at Caddy (Mosquitto auth)    | None at Caddy (Mosquitto auth)    | Google auth (`google_auth_admin`) + Mosquitto auth |
| `z2m.{$SITE_DOMAIN}`  | `authp/admin`    | `google_auth_admin` (`admin`) | Google auth (`google_auth_admin`) | Google auth (`google_auth_admin`) | Google auth (`google_auth_admin`)                  |

> [!IMPORTANT]
> `iot-ts.container.tmpl` advertises `tag:iot`.
> Restrict `tag:iot:8085` strictly to `tag:gw` in your Tailscale ACL policy so tailnet peers cannot reach the unauthenticated Zigbee2MQTT web frontend directly.
> Allow `tag:gw` to reach `tag:iot:9001` for `mqtt.{$SITE_DOMAIN}` WebSocket traffic, and restrict `tag:iot:1883` to authorized tailnet MQTT clients.

## Deployment and Mosquitto Passwords

Apply `gw` first. Next, stage `iot` before starting it so you can initialize the Mosquitto password file or import existing volume data:

```bash
sudo podctl apply --no-start iot
```

`podctl` prompts for `iot_ts_authkey`, `iot_z2m_mqtt_password`, and `zigbee_device`, installs `/etc/udev/rules.d/90-podctl-iot.rules`, and installs units and `gw` drops.

Start the stack:

```bash
sudo podctl apply iot
```

Create or update MQTT users inside `iot-mqtt-data.volume` as container user `mosquitto` (`1883`) and restart `iot`:

```bash
sudo podctl exec -u 1883 iot iot-mqtt -- mosquitto_passwd -c /mosquitto/data/passwd zigbee2mqtt
sudo podctl exec -u 1883 iot iot-mqtt -- mosquitto_passwd /mosquitto/data/passwd <other-user>
sudo podctl restart iot
```

`iot-z2m` injects `ZIGBEE2MQTT_CONFIG_MQTT_PASSWORD` from the `iot_z2m_mqtt_password` Podman secret. Do not hardcode `mqtt.password` or `frontend.auth_token` in `/app/data/configuration.yaml`.

## Updates

`podctl update run iot` applies 7-day delayed SemVer updates for `iot-ts`, `iot-mqtt`, and `iot-z2m`.

## Backups

When `restic-ops` is present, `podctl` writes `/etc/restic/conf.d/podctl-iot.toml`.
The drop-in backs up `iot-mqtt-data`, `iot-z2m-data`, `iot-ts-state`, and `~iot/config`, and excludes `iot-z2m-data:log/**`.
