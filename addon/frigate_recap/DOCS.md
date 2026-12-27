# Frigate Recap Home Assistant Add-on

Render daily or multi-day Frigate NVR digest MP4s directly into Home Assistant's `/media` folder using a static zero-CGO Go binary, with optional GPU encoding, overlap trimming, snapshot Ken Burns fallback, chat delivery, and MQTT sensor publishing.

## Installation

1. In Home Assistant, open **Settings -> Add-ons -> Add-on Store -> Repositories**.
2. Add `https://github.com/Booyaka101/frigate-recap`.
3. Install **Frigate Recap**, configure `frigate_url` (for example `http://ccab4aaf-frigate:5000` or your LAN Frigate address), and start the add-on.

## Output & Media Browser

By default recaps are written to `/media/frigate-recap` (`recap-YYYY-MM-DD.mp4` and `.json`, or `recap-<start>_to_<end>-<camera>.mp4` when split by camera), which appears immediately in Home Assistant's **Media -> My media -> frigate-recap** browser.

## MQTT & Home Assistant Discovery

When `mqtt_enabled` is `true` and `mqtt_broker` is left blank, the add-on automatically queries the Supervisor MQTT service (Mosquitto broker add-on). With `mqtt_ha_discovery: true`, Home Assistant registers a `Frigate Recap` sensor (`sensor.frigate_recap_last_recap`) whose state is the clip count and whose attributes carry the date range, encoder, per-camera counts, duration, and output path.

## Hardware Acceleration

The add-on sets `video: true` so `/dev/dri/renderD128` is exposed when available. Set `hwaccel: auto` to probe hardware encoders and fall back cleanly to `libx264` if no VAAPI driver is present. Set `hwdecode: true` to enable GPU decode + scaling (`scale_vaapi` / `scale_cuda`) with automatic per-clip CPU fallback.
