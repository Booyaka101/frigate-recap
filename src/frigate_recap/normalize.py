"""Probe clips with ffprobe and build the normalizing ffmpeg arguments."""
from __future__ import annotations

import json
import math
import subprocess
from dataclasses import dataclass

from .config import (
    AUDIO_BITRATE_BPS,
    MAX_VIDEO_BITRATE_BPS,
    MIN_VIDEO_BITRATE_BPS,
    OUT_FPS,
    OUT_HEIGHT,
    OUT_SAMPLE_RATE,
    OUT_WIDTH,
    SIZE_BUDGET_OVERHEAD,
)


class ProbeError(Exception):
    """A one-line probe failure."""


@dataclass(frozen=True)
class ClipInfo:
    path: str
    duration: float
    width: int
    height: int
    has_audio: bool


def probe_clip(ffprobe: str, path: str) -> ClipInfo:
    cmd = [
        ffprobe, "-v", "error",
        "-print_format", "json", "-show_streams", "-show_format",
        str(path),
    ]
    try:
        # errors=replace: ffprobe stderr can carry arbitrary bytes from file paths
        proc = subprocess.run(cmd, capture_output=True, text=True, timeout=120, errors="replace")
    except OSError as exc:
        raise ProbeError(f"cannot run ffprobe {ffprobe!r}: {exc}") from exc
    except subprocess.TimeoutExpired as exc:
        raise ProbeError(f"ffprobe timed out on {path}") from exc
    if proc.returncode != 0:
        detail = proc.stderr.strip().splitlines()[-1] if proc.stderr.strip() else "unknown error"
        raise ProbeError(f"ffprobe failed on {path}: {detail}")

    try:
        data = json.loads(proc.stdout)
    except ValueError as exc:
        raise ProbeError(f"ffprobe returned unparsable output for {path}") from exc

    streams = data.get("streams") or []
    video = next((s for s in streams if s.get("codec_type") == "video"), None)
    if video is None:
        raise ProbeError(f"no video stream in {path}")

    duration = None
    fmt = data.get("format") or {}
    if fmt.get("duration"):
        duration = float(fmt["duration"])
    elif video.get("duration"):
        duration = float(video["duration"])
    if duration is None or duration <= 0:
        raise ProbeError(f"cannot determine duration of {path}")

    return ClipInfo(
        path=str(path),
        duration=duration,
        width=int(video.get("width") or 0),
        height=int(video.get("height") or 0),
        has_audio=any(s.get("codec_type") == "audio" for s in streams),
    )


def compute_video_bitrate(
    max_size_mb: float,
    expected_duration: float,
    audio_bitrate_bps: int = AUDIO_BITRATE_BPS,
) -> tuple[int, str | None]:
    """Compute target video bitrate (bps) for a --max-size-mb budget.

    Uses 92% of the byte budget to leave room for MP4 container overhead,
    subtracts audio bitrate, and clamps at a 250 kbps floor with a warning.
    """
    if not math.isfinite(max_size_mb) or max_size_mb <= 0:
        raise ValueError("max_size_mb must be positive")
    duration = max(expected_duration, 0.1)
    total_bps = (max_size_mb * 8.0 * 1024.0 * 1024.0 * SIZE_BUDGET_OVERHEAD) / duration
    raw_video_bps = int(total_bps - audio_bitrate_bps)
    if raw_video_bps < MIN_VIDEO_BITRATE_BPS:
        warning = (
            f"warning: --max-size-mb {max_size_mb:g} for {duration:.1f}s yields "
            f"{max(0, raw_video_bps) // 1000} kbps video; clamping to "
            f"{MIN_VIDEO_BITRATE_BPS // 1000} kbps floor (output may exceed target size)"
        )
        return MIN_VIDEO_BITRATE_BPS, warning
    return min(raw_video_bps, MAX_VIDEO_BITRATE_BPS), None


def video_filter(extra: str | None = None) -> str:
    """Normalize any input to 1080p30: fit inside, then pad. Never crops."""
    chain = (
        f"scale={OUT_WIDTH}:{OUT_HEIGHT}:force_original_aspect_ratio=decrease,"
        f"pad={OUT_WIDTH}:{OUT_HEIGHT}:(ow-iw)/2:(oh-ih)/2:color=black,"
        f"fps={OUT_FPS},setsar=1,format=yuv420p"
    )
    if extra:
        chain += "," + extra
    return chain


def audio_filter(has_audio: bool) -> str | None:
    if not has_audio:
        return None
    return (
        f"aresample={OUT_SAMPLE_RATE},"
        f"aformat=sample_fmts=fltp:channel_layouts=stereo,"
        f"apad"
    )


def normalize_command(
    ffmpeg: str,
    src: str,
    dst: str,
    duration: float,
    has_audio: bool,
    extra_video_filter: str | None = None,
) -> list[str]:
    """Build the argv for one clip -> uniform 1080p30 segment with AAC stereo audio.

    Sources without audio get a generated silent track, because concat filters
    and most players expect every segment to carry an audio stream.
    """
    cmd = [ffmpeg, "-y", "-nostdin", "-v", "error", "-i", str(src)]
    audio_map = "0:a:0"
    if not has_audio:
        cmd += [
            "-f", "lavfi", "-i",
            f"anullsrc=channel_layout=stereo:sample_rate={OUT_SAMPLE_RATE}",
        ]
        audio_map = "1:a:0"
    vf = video_filter(extra_video_filter)
    af = audio_filter(has_audio)
    cmd += ["-vf", vf]
    if af:
        cmd += ["-af", af]
    cmd += [
        "-map", "0:v:0", "-map", audio_map,
        "-t", f"{duration:.3f}",
        "-c:v", "libx264", "-preset", "veryfast", "-crf", "20", "-pix_fmt", "yuv420p",
        "-c:a", "aac", "-b:a", "192k", "-ar", str(OUT_SAMPLE_RATE), "-ac", "2",
        "-movflags", "+faststart",
        str(dst),
    ]
    return cmd
