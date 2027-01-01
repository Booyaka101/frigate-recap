# Changelog

## 1.1.0 - 2027-01-01

Added native Frigate 0.16-0.18 port 8971 `/api/login` JWT cookie authentication and TLS CA support, alongside timezone stats, OpenAPI discovery, MQTT, manifest, and delivery reliability fixes.

### Added

- `--frigate-user` / `FRIGATE_USER` and `--frigate-password` / `FRIGATE_PASSWORD`
  (plus Home Assistant add-on options `frigate_user` and `frigate_password`) to
  authenticate via `POST /api/login` using an `http.CookieJar` for the `frigate_token`
  JWT cookie, with single-flight automatic re-login on HTTP `401` and immediate
  `ErrAuth` failure on invalid credentials.
- `--ca-cert` / `FRIGATE_CA_CERT` and `--insecure-tls` / `FRIGATE_INSECURE_TLS`
  (plus add-on options `frigate_ca_cert` and `frigate_insecure_tls`) for Frigate's
  default self-signed HTTPS port 8971. Custom CA bundles preserve system roots and
  are validated upfront with clear errors on missing or invalid PEM files.
- Optional MQTT TLS settings `FRIGATE_RECAP_MQTT_CA_CERT` (falling back to
  `FRIGATE_CA_CERT` / `--ca-cert` when unset) and `FRIGATE_RECAP_MQTT_INSECURE_TLS`.

### Fixed

- Passed the effective IANA timezone (`cfg.TZName` or valid `time.Local` name) to
  `GET /api/events/summary` and filtered summary rows in that same timezone via
  `manifest.FilterSummaryRowsInTZ`, stopping non-UTC title cards from double-counting
  across two UTC calendar dates.
- Sorted OpenAPI path keys with `sort.Strings` for deterministic route selection,
  only cached `openAPIProbed` and route templates after definitive probes (retrying
  transient 429/5xx/I/O failures), and propagated `401`/`403` as `ErrAuth` after
  single-flight cookie re-login when credentials are configured.
- Logged concrete HTTP status and I/O errors when clip or snapshot downloads fail
  while preserving per-clip skip behavior, and stopped progress output from printing
  `downloaded` on failed items.
- Replaced PID-only MQTT client IDs (`frigate-recap-1` collisions across Docker
  containers) with `frigate-recap-<pid>-<8hex>`, and closed active MQTT sockets
  promptly on context cancellation.
- Redacted URL userinfo, query parameters, and fragments from startup logs, `--plan`
  output, manifests (`frigate_url`), and client error messages.
- Wrote recap manifest JSON atomically via temp file in the destination directory,
  `Sync`, `Chmod(0644)`, and `os.Rename`.
- Removed stale `.part` MP4 files on quiet-card, final concat, probe, or promote
  failures, and aggregated `--split-by-camera` post-render errors with `errors.Join`.
- Parsed Telegram HTTP `429` JSON `parameters.retry_after` (clamped to `[0, 30]`)
  when the HTTP `Retry-After` header is absent.

## 1.0.0 - 2026-12-27

Rewrote the CLI and runtime from Python 3.12 (`httpx`, `Pillow`, `tzdata`) to pure zero-CGO Go 1.26.

### Changed

- Single static binaries (`frigate-recap-linux-amd64`, `frigate-recap-linux-arm64`,
  `frigate-recap-darwin-arm64`, `frigate-recap.exe`) plus `SHA256SUMS.txt` are now
  built and published directly to GitHub Releases. The final Python release (`0.3.0`)
  remains archived on PyPI.
- Uses Go standard library for HTTP retries, multipart streaming uploads, MQTT 3.1.1
  QoS 1 TCP/TLS publishing, and embedded IANA timezone data (`time/tzdata`), with
  `golang.org/x/image` as the sole external module for OpenType PNG card rendering
  and snapshot validation.
- Switched the container image from `python:3.12-slim` to a multi-stage
  `golang:1.26-alpine` to `debian:bookworm-slim` build keeping Debian VAAPI driver
  compatibility while dropping the Python runtime.
- Updated the Home Assistant add-on (`addon/frigate_recap/`) to `1.0.0` on
  `debian:bookworm-slim`, downloading and SHA-256 verifying the released static Go
  binary instead of installing from PyPI.
- Preserved existing CLI flags, JSON manifest/plan schemas, OpenAPI 0.14-0.18
  route discovery, hardware encoder/decoder probing, overlap trimming, snapshot
  Ken Burns fallback, delivery redaction, MQTT/HA Discovery, and exit codes (`0/1/2/130`).
