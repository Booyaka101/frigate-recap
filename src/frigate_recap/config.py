"""Runtime configuration and the local-day window a recap covers."""
from __future__ import annotations

import os
from dataclasses import dataclass
from datetime import date, datetime, time as dt_time, timedelta
from zoneinfo import ZoneInfo

OUT_WIDTH = 1920
OUT_HEIGHT = 1080
OUT_FPS = 30
OUT_SAMPLE_RATE = 48000
AUDIO_BITRATE_BPS = 192_000
MIN_VIDEO_BITRATE_BPS = 250_000
MAX_VIDEO_BITRATE_BPS = 500_000_000
SIZE_BUDGET_OVERHEAD = 0.92
TITLE_SECONDS = 1.5
END_SECONDS = 1.5
QUIET_SECONDS = 5.0
XFADE_SECONDS = 0.4
DEFAULT_MAX_CLIP_SECONDS = 15.0
DEFAULT_PRE_CAPTURE_SECONDS = 5.0
DEFAULT_SNAPSHOT_SECONDS = 3.0
DEFAULT_MQTT_TOPIC = "frigate_recap/status"
# A clip shorter than this cannot survive a crossfade at each end.
MIN_CLIP_SECONDS = XFADE_SECONDS + 0.1
VALID_SOURCES = ("events", "review")
VALID_SEVERITIES = ("alert", "detection", "all")
VALID_HWACCELS = ("none", "auto", "vaapi", "nvenc", "qsv", "videotoolbox")
DEFAULT_VAAPI_DEVICE = "/dev/dri/renderD128"
MAX_RANGE_DAYS = 31


def parse_day(value: str, flag: str = "--day") -> date:
    try:
        return date.fromisoformat(value)
    except ValueError as exc:
        raise ValueError(f"invalid {flag} {value!r} (expected YYYY-MM-DD)") from exc


def parse_time_of_day(value: str, flag: str = "--since") -> dt_time:
    """Parse HH:MM or HH:MM:SS into a wall-clock time."""
    raw = value.strip()
    parts = raw.split(":")
    if len(parts) not in (2, 3) or not all(p.isdigit() and len(p) == 2 for p in parts):
        raise ValueError(f"invalid {flag} {value!r} (expected HH:MM or HH:MM:SS)")
    hour, minute = int(parts[0]), int(parts[1])
    second = int(parts[2]) if len(parts) == 3 else 0
    try:
        return dt_time(hour, minute, second)
    except ValueError as exc:
        raise ValueError(f"invalid {flag} {value!r} (expected HH:MM or HH:MM:SS)") from exc


def format_time_of_day(value: dt_time) -> str:
    return value.strftime("%H:%M:%S") if value.second else value.strftime("%H:%M")


def validate_vaapi_device(value: str) -> str:
    if not value or not value.strip():
        raise ValueError("invalid --vaapi-device: path must not be empty")
    if any(ord(ch) < 32 or 0x7F <= ord(ch) <= 0x9F for ch in value):
        raise ValueError("invalid --vaapi-device: control characters are not allowed")
    return value


def resolve_tz(name: str | None):
    """IANA name -> tzinfo. None means 'the machine's own zone'."""
    if not name:
        return None
    try:
        return ZoneInfo(name)
    except Exception as exc:
        raise ValueError(f"unknown timezone {name!r}") from exc


