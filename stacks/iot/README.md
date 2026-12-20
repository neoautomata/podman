# IoT Stack (`iot`)

This stack runs Eclipse Mosquitto, Zigbee2MQTT, and a Tailscale sidecar in a rootless Podman pod managed by `podctl`.

## Components

- `iot.pod`: Shared pod namespace for `iot-ts`, `iot-mqtt`, and `iot-z2m`.
- `iot-ts.container`: Tailscale sidecar (`TS_HOSTNAME=iot`, health check on `127.0.0.1:8080`).
- `iot-mqtt.container.tmpl`: Eclipse Mosquitto broker (`docker.io/library/eclipse-mosquitto:2`, MQTT on `1883` and WebSockets on `9001`).
- `iot-z2m.container.tmpl`: Zigbee2MQTT server (`ghcr.io/koenkk/zigbee2mqtt:latest`, web frontend on `8085`, USB adapter mapped to `/dev/ttyUSB0`).
- `iot-ts-state.volume`, `iot-mqtt-data.volume`, and `iot-z2m-data.volume`: Persistent storage volumes for Tailscale state, Mosquitto data and passwords, and Zigbee2MQTT data.
- `templates/mosquitto.conf`: Read-only Mosquitto configuration mounted at `/mosquitto/config/mosquitto.conf`.
- `drops/iot.caddy`: Caddy routes for `mqtt.{$SITE_DOMAIN}` and `z2m.{$SITE_DOMAIN}` dropped into `gw`.
- `drops/iot-links.caddy`: Portal link for role `authp/admin`.

## USB Serial Device Access

`stack.toml` declares `[[udev_devices]]` for `zigbee_device` under subsystem `tty`.
During `podctl apply iot`, `podctl` writes `/etc/udev/rules.d/90-podctl-iot.rules` to set `OWNER="iot"` and `MODE="0660"` on only that adapter, then reloads udev.
This works with both `runc` and `crun` without adding `iot` to the host `dialout` group.
Store the host adapter path (for example `/dev/serial/by-id/usb-...`) when `podctl` prompts for `zigbee_device`.

## Authentication

`drops/iot.caddy` protects both endpoints with `gw` authorization policies:

| Route                 | LAN / Tailscale                   | Internet                          | Application Auth                      |
| --------------------- | --------------------------------- | --------------------------------- | ------------------------------------- |
| `mqtt.{$SITE_DOMAIN}` | No Caddy auth                     | Google auth (`google_auth_admin`) | Mosquitto username and password       |
| `z2m.{$SITE_DOMAIN}`  | Google auth (`google_auth_admin`) | Google auth (`google_auth_admin`) | None (Caddy `google_auth_admin` only) |

> [!IMPORTANT]
> `iot-ts.container` advertises `tag:iot`.
> Restrict `tag:iot:8085` strictly to `tag:gw` in your Tailscale ACL policy so tailnet peers cannot reach the unauthenticated Zigbee2MQTT web frontend directly.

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

When migrating from a legacy host directory, remove any hardcoded `mqtt.password` and `frontend.auth_token` fields from `/app/data/configuration.yaml`.
`iot-z2m` injects `ZIGBEE2MQTT_CONFIG_MQTT_PASSWORD` from the `iot_z2m_mqtt_password` Podman secret.

## Updates

`podctl update run iot` applies 7-day delayed SemVer updates for `iot-ts`, `iot-mqtt`, and `iot-z2m`.

## Backups

When `restic-ops` is present, `podctl` writes `/etc/restic/conf.d/podctl-iot.toml`.
The drop-in backs up `iot-mqtt-data`, `iot-z2m-data`, `iot-ts-state`, and `~iot/config`, and excludes `iot-z2m-data:log/**`.
