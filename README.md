<picture>
  <source media="(prefers-color-scheme: dark)" srcset=".github/assets/banner-dark.svg">
  <source media="(prefers-color-scheme: light)" srcset=".github/assets/banner-light.svg">
  <img alt="frigate-recap: Turn one or more days of Frigate NVR events into a single 1080p30 digest MP4 with lower thirds and crossfades." src=".github/assets/banner-light.svg" width="100%">
</picture>

<p align="center">
  <a href="#quick-start"><picture>
    <source media="(prefers-color-scheme: dark)" srcset=".github/assets/btn-1-dark.svg">
    <source media="(prefers-color-scheme: light)" srcset=".github/assets/btn-1-light.svg">
    <img alt="Quick Start" src=".github/assets/btn-1-light.svg" height="34">
  </picture></a>&nbsp;
  <a href="https://github.com/Booyaka101/frigate-recap/releases/tag/v1.1.0"><picture>
    <source media="(prefers-color-scheme: dark)" srcset=".github/assets/btn-2-dark.svg">
    <source media="(prefers-color-scheme: light)" srcset=".github/assets/btn-2-light.svg">
    <img alt="Release v1.1.0" src=".github/assets/btn-2-light.svg" height="34">
  </picture></a>&nbsp;
  <a href="#docker"><picture>
    <source media="(prefers-color-scheme: dark)" srcset=".github/assets/btn-3-dark.svg">
    <source media="(prefers-color-scheme: light)" srcset=".github/assets/btn-3-light.svg">
    <img alt="Docker / GHCR" src=".github/assets/btn-3-light.svg" height="34">
  </picture></a>
</p>

<p align="center">
  <a href="https://github.com/Booyaka101/frigate-recap/actions/workflows/ci.yml"><img alt="CI" src="https://img.shields.io/github/actions/workflow/status/Booyaka101/frigate-recap/ci.yml?branch=main&style=flat-square&label=CI&labelColor=181816&color=1f6f4a"></a>
  <a href="https://github.com/Booyaka101/frigate-recap/releases/latest"><img alt="Release" src="https://img.shields.io/github/v/release/Booyaka101/frigate-recap?style=flat-square&label=release&labelColor=181816&color=c24d2c"></a>
  <a href="go.mod"><img alt="Go" src="https://img.shields.io/github/go-mod/go-version/Booyaka101/frigate-recap?style=flat-square&label=GO&labelColor=181816&color=5c5a54"></a>
  <a href="LICENSE"><img alt="License: AGPL-3.0" src="https://img.shields.io/badge/license-AGPL--3.0-5c5a54?style=flat-square&labelColor=181816"></a>
</p>

<p align="center">
  <a href="#quick-start">Quick Start</a> &nbsp;&middot;&nbsp;
  <a href="#pipeline">Pipeline</a> &nbsp;&middot;&nbsp;
  <a href="#output">Output</a> &nbsp;&middot;&nbsp;
  <a href="#telemetry">Telemetry</a> &nbsp;&middot;&nbsp;
  <a href="#reference">Reference</a> &nbsp;&middot;&nbsp;
  <a href="#companion-tool">Companion</a>
</p>

