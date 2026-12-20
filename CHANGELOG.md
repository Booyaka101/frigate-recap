# Changelog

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
