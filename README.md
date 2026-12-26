<picture>
  <source media="(prefers-color-scheme: dark)" srcset=".github/assets/banner-dark.svg">
  <source media="(prefers-color-scheme: light)" srcset=".github/assets/banner-light.svg">
  <img alt="frigate-recap: Turn one day of Frigate NVR events into a single 1080p30 digest MP4 with lower thirds and crossfades." src=".github/assets/banner-light.svg" width="100%">
</picture>

<p align="center">
  <a href="#quick-start"><picture>
    <source media="(prefers-color-scheme: dark)" srcset=".github/assets/btn-1-dark.svg">
    <source media="(prefers-color-scheme: light)" srcset=".github/assets/btn-1-light.svg">
    <img alt="Quick Start" src=".github/assets/btn-1-light.svg" height="34">
  </picture></a>&nbsp;
  <a href="https://github.com/Booyaka101/frigate-recap/releases/tag/v0.2.1"><picture>
    <source media="(prefers-color-scheme: dark)" srcset=".github/assets/btn-2-dark.svg">
    <source media="(prefers-color-scheme: light)" srcset=".github/assets/btn-2-light.svg">
    <img alt="Release v0.2.1" src=".github/assets/btn-2-light.svg" height="34">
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
  <a href="https://pypi.org/project/frigate-recap/"><img alt="PyPI" src="https://img.shields.io/pypi/v/frigate-recap?style=flat-square&label=pypi&labelColor=181816&color=c24d2c"></a>
  <a href="pyproject.toml"><img alt="Python 3.12+" src="https://img.shields.io/badge/python-3.12%2B-5c5a54?style=flat-square&labelColor=181816"></a>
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