- Added graceful `SIGINT`/`SIGTERM` cancellation via `signal.NotifyContext`, and
  matched Python's `urllib.parse.quote(s, safe="")` path-segment encoding for `:`
  and spaces.

## 0.3.0 - 2026-12-27

Verified hardware-accelerated video encoding, multi-day digest ranges, and Frigate 0.18 OpenAPI review-clip route discovery.

- Hardware-accelerated encoding (`--hwaccel {none,auto,vaapi,nvenc,qsv,videotoolbox}`,
  default `none`, env `FRIGATE_RECAP_HWACCEL`; `--vaapi-device PATH`, default
  `/dev/dri/renderD128`, env `FRIGATE_RECAP_VAAPI_DEVICE`):
  - Added `VideoEncoder` and `probe_hwaccel()` in `normalize.py`, running a 1-frame
    null-output probe with a 10-second timeout to verify the encoder initializes on
    the actual host or container.
  - `auto` mode probes platform candidates in order (Linux: `nvenc`, `vaapi`, `qsv`;
    macOS: `videotoolbox`; Windows: `nvenc`, `qsv`) and falls back to `libx264` with
    a single-line log note when unavailable. Explicit modes fail fast with `RenderError`
    naming the probe stderr line.
  - Built per-encoder ffmpeg arguments for `card_command()`, `normalize_command()`,
    and `final_command()`, including VAAPI `-vaapi_device` placement before inputs,
    `,format=nv12,hwupload` after software `drawtext` and `xfade` (`[vout]`), omitting
    `-pix_fmt yuv420p` for VAAPI hardware surfaces, and translating `--max-size-mb`
    rate-control flags (`-b:v`, `-maxrate`, `-bufsize`) with the 250 kbps floor and
    500 Mbps ceiling.
  - Rejected empty paths and control characters in `--vaapi-device` and
    `FRIGATE_RECAP_VAAPI_DEVICE`.
  - Recorded `encoder` and `hwaccel_requested` in both `--plan` JSON and `recap-*.json`
    manifests.
  - Added `--hwdecode` (`FRIGATE_RECAP_HWDECODE=1`) to probe and enable GPU decode +
    scaling (`scale_cuda` on NVENC, `scale_vaapi` on VAAPI) with `hwdownload,format=nv12`
    before software `drawtext`, automatically falling back to software decode if a
    clip uses an unsupported codec or pixel format.
- Multi-day digest ranges (`--from YYYY-MM-DD`, `--to YYYY-MM-DD`, `--days N`):
  - Added inclusive local calendar day ranges up to 31 days (`--from`/`--to`, or
    `--days N` for the last N completed days ending yesterday), with clean exit-1
    validation for mutual exclusivity with `--day`, reversed bounds, or ranges over
    31 days, and DST-accurate window boundaries.
  - Multi-day runs write `recap-<start>_to_<end>.mp4` and `.json`, title cards with
    `<start> to <end>` headers (auto-fitted to 1920px width), `MM-DD HH:MM` lower
    thirds, and a `date_range` object in the manifest and plan JSON. Single-day runs
    keep exact existing filenames, card text, and `HH:MM` lower thirds.
- Intraday windows (`--since HH:MM`, `--until HH:MM`) and per-camera splits (`--split-by-camera`):
  - Single-day `--since`/`--until` narrows the query window directly (wrapping overnight
    when `--since > --until`, e.g. `22:00` to `06:00`); multi-day runs filter each day's
    events by local time of day.
  - `--split-by-camera` fetches once and writes one `recap-<date>-<camera>.mp4` and
    `.json` per active camera.
- Pre-capture overlap trimming (`--trim-overlaps`, `--pre-capture-seconds`):
  - Seeks past duplicated pre-capture and overlapping footage between consecutive clips
    on the same camera (capping assumed pre-capture to the clip's actual extra duration
    on disk), skipping fully subsumed clips and recording `trim_start_seconds` in the
    manifest and plan.
- Snapshot Ken Burns fallback (`--snapshot-fallback`, `--snapshot-seconds`):
  - When `has_clip` is false and `has_snapshot` is true, fetches the OpenAPI-discovered
    snapshot (`/api/events/{event_id}/snapshot.jpg` or review recording snapshot),
    validates it with Pillow, renders a 1080p30 Ken Burns `zoompan` segment with
    lower third and silent audio, and marks `"media": "snapshot"` in the manifest.