Turn one or more days of [Frigate](https://frigate.video) NVR events into a single digest MP4: a title card, every event clip normalized to 1080p30 and burned with a lower third (`HH:MM camera - label` for single days, `MM-DD HH:MM camera - label` for multi-day digests), crossfades between clips, and a stats end card. Built to run from cron, with optional verified GPU encoding (`--hwaccel auto`).

Frigate records each detection as its own short clip, with no built-in way to watch a day's events as one video. People have asked for a daily summary since [issue #54](https://github.com/blakeblackshear/frigate/issues/54) (and again in [#23886](https://github.com/blakeblackshear/frigate/issues/23886)), and the maintainers' position has been that it fits better as [a separate tool against the API](https://github.com/blakeblackshear/frigate/discussions/7519). Unlike the motion-superimposition demo in #54, this stitches clips sequentially with lower thirds, crossfades, and optional overlap trimming.

<p align="center">
  <img alt="A rendered recap of the public demo instance: title card, beach-camera clips with lower thirds, stats end card" src="examples/images/recap-sample.gif" width="100%">
</p>

That is real footage from Frigate's public demo instance, rendered by this tool. The full 23-second video from the GIF is attached to the [v0.1.3 release](https://github.com/Booyaka101/frigate-recap/releases/tag/v0.1.3) as `sample-recap-2026-10-04.mp4`.

<table>
  <tr>
    <th align="center">Title card</th>
    <th align="center">Lower third (demo footage)</th>
    <th align="center">End card</th>
  </tr>
  <tr>
    <td align="center"><img alt="Title card" src="examples/images/title-card.png" width="100%"></td>
    <td align="center"><img alt="Lower third on demo footage" src="examples/images/lower-third.jpg" width="100%"></td>
    <td align="center"><img alt="Stats end card" src="examples/images/end-card.png" width="100%"></td>
  </tr>
</table>

<p>The GIF is an excerpt; the lower-third frame above is full resolution. Title and end cards are from the walkthrough example below.</p>

<picture>
  <source media="(prefers-color-scheme: dark)" srcset=".github/assets/demo-dark.svg">
  <source media="(prefers-color-scheme: light)" srcset=".github/assets/demo-light.svg">
  <img alt="frigate-recap terminal replay" src=".github/assets/demo-light.svg" width="100%">
</picture>

<picture>
  <source media="(prefers-color-scheme: dark)" srcset=".github/assets/divider-dark.svg">
  <source media="(prefers-color-scheme: light)" srcset=".github/assets/divider-light.svg">
  <img alt="" src=".github/assets/divider-light.svg" width="100%">
</picture>

## Quick Start

**Requirements:**

- `ffmpeg` and `ffprobe` on `PATH` (Debian/Ubuntu: `apt install ffmpeg`, macOS: `brew install ffmpeg`, Windows: `winget install Gyan.FFmpeg`). The Docker image and Home Assistant add-on include them.
- A Frigate server, 0.14 through 0.18. Clip routes are confirmed against the server's own OpenAPI (`/api/openapi.json`, falling back to `/openapi.json`) before the first download, automatically using Frigate 0.18's `/api/review/{review_id}/clip.mp4` endpoint when present and falling back to `/api/{camera}/start/{start_ts}/end/{end_ts}/clip.mp4` on 0.14-0.17.

Download a static binary from the [latest release](https://github.com/Booyaka101/frigate-recap/releases/latest) (`frigate-recap-linux-amd64`, `frigate-recap-linux-arm64`, `frigate-recap-darwin-arm64`, or `frigate-recap.exe`, verified against `SHA256SUMS.txt`), use the Docker image below, or build from source:

```console
$ go install github.com/Booyaka101/frigate-recap/cmd/frigate-recap@latest
$ frigate-recap --version
frigate-recap 1.1.0
```

Static zero-CGO Go binary with embedded IANA timezone data (`time/tzdata`) and zero runtime dependencies beyond `ffmpeg`, `ffprobe`, and a system font (`fonts-dejavu-core` on Debian/Ubuntu). The legacy Python `0.3.0` release remains archived on PyPI.

Try it against Frigate's public demo instance (the demo keeps a few days of footage, so pick a recent day):

```console
$ export FRIGATE_URL=https://demo.frigate.video
$ frigate-recap --day 2026-10-04 --tz UTC --camera beach --label person \
    --min-score 0.84 --max-clip-seconds 3 --out recaps
wrote recaps/recap-2026-10-04.mp4 (23.4s, stats source: summary)
done: 8 clips, 0 skipped, 18s wall
```

Example using a 7-day Frigate Review alert digest, GPU encoding (`--hwaccel auto`), clip and size budgeting, and Telegram delivery:

```console
$ export FRIGATE_URL=https://frigate.lan
$ export TELEGRAM_BOT_TOKEN=... TELEGRAM_CHAT_ID=...
$ frigate-recap --days 7 --source review --severity alert --hwaccel auto \
    --max-clips 30 --max-size-mb 45 --deliver-telegram --out /data
```

### Docker

Build and run the container, which bundles `ffmpeg`, DejaVu fonts, and `tzdata`:

```console
$ docker build -t frigate-recap .
$ docker run --rm -e FRIGATE_URL=https://frigate.lan -e TZ=Europe/London \
    -v "$PWD/recaps:/data" frigate-recap --day 2026-10-04 --out /data
```

For VAAPI hardware encoding on Intel or AMD Linux hosts, pass the DRM render node and add the host `render` group GID (the container runs as non-root user `recap`, UID 1000, so it needs group access to `/dev/dri/renderD128`):

```console
$ docker run --rm \
    --device /dev/dri/renderD128:/dev/dri/renderD128 \
    --group-add "$(getent group render | cut -d: -f3)" \
    -e FRIGATE_URL=https://frigate.lan -e TZ=Europe/London \
    -v "$PWD/recaps:/data" \
    frigate-recap --days 7 --source review --hwaccel auto --out /data
```

The default `debian:bookworm-slim` image keeps size down by dropping the Python runtime and omitting GPU userspace drivers. For VAAPI inside Docker, extend the image with your GPU's VAAPI driver package (`intel-media-va-driver` for Intel Gen 6+, `i965-va-driver` for older Intel Gen 1-5, or `mesa-va-drivers` for AMD Radeon), or run with `--hwaccel auto` to fall back cleanly to `libx264` when no hardware driver is installed. For NVIDIA GPUs, use the NVIDIA Container Toolkit (`--gpus all`) with an NVENC-enabled FFmpeg build. See Frigate's [hardware acceleration guide](https://docs.frigate.video/configuration/hardware_acceleration_video/) for host driver details.

The release workflow publishes container images to `ghcr.io/booyaka101/frigate-recap` when a version tag is pushed.

### Home Assistant Add-on

This repository doubles as a Home Assistant Supervisor add-on repository (`repository.yaml` + `addon/frigate_recap/`). To install it in Home Assistant:

1. Open **Settings -> Add-ons -> Add-on Store -> Repositories** and add `https://github.com/Booyaka101/frigate-recap`.
2. Install **Frigate Recap**, set `frigate_url` (e.g. `http://ccab4aaf-frigate:5000`), and start it.
3. Finished MP4s land in `/media/frigate-recap` (playable directly in Home Assistant's Media Browser), and with `mqtt_enabled: true` + `mqtt_ha_discovery: true` the add-on auto-discovers Home Assistant's Mosquitto broker and publishes a `Frigate Recap` sensor entity (`sensor.frigate_recap_last_recap`).

### Cron

```cron
15 0 * * *  FRIGATE_URL=https://frigate.lan frigate-recap --out /var/recaps >> /var/log/frigate-recap.log 2>&1
```

Progress goes to stdout, errors to stderr, one line each. Work happens in a temp directory and the output file is replaced atomically only after probing clean, so a run never leaves a half-written recap.

<picture>
  <source media="(prefers-color-scheme: dark)" srcset=".github/assets/divider-dark.svg">
  <source media="(prefers-color-scheme: light)" srcset=".github/assets/divider-light.svg">
  <img alt="" src=".github/assets/divider-light.svg" width="100%">
</picture>

## Pipeline

<picture>
  <source media="(prefers-color-scheme: dark)" srcset=".github/assets/pipeline-dark.svg">
  <source media="(prefers-color-scheme: light)" srcset=".github/assets/pipeline-light.svg">
  <img alt="frigate-recap 5-stage pipeline" src=".github/assets/pipeline-light.svg" width="100%">
</picture>

1. `GET /api/events` (or `GET /api/review` with `--source review`) for the day window, paginated and deduplicated. Every filter is applied again client-side so ordering and day assignment do not depend on server defaults.
2. Title card (1.5s): date and event/camera counts from `GET /api/events/summary`, noting active filters when set.
3. Each clip is downloaded (four at a time, with 429/5xx retries and `Accept-Encoding: identity`) and probed, then normalized to **1920x1080 at 30 fps** (scaled to fit, padded with black, never cropped) and burned with its lower third. Clips without an audio track get a generated silent stereo track so every segment is uniform.
4. All segments are joined with 0.4s crossfades (`xfade` + `acrossfade`), followed by a stats end card (1.5s).

Total duration = title 1.5 + sum of clip durations + end 1.5, minus 0.4 per join. For a three-clip recap totaling 22.5s of clips: `1.5 + 22.5 + 1.5 - 4 * 0.4 = 23.9s`.

A day with no events is not an error: `frigate-recap` still writes `recap-YYYY-MM-DD.mp4` as a 5-second quiet-day card and exits `0`, with the manifest marking it empty.

<picture>
  <source media="(prefers-color-scheme: dark)" srcset=".github/assets/divider-dark.svg">
  <source media="(prefers-color-scheme: light)" srcset=".github/assets/divider-light.svg">
  <img alt="" src=".github/assets/divider-light.svg" width="100%">
</picture>

## Output

`--out` receives `recap-YYYY-MM-DD.mp4` and `recap-YYYY-MM-DD.json` (or `recap-<start>_to_<end>.mp4` and `.json` when spanning multiple days). The manifest records `encoder`, `hwaccel_requested`, every included event (id, camera, label, zones, times, score), every skipped item with a reason (`has_clip false`, `event still in progress`, `clip download failed after retries`, `exceeded --max-clips budget`, ...), per-camera counts, the stats source, delivery results, wall time, and the ffmpeg version:

```json
{
  "day": "2026-10-04",
  "timezone": "local",
  "encoder": "libx264",
  "hwaccel_requested": "none",
  "stats": {"events": 3, "cameras": 3, "source": "summary"},
  "included": [
    {"id": "1791382353.012345-abc123", "camera": "front_door", "label": "person",
     "zones": ["front_door_steps"], "duration_seconds": 7.2, "clip_seconds": 7.2,
     "score": 0.91}
  ],
  "skipped": [],
  "per_camera": {"front_door": {"included": 1, "skipped": 0}},
  "output": {"duration_seconds": 23.9, "expected_duration_seconds": 23.9,
             "width": 1920, "height": 1080, "fps": 30}
}
```

`duration_seconds` is probed off the finished file; `expected_duration_seconds` is what the plan formula predicted. Per event, `duration_seconds` is the API's own length and `clip_seconds` is what made the cut after `--max-clip-seconds`.

### Exit codes

| Code | Meaning |
|---|---|
| `0` | A recap was written (even a quiet-day card, even with some clips skipped) |
| `1` | Error: bad arguments, ffmpeg missing, unexpected response, or delivery failure |
| `2` | `auth failed: HTTP 401/403`, or the API is unreachable |
| `130` | Interrupted by `SIGINT` or `SIGTERM` |

<picture>
  <source media="(prefers-color-scheme: dark)" srcset=".github/assets/divider-dark.svg">
  <source media="(prefers-color-scheme: light)" srcset=".github/assets/divider-light.svg">
  <img alt="" src=".github/assets/divider-light.svg" width="100%">
</picture>

## Telemetry

<picture>
  <source media="(prefers-color-scheme: dark)" srcset=".github/assets/metrics-dark.svg">
  <source media="(prefers-color-scheme: light)" srcset=".github/assets/metrics-light.svg">
  <img alt="frigate-recap measured telemetry" src=".github/assets/metrics-light.svg" width="100%">
</picture>

- Demo run (`demo.frigate.video`, `beach`, `person`, `--min-score 0.84`, `--max-clip-seconds 3`): **23.4s** 1080p30 MP4 across 8 clips, rendered in **18s wall** with 4x parallel clip downloads.
- Frigate 0.18.4 multi-day review run (`demo.frigate.video`, `--days 2 --source review --hwaccel auto --max-clips 4 --max-clip-seconds 3`): auto-discovered `/api/review/{review_id}/clip.mp4` and encoded 13.0s 1080p30 via `h264_nvenc`.
- Default limits: `15.0s` max clip duration, `0.4s` crossfade window (minimum clip length `0.5s`), `5.0s` quiet-day card, `250 kbps` floor and `500 Mbps` ceiling for `--max-size-mb` rate control.

<picture>
  <source media="(prefers-color-scheme: dark)" srcset=".github/assets/divider-dark.svg">
  <source media="(prefers-color-scheme: light)" srcset=".github/assets/divider-light.svg">
  <img alt="" src=".github/assets/divider-light.svg" width="100%">
</picture>

## Reference

<details>
<summary><strong>CLI flags and options</strong></summary>

```
frigate-recap [--day YYYY-MM-DD | --from YYYY-MM-DD --to YYYY-MM-DD | --days N]
              [--since HH:MM] [--until HH:MM]
              [--source events|review] [--severity alert|detection|all]
              [--camera NAME] [--split-by-camera] [--label A,B] [--zone NAME]
              [--min-score 0.7] [--max-clip-seconds 15] [--max-clips N]
              [--trim-overlaps] [--pre-capture-seconds 5]
              [--snapshot-fallback] [--snapshot-seconds 3]
              [--max-size-mb MB] [--hwaccel none|auto|vaapi|nvenc|qsv|videotoolbox]
              [--hwdecode] [--vaapi-device PATH]
              [--deliver-telegram] [--deliver-discord] [--deliver-webhook [URL]]
              [--mqtt-broker HOST[:PORT]] [--mqtt-topic TOPIC] [--mqtt-retain]
              [--mqtt-ha-discovery]
              [--out DIR] [--plan] [--keep-work] [--tz ZONE]
              [--font PATH] [--ffmpeg PATH] [--ffprobe PATH] [--base-url URL]
              [--frigate-user USER] [--frigate-password PASS]
              [--ca-cert PATH] [--insecure-tls]
```

- `--day` is a single local calendar day. Events belong to the day they **start** in, so an event from 23:59 to 00:05 lands in the day it began. Defaults to yesterday, which is what a cron job wants.
- `--from YYYY-MM-DD` and `--to YYYY-MM-DD` recap an inclusive range of up to 31 local calendar days (DST-aware). `--days N` recaps the last `N` completed local days ending yesterday (`1` to `31`). Both are mutually exclusive with `--day`. Multi-day runs write `recap-<start>_to_<end>.mp4` / `.json`, show `<start> to <end>` on the title card, and prefix lower thirds with `MM-DD HH:MM`.
- `--since HH:MM` and `--until HH:MM` narrow a recap to an intraday window (also accepting `HH:MM:SS`). On a single day, `--since 22:00 --until 06:00` wraps overnight into the next morning; on multi-day runs it filters each day's events by local time of day.
- `--source` selects legacy `/api/events` (default) or Frigate's `/api/review` items (`--source review`). With `--source review`, `--severity` filters `alert` (default), `detection`, or `all`, Frigate 0.18's `/api/review/{review_id}/clip.mp4` route is used automatically when OpenAPI advertises it (falling back to `/api/{camera}/start/{start_ts}/end/{end_ts}/clip.mp4` on 0.14-0.17), and GenAI titles/descriptions or sub-labels are appended to lower thirds (`07:19 front_door - person | Delivery driver drops package`). Passing `--severity` with `--source events` exits `1`.
- `--hwaccel` selects the video encoder: `none` (default, `libx264`), `auto` (probes platform candidates with a 1-frame null encode and falls back to `libx264` with a one-line log note), or an explicit hardware encoder (`vaapi`, `nvenc`, `qsv`, `videotoolbox`, failing fast with the probe stderr line if unavailable). `--hwdecode` probes and enables GPU decode + scaling (`scale_cuda` / `scale_vaapi`) before `hwdownload` for software `drawtext`, automatically falling back to CPU decode on any incompatible clip. `--vaapi-device` sets the DRM render node for VAAPI (default `/dev/dri/renderD128`).
- `--split-by-camera` fetches events once and renders a separate `recap-<date>-<camera>.mp4` and `.json` for each active camera.
- `--trim-overlaps` trims duplicated pre-capture and overlapping footage between consecutive clips on the same camera (`--pre-capture-seconds`, default `5`), recording `trim_start_seconds` in the manifest and skipping fully subsumed clips.
- `--snapshot-fallback` turns events with `has_clip=false` and `has_snapshot=true` into smooth 1080p30 Ken Burns `zoompan` segments (`--snapshot-seconds`, default `3`), marked `"media": "snapshot"` in the manifest. (JPEG, PNG, and WebP snapshots are validated in Go before rendering.)
- `--mqtt-broker`, `--mqtt-topic` (default `frigate_recap/status`), `--mqtt-retain`, and `--mqtt-ha-discovery` publish the secret-free manifest summary over MQTT 3.1.1 (TCP or TLS `mqtts://`, zero extra dependencies) and optionally register Home Assistant MQTT Discovery sensor entities.
- `--camera NAME` filters to a single camera. `--label A,B` takes a comma list. `--min-score` filters on `data.score` (0.0 to 1.0). `--zone NAME` matches events that entered the zone.
- `--max-clip-seconds` caps each clip (default 15). A clip shorter than the 0.4s crossfade window is skipped and reported.
- `--max-clips N` caps the number of clips kept on busy days, ranking overflows by alert severity, score, and duration before restoring chronological order (dropped items are logged in `skipped` as `exceeded --max-clips budget`).
- `--max-size-mb M` rate-controls the final concat encode to target a file-size ceiling (useful for Telegram's 50 MB bot limit or Discord webhooks), clamping video bitrate between a 250 kbps floor (with a warning if tight) and a 500 Mbps ceiling.
- `--deliver-telegram`, `--deliver-discord`, and `--deliver-webhook [URL]` are composable opt-in delivery flags (disabled by default, skipped under `--plan`). Required environment variables are validated before rendering, secrets are redacted from logs, `--plan`, and manifest, and the rendered MP4 is kept on disk even if delivery fails (exit `1`).
- `--tz` sets the IANA timezone for the day window and the lower-third clock. Default is the machine's own zone; containers usually want this flag (`--tz Europe/London`) or the `TZ` environment variable.
- `--font PATH`, `--ffmpeg PATH`, and `--ffprobe PATH` override auto-detected binaries and card font paths.
- `--plan` prints the whole render as JSON and exits: segments, durations, lower thirds, the exact ffmpeg filter graphs, skipped reasons. It fetches data but writes nothing, renders nothing, and sends nothing.
- `--keep-work` preserves the temporary render working directory (downloaded clips, cards, segments).
- `--base-url URL` overrides `FRIGATE_URL`. `--frigate-user` / `--frigate-password` authenticate against Frigate port 8971 via `POST /api/login` (`frigate_token` cookie jar with automatic 401 re-login). `--ca-cert PATH` trusts an additional PEM CA bundle and `--insecure-tls` skips TLS verification for self-signed certificates. `--version` prints the installed version.

</details>

<details>
<summary><strong>Environment variables and authentication</strong></summary>

| Environment | Meaning |
|---|---|
| `FRIGATE_URL` | Base URL of the server (or `--base-url`) |
| `FRIGATE_USER` / `FRIGATE_PASSWORD` | Username and password for Frigate's `POST /api/login` JWT cookie auth on port 8971 (or `--frigate-user` / `--frigate-password`) |
| `FRIGATE_CA_CERT` | PEM CA bundle path for self-signed HTTPS certificates (or `--ca-cert`; also used as fallback CA for `mqtts://`) |
| `FRIGATE_INSECURE_TLS` | Skip TLS certificate verification for Frigate HTTPS (`1`/`true`, or `--insecure-tls`) |
| `FRIGATE_API_KEY` | Sent as `x-api-key`, the pattern for reverse proxies in front of Frigate |
| `FRIGATE_TOKEN` | Sent as `Authorization: Bearer ...`, for an existing Frigate login JWT |
| `FRIGATE_RECAP_FONT` | TrueType font for the cards (or `--font`) |
| `FRIGATE_RECAP_FFMPEG` / `FRIGATE_RECAP_FFPROBE` | Binary paths if not on `PATH` |
| `FRIGATE_RECAP_HWACCEL` | Hardware encoder mode: `none`, `auto`, `vaapi`, `nvenc`, `qsv`, `videotoolbox` (or `--hwaccel`) |
| `FRIGATE_RECAP_HWDECODE` | Enable verified GPU decode + scaling (`1`/`true`, or `--hwdecode`) |
| `FRIGATE_RECAP_VAAPI_DEVICE` | DRM render node for VAAPI encoding (default `/dev/dri/renderD128`, or `--vaapi-device`) |
| `FRIGATE_RECAP_MQTT_BROKER` | MQTT broker `host[:port]` or `mqtt[s]://host[:port]` (fallback: `MQTT_HOST`/`MQTT_PORT`/`MQTT_TLS`) |
| `FRIGATE_RECAP_MQTT_TOPIC` | MQTT publish topic (default `frigate_recap/status`) |
| `FRIGATE_RECAP_MQTT_USERNAME` / `FRIGATE_RECAP_MQTT_PASSWORD` | Optional MQTT credentials (fallback: `MQTT_USERNAME`/`MQTT_PASSWORD`) |
| `FRIGATE_RECAP_MQTT_RETAIN` / `FRIGATE_RECAP_MQTT_HA_DISCOVERY` | Retain MQTT status / publish Home Assistant MQTT Discovery (`1`/`true`) |
| `FRIGATE_RECAP_MQTT_CA_CERT` / `FRIGATE_RECAP_MQTT_INSECURE_TLS` | Optional PEM CA bundle or TLS verification override for `mqtts://` brokers |
| `TELEGRAM_BOT_TOKEN` / `TELEGRAM_CHAT_ID` | Required for `--deliver-telegram` (optional `TELEGRAM_API_BASE`) |
| `DISCORD_WEBHOOK_URL` | Required for `--deliver-discord` |
| `FRIGATE_RECAP_WEBHOOK_URL` / `FRIGATE_RECAP_WEBHOOK_TOKEN` | Fallback URL and optional bearer token for `--deliver-webhook` |

Frigate's unauthenticated internal port (5000) needs no auth at all. For Frigate 0.16-0.18's authenticated port (8971), set `FRIGATE_USER` and `FRIGATE_PASSWORD` along with `--ca-cert` (or `--insecure-tls` for the default self-signed certificate), or pass an existing JWT via `FRIGATE_TOKEN`. Credentials and URL userinfo are redacted from logs, `--plan` output, and manifests.

</details>

<details>
<summary><strong>Plan JSON preview example</strong></summary>

Before committing to a big render, preview what would be included with `--plan`:

```console
$ frigate-recap --day 2026-10-04 --camera beach --label person --min-score 0.84 --plan
{
  "day": "2026-10-04",
  "stats": {"events": 8, "cameras": 1, "source": "summary"},
  "segments": [
    {"kind": "title", "duration": 1.5, "duration_is_estimate": false, "lower_third": null},
    {"kind": "clip", "duration": 3.0, "duration_is_estimate": true,
     "lower_third": "07:19 beach - person", "camera": "beach", "label": "person"},
    {"kind": "end", "duration": 1.5, "duration_is_estimate": false, "lower_third": null}
  ],
  "xfade_seconds": 0.4,
  "joins": 8,
  "total_duration": 26.4,
  "duration_basis": "event end-start from the API; rendered clips may run longer when pre/post capture applies",
  "note": "plan only: nothing was written and nothing was rendered"
}
```

Plan durations come from event metadata. Real Frigate clips include pre/post capture, so a rendered recap can run longer than the plan says.

</details>

<details>
<summary><strong>Limitations and edge cases</strong></summary>

- Timezone: the day window and the `HH:MM` stamps use the machine's zone unless `--tz` is given. In a container set `TZ` or pass `--tz`.
- The title-card counts come from `/api/events/summary` and follow `--camera`/`--label` but not `--zone` (summary rows cannot be zone-filtered reliably).
- Real Frigate clips include pre/post capture, so adjacent clips on the same camera can repeat a few seconds unless `--trim-overlaps` is passed.
- Servers that ignore `offset` paging cap a run at 500 events; the manifest carries a note when that happens.
- Lower thirds are injected through `textfile=` with `expansion=none`, so GenAI descriptions containing `:`, `'`, `%`, `\`, or `%{` render safely without breaking the filter graph.

</details>

<details>
<summary><strong>Development and testing</strong></summary>

```console
$ go test ./...
$ go vet ./...
$ go build -o frigate-recap ./cmd/frigate-recap
```

Tests run against `httptest.Server` mock Frigate endpoints, a loopback TCP MQTT 3.1.1 broker, and real `ffmpeg`/`ffprobe` end-to-end rendering (skipping cleanly when ffmpeg is absent). CI runs `gofmt`, `go vet`, `go test -race ./...` on Ubuntu (with ffmpeg), `go test ./...` on Windows, cross-compiles static binaries for `linux/amd64`, `linux/arm64`, `darwin/arm64`, and `windows/amd64`, validates `addon/frigate_recap/run.sh`, and builds the Docker image.

</details>

<picture>
  <source media="(prefers-color-scheme: dark)" srcset=".github/assets/divider-dark.svg">
  <source media="(prefers-color-scheme: light)" srcset=".github/assets/divider-light.svg">
  <img alt="" src=".github/assets/divider-light.svg" width="100%">
</picture>

## Companion tool

If your problem is disk space rather than review time, [frigate-tier](https://github.com/Booyaka101/frigate-tier) moves old recording segments onto a NAS and keeps them playable in the Frigate UI. The two compose cleanly: frigate-tier archives continuous recordings and previews, while frigate-recap reads event clips over the API, so neither tool touches what the other manages. A typical setup runs both from cron: tier old footage off the fast disk nightly, render yesterday's digest at 00:15.

## Support

If frigate-recap helps you review your NVR events faster, you can support development via [GitHub Sponsors](https://github.com/sponsors/Booyaka101).

## License

Dual-licensed under GNU AGPL-3.0-or-later ([LICENSE](LICENSE)) and a Commercial License.

Copyright (c) 2026 Christo Bosch (Booyaka101).

Previously published MIT releases remain available under MIT. Changes on `main` and future releases are licensed under AGPL-3.0-or-later unless covered by a commercial license.

For commercial licensing inquiries, contact `cbosch101@gmail.com`.

Frigate itself is unrelated to this project; this tool only speaks its HTTP API.