def date_range_window(
    start_day: date,
    end_day: date,
    tz=None,
    since_time: dt_time | None = None,
    until_time: dt_time | None = None,
) -> tuple[float, float]:
    """Epoch window [start, end) covering inclusive local calendar days [start_day, end_day].

    Events are assigned to a day by start_time, so an event that begins at
    23:59 and ends after midnight belongs to the day it started in. Constructing
    local datetimes explicitly preserves 23h/25h DST transitions accurately.
    For single-day runs, since_time/until_time narrow the query window directly
    (including overnight windows when since_time > until_time).
    """
    if end_day < start_day:
        raise ValueError(
            f"invalid date range: start ({start_day.isoformat()}) is after end ({end_day.isoformat()})"
        )
    if since_time is not None and until_time is not None and since_time == until_time:
        raise ValueError("--since and --until must not be identical")

    def _local_dt(d: date, t: dt_time) -> datetime:
        if tz is not None:
            return datetime(d.year, d.month, d.day, t.hour, t.minute, t.second, tzinfo=tz)
        return datetime(d.year, d.month, d.day, t.hour, t.minute, t.second)

    midnight = dt_time(0, 0, 0)
    if start_day == end_day and (since_time is not None or until_time is not None):
        s_time = since_time if since_time is not None else midnight
        start_dt = _local_dt(start_day, s_time)
        if until_time is None:
            end_dt = _local_dt(end_day + timedelta(days=1), midnight)
        elif since_time is not None and until_time < since_time:
            # Overnight intraday window on a single day (e.g. 22:00 to 06:00 next morning)
            end_dt = _local_dt(end_day + timedelta(days=1), until_time)
        else:
            end_dt = _local_dt(end_day, until_time)
        return start_dt.timestamp(), end_dt.timestamp()

    start_dt = _local_dt(start_day, midnight)
    end_dt = _local_dt(end_day + timedelta(days=1), midnight)
    return start_dt.timestamp(), end_dt.timestamp()


def day_window(day: date, tz=None) -> tuple[float, float]:
    """Epoch window [start, end) of a single local calendar day."""
    return date_range_window(day, day, tz)


def resolve_date_range(
    day_str: str | None,
    from_str: str | None,
    to_str: str | None,
    days: int | None,
    tz=None,
    *,
    today: date | None = None,
) -> tuple[date, date]:
    """Resolve CLI date flags into an inclusive (start_day, end_day) pair."""
    has_range = from_str is not None or to_str is not None
    if day_str is not None and (has_range or days is not None):
        raise ValueError("--day cannot be combined with --from, --to, or --days")
    if days is not None and has_range:
        raise ValueError("--days cannot be combined with --from or --to")
    if (from_str is None) != (to_str is None):
        raise ValueError("--from and --to must be used together")

    if day_str is not None:
        parsed = parse_day(day_str, "--day")
        return parsed, parsed

    if from_str is not None and to_str is not None:
        start_day = parse_day(from_str, "--from")
        end_day = parse_day(to_str, "--to")
        if start_day > end_day:
            raise ValueError(
                f"--from ({start_day.isoformat()}) must not be after --to ({end_day.isoformat()})"
            )
        span = (end_day - start_day).days + 1
        if span > MAX_RANGE_DAYS:
            raise ValueError(
                f"date range spans {span} days (maximum is {MAX_RANGE_DAYS})"
            )
        return start_day, end_day

    ref_today = today if today is not None else (
        datetime.now(tz).date() if tz is not None else date.today()
    )
    yesterday = ref_today - timedelta(days=1)

    if days is not None:
        if days < 1 or days > MAX_RANGE_DAYS:
            raise ValueError(f"--days must be between 1 and {MAX_RANGE_DAYS}")
        return yesterday - timedelta(days=days - 1), yesterday

    return yesterday, yesterday


