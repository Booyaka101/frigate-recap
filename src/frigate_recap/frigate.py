"""Frigate REST API client with retries, plus the event model and day filtering."""
from __future__ import annotations

import math
import os
import threading
import time
from dataclasses import dataclass
from datetime import datetime, time as dt_time
from urllib.parse import quote

import httpx

PAGE_SIZE = 500
RETRY_ATTEMPTS = 3
RETRY_BACKOFF_SECONDS = 1.0
MAX_PAGES = 40
CLIP_TEMPLATE = "/api/events/{event_id}/clip.mp4"
REVIEW_CLIP_TEMPLATE = "/api/{camera}/start/{start_ts}/end/{end_ts}/clip.mp4"
SNAPSHOT_TEMPLATE = "/api/events/{event_id}/snapshot.jpg"
RECORDING_SNAPSHOT_TEMPLATE = "/api/{camera}/recordings/{frame_time}/snapshot.jpg"
OPENAPI_CANDIDATES = ("/api/openapi.json", "/openapi.json")
_UNSET = object()


class FrigateError(Exception):
    """A one-line message suitable for a cron log."""


class FrigateAuthError(FrigateError):
    pass


class FrigateUnreachableError(FrigateError):
    pass


class FrigateApiError(FrigateError):
    pass


SKIP_NO_CLIP = "has_clip false"
SKIP_IN_PROGRESS = "event still in progress (no end_time)"
SKIP_OUT_OF_WINDOW = "starts outside the requested day"
SKIP_TIME_WINDOW = "outside --since/--until time window"
SKIP_SEVERITY_FILTER = "outside --severity filter"
SKIP_CAMERA_FILTER = "outside --camera filter"
SKIP_LABEL_FILTER = "outside --label filter"
SKIP_ZONE_FILTER = "outside --zone filter"
SKIP_LOW_SCORE = "score below --min-score"
SKIP_MAX_CLIPS = "exceeded --max-clips budget"
SKIP_DOWNLOAD_FAILED = "clip download failed after retries"
SKIP_SNAPSHOT_FAILED = "snapshot download failed after retries"
SKIP_OVERLAP_SUBSUMED = "fully covered by previous clip overlap"
SKIP_PROBE_FAILED = "clip could not be probed"
SKIP_TOO_SHORT = "clip shorter than the crossfade window"


def _clean_text(value) -> str | None:
    if not isinstance(value, str):
        return None
    cleaned = value.strip()
    return cleaned or None


def _parse_sub_labels(value) -> tuple[str, ...]:
    if not value:
        return ()
    if isinstance(value, str):
        cleaned = value.strip()
        return (cleaned,) if cleaned else ()
    if isinstance(value, (list, tuple)):
        if (
            len(value) == 2
            and isinstance(value[0], str)
            and (value[1] is None or isinstance(value[1], (int, float)))
        ):
            cleaned = value[0].strip()
            return (cleaned,) if cleaned else ()
        seen: list[str] = []
        for item in value:
            candidate = item[0] if isinstance(item, (list, tuple)) and item else item
            cleaned = _clean_text(candidate)
            if cleaned and cleaned not in seen:
                seen.append(cleaned)
        return tuple(seen)
    return ()


def _format_ts(value: float) -> str:
    return f"{value:.3f}".rstrip("0").rstrip(".")


def parse_retry_after(header: str | None, cap: float = 30.0) -> float | None:
    """Parse a numeric Retry-After header, clamped to [0.0, cap]."""
    if not header:
        return None
    try:
        delay = float(header.strip())
    except ValueError:
        return None
    if not math.isfinite(delay):
        return None
    return max(0.0, min(delay, cap))


def _extract_genai_metadata(raw: dict, data: dict) -> tuple[str | None, str | None]:
    metadata = data.get("metadata") if isinstance(data.get("metadata"), dict) else {}
    title = _clean_text(metadata.get("title"))
    description = (
        _clean_text(data.get("description"))
        or _clean_text(metadata.get("shortSummary"))
        or _clean_text(metadata.get("description"))
        or _clean_text(metadata.get("scene"))
        or _clean_text(raw.get("description"))
    )
    return title, description