Turn one day of [Frigate](https://frigate.video) NVR events into a single digest MP4: a title card, every event clip normalized to 1080p30 and burned with a `HH:MM camera - label` lower third, crossfades between clips, and a stats end card. Built to run from cron.

Frigate records each detection as its own short clip, with no built-in way to review a full day as one video. That feature has been requested since [2019](https://github.com/blakeblackshear/frigate/issues/54) ("Something like this would be incredible." is the maintainer's own words on the pinned issue), came up again in [2026](https://github.com/blakeblackshear/frigate/issues/23886), and the maintainers' answer has been that it belongs in [a separate repo that uses the API](https://github.com/blakeblackshear/frigate/discussions/7519). That is this repo.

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

- Python 3.12+
- `ffmpeg` and `ffprobe` on `PATH` (Debian/Ubuntu: `apt install ffmpeg`, macOS: `brew install ffmpeg`, Windows: `winget install Gyan.FFmpeg`). The Docker image includes them.
- A Frigate server, 0.14 through 0.18. The clip route is confirmed against the server's own OpenAPI (`/api/openapi.json`, falling back to `/openapi.json`) before the first download, so point releases that move it keep working.

Install from source with `uv` (or `pip install frigate-recap` / `pip install .`):

```console
$ git clone https://github.com/Booyaka101/frigate-recap
$ cd frigate-recap
$ uv sync            # or: pip install .
$ uv run frigate-recap --version
frigate-recap 0.2.1
```

Try it against Frigate's public demo instance (the demo keeps a few days of footage, so pick a recent day):

```console
$ export FRIGATE_URL=https://demo.frigate.video
$ frigate-recap --day 2026-10-04 --tz UTC --camera beach --label person \
    --min-score 0.84 --max-clip-seconds 3 --out recaps
wrote recaps/recap-2026-10-04.mp4 (23.4s, stats source: summary)
done: 8 clips, 0 skipped, 18s wall
```

Example using Frigate Review alerts, GenAI lower thirds, clip and size budgeting, and Telegram delivery:

```console
$ export FRIGATE_URL=https://frigate.lan
$ export TELEGRAM_BOT_TOKEN=... TELEGRAM_CHAT_ID=...
$ frigate-recap --day 2026-12-19 --source review --severity alert \
    --max-clips 20 --max-size-mb 45 --deliver-telegram --out /data
```

### Docker

Build and run the container, which bundles `ffmpeg`, DejaVu fonts, and `tzdata`:

```console
$ docker build -t frigate-recap .
$ docker run --rm -e FRIGATE_URL=https://frigate.lan -e TZ=Europe/London \
    -v "$PWD/recaps:/data" frigate-recap --day 2026-10-04 --out /data
```

The release workflow publishes container images to `ghcr.io/booyaka101/frigate-recap` when a version tag is pushed.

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

`--out` receives `recap-YYYY-MM-DD.mp4` and `recap-YYYY-MM-DD.json`. The manifest records every included event (id, camera, label, zones, times, score), every skipped item with a reason (`has_clip false`, `event still in progress`, `clip download failed after retries`, `exceeded --max-clips budget`, ...), per-camera counts, the stats source, delivery results, wall time, and the ffmpeg version:

```json
{
  "day": "2026-10-04",
  "timezone": "local",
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
- Default config limits: `15.0s` max clip duration, `0.4s` crossfade window (minimum clip length `0.5s`), `5.0s` quiet-day card, `250 kbps` floor and `500 Mbps` ceiling for `--max-size-mb` rate control.
- Packaging in `v0.2.1` excludes `examples/`, `.github/`, and scratch directories from the PyPI sdist (shrinking it from 3.89 MB to ~75 KB).

<picture>
  <source media="(prefers-color-scheme: dark)" srcset=".github/assets/divider-dark.svg">
  <source media="(prefers-color-scheme: light)" srcset=".github/assets/divider-light.svg">
  <img alt="" src=".github/assets/divider-light.svg" width="100%">
</picture>

## Reference

<details>
<summary><strong>CLI flags and options</strong></summary>

```
frigate-recap --day YYYY-MM-DD [--source events|review] [--severity alert|detection|all]
              [--camera NAME] [--label A,B] [--zone NAME] [--min-score 0.7]
              [--max-clip-seconds 15] [--max-clips N] [--max-size-mb MB]
              [--deliver-telegram] [--deliver-discord] [--deliver-webhook [URL]]
              [--out DIR] [--plan] [--keep-work] [--tz ZONE]
              [--font PATH] [--ffmpeg PATH] [--ffprobe PATH] [--base-url URL]
```

- `--day` is a local calendar day. Events belong to the day they **start** in, so an event from 23:59 to 00:05 lands in the day it began. Defaults to yesterday, which is what a cron job wants.
- `--source` selects legacy `/api/events` (default) or Frigate's `/api/review` items (`--source review`). With `--source review`, `--severity` filters `alert` (default), `detection`, or `all`, and GenAI titles/descriptions or sub-labels are appended to lower thirds (`07:19 front_door - person | Delivery driver drops package`). Passing `--severity` with `--source events` exits `1`.
- `--camera NAME` filters to a single camera. `--label A,B` takes a comma list. `--min-score` filters on `data.score` (0.0 to 1.0). `--zone NAME` matches events that entered the zone.
- `--max-clip-seconds` caps each clip (default 15). A clip shorter than the 0.4s crossfade window is skipped and reported.
- `--max-clips N` caps the number of clips kept on busy days, ranking overflows by alert severity, score, and duration before restoring chronological order (dropped items are logged in `skipped` as `exceeded --max-clips budget`).
- `--max-size-mb M` rate-controls the final concat encode to target a file-size ceiling (useful for Telegram's 50 MB bot limit or Discord webhooks), clamping video bitrate between a 250 kbps floor (with a warning if tight) and a 500 Mbps ceiling.
- `--deliver-telegram`, `--deliver-discord`, and `--deliver-webhook [URL]` are composable opt-in delivery flags (disabled by default, skipped under `--plan`). Required environment variables are validated before rendering, secrets are redacted from logs, `--plan`, and manifest, and the rendered MP4 is kept on disk even if delivery fails (exit `1`).
- `--tz` sets the IANA timezone for the day window and the lower-third clock. Default is the machine's own zone; containers usually want this flag (`--tz Europe/London`) or the `TZ` environment variable.
- `--font PATH`, `--ffmpeg PATH`, and `--ffprobe PATH` override auto-detected binaries and card font paths.
- `--plan` prints the whole render as JSON and exits: segments, durations, lower thirds, the exact ffmpeg filter graphs, skipped reasons. It fetches data but writes nothing, renders nothing, and sends nothing.
- `--keep-work` preserves the temporary render working directory (downloaded clips, cards, segments).
- `--base-url URL` overrides `FRIGATE_URL`. `--version` prints the installed version.

</details>

<details>
<summary><strong>Environment variables and authentication</strong></summary>

| Environment | Meaning |
|---|---|
| `FRIGATE_URL` | Base URL of the server (or `--base-url`) |
| `FRIGATE_API_KEY` | Sent as `x-api-key`, the pattern for reverse proxies in front of Frigate |
| `FRIGATE_TOKEN` | Sent as `Authorization: Bearer ...`, for Frigate's own login JWT (port 8971) |
| `FRIGATE_RECAP_FONT` | TrueType font for the cards (or `--font`) |
| `FRIGATE_RECAP_FFMPEG` / `FRIGATE_RECAP_FFPROBE` | Binary paths if not on `PATH` |
| `TELEGRAM_BOT_TOKEN` / `TELEGRAM_CHAT_ID` | Required for `--deliver-telegram` (optional `TELEGRAM_API_BASE`) |
| `DISCORD_WEBHOOK_URL` | Required for `--deliver-discord` |
| `FRIGATE_RECAP_WEBHOOK_URL` / `FRIGATE_RECAP_WEBHOOK_TOKEN` | Fallback URL and optional bearer token for `--deliver-webhook` |

Frigate's unauthenticated internal port (5000) needs no auth at all; the authenticated port (8971) wants `FRIGATE_TOKEN` from `POST /api/login`.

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
- Real Frigate clips include pre/post capture, so two events close together can share a little footage.
- Servers that ignore `offset` paging cap a run at 500 events; the manifest carries a note when that happens.
- Lower thirds are injected through `textfile=` with `expansion=none`, so GenAI descriptions containing `:`, `'`, `%`, `\`, or `%{` render safely without breaking the filter graph.

</details>

<details>
<summary><strong>Development and testing</strong></summary>

```console
$ uv sync --extra dev
$ uv run pytest -q
..............
99 passed
```

The suite runs against a mock Frigate (FastAPI) with fixture events shaped like a real server's. End-to-end tests render real video with ffmpeg; they skip cleanly when ffmpeg is absent. CI runs the suite on Ubuntu and Windows and builds the Docker image.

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