@dataclass(frozen=True)
class RecapConfig:
    base_url: str
    day: date
    end_day: date | None = None
    since_time: dt_time | None = None
    until_time: dt_time | None = None
    api_key: str | None = None
    bearer_token: str | None = None
    source: str = "events"
    severity: str | None = None
    camera: str | None = None
    split_by_camera: bool = False
    labels: tuple[str, ...] = ()
    zone: str | None = None
    min_score: float | None = None
    max_clip_seconds: float = DEFAULT_MAX_CLIP_SECONDS
    max_clips: int | None = None
    max_size_mb: float | None = None
    trim_overlaps: bool = False
    pre_capture_seconds: float = DEFAULT_PRE_CAPTURE_SECONDS
    snapshot_fallback: bool = False
    snapshot_seconds: float = DEFAULT_SNAPSHOT_SECONDS
    out_dir: str = "."
    font_path: str | None = None
    ffmpeg: str = "ffmpeg"
    ffprobe: str = "ffprobe"
    hwaccel: str = "none"
    hwdecode: bool = False
    vaapi_device: str = DEFAULT_VAAPI_DEVICE
    title_seconds: float = TITLE_SECONDS
    end_seconds: float = END_SECONDS
    xfade_seconds: float = XFADE_SECONDS
    tz_name: str | None = None
    deliver_telegram: bool = False
    deliver_discord: bool = False
    deliver_webhook: str | None = None
    mqtt_broker: str | None = None
    mqtt_topic: str = DEFAULT_MQTT_TOPIC
    mqtt_retain: bool = False
    mqtt_ha_discovery: bool = False

    @property
    def effective_end_day(self) -> date:
        return self.end_day if self.end_day is not None else self.day

    @property
    def is_multi_day(self) -> bool:
        return self.effective_end_day > self.day

    @property
    def day_count(self) -> int:
        return (self.effective_end_day - self.day).days + 1

    @property
    def date_slug(self) -> str:
        if self.is_multi_day:
            return f"{self.day.isoformat()}_to_{self.effective_end_day.isoformat()}"
        return self.day.isoformat()

    @property
    def date_label(self) -> str:
        if self.is_multi_day:
            return f"{self.day.isoformat()} to {self.effective_end_day.isoformat()}"
        return self.day.isoformat()

    @property
    def effective_severity(self) -> str | None:
        if self.source != "review":
            return None
        return self.severity or "alert"

    @property
    def tz(self):
        return resolve_tz(self.tz_name)

    @property
    def window(self) -> tuple[float, float]:
        return date_range_window(
            self.day,
            self.effective_end_day,
            self.tz,
            since_time=self.since_time,
            until_time=self.until_time,
        )

    @property
    def video_name(self) -> str:
        return f"recap-{self.date_slug}.mp4"

    @property
    def manifest_name(self) -> str:
        return f"recap-{self.date_slug}.json"


def _bool_from_env(name: str) -> bool:
    return os.environ.get(name, "").strip().lower() in ("1", "true", "yes", "on")


def base_url_from_env() -> str | None:
    value = os.environ.get("FRIGATE_URL", "").strip()
    return value.rstrip("/") or None


def api_key_from_env() -> str | None:
    return os.environ.get("FRIGATE_API_KEY", "").strip() or None


def bearer_from_env() -> str | None:
    return os.environ.get("FRIGATE_TOKEN", "").strip() or None


def hwaccel_from_env() -> str:
    raw = os.environ.get("FRIGATE_RECAP_HWACCEL", "").strip().lower()
    if not raw:
        return "none"
    if raw not in VALID_HWACCELS:
        raise ValueError(
            f"invalid FRIGATE_RECAP_HWACCEL {raw!r} "
            f"(expected one of: {', '.join(VALID_HWACCELS)})"
        )
    return raw


def hwdecode_from_env() -> bool:
    return _bool_from_env("FRIGATE_RECAP_HWDECODE")


def vaapi_device_from_env() -> str:
    raw = os.environ.get("FRIGATE_RECAP_VAAPI_DEVICE")
    if raw is None or raw == "":
        return DEFAULT_VAAPI_DEVICE
    return validate_vaapi_device(raw)


def mqtt_broker_from_env() -> str | None:
    direct = os.environ.get("FRIGATE_RECAP_MQTT_BROKER", "").strip()
    if direct:
        return direct
    host = os.environ.get("MQTT_HOST", "").strip()
    if not host:
        return None
    port = os.environ.get("MQTT_PORT", "").strip()
    scheme = "mqtts" if _bool_from_env("MQTT_TLS") else "mqtt"
    return f"{scheme}://{host}:{port}" if port else f"{scheme}://{host}"


def mqtt_topic_from_env() -> str:
    return os.environ.get("FRIGATE_RECAP_MQTT_TOPIC", "").strip() or DEFAULT_MQTT_TOPIC


def mqtt_retain_from_env() -> bool:
    return _bool_from_env("FRIGATE_RECAP_MQTT_RETAIN")


def mqtt_ha_discovery_from_env() -> bool:
    return _bool_from_env("FRIGATE_RECAP_MQTT_HA_DISCOVERY")