@dataclass(frozen=True)
class RecapEvent:
    id: str
    camera: str
    label: str
    zones: tuple[str, ...]
    start_time: float
    end_time: float | None
    has_clip: bool
    has_snapshot: bool
    score: float | None
    source: str = "events"
    severity: str | None = None
    objects: tuple[str, ...] = ()
    title: str | None = None
    description: str | None = None
    sub_labels: tuple[str, ...] = ()
    detection_id: str | None = None

    @property
    def uses_snapshot(self) -> bool:
        return not self.has_clip and self.has_snapshot

    @property
    def duration(self) -> float | None:
        if self.end_time is None:
            return None
        return max(0.0, self.end_time - self.start_time)

    @classmethod
    def from_api(cls, raw: dict) -> "RecapEvent":
        data = raw.get("data") if isinstance(raw.get("data"), dict) else {}
        title, description = _extract_genai_metadata(raw, data)
        end_time = raw.get("end_time")
        score = data.get("score")
        label = str(raw.get("label", ""))
        sub_labels = _parse_sub_labels(
            raw.get("sub_label") or data.get("sub_label") or data.get("sub_labels")
        )
        return cls(
            id=str(raw.get("id", "")),
            camera=str(raw.get("camera", "")),
            label=label,
            zones=tuple(raw.get("zones") or ()),
            start_time=float(raw.get("start_time") or 0.0),
            end_time=float(end_time) if end_time is not None else None,
            has_clip=bool(raw.get("has_clip")),
            has_snapshot=bool(raw.get("has_snapshot")),
            score=float(score) if score is not None else None,
            source="events",
            severity=None,
            objects=(label,) if label else (),
            title=title,
            description=description,
            sub_labels=sub_labels,
        )

    @classmethod
    def from_review(cls, raw: dict) -> "RecapEvent":
        data = raw.get("data") if isinstance(raw.get("data"), dict) else {}
        title, description = _extract_genai_metadata(raw, data)
        end_time = raw.get("end_time")
        severity = _clean_text(raw.get("severity"))
        objects = tuple(str(obj) for obj in (data.get("objects") or ()) if obj)
        zones = tuple(str(z) for z in (data.get("zones") or raw.get("zones") or ()) if z)
        label = objects[0] if objects else str(raw.get("label") or severity or "")
        score = data.get("score")
        if score is None:
            score = data.get("top_score") if data.get("top_score") is not None else raw.get("score")
        raw_has_clip = raw.get("has_clip")
        detections = data.get("detections") if isinstance(data.get("detections"), list) else ()
        detection_id = next((_clean_text(d) for d in detections if _clean_text(d)), None)
        return cls(
            id=str(raw.get("id", "")),
            camera=str(raw.get("camera", "")),
            label=label,
            zones=zones,
            start_time=float(raw.get("start_time") or 0.0),
            end_time=float(end_time) if end_time is not None else None,
            has_clip=True if raw_has_clip is None else bool(raw_has_clip),
            has_snapshot=bool(raw.get("has_snapshot") or raw.get("thumb_path") or detection_id),
            score=float(score) if score is not None else None,
            source="review",
            severity=severity,
            objects=objects,
            title=title,
            description=description,
            sub_labels=_parse_sub_labels(data.get("sub_labels") or raw.get("sub_label")),
            detection_id=detection_id,
        )


@dataclass(frozen=True)
class SkippedEvent:
    event: RecapEvent
    reason: str


def apply_max_clips(
    included: list[RecapEvent],
    max_clips: int | None,
) -> tuple[list[RecapEvent], list[SkippedEvent]]:
    """Keep at most max_clips events ranked by (alert, score, duration),
    then restore chronological (start_time, id) order."""
    if max_clips is None or len(included) <= max_clips:
        return included, []
    chronological = sorted(included, key=lambda e: (e.start_time, e.id))
    ranked = sorted(
        chronological,
        key=lambda e: (e.severity == "alert", e.score or 0.0, e.duration or 0.0),
        reverse=True,
    )
    kept = sorted(ranked[:max_clips], key=lambda e: (e.start_time, e.id))
    dropped = [
        SkippedEvent(event, SKIP_MAX_CLIPS)
        for event in sorted(ranked[max_clips:], key=lambda e: (e.start_time, e.id))
    ]
    return kept, dropped


def _in_time_of_day_window(
    timestamp: float,
    since_time: dt_time | None,
    until_time: dt_time | None,
    tz=None,
) -> bool:
    if since_time is None and until_time is None:
        return True
    local_dt = datetime.fromtimestamp(timestamp, tz=tz) if tz is not None else datetime.fromtimestamp(timestamp)
    tod = local_dt.time().replace(microsecond=0)
    if since_time is not None and until_time is not None:
        if since_time < until_time:
            return since_time <= tod < until_time
        # Overnight time-of-day filter (e.g. 22:00..06:00)
        return tod >= since_time or tod < until_time
    if since_time is not None:
        return tod >= since_time
    return tod < until_time  # type: ignore[operator]


