"""Probe clips with ffprobe, probe hardware encoders, and build ffmpeg arguments."""
from __future__ import annotations

import json
import math
import platform
import subprocess
from dataclasses import dataclass

from .config import (
    AUDIO_BITRATE_BPS,
    DEFAULT_VAAPI_DEVICE,
    MAX_VIDEO_BITRATE_BPS,
    MIN_VIDEO_BITRATE_BPS,
    OUT_FPS,
    OUT_HEIGHT,
    OUT_SAMPLE_RATE,
    OUT_WIDTH,
    SIZE_BUDGET_OVERHEAD,
    VALID_HWACCELS,
    validate_vaapi_device,
)

HWACCEL_PROBE_TIMEOUT_SECONDS = 10
# 256x256: NVENC rejects frames narrower than 145px even on a working GPU.
HWACCEL_PROBE_INPUT = "color=black:s=256x256:d=0.1"

_AUTO_PROBE_ORDER: dict[str, tuple[str, ...]] = {
    "linux": ("nvenc", "vaapi", "qsv"),
    "darwin": ("videotoolbox",),
    "windows": ("nvenc", "qsv"),
}

_MODE_TO_CODEC: dict[str, str] = {
    "none": "libx264",
    "vaapi": "h264_vaapi",
    "nvenc": "h264_nvenc",
    "qsv": "h264_qsv",
    "videotoolbox": "h264_videotoolbox",
}


class ProbeError(Exception):
    """A one-line probe failure."""


class RenderError(Exception):
    """A one-line render or encoder failure."""


