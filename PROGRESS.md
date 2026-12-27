# PROGRESS: frigate-recap

## State: v0.3.0 COMPLETE (2026-12-27)

### Phase 0 verification (2026-12-27, re-fetched live)

| Resource | Claim | Status |
|---|---|---|
| `docs.frigate.video/configuration/hardware_acceleration_video/` (note: `/configuration/hardware_acceleration/` returns 404; canonical page is `hardware_acceleration_video/`) and `docs.frigate.video/frigate/installation/` | VAAPI (`/dev/dri/renderD128`), Intel QSV, NVIDIA NVENC device mapping and FFmpeg encoder conventions | VERIFIED (200 OK; `iHD`/`i965` VAAPI, `preset-intel-qsv-*`, `preset-nvidia`, `/dev/dri/renderD128` Docker mapping confirmed) |
| `github.com/blakeblackshear/frigate/releases` (`v0.18.0`) & PR `#22597` (`frigate/api/media.py`) | `GET /api/review/{review_id}/clip.mp4` review-item clip retrieval | VERIFIED (PR #22597 merged; v0.18.0 release notes confirm review clips by review item ID; live `demo.frigate.video` running `0.18.4-e078001` advertises `/review/{review_id}/clip.mp4` in `/api/openapi.json`) |
| Cost model | Zero paid APIs, accounts, or hosting | VERIFIED (100% local Python + FFmpeg + self-hosted Frigate HTTP API) |

### Shipped in v0.3.0
- Hardware-accelerated video encoding (`normalize.py`, `config.py`, `render.py`, `cli.py`, `manifest.py`):
  - `--hwaccel {none,auto,vaapi,nvenc,qsv,videotoolbox}` (`FRIGATE_RECAP_HWACCEL`, default `none`) and `--vaapi-device PATH` (`FRIGATE_RECAP_VAAPI_DEVICE`, default `/dev/dri/renderD128`, rejecting empty strings and control characters).
  - `VideoEncoder` + `probe_hwaccel()` with 1-frame null-output probe (`256x256`, 10s timeout; empirically discovered that real NVIDIA NVENC rejects `128x128` below its 145px minimum frame dimension). Platform probe order (`Linux: nvenc/vaapi/qsv`, `Darwin: videotoolbox`, `Windows: nvenc/qsv`) with clean `libx264` fallback + single-line log note in `auto`, and fast `RenderError` naming the root-cause probe stderr line in explicit modes.
  - Per-encoder FFmpeg args across `card_command()`, `normalize_command()`, and `final_command()`, including VAAPI `-vaapi_device` before inputs, `,format=nv12,hwupload` after software `drawtext` and `xfade` (`[vout]`), omitting `-pix_fmt yuv420p` for VAAPI, and translating `--max-size-mb` rate-control flags cleanly per encoder.
  - `encoder` and `hwaccel_requested` recorded in both `--plan` JSON and `recap-*.json` manifests.
  - `--hwdecode` (`FRIGATE_RECAP_HWDECODE=1`) probes GPU scaling (`scale_cuda` / `scale_vaapi`) + `hwdownload,format=nv12` before software `drawtext`, with automatic per-clip fallback to software decode on incompatible inputs.
- Multi-day digest ranges, intraday windows, and camera splits (`config.py`, `cli.py`, `cards.py`, `render.py`, `manifest.py`, `deliver.py`):
  - `--from YYYY-MM-DD` / `--to YYYY-MM-DD` (inclusive local calendar days, max 31 days) and `--days N` (last N completed local days ending yesterday, 1..31), mutually exclusive with `--day`, DST-accurate window boundaries (`23h`/`25h` transition days).
  - `--since HH:MM` / `--until HH:MM` intraday windows (wrapping overnight on single-day runs when `since > until`, and filtering local time-of-day across multi-day runs).
  - `--split-by-camera` renders per-camera `recap-<date>-<camera>.mp4` / `.json` files from a single API fetch.
  - Multi-day outputs named `recap-<start>_to_<end>.mp4` / `.json`, title cards auto-fitted to `<start> to <end>`, `MM-DD HH:MM` lower thirds, and `date_range` manifest metadata. Single-day runs preserve exact existing behavior.
- Pre-capture overlap trimming (`--trim-overlaps`, `--pre-capture-seconds`):
  - Trims duplicated pre-capture and overlapping footage between consecutive clips on the same camera, capping assumed pre-capture to each clip's actual extra duration on disk, skipping fully subsumed clips, and recording `trim_start_seconds`.
- Snapshot Ken Burns fallback (`--snapshot-fallback`, `--snapshot-seconds`):
  - Fetches OpenAPI-discovered snapshots (`/api/events/{event_id}/snapshot.jpg` or review recording snapshot), validates with Pillow, renders 1080p30 Ken Burns `zoompan` segments with lower thirds and silent audio, and marks `"media": "snapshot"` in the manifest.
- MQTT 3.1.1 manifest publishing & Home Assistant add-on packaging (`mqtt.py`, `repository.yaml`, `addon/frigate_recap/*`):
  - Zero-dependency stdlib TCP/TLS MQTT 3.1.1 publisher with auth, QoS 1 PUBACK confirmation, retain flag, secret redaction, and Home Assistant MQTT Discovery sensor payloads (`--mqtt-ha-discovery`).
  - Home Assistant Supervisor add-on repository (`repository.yaml` + `addon/frigate_recap/{config.yaml,build.yaml,Dockerfile,run.sh,DOCS.md}`) with Supervisor MQTT service auto-discovery, `/media/frigate-recap` output, and cron scheduling.
- Frigate 0.18 OpenAPI review-clip route discovery (`frigate.py`):
  - `review_clip_url()` / `event_clip_url()` prefer `/api/review/{review_id}/clip.mp4` (or equivalent `{id}` review clip template) when OpenAPI advertises it, seamlessly falling back to `/api/{camera}/start/{start_ts}/end/{end_ts}/clip.mp4` on 0.14-0.17 or missing OpenAPI.

### Verified working (v0.3.0)
- Live end-to-end render against `https://demo.frigate.video` (Frigate `0.18.4-e078001`): `--days 2 --tz UTC --source review --severity all --hwaccel auto --max-clips 4 --max-clip-seconds 3 --max-size-mb 20` discovered `/api/review/{review_id}/clip.mp4` from live OpenAPI, encoded on real GPU (`h264_nvenc`, verified in `ffprobe` stream encoder tag), produced `recap-2026-12-25_to_2026-12-26.mp4` (13.0s, 1920x1080 30fps, AAC 48k stereo) + JSON manifest, and visually verified multi-day `title.png` and `end.png`.
- Full combined E2E test verified real CUDA `--hwaccel auto --hwdecode` (`scale_cuda`), `--trim-overlaps`, intraday `--since`/`--until`, `--split-by-camera`, `--snapshot-fallback` Ken Burns `zoompan`, and real loopback TCP MQTT 3.1.1 + Home Assistant Discovery.
- Full test suite: 145 passed (`uv run pytest -v`).
- Clone check (`difflib` across all `src/frigate_recap/*.py` function pairs): all pairs below 0.60.
- Clean packaging verification: wheel + sdist built (excluding `addon/` and `repository.yaml`) and installed into a clean venv (`frigate-recap --version` -> `0.3.0`).

### Next steps
- Validate Docker VAAPI `--hwaccel vaapi --hwdecode` on a real Linux Intel/AMD host with `/dev/dri/renderD128`.
- Optional background music bed with auto-ducking and night-mode speed ramp.
- Static HTML/gh-pages archive index generated from accumulated `recap-*.json` manifests.

## Phase 0 verification (2026-10-05, all re-fetched live this session)

| Resource | Claim | Status |
|---|---|---|
| docs.frigate.video/integrations/api/events-summary-events-summary-get | `GET /events/summary`, "Access: Any authenticated user", per-day/camera/label counts | VERIFIED (page live; source confirms row shape `{camera,label,sub_label,data,day,zones,count}`) |
| docs.frigate.video/configuration/record | "defaults to time-lapse output settings (25x speed, 30 FPS) with audio removed (-an)" | VERIFIED verbatim on page |
| github.com/blakeblackshear/frigate/issues/54 | maintainer-opened pinned request, "Something like this would be incredible." | VERIFIED (open, labels: enhancement + planned) |
| github.com/blakeblackshear/frigate/issues/23886 | PaulEins 2026-08-02 daily-recap request, closed dup of #54 | VERIFIED (exact quote present) |
| github.com/blakeblackshear/frigate/discussions/7519 | NickM-27: separate repo using the API is the shape; zmMagik license-incompatible | VERIFIED (collaborator reply, both facts) |
| github.com/blakeblackshear/frigate | repo live; API shapes | VERIFIED (36.4k stars; live demo instance used as a real server) |

Extra verification beyond the brief:
- Event clip endpoint read from source at two versions: v0.14.0 `@MediaBp.route("/events/<id>/clip.mp4")` and master `@router.get("/events/{event_id}/clip.mp4")` -> stable `GET /api/events/{id}/clip.mp4` across 0.14-0.18.
- `GET /api/events` params confirmed at v0.14.0 (Flask: after/before/camera/label/zone/min_score/has_clip, limit) and master (FastAPI, same names). Server uses strict `start_time > after` / `< before`, default sort start_time DESC -> client sorts + window-filters itself. `offset` paging deduped by id defensively.
- LIVE demo server (demo.frigate.video) used as a real Frigate throughout: real event JSON recorded for fixtures, `min_score` and `has_clip` server semantics probed (0.18 types `has_clip` as int; our client never sends it), and a real 8-clip recap rendered from the live `beach` camera (exit 0, 23.4s).
- Auth: Frigate's own API auth is JWT bearer via /api/login (port 8971). `x-api-key` is the reverse-proxy pattern -> tool sends both if configured (`FRIGATE_API_KEY` as x-api-key per brief, `FRIGATE_TOKEN` as bearer).
- Cost: zero paid inputs (self-hosted Frigate, httpx/Pillow/tzdata permissive licenses, system ffmpeg, Docker already installed, GitHub Actions/ghcr free). No cost barrier.

## State: v1.3 UI/UX pass COMPLETE (2026-10-05)

Third loop shipped as **0.1.3** — every user-facing surface reworked:

- `--help`: examples epilog, environment variables, exit-code contract, grouped
  options (narrow what goes in / output / connection), real help text on
  --ffmpeg/--ffprobe, SCORE/SECONDS metavars.
- Title card: filtered recaps self-describe ("filtered: camera=driveway,
  min_score=0.8" burned under the body line); footnote is "frigate NVR".
  Verified visually on a filtered render.
- Stats end card: rows capped at 7 with "+N more cameras (see manifest)" so
  busy multi-camera systems stay on the frame (was: rows drew off the bottom).
- Console: download lines name the camera ("downloaded 2/3: driveway/car");
  closing line is "done: N clips, M skipped, Xs wall" (render logs it; the CLI
  no longer prints a duplicate); manifest records `wall_seconds`.
- Missing-FRIGATE_URL error now shows an example address.

Caught during the loop: the cli rewrite dropped `keep_work=args.keep_work`
(--keep-work silently ignored) — the e2e workdir assertion caught it.

Verification: 67 passed; filtered + unfiltered title cards inspected as pixels;
docker acceptance on the rebuilt 0.1.3 image (exit 0); live demo re-run (8 real
clips, 17s wall, exit 0); examples regenerated.

## State: v1.2 review pass COMPLETE (2026-10-05)

Second loop shipped as **0.1.2**:

Fixes:
- HTTP 429 treated as transient everywhere (retried like a 5xx, honours Retry-After up to 30s, clear one-line message when exhausted). Previously a rate-limiting proxy failed the run or skipped clips.
- Event paging continues until an empty page, so a server that caps the page size below the requested limit no longer silently truncates the day. Offset-ignored servers still detected via page overlap; hard 40-page guard stops pathological cases.
- `os.replace` failure (previous recap open in a player, Windows) is a one-line "cannot finalize" error, proven by a Windows-only test that holds the target open.

Enhancements:
- Parallel clip downloads (4 workers); render still walks events chronologically and per-event retry/skip behaviour is unchanged (fail-injection tests stay deterministic).
- Manifest `output.expected_duration_seconds` next to the probed actual, so plan-vs-render drift is visible in the file.
- CI jobs carry `timeout-minutes` (30 test / 15 docker); duplicated `run_cli` test helper deduped into conftest (clone check clean, all pairs < 0.5).

Verification: 63 passed; examples regenerated on 0.1.2 (expected 23.9 = actual 23.9); docker acceptance on the rebuilt 0.1.2 image (exit 0, 23.957s); live demo re-run (8 real clips, exit 0).

## State: v1.1 review pass COMPLETE (2026-10-05, same day)

Full review-fix-enhancement loop shipped as **0.1.1**:

Fixes found by re-review + real runs:
- Atomic output: final encode goes to `recap-<day>.mp4.part` and is `os.replace`d into place only after probing clean (the README's "never leaves a half-written recap" claim is now true; it was aspirational before).
- `-f mp4` on staging outputs (ffmpeg cannot infer a muxer from `.part` — caught by the suite, not by review).
- Clip downloads send `Accept-Encoding: identity` so a compressing proxy cannot false-positive the Content-Length short-read check into skipping every clip.
- ffprobe/ffmpeg subprocess output decoded with `errors=replace`; stdout/stderr reconfigured to UTF-8 (a non-cp1252 camera name would have raised inside print after a successful render, exit 1 on Windows).
- Card rows shrink to fit (long camera names ran off the card edge).
- `--min-score` range-checked, `--max-clip-seconds` must be positive (clean exit 1).

Enhancements:
- Manifest `clip_seconds` per included event: the duration actually in the video after clamping.
- Plan JSON carries `duration_basis` documenting that plan durations come from event metadata and real clips may run longer with pre/post capture.
- tests/test_cards.py (fit-to-width, sizes); version-subprocess test derives the version instead of pinning it.

Verification after the loop: 57 passed; examples regenerated on 0.1.1; docker acceptance re-run on the rebuilt 0.1.1 image (exit 0, 23.957s); live demo re-run (8 real clips, exit 0, no `.part` left behind).

## State: v1 COMPLETE

Note on the brief's worked example: it says "about 27s (1.5s title + 23.9s clips + 1.5s end card)", whose own pieces sum to 26.9. The real crossfade arithmetic is 1.5 + 22.5 + 1.5 - 4 joins x 0.4 = 23.9s total, which the build produces and tests assert within +-0.5s. The brief's "23.9s" figure matches the produced total exactly.

All 8 bar items met:
1. FEATURE-COMPLETE: day recap MP4 (title card, lower thirds, 0.4s xfade, stats end card, quiet-day card), all brief filters, --plan, manifest, exit codes 0/1/2, auth headers, retries, Dockerfile, CI, release workflow.
2. NO MOCKS in the product: the mock Frigate exists only in tests/; examples/ carries real rendered pixels from the real pipeline.
3. REAL END-TO-END, by the tool itself: (a) worked example against the mock -> exit 0, 23.900s, ffprobe-verified h264 1920x1080 30fps aac 48k stereo, drawtext lines exactly as briefed; (b) live demo.frigate.video -> 8 real events, exit 0, 23.4s; (c) docker run against the mock -> exit 0, 23.957s (within +-0.5s of local).
4. HANDLES REALITY: 401 -> exit 2 one-liner; unreachable -> exit 2 one-liner; 500 retries x3; short reads detected against Content-Length; all-clips-failed -> quiet card + report; bad --day / missing FRIGATE_URL -> clean exit 1; missing ffmpeg -> clean exit 1 (proven live during the demo run before .tools was on PATH).
5. TESTS: 51 passed (0 skipped with ffmpeg present) via `.venv\Scripts\python.exe -m pytest -q` and `uv run pytest -q` (the CI command).
6. PACKAGING: pyproject (hatchling, console script `frigate-recap`, MIT, keywords, repo URLs), uv.lock committed, Dockerfile (ffmpeg + fonts + tzdata, non-root), CI (ubuntu+windows, uv --frozen) + release workflow (ghcr + GitHub Release on tags), .gitignore/.gitattributes (LF enforcement per LESSONS 120).
7. README: real GIF + card frames, exact commands, real output, config, exit codes, limitations, cron line, origin story.
8. VERSION 0.1.0 (brief prefers 0.1.0).

## Verified working (this box)
- `py -3.12` + `.venv` (uv 0.12.23 inside), ffmpeg N-127197 in `.tools/` (dev only, gitignored), Docker 29.8.0 (engine started during the build).

## Release record (2026-10-05)
- v0.1.3 shipped. Sequence followed the house rules: pushed main first, waited
  for CI on the exact commit (3/3 check-runs success: ubuntu, windows, docker,
  verified via the check-runs API), THEN pushed the tag; the release workflow
  built and published the artifacts.
- Repo: github.com/Booyaka101/frigate-recap (public), topics
  frigate/nvr/cctv/home-assistant/ffmpeg.
- GitHub Release v0.1.3 with frigate_recap-0.1.3 wheel + tar.gz.
- ghcr.io/booyaka101/frigate-recap:0.1.3 published and PUBLIC (verified by
  anonymous docker pull), and the pulled image was itself run against the mock:
  exit 0, 3 clips, expected 23.9s / actual 23.957s.
- Acceptance (3) on the owner's own NVR remains the one owner-side step
  (needs their FRIGATE_URL); the live demo instance run stands in as proof.

## Next steps (best-in-class candidates, v2 per brief non-goals)
- Pre-capture aware overlap trim (drop duplicated footage between adjacent events).
- Optional music bed with auto ducking; night-mode speed ramp (the Synology "Smart Time-Lapse" shape from issue #23886).
- --since/--until half-day windows and per-camera split outputs.
- HA add-on packaging + MQTT notification with the manifest summary.
- VLM captions (v2 non-goal here).
- Snapshot-based fallback when has_clip=false but has_snapshot=true (Kenburns stills segment).
- gh-pages rendered index of manifests (a watchable archive over time).