def select_events(
    raw_events: list[dict],
    window: tuple[float, float],
    camera: str | None = None,
    labels: tuple[str, ...] = (),
    zone: str | None = None,
    min_score: float | None = None,
    *,
    source: str = "events",
    severity: str | None = None,
    max_clips: int | None = None,
    snapshot_fallback: bool = False,
    since_time: dt_time | None = None,
    until_time: dt_time | None = None,
    tz=None,
    apply_time_filter: bool = False,
) -> tuple[list[RecapEvent], list[SkippedEvent]]:
    """Apply every filter client-side; the API query is only a pre-filter.

    Ordering is (start_time, id) because the API returns start_time DESC and
    gives no order guarantee between events that share a start_time.
    """
    window_start, window_end = window
    included: list[RecapEvent] = []
    skipped: list[SkippedEvent] = []
    seen: set[str] = set()
    parser = RecapEvent.from_review if source == "review" else RecapEvent.from_api

    for raw in raw_events:
        event = parser(raw)
        if event.id in seen:
            continue
        seen.add(event.id)

        event_labels = event.objects or ((event.label,) if event.label else ())
        if not (window_start <= event.start_time < window_end):
            skipped.append(SkippedEvent(event, SKIP_OUT_OF_WINDOW))
        elif apply_time_filter and not _in_time_of_day_window(event.start_time, since_time, until_time, tz):
            skipped.append(SkippedEvent(event, SKIP_TIME_WINDOW))
        elif source == "review" and severity and severity != "all" and event.severity != severity:
            skipped.append(SkippedEvent(event, SKIP_SEVERITY_FILTER))
        elif camera and event.camera != camera:
            skipped.append(SkippedEvent(event, SKIP_CAMERA_FILTER))
        elif labels and not any(lbl in labels for lbl in event_labels):
            skipped.append(SkippedEvent(event, SKIP_LABEL_FILTER))
        elif zone and zone not in event.zones:
            skipped.append(SkippedEvent(event, SKIP_ZONE_FILTER))
        elif not event.has_clip and not (snapshot_fallback and event.has_snapshot):
            skipped.append(SkippedEvent(event, SKIP_NO_CLIP))
        elif event.end_time is None and event.has_clip:
            skipped.append(SkippedEvent(event, SKIP_IN_PROGRESS))
        elif min_score is not None and (event.score is None or event.score < min_score):
            skipped.append(SkippedEvent(event, SKIP_LOW_SCORE))
        else:
            included.append(event)

    included.sort(key=lambda e: (e.start_time, e.id))
    included, budget_skipped = apply_max_clips(included, max_clips)
    skipped.extend(budget_skipped)
    return included, skipped


