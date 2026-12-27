"""The machine-readable record of what a recap run included and skipped."""
from __future__ import annotations

import json
from datetime import date, datetime, timezone

from .config import RecapConfig, format_time_of_day
from .frigate import RecapEvent, SkippedEvent

SCHEMA_VERSION = 1


def day_keys_for_window(window: tuple[float, float]) -> set[str]:
    """UTC day strings the local window overlaps.

    /api/events/summary buckets by `day` in the server's timezone, which
    defaults to UTC, so filter its rows against these keys instead of
    re-deriving the local day server-side.
    """
    start, end = window
    first = datetime.fromtimestamp(start, tz=timezone.utc).date()
    last = datetime.fromtimestamp(end - 0.001, tz=timezone.utc).date()
    keys: set[str] = set()
    current = first
    while current <= last:
        keys.add(current.isoformat())
        current = date.fromordinal(current.toordinal() + 1)
    return keys


def filter_summary_rows(
    rows: list[dict],
    window: tuple[float, float],
    camera: str | None = None,
    labels: tuple[str, ...] = (),
) -> list[dict]:
    keys = day_keys_for_window(window)
    selected = []
    for row in rows:
        if not isinstance(row, dict) or row.get("day") not in keys:
            continue
        if camera and row.get("camera") != camera:
            continue
        if labels and row.get("label") not in labels:
            continue
        selected.append(row)
    return selected


def count_summary(rows: list[dict]) -> tuple[int, int]:
    events = sum(int(row.get("count") or 0) for row in rows)
    cameras = len({row.get("camera") for row in rows})
    return events, cameras


def build_manifest(
    cfg: RecapConfig,
    included: list[RecapEvent],
    skipped: list[SkippedEvent],
    stats: dict,
    output_file: str,
    output_duration: float | None,
    note: str | None = None,
    versions: dict | None = None,
    clip_seconds: dict[str, float] | None = None,
    expected_duration: float | None = None,
    wall_seconds: float | None = None,
    delivery: list[dict] | None = None,
    encoder: str = "libx264",
    hwdecode: bool = False,
    trim_starts: dict[str, float] | None = None,
    mqtt: dict | None = None,
) -> dict:
    per_camera: dict[str, dict[str, int]] = {}
    per_label: dict[str, int] = {}
    for event in included:
        cam = per_camera.setdefault(event.camera, {"included": 0, "skipped": 0})
        cam["included"] += 1
        per_label[event.label] = per_label.get(event.label, 0) + 1
    for skip in skipped:
        cam = per_camera.setdefault(skip.event.camera, {"included": 0, "skipped": 0})
        cam["skipped"] += 1

    clip_seconds = clip_seconds or {}
    trim_starts = trim_starts or {}

    return {
        "schema_version": SCHEMA_VERSION,
        "generated_at": datetime.now(timezone.utc).isoformat(timespec="seconds"),
        "frigate_url": cfg.base_url,
        "day": cfg.date_label,
        **(
            {
                "date_range": {
                    "from": cfg.day.isoformat(),
                    "to": cfg.effective_end_day.isoformat(),
                    "days": cfg.day_count,
                }
            }
            if cfg.is_multi_day
            else {}
        ),
        "timezone": cfg.tz_name or "local",
        "encoder": encoder,
        "hwaccel_requested": cfg.hwaccel,
        **({"hwdecode": True} if hwdecode else {}),
        "filters": {
            "source": cfg.source,
            "severity": cfg.effective_severity,
            "camera": cfg.camera,
            "labels": list(cfg.labels),
            "zone": cfg.zone,
            "min_score": cfg.min_score,
            "max_clip_seconds": cfg.max_clip_seconds,
            "max_clips": cfg.max_clips,
            "max_size_mb": cfg.max_size_mb,
            **({"since": format_time_of_day(cfg.since_time)} if cfg.since_time is not None else {}),
            **({"until": format_time_of_day(cfg.until_time)} if cfg.until_time is not None else {}),
            **({"trim_overlaps": True} if cfg.trim_overlaps else {}),
            **({"snapshot_fallback": True} if cfg.snapshot_fallback else {}),
        },
        "stats": stats,
        "wall_seconds": round(wall_seconds, 1) if wall_seconds is not None else None,
        "included": [
            {
                "id": event.id,
                "camera": event.camera,
                "label": event.label,
                "zones": list(event.zones),
                "start_time": event.start_time,
                "end_time": event.end_time,
                "duration_seconds": round(event.duration, 3) if event.duration is not None else None,
                "clip_seconds": round(clip_seconds[event.id], 3) if event.id in clip_seconds else None,
                "score": event.score,
                **({"media": "snapshot"} if event.uses_snapshot else {}),
                **({"trim_start_seconds": round(trim_starts[event.id], 3)} if trim_starts.get(event.id, 0.0) > 0 else {}),
                **({"severity": event.severity} if event.severity is not None else {}),
                **({"title": event.title} if event.title else {}),
                **({"description": event.description} if event.description else {}),
                **({"sub_labels": list(event.sub_labels)} if event.sub_labels else {}),
            }
            for event in included
        ],
        "skipped": [
            {"id": skip.event.id, "camera": skip.event.camera, "label": skip.event.label, "reason": skip.reason}
            for skip in skipped
        ],
        "per_camera": {name: per_camera[name] for name in sorted(per_camera)},
        "per_label": {name: per_label[name] for name in sorted(per_label)},
        "output": {
            "file": output_file,
            "duration_seconds": round(output_duration, 3) if output_duration is not None else None,
            "expected_duration_seconds": round(expected_duration, 3) if expected_duration is not None else None,
            "width": 1920,
            "height": 1080,
            "fps": 30,
        },
        **({"delivery": delivery} if delivery is not None else {}),
        **({"mqtt": mqtt} if mqtt is not None else {}),
        **({"versions": versions} if versions else {}),
        **({"note": note} if note else {}),
    }


def write(path: str, data: dict) -> None:
    with open(path, "w", encoding="utf-8", newline="\n") as fh:
        json.dump(data, fh, indent=2, ensure_ascii=False)
        fh.write("\n")