- MQTT manifest publishing and Home Assistant add-on packaging:
  - Added a zero-dependency MQTT 3.1.1 publisher (`--mqtt-broker`, `--mqtt-topic`,
    `--mqtt-retain`, `--mqtt-ha-discovery`, plus `FRIGATE_RECAP_MQTT_*` / `MQTT_*`
    env vars) with TLS, username/password auth, QoS 1 PUBACK verification, secret
    redaction, and Home Assistant MQTT Discovery sensor payloads.
  - Added Home Assistant Supervisor add-on repository packaging (`repository.yaml` and
    `addon/frigate_recap/{config.yaml,build.yaml,Dockerfile,run.sh,DOCS.md}`) with
    automatic Supervisor MQTT service discovery, `/media/frigate-recap` output, and
    cron scheduling.
- Frigate 0.18 review-clip route discovery:
  - Extended `review_clip_url()` and `event_clip_url()` to prefer Frigate 0.18's
    `/api/review/{review_id}/clip.mp4` route (or an equivalent `{id}` review clip
    template) when advertised by OpenAPI, falling back to
    `/api/{camera}/start/{start_ts}/end/{end_ts}/clip.mp4` on Frigate 0.14-0.17 or
    when OpenAPI is unreachable.

## 0.2.1 - 2026-12-20

Review-pass hardening and lean source distribution packaging.

- Packaging: exclude `examples/`, `.github/`, `.scratch/`, `.tools/`, `recaps/`, and
  `PROGRESS.md` from `[tool.hatch.build.targets.sdist]`, reducing the PyPI sdist from
  3.89 MB to ~75 KB.
- Drawtext and ffmpeg safety:
  - Fix two-level single-quote escaping in `_escape_filter_path()` so paths containing
    apostrophes render cleanly with ffmpeg `drawtext` on Windows and POSIX.
  - Strip DEL (`0x7F`) and C1 control characters (`0x80`-`0x9F`) in captions, camera
    names, and labels.
  - Clamp the `--max-size-mb` video bitrate ceiling at 500 Mbps (`MAX_VIDEO_BITRATE_BPS`)
    so short recaps with large size budgets cannot overflow libx264's 32-bit rate-control
    limits, and reject `nan`/`inf` values on `--max-size-mb` and `--max-clip-seconds`.
  - Use index-only clip staging filenames (`clip_0000.mp4`) so unsafe characters in
    event or review IDs cannot fail on Windows or escape the temp directory.
- Review API and client hardening:
  - Parse Frigate 0.15/0.16 `data.metadata.shortSummary`, `data.metadata.description`,
    and `data.metadata.scene` fallbacks and treat `has_clip: null` on review items as
    downloadable.
  - Serialize OpenAPI route probing with a lock so concurrent clip downloads probe
    `/api/openapi.json` once.
  - Avoid double-sleeping when `429` responses provide `Retry-After`, validate numeric
    `Content-Length` headers, and unlink partial files on short reads.
- Delivery hardening:
  - Redact `TELEGRAM_API_BASE` credentials/paths, Discord webhook token segments,
    query parameter values, fragments, and `Bearer` headers across network errors and
    4xx JSON responses.
  - Reject whitespace or URL path separators in `TELEGRAM_BOT_TOKEN` during preflight.
  - Surface redacted Telegram `description` and Discord `message` details on 4xx API
    responses and avoid double-sleeping on `429 Retry-After`.

## 0.2.0 - 2026-12-20

Frigate Review API, GenAI captions, clip and file-size budgeting, and opt-in chat delivery.

- Review API source (`--source review`, `--severity {alert,detection,all}`, default `alert`):
  queries `GET /api/review` with pagination, parses `data.objects`, `data.zones`,
  `data.metadata.title`, `data.description`, and `data.sub_labels`, probes OpenAPI
  for `/api/{camera}/start/{start_ts}/end/{end_ts}/clip.mp4` with graceful fallback,
  and downloads clips with existing 429/5xx retries and `Accept-Encoding: identity`.
  Passing `--severity` with the default `--source events` exits 1 with a clear error.