class FrigateClient:
    def __init__(
        self,
        base_url: str,
        api_key: str | None = None,
        bearer_token: str | None = None,
        timeout: float = 30.0,
        transport: httpx.BaseTransport | None = None,
        attempts: int = RETRY_ATTEMPTS,
        trust_env: bool = True,
        sleep=time.sleep,
    ):
        headers = {}
        if api_key:
            headers["x-api-key"] = api_key
        if bearer_token:
            headers["Authorization"] = f"Bearer {bearer_token}"
        self._client = httpx.Client(
            base_url=base_url.rstrip("/"),
            headers=headers,
            timeout=timeout,
            transport=transport,
            trust_env=trust_env,
            follow_redirects=True,
        )
        self._attempts = max(1, attempts)
        self._sleep = sleep
        self._openapi_lock = threading.Lock()
        self._openapi_paths: dict | None = None
        self._clip_template: str | None = None
        self._review_clip_template: str | None = None
        self._review_id_clip_template: str | None | object = _UNSET
        self._snapshot_template: str | None = None
        self._recording_snapshot_template: str | None = None

    def close(self) -> None:
        self._client.close()

    def _fetch_openapi_paths(self) -> dict:
        if self._openapi_paths is not None:
            return self._openapi_paths
        for candidate in OPENAPI_CANDIDATES:
            try:
                resp = self._client.get(candidate)
            except httpx.HTTPError:
                continue
            if resp.status_code != 200 or "json" not in resp.headers.get("content-type", ""):
                continue
            try:
                paths = (resp.json() or {}).get("paths") or {}
            except ValueError:
                continue
            if isinstance(paths, dict):
                self._openapi_paths = paths
                return paths
        self._openapi_paths = {}
        return self._openapi_paths

    def _resolve_template(self, predicate, default: str | None, transform=None) -> str | None:
        for path in self._fetch_openapi_paths():
            if predicate(path):
                resolved = path if path.startswith("/api/") else f"/api{path}"
                return transform(resolved) if transform else resolved
        return default

    def _review_id_template(self) -> str | None:
        """Probe OpenAPI for Frigate 0.18's /api/review/{review_id}/clip.mp4 route."""
        if self._review_id_clip_template is _UNSET:
            with self._openapi_lock:
                if self._review_id_clip_template is _UNSET:
                    self._review_id_clip_template = self._resolve_template(
                        lambda p: (
                            p.endswith("/clip.mp4")
                            and "/review/" in p
                            and ("{review_id}" in p or "{id}" in p)
                            and p.count("{") == 1
                            and p.count("}") == 1
                        ),
                        None,
                        transform=lambda p: p.replace("{id}", "{review_id}"),
                    )
        return self._review_id_clip_template  # type: ignore[return-value]

    def clip_url(self, event_id: str) -> str:
        """Clip URL for an event, from the server's own OpenAPI when reachable.

        0.14 through 0.18 all expose the same route, so any probe failure
        quietly falls back to the known template; this only catches drift.
        """
        if self._clip_template is None:
            with self._openapi_lock:
                if self._clip_template is None:
                    self._clip_template = self._resolve_template(
                        lambda p: p.endswith("/clip.mp4") and "{event_id}" in p,
                        CLIP_TEMPLATE,
                    )
        return self._clip_template.format(event_id=quote(event_id, safe=""))

    def review_clip_url(
        self,
        camera: str,
        start_ts: float,
        end_ts: float,
        review_id: str | None = None,
    ) -> str:
        """Clip URL for a review segment, preferring Frigate 0.18's review-ID route
        when advertised by OpenAPI and falling back to the recording-range route."""
        if review_id:
            by_id = self._review_id_template()
            if by_id is not None:
                return by_id.format(review_id=quote(review_id, safe=""))
        if self._review_clip_template is None:
            with self._openapi_lock:
                if self._review_clip_template is None:
                    self._review_clip_template = self._resolve_template(
                        lambda p: (
                            p.endswith("/clip.mp4")
                            and ("{camera}" in p or "{camera_name}" in p)
                            and "{start_ts}" in p
                            and "{end_ts}" in p
                        ),
                        REVIEW_CLIP_TEMPLATE,
                        transform=lambda p: p.replace("{camera_name}", "{camera}"),
                    )
        return self._review_clip_template.format(
            camera=quote(camera, safe=""),
            start_ts=_format_ts(start_ts),
            end_ts=_format_ts(end_ts),
        )

    def event_clip_url(self, event: RecapEvent) -> str:
        if event.source == "review" and event.end_time is not None:
            return self.review_clip_url(
                event.camera, event.start_time, event.end_time, review_id=event.id or None
            )
        return self.clip_url(event.id)

    def snapshot_url(self, event_id: str) -> str:
        """Snapshot JPEG URL for an event, probed from OpenAPI with fallback."""
        if self._snapshot_template is None:
            with self._openapi_lock:
                if self._snapshot_template is None:
                    self._snapshot_template = self._resolve_template(
                        lambda p: p.endswith("/snapshot.jpg") and "{event_id}" in p,
                        SNAPSHOT_TEMPLATE,
                    )
        return self._snapshot_template.format(event_id=quote(event_id, safe=""))

    def recording_snapshot_url(self, camera: str, frame_time: float) -> str:
        """Recording-frame snapshot URL for a review item lacking a linked event ID."""
        if self._recording_snapshot_template is None:
            with self._openapi_lock:
                if self._recording_snapshot_template is None:
                    self._recording_snapshot_template = self._resolve_template(
                        lambda p: (
                            "/recordings/" in p
                            and ("{camera}" in p or "{camera_name}" in p)
                            and "{frame_time}" in p
                            and "snapshot" in p
                        ),
                        RECORDING_SNAPSHOT_TEMPLATE,
                        transform=lambda p: (
                            p.replace("{camera_name}", "{camera}")
                            .replace("{format}", "jpg")
                            .replace("{extension}", "jpg")
                        ),
                    )
        return self._recording_snapshot_template.format(
            camera=quote(camera, safe=""),
            frame_time=_format_ts(frame_time),
        )

    def event_snapshot_url(self, event: RecapEvent) -> str:
        if event.source == "review":
            if event.detection_id:
                return self.snapshot_url(event.detection_id)
            return self.recording_snapshot_url(event.camera, event.start_time)
        return self.snapshot_url(event.id)

    def _get(self, path: str, params: dict | None = None) -> httpx.Response:
        last_error: Exception | None = None
        next_delay: float | None = None
        for attempt in range(self._attempts):
            if attempt:
                self._sleep(next_delay if next_delay is not None else RETRY_BACKOFF_SECONDS * attempt)
            next_delay = None
            try:
                resp = self._client.get(path, params=params)
            except httpx.HTTPError as exc:
                last_error = exc
                continue
            if resp.status_code in (401, 403):
                # Auth failures are deterministic; retrying would only delay the answer.
                raise FrigateAuthError(f"auth failed: HTTP {resp.status_code}")
            if 200 <= resp.status_code < 300:
                return resp
            if resp.status_code == 429 or resp.status_code >= 500:
                last_error = FrigateApiError(f"HTTP {resp.status_code} from {path}")
                if attempt + 1 < self._attempts:
                    next_delay = parse_retry_after(resp.headers.get("retry-after"))
                continue
            raise FrigateApiError(f"HTTP {resp.status_code} from {path}")
        if isinstance(last_error, FrigateApiError):
            raise last_error
        raise FrigateUnreachableError(f"unreachable API: {last_error}")

    def _get_json(self, path: str, params: dict | None = None):
        resp = self._get(path, params)
        try:
            return resp.json()
        except ValueError as exc:
            raise FrigateApiError(
                f"unexpected response from {path}: not JSON ({resp.headers.get('content-type', 'no content-type')})"
            ) from exc

    def _paginate(
        self,
        path: str,
        initial_cursor,
        build_params,
        advance_cursor,
        on_no_fresh,
        noun: str,
    ) -> tuple[list[dict], str | None]:
        items: list[dict] = []
        seen: set[str] = set()
        cursor = initial_cursor
        note: str | None = None

        for _ in range(MAX_PAGES):
            page = self._get_json(path, build_params(cursor))
            if not isinstance(page, list):
                raise FrigateApiError(f"unexpected {path} response: expected a JSON array")
            if not page:
                break

            fresh = [
                raw for raw in page
                if isinstance(raw, dict) and str(raw.get("id", "")) not in seen
            ]
            for raw in fresh:
                seen.add(str(raw.get("id", "")))
            items.extend(fresh)

            if not fresh:
                note = on_no_fresh(page, items)
                break
            next_cursor = advance_cursor(cursor, page, fresh)
            if next_cursor is None:
                break
            cursor = next_cursor
        else:
            note = f"stopped after {MAX_PAGES} pages ({len(items)} {noun})"

        return items, note

    def events(
        self,
        after: float,
        before: float,
        camera: str | None = None,
        labels: tuple[str, ...] = (),
        zone: str | None = None,
        min_score: float | None = None,
    ) -> tuple[list[dict], str | None]:
        """Fetch events with start_time in (after, before). Returns (raw events, paging note).

        The singular `label`/`zone` params are the old names every 0.14-0.18
        release accepts; the server splits them on commas itself.

        Paging continues until an empty page, so a server that caps `limit`
        below what we asked for still yields everything; a server that ignores
        `offset` is detected by page overlap and reported instead of looping.
        """
        base: dict = {"after": f"{after:.3f}", "before": f"{before:.3f}"}
        if camera:
            base["camera"] = camera
        if labels:
            base["label"] = ",".join(labels)
        if zone:
            base["zone"] = zone
        if min_score is not None:
            base["min_score"] = min_score

        return self._paginate(
            "/api/events",
            initial_cursor=0,
            build_params=lambda offset: {**base, "limit": PAGE_SIZE, "offset": offset},
            advance_cursor=lambda offset, page, _fresh: offset + len(page),
            on_no_fresh=lambda _page, items: (
                f"server ignored offset paging; results capped at {len(items)} events"
            ),
            noun="events",
        )

    def reviews(
        self,
        after: float,
        before: float,
        camera: str | None = None,
        labels: tuple[str, ...] = (),
        severity: str | None = None,
    ) -> tuple[list[dict], str | None]:
        """Fetch review items from /api/review with start_time in (after, before).

        Frigate's /api/review uses `cameras`/`labels`/`severity` and paginates
        newest-first via `before`. When `severity` is `"all"` or None, the param
        is omitted so Frigate returns both alerts and detections.
        """
        base: dict = {"after": f"{after:.3f}"}
        if camera:
            base["cameras"] = camera
        if labels:
            base["labels"] = ",".join(labels)
        if severity and severity != "all":
            base["severity"] = severity

        def build_params(current_before: float) -> dict:
            formatted = f"{current_before:.6f}".rstrip("0").rstrip(".")
            if "." not in formatted:
                formatted += ".000"
            return {**base, "before": formatted, "limit": PAGE_SIZE}

        def advance_cursor(current_before: float, _page: list, fresh: list[dict]) -> float | None:
            times = [
                float(raw["start_time"])
                for raw in fresh
                if raw.get("start_time") is not None
            ]
            if not times:
                return None
            oldest = min(times)
            if oldest <= after or oldest >= current_before:
                return None
            return oldest

        def on_no_fresh(page: list, items: list[dict]) -> str | None:
            if len(page) >= PAGE_SIZE:
                return f"server ignored before paging; results capped at {len(items)} review items"
            return None

        return self._paginate(
            "/api/review",
            initial_cursor=before,
            build_params=build_params,
            advance_cursor=advance_cursor,
            on_no_fresh=on_no_fresh,
            noun="review items",
        )

    def event_summary(self, timezone: str | None = None) -> list[dict]:
        params = {"timezone": timezone} if timezone else {}
        rows = self._get_json("/api/events/summary", params)
        if not isinstance(rows, list):
            raise FrigateApiError("unexpected /api/events/summary response: expected a JSON array")
        return rows

    def _download_url(self, url: str, dest_path: str) -> bool:
        """Stream a clip URL to disk, retrying transient failures. False after retries."""
        last_error: Exception | None = None
        next_delay: float | None = None
        for attempt in range(self._attempts):
            if attempt:
                self._sleep(next_delay if next_delay is not None else RETRY_BACKOFF_SECONDS * attempt)
            next_delay = None
            try:
                # identity: the Content-Length short-read check below compares
                # raw bytes, which breaks if a proxy compresses the body
                with self._client.stream("GET", url, headers={"Accept-Encoding": "identity"}) as resp:
                    if resp.status_code in (401, 403):
                        raise FrigateAuthError(f"auth failed: HTTP {resp.status_code}")
                    if resp.status_code == 404:
                        last_error = FrigateApiError("clip not found (HTTP 404)")
                        break
                    if resp.status_code == 429 or resp.status_code >= 500:
                        last_error = FrigateApiError(f"HTTP {resp.status_code}")
                        if attempt + 1 < self._attempts:
                            next_delay = parse_retry_after(resp.headers.get("retry-after"))
                        continue
                    if resp.status_code >= 400:
                        last_error = FrigateApiError(f"HTTP {resp.status_code}")
                        break
                    written = 0
                    with open(dest_path, "wb") as fh:
                        for chunk in resp.iter_bytes():
                            fh.write(chunk)
                            written += len(chunk)
                    declared = resp.headers.get("content-length")
                    # A closed connection can pass Content-Length and deliver less;
                    # reads return short without raising, so compare instead.
                    if declared is not None and declared.strip().isdigit() and written != int(declared.strip()):
                        try:
                            os.unlink(dest_path)
                        except OSError:
                            pass
                        last_error = FrigateApiError(
                            f"short read: got {written} of {declared} bytes"
                        )
                        continue
                    return True
            except httpx.HTTPError as exc:
                last_error = exc
                continue
        if isinstance(last_error, FrigateAuthError):
            raise last_error
        return False

    def download_clip(self, event_id: str, dest_path: str) -> bool:
        """Download an event clip, retrying transient failures. False after 3 attempts."""
        return self._download_url(self.clip_url(event_id), dest_path)

    def download_review_clip(
        self,
        camera: str,
        start_ts: float,
        end_ts: float,
        dest_path: str,
        review_id: str | None = None,
    ) -> bool:
        """Download a review segment clip, retrying transient failures."""
        return self._download_url(
            self.review_clip_url(camera, start_ts, end_ts, review_id=review_id), dest_path
        )

    def download_event_clip(self, event: RecapEvent, dest_path: str) -> bool:
        """Download the clip for either a legacy event or a review item."""
        return self._download_url(self.event_clip_url(event), dest_path)

    def download_event_snapshot(self, event: RecapEvent, dest_path: str) -> bool:
        """Download a snapshot image for snapshot Ken Burns fallback."""
        return self._download_url(self.event_snapshot_url(event), dest_path)