@dataclass(frozen=True)
class VideoEncoder:
    name: str
    mode: str
    vaapi_device: str | None = None
    hwdecode: bool = False

    def without_hwdecode(self) -> "VideoEncoder":
        return VideoEncoder(name=self.name, mode=self.mode, vaapi_device=self.vaapi_device, hwdecode=False)

    def input_args(self) -> list[str]:
        if self.mode == "vaapi" and self.vaapi_device:
            return ["-vaapi_device", self.vaapi_device]
        return []

    def decode_input_args(self) -> list[str]:
        """Input args for clip normalization, adding GPU decode when verified."""
        if self.hwdecode and self.mode == "nvenc":
            return ["-hwaccel", "cuda", "-hwaccel_output_format", "cuda"]
        if self.hwdecode and self.mode == "vaapi" and self.vaapi_device:
            return [
                "-vaapi_device", self.vaapi_device,
                "-hwaccel", "vaapi", "-hwaccel_output_format", "vaapi",
            ]
        return self.input_args()

    def filter_suffix(self) -> str:
        if self.mode == "vaapi":
            return "format=nv12,hwupload"
        return ""

    def apply_to_graph(self, graph: str) -> str:
        suffix = self.filter_suffix()
        if not suffix:
            return graph
        if "[vout]" in graph:
            return graph.replace("[vout]", f",{suffix}[vout]", 1)
        return f"{graph},{suffix}"

    def video_args(
        self,
        quality_preset: str = "fast",
        video_bitrate_bps: int | None = None,
    ) -> list[str]:
        """Build per-encoder codec, quality/rate-control, and pixel-format flags."""
        rc_args: list[str] | None = None
        if video_bitrate_bps is not None:
            min_kbps = MIN_VIDEO_BITRATE_BPS // 1000
            max_kbps = MAX_VIDEO_BITRATE_BPS // 1000
            kbps = min(max_kbps, max(min_kbps, int(video_bitrate_bps // 1000)))
            maxrate_k = int(round(kbps * 1.5))
            bufsize_k = kbps * 2
            rc_args = [
                "-b:v", f"{kbps}k",
                "-maxrate", f"{maxrate_k}k",
                "-bufsize", f"{bufsize_k}k",
            ]

        if self.mode == "vaapi":
            # VAAPI encodes hardware surfaces directly; -pix_fmt yuv420p breaks it.
            return ["-c:v", self.name, *(rc_args if rc_args is not None else ["-qp", "20"])]

        if self.mode == "nvenc":
            preset = "p4" if quality_preset == "final" else "p2"
            quality = rc_args if rc_args is not None else ["-cq", "20"]
            return ["-c:v", self.name, "-preset", preset, *quality, "-pix_fmt", "yuv420p"]

        if self.mode == "qsv":
            preset = "medium" if quality_preset == "final" else "veryfast"
            quality = rc_args if rc_args is not None else ["-global_quality", "20"]
            return ["-c:v", self.name, "-preset", preset, *quality, "-pix_fmt", "nv12"]

        if self.mode == "videotoolbox":
            quality = rc_args if rc_args is not None else ["-q:v", "65"]
            return ["-c:v", self.name, *quality, "-pix_fmt", "yuv420p"]

        preset = "medium" if quality_preset == "final" else "veryfast"
        quality = rc_args if rc_args is not None else ["-crf", "20"]
        return ["-c:v", self.name, "-preset", preset, *quality, "-pix_fmt", "yuv420p"]


SOFTWARE_ENCODER = VideoEncoder(name="libx264", mode="none")


def encoder_for_mode(
    mode: str,
    vaapi_device: str = DEFAULT_VAAPI_DEVICE,
    *,
    hwdecode: bool = False,
) -> VideoEncoder:
    if mode not in _MODE_TO_CODEC:
        raise ValueError(f"unsupported hwaccel encoder mode {mode!r}")
    return VideoEncoder(
        name=_MODE_TO_CODEC[mode],
        mode=mode,
        vaapi_device=vaapi_device if mode == "vaapi" else None,
        hwdecode=hwdecode and mode in ("nvenc", "vaapi"),
    )


def _probe_error_detail(stderr: str, returncode: int) -> str:
    lines = [line.strip() for line in stderr.splitlines() if line.strip()]
    if not lines:
        return f"exit {returncode}"
    # FFmpeg ends failed probes with generic EOF/no-packets boilerplate; surface
    # the root-cause encoder or device init error line when present.
    for line in lines:
        lower = line.lower()
        if "nothing was written" in lower or "could not open encoder before eof" in lower:
            continue
        if "task finished with error" in lower or "terminating thread" in lower:
            continue
        return line
    return lines[-1]


_GPU_SCALE_PROBE_FILTERS: dict[str, str] = {
    "nvenc": "format=nv12,hwupload_cuda,scale_cuda=256:256:force_original_aspect_ratio=decrease:format=nv12,hwdownload,format=nv12",
    "vaapi": "format=nv12,hwupload,scale_vaapi=w=256:h=256:force_original_aspect_ratio=decrease:format=nv12,hwdownload,format=nv12,format=nv12,hwupload",
}


def _run_encoder_probe(
    ffmpeg: str,
    encoder: VideoEncoder,
    vf: str | None = None,
) -> tuple[bool, str | None]:
    cmd = [
        ffmpeg, "-y", "-nostdin", "-v", "error",
        *encoder.input_args(),
        "-f", "lavfi", "-i", HWACCEL_PROBE_INPUT,
        "-frames:v", "1",
    ]
    active_vf = vf if vf is not None else encoder.filter_suffix()
    if active_vf:
        cmd += ["-vf", active_vf]
    cmd += [*encoder.video_args("fast"), "-f", "null", "-"]
    try:
        proc = subprocess.run(
            cmd,
            capture_output=True,
            text=True,
            timeout=HWACCEL_PROBE_TIMEOUT_SECONDS,
            errors="replace",
        )
    except OSError as exc:
        return False, f"cannot run {ffmpeg!r}: {exc}"
    except subprocess.TimeoutExpired:
        return False, f"probe timed out after {HWACCEL_PROBE_TIMEOUT_SECONDS}s"
    if proc.returncode == 0:
        return True, None
    return False, _probe_error_detail(proc.stderr, proc.returncode)


def probe_hwaccel(
    ffmpeg: str,
    mode: str,
    vaapi_device: str = DEFAULT_VAAPI_DEVICE,
    *,
    hwdecode: bool = False,
    platform_name: str | None = None,
    log=None,
) -> VideoEncoder:
    """Verify and return a working VideoEncoder for the requested --hwaccel mode.

    In `none` mode, returns libx264 without spawning ffmpeg. In `auto` mode,
    probes platform candidates with a 1-frame null encode and falls back cleanly
    to libx264. In explicit modes, fails fast with RenderError on probe failure.
    When hwdecode=True on nvenc/vaapi, also probes scale_cuda/scale_vaapi and
    falls back to software decode if the GPU scale filter is unavailable.
    """
    if mode not in VALID_HWACCELS:
        raise RenderError(
            f"invalid --hwaccel {mode!r} (expected one of: {', '.join(VALID_HWACCELS)})"
        )
    if vaapi_device is not None:
        try:
            vaapi_device = validate_vaapi_device(vaapi_device)
        except ValueError as exc:
            raise RenderError(str(exc)) from exc

    if mode == "none":
        return SOFTWARE_ENCODER

    def _maybe_enable_hwdecode(enc: VideoEncoder) -> VideoEncoder:
        scale_vf = _GPU_SCALE_PROBE_FILTERS.get(enc.mode)
        if not hwdecode or not scale_vf:
            return enc
        ok_scale, detail = _run_encoder_probe(ffmpeg, enc, vf=scale_vf)
        if ok_scale:
            return VideoEncoder(
                name=enc.name, mode=enc.mode, vaapi_device=enc.vaapi_device, hwdecode=True
            )
        if log is not None:
            log(f"hwdecode unavailable for {enc.name} ({detail}); using software decode")
        return enc

    if mode == "auto":
        sys_name = (platform_name or platform.system()).lower()
        candidates = _AUTO_PROBE_ORDER.get(sys_name, ())
        for candidate_mode in candidates:
            enc = encoder_for_mode(candidate_mode, vaapi_device)
            ok, _detail = _run_encoder_probe(ffmpeg, enc)
            if ok:
                return _maybe_enable_hwdecode(enc)
        if log is not None:
            log(f"hwaccel auto: no hardware encoder available; falling back to {SOFTWARE_ENCODER.name}")
        return SOFTWARE_ENCODER

    enc = encoder_for_mode(mode, vaapi_device)
    ok, detail = _run_encoder_probe(ffmpeg, enc)
    if ok:
        return _maybe_enable_hwdecode(enc)
    raise RenderError(f"hwaccel {mode} ({enc.name}) unavailable: {detail}")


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


def video_filter(extra: str | None = None, *, encoder: VideoEncoder | None = None) -> str:
    """Normalize any input to 1080p30: fit inside, then pad. Never crops.

    When encoder.hwdecode is enabled (nvenc/vaapi), scales on the GPU first and
    downloads nv12 frames to CPU memory so software pad and drawtext work safely.
    """
    enc = encoder or SOFTWARE_ENCODER
    if enc.hwdecode and enc.mode == "nvenc":
        head = (
            f"scale_cuda={OUT_WIDTH}:{OUT_HEIGHT}:force_original_aspect_ratio=decrease:format=nv12,"
            "hwdownload,format=nv12,"
        )
    elif enc.hwdecode and enc.mode == "vaapi":
        head = (
            f"scale_vaapi=w={OUT_WIDTH}:h={OUT_HEIGHT}:force_original_aspect_ratio=decrease:format=nv12,"
            "hwdownload,format=nv12,"
        )
    else:
        head = f"scale={OUT_WIDTH}:{OUT_HEIGHT}:force_original_aspect_ratio=decrease,"

    chain = (
        head
        + f"pad={OUT_WIDTH}:{OUT_HEIGHT}:(ow-iw)/2:(oh-ih)/2:color=black,"
        + f"fps={OUT_FPS},setsar=1,format=yuv420p"
    )
    if extra:
        chain += "," + extra
    suffix = enc.filter_suffix()
    if suffix:
        chain += "," + suffix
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
    *,
    encoder: VideoEncoder | None = None,
    trim_start: float = 0.0,
) -> list[str]:
    """Build the argv for one clip -> uniform 1080p30 segment with AAC stereo audio.

    Sources without audio get a generated silent track, because concat filters
    and most players expect every segment to carry an audio stream.
    """
    enc = encoder or SOFTWARE_ENCODER
    cmd = [ffmpeg, "-y", "-nostdin", "-v", "error", *enc.decode_input_args()]
    if trim_start > 0.0:
        cmd += ["-ss", f"{trim_start:.3f}"]
    cmd += ["-i", str(src)]
    audio_map = "0:a:0"
    if not has_audio:
        cmd += [
            "-f", "lavfi", "-i",
            f"anullsrc=channel_layout=stereo:sample_rate={OUT_SAMPLE_RATE}",
        ]
        audio_map = "1:a:0"
    vf = video_filter(extra_video_filter, encoder=enc)
    af = audio_filter(has_audio)
    cmd += ["-vf", vf]
    if af:
        cmd += ["-af", af]
    cmd += [
        "-map", "0:v:0", "-map", audio_map,
        "-t", f"{duration:.3f}",
        *enc.video_args("fast"),
        "-c:a", "aac", "-b:a", "192k", "-ar", str(OUT_SAMPLE_RATE), "-ac", "2",
        "-movflags", "+faststart",
        str(dst),
    ]
    return cmd


def snapshot_command(
    ffmpeg: str,
    src_image: str,
    dst: str,
    duration: float,
    extra_video_filter: str | None = None,
    *,
    encoder: VideoEncoder | None = None,
) -> list[str]:
    """Turn a still snapshot into a smooth 1080p30 Ken Burns segment with silent audio."""
    enc = encoder or SOFTWARE_ENCODER
    frames = max(1, int(round(duration * OUT_FPS)))
    overscan_w = int(OUT_WIDTH * 1.2)
    overscan_h = int(OUT_HEIGHT * 1.2)
    vf = (
        f"scale={OUT_WIDTH}:{OUT_HEIGHT}:force_original_aspect_ratio=decrease,"
        f"pad={OUT_WIDTH}:{OUT_HEIGHT}:(ow-iw)/2:(oh-ih)/2:color=black,"
        f"scale={overscan_w}:{overscan_h},"
        f"zoompan=z='min(zoom+0.0012,1.15)':x='iw/2-(iw/zoom/2)':y='ih/2-(ih/zoom/2)':"
        f"d={frames}:s={OUT_WIDTH}x{OUT_HEIGHT}:fps={OUT_FPS},"
        "setsar=1,format=yuv420p"
    )
    if extra_video_filter:
        vf += "," + extra_video_filter
    suffix = enc.filter_suffix()
    if suffix:
        vf += "," + suffix
    return [
        ffmpeg, "-y", "-nostdin", "-v", "error",
        *enc.input_args(),
        "-loop", "1", "-i", str(src_image),
        "-f", "lavfi", "-i", f"anullsrc=channel_layout=stereo:sample_rate={OUT_SAMPLE_RATE}",
        "-vf", vf,
        "-map", "0:v:0", "-map", "1:a:0",
        "-t", f"{duration:.3f}",
        *enc.video_args("fast"),
        "-c:a", "aac", "-b:a", "192k", "-ar", str(OUT_SAMPLE_RATE), "-ac", "2",
        "-movflags", "+faststart",
        "-f", "mp4",
        str(dst),
    ]