- Legacy `/api/events` items now also parse `description` and `sub_label` metadata.
- GenAI lower thirds: `lower_third()` appends a sanitized single-line GenAI title,
  description, or sub-label truncated to 60 characters (`07:19 front_door - person | Delivery driver drops package`).
  `drawtext_filter()` sets `expansion=none` and `escape_drawtext()` escapes ffmpeg
  drawtext special characters (`:`, `'`, `%`, `\`).
- Clip and size budgeting:
  - `--max-clips N` ranks overflows by `(severity == 'alert', score or 0.0, duration or 0.0)`,
    keeps the top N, restores chronological `(start_time, id)` order, and records
    drops in `skipped` as `exceeded --max-clips budget`.
  - `--max-size-mb M` computes target video bitrate from
    `M * 8 * 1024 * 1024 * 0.92 / expected_duration` minus audio bitrate (250 kbps
    floor with warning) and passes `-b:v`, `-maxrate` (1.5x), and `-bufsize` (2x)
    on the final concat encode.
- Opt-in zero-extra-dep delivery over `httpx` (disabled by default, skipped under `--plan`):
  `--deliver-telegram` (`TELEGRAM_BOT_TOKEN`, `TELEGRAM_CHAT_ID`, optional `TELEGRAM_API_BASE`),
  `--deliver-discord` (`DISCORD_WEBHOOK_URL`), and `--deliver-webhook [URL]`
  (`FRIGATE_RECAP_WEBHOOK_URL`, optional `FRIGATE_RECAP_WEBHOOK_TOKEN` bearer auth).
  Preflight-validates required env vars before rendering, retries 429/5xx with backoff,
  redacts secrets from logs, `--plan`, and manifest, records `delivery` results in
  the manifest, and keeps the rendered MP4 on disk before exiting 1 if delivery fails.

## 0.1.3 - 2026-10-05

UI/UX pass: the help text, the console output and the cards.

- `--help` gained examples, the environment variables, the exit-code contract,
  and grouped options (filters / output / connection). `--ffmpeg`/`--ffprobe`
  finally have help text.
- Filtered recaps say so on the title card ("filtered: camera=front_door,
  min_score=0.7") instead of looking like an unfiltered day.
- The stats end card caps its rows and shows "+N more cameras (see manifest)"
  instead of drawing off the bottom of the frame on busy multi-camera systems.
- Progress lines: download completions name the camera, and the closing line
  carries wall time ("done: 3 clips, 0 skipped, 41s wall"). The manifest
  records `wall_seconds` too.
- The title card footnote now reads "frigate NVR".

## 0.1.2 - 2026-10-05

Second review pass: rate limits, paging, and download throughput.

- HTTP 429 is now treated as transient everywhere (events, summary and clip
  downloads): retried like a 5xx, honouring `Retry-After` up to 30 seconds.
  A rate-limiting reverse proxy no longer fails the run or skips clips.
- Event paging continues until an empty page instead of stopping at the first
  short one, so a server that caps the page size below the requested limit
  still yields the whole day. A server that ignores `offset` is detected by
  page overlap and reported in the manifest as before, and a hard 40-page
  guard stops pathological servers.
- Clips download four at a time; the render still walks events in
  chronological order, and per-event retry and skip behaviour is unchanged.
- The manifest records `expected_duration_seconds` (from the plan formula)
  next to the probed actual duration, so drift is visible in the file.
- `os.replace` failures (the previous recap still open in a player on Windows)
  are a one-line error instead of a traceback.
- CI jobs carry `timeout-minutes`, and the duplicated test CLI helper moved
  into conftest.

## 0.1.1 - 2026-10-05

Review-pass fixes and small hardening. No output changes for a clean run except
two extra manifest fields.

- The recap is now written to `recap-YYYY-MM-DD.mp4.part` and moved into place
  only after it probes clean, so a crashed run can never leave a half-written
  file at the final name.
- Clip downloads request `Accept-Encoding: identity`, because the short-read
  check compares raw bytes and a compressing proxy would false-positive every
  clip into a skip.
- The manifest records `clip_seconds` per included event: the duration that is
  actually in the video after `--max-clip-seconds` clamping.
- Card rows shrink to fit, so long camera names stay on the card.
- `--min-score` is validated against 0.0-1.0 and `--max-clip-seconds` must be
  positive, both as clean one-line errors.
- Stdout and stderr are reconfigured to UTF-8 with replacement, so a camera or
  label name outside the console code page can no longer raise after a
  successful render on Windows.
- ffprobe/ffmpeg output is decoded with errors=replace for the same reason.

## 0.1.0 - 2026-10-05

First release.

- `frigate-recap --day YYYY-MM-DD` renders one day of Frigate events into a single
  1080p30 MP4: 1.5s title card, every event clip normalized (padded, never cropped)
  with a burned-in `HH:MM camera - label` lower third, 0.4s crossfades, 1.5s stats
  end card, and a JSON manifest of what was included and skipped.
- Filters: `--camera`, `--label a,b`, `--zone`, `--min-score`, `--max-clip-seconds`.
- `--tz` sets the IANA timezone for the day window and the lower-third clock
  (default: the machine's own zone; containers usually want this).
- `--plan` prints the whole render plan as JSON without touching disk or ffmpeg.
- Quiet days produce a 5s quiet-day card instead of an empty file.
- Auth: `FRIGATE_API_KEY` sent as `x-api-key`, `FRIGATE_TOKEN` sent as bearer.
- Exit codes: 0 success, 1 error, 2 auth failure or unreachable API.
- Docker image with ffmpeg, DejaVu fonts and tzdata baked in.
