"""Command line entry point."""
from __future__ import annotations

import argparse
import json
import math
import os
import sys

from . import __version__
from .cards import CardsError
from .config import (
    DEFAULT_MAX_CLIP_SECONDS,
    DEFAULT_MQTT_TOPIC,
    DEFAULT_PRE_CAPTURE_SECONDS,
    DEFAULT_SNAPSHOT_SECONDS,
    DEFAULT_VAAPI_DEVICE,
    MAX_RANGE_DAYS,
    MIN_CLIP_SECONDS,
    RecapConfig,
    VALID_HWACCELS,
    VALID_SEVERITIES,
    VALID_SOURCES,
    api_key_from_env,
    base_url_from_env,
    bearer_from_env,
    hwaccel_from_env,
    hwdecode_from_env,
    mqtt_broker_from_env,
    mqtt_ha_discovery_from_env,
    mqtt_retain_from_env,
    mqtt_topic_from_env,
    parse_time_of_day,
    resolve_date_range,
    resolve_tz,
    vaapi_device_from_env,
    validate_vaapi_device,
)
from .deliver import DeliveryError, resolve_delivery_targets
from .frigate import (
    FrigateAuthError,
    FrigateClient,
    FrigateError,
    FrigateUnreachableError,
)
from .mqtt import MqttError, resolve_mqtt_target
from .normalize import ProbeError
from .render import RenderError, plan_recap, render_recap

EPILOG = """\
examples:
  frigate-recap --day 2026-10-04                      recap one day, all cameras
  frigate-recap --day 2026-10-04 --since 22:00 --until 06:00
  frigate-recap --days 7 --source review --hwaccel auto --hwdecode --trim-overlaps \\
      --snapshot-fallback --split-by-camera --out /data
  frigate-recap --day 2026-12-19 --source review --severity alert --max-clips 20 \\
      --max-size-mb 45 --deliver-telegram --mqtt-broker mqtt://homeassistant.lan \\
      --mqtt-retain --mqtt-ha-discovery --out /data

environment:
  FRIGATE_URL                   server address (same as --base-url; required)
  FRIGATE_API_KEY               sent as the x-api-key header (reverse-proxy auth)
  FRIGATE_TOKEN                 sent as "Authorization: Bearer ..." (Frigate login JWT)
  FRIGATE_RECAP_FONT            TrueType font for the cards (same as --font)
  FRIGATE_RECAP_HWACCEL         hardware encoder mode (same as --hwaccel; default: none)
  FRIGATE_RECAP_HWDECODE        enable GPU decode + scale (1/true)
  FRIGATE_RECAP_VAAPI_DEVICE    DRM render node for VAAPI (default: /dev/dri/renderD128)
  FRIGATE_RECAP_MQTT_BROKER     MQTT broker URL/host[:port] (fallback: MQTT_HOST/MQTT_PORT)
  FRIGATE_RECAP_MQTT_TOPIC      MQTT publish topic (default: frigate_recap/status)
  FRIGATE_RECAP_MQTT_USERNAME   MQTT username (fallback: MQTT_USERNAME)
  FRIGATE_RECAP_MQTT_PASSWORD   MQTT password (fallback: MQTT_PASSWORD)
  FRIGATE_RECAP_MQTT_RETAIN     retain MQTT status message (1/true)
  FRIGATE_RECAP_MQTT_HA_DISCOVERY publish Home Assistant MQTT Discovery config (1/true)
  TELEGRAM_BOT_TOKEN            bot token for --deliver-telegram
  TELEGRAM_CHAT_ID              target chat id for --deliver-telegram
  TELEGRAM_API_BASE             optional Telegram Bot API base URL
  DISCORD_WEBHOOK_URL           webhook URL for --deliver-discord
  FRIGATE_RECAP_WEBHOOK_URL     fallback URL for --deliver-webhook
  FRIGATE_RECAP_WEBHOOK_TOKEN   optional bearer token for --deliver-webhook

exit codes: 0 a recap was written, 1 an error, 2 auth failure or unreachable API
"""


def build_parser() -> argparse.ArgumentParser:
    parser = argparse.ArgumentParser(
        prog="frigate-recap",
        description="Turn one or more days of Frigate NVR events into a single digest MP4: "
                    "title card, every clip normalized to 1080p30 with a burned-in "
                    "lower third, 0.4s crossfades, and a stats end card.",
        epilog=EPILOG,
        formatter_class=argparse.RawDescriptionHelpFormatter,
    )
    parser.add_argument(
        "--day",
        metavar="YYYY-MM-DD",
        default=None,
        help="single day to recap; events belong to the day they start in, local time "
             "(default: yesterday)",
    )
    parser.add_argument(
        "--from",
        dest="from_day",
        metavar="YYYY-MM-DD",
        default=None,
        help=f"inclusive start day for a multi-day digest (pair with --to, max {MAX_RANGE_DAYS} days)",
    )
    parser.add_argument(
        "--to",
        dest="to_day",
        metavar="YYYY-MM-DD",
        default=None,
        help=f"inclusive end day for a multi-day digest (pair with --from, max {MAX_RANGE_DAYS} days)",
    )
    parser.add_argument(
        "--days",
        type=int,
        metavar="N",
        default=None,
        help=f"recap the last N completed local days ending yesterday (1-{MAX_RANGE_DAYS})",
    )
    parser.add_argument(
        "--since",
        metavar="HH:MM",
        default=None,
        help="intraday start time (local HH:MM or HH:MM:SS; wraps overnight when > --until)",
    )
    parser.add_argument(
        "--until",
        metavar="HH:MM",
        default=None,
        help="intraday end time (local HH:MM or HH:MM:SS)",
    )

    filters = parser.add_argument_group("narrow what goes in")
    filters.add_argument(
        "--source", choices=VALID_SOURCES, default="events",
        help="Frigate API source: legacy events or review items (default: events)",
    )
    filters.add_argument(
        "--severity", choices=VALID_SEVERITIES, default=None,
        help="review severity filter (requires --source review; default: alert)",
    )
    filters.add_argument("--camera", metavar="NAME", help="only this camera")
    filters.add_argument("--label", metavar="A,B", help="only these labels, comma separated")
    filters.add_argument("--zone", metavar="NAME", help="only events that entered this zone")
    filters.add_argument("--min-score", type=float, metavar="SCORE",
                         help="minimum detection score, 0.0-1.0")
    filters.add_argument(
        "--max-clip-seconds", type=float, default=DEFAULT_MAX_CLIP_SECONDS, metavar="SECONDS",
        help=f"cap each clip at this many seconds (default: {DEFAULT_MAX_CLIP_SECONDS:g})",
    )
    filters.add_argument(
        "--max-clips", type=int, metavar="N", default=None,
        help="keep at most N clips, ranked by alert severity, score and duration",
    )
    filters.add_argument(
        "--trim-overlaps", action="store_true",
        help="trim duplicated pre-capture / overlapping footage between adjacent clips on the same camera",
    )
    filters.add_argument(
        "--pre-capture-seconds", type=float, default=DEFAULT_PRE_CAPTURE_SECONDS, metavar="SECONDS",
        help=f"Frigate pre-capture duration used by --trim-overlaps (default: {DEFAULT_PRE_CAPTURE_SECONDS:g})",
    )
    filters.add_argument(
        "--snapshot-fallback", action="store_true",
        help="render a Ken Burns still segment from the snapshot when has_clip is false and has_snapshot is true",
    )
    filters.add_argument(
        "--snapshot-seconds", type=float, default=DEFAULT_SNAPSHOT_SECONDS, metavar="SECONDS",
        help=f"duration of each Ken Burns snapshot segment (default: {DEFAULT_SNAPSHOT_SECONDS:g})",
    )

    output = parser.add_argument_group("output")
    output.add_argument("--out", default=".", metavar="DIR",
                        help="directory for recap-<day>.mp4 and .json (default: current directory)")
    output.add_argument(
        "--split-by-camera", action="store_true",
        help="write one recap MP4 and JSON manifest per camera (recap-<day>-<camera>.mp4)",
    )
    output.add_argument(
        "--max-size-mb", type=float, metavar="MB", default=None,
        help="target maximum output size in MB (rate-controls final encode)",
    )
    output.add_argument("--font", metavar="PATH", help="TrueType font for cards (default: auto-detect)")
    output.add_argument("--ffmpeg", default=os.environ.get("FRIGATE_RECAP_FFMPEG", "ffmpeg"),
                        metavar="PATH", help="ffmpeg binary (default: on PATH)")
    output.add_argument("--ffprobe", default=os.environ.get("FRIGATE_RECAP_FFPROBE", "ffprobe"),
                        metavar="PATH", help="ffprobe binary (default: on PATH)")
    output.add_argument(
        "--hwaccel", choices=VALID_HWACCELS, default=None,
        help="hardware video encoder: none, auto, vaapi, nvenc, qsv, videotoolbox "
             "(default: $FRIGATE_RECAP_HWACCEL or none)",
    )
    output.add_argument(
        "--hwdecode", action="store_true", default=None,
        help="enable verified GPU decode + scaling (scale_cuda / scale_vaapi) with automatic CPU fallback",
    )
    output.add_argument(
        "--vaapi-device", default=None, metavar="PATH",
        help=f"DRM render node for VAAPI encoding (default: $FRIGATE_RECAP_VAAPI_DEVICE or {DEFAULT_VAAPI_DEVICE})",
    )
    output.add_argument(
        "--plan", action="store_true",
        help="print the render plan as JSON and exit; writes nothing, renders nothing",
    )
    output.add_argument(
        "--keep-work", action="store_true",
        help="keep the temporary render working directory (downloaded clips, cards, segments)",
    )

    delivery = parser.add_argument_group("delivery & MQTT (opt-in, skipped under --plan)")
    delivery.add_argument(
        "--deliver-telegram", action="store_true",
        help="send recap MP4 via Telegram Bot API ($TELEGRAM_BOT_TOKEN, $TELEGRAM_CHAT_ID)",
    )
    delivery.add_argument(
        "--deliver-discord", action="store_true",
        help="send recap MP4 via Discord webhook ($DISCORD_WEBHOOK_URL)",
    )
    delivery.add_argument(
        "--deliver-webhook", nargs="?", const="", default=None, metavar="URL",
        help="POST recap MP4 and summary to URL (or $FRIGATE_RECAP_WEBHOOK_URL)",
    )
    delivery.add_argument(
        "--mqtt-broker", default=None, metavar="HOST[:PORT]",
        help="publish manifest summary to MQTT broker (host[:port] or mqtt[s]://host[:port]; "
             "default: $FRIGATE_RECAP_MQTT_BROKER / $MQTT_HOST)",
    )
    delivery.add_argument(
        "--mqtt-topic", default=None, metavar="TOPIC",
        help=f"MQTT topic for manifest summary (default: $FRIGATE_RECAP_MQTT_TOPIC or {DEFAULT_MQTT_TOPIC})",
    )
    delivery.add_argument(
        "--mqtt-retain", action="store_true", default=None,
        help="set the MQTT retain flag on the published summary",
    )
    delivery.add_argument(
        "--mqtt-ha-discovery", action="store_true", default=None,
        help="also publish Home Assistant MQTT Discovery sensor config",
    )

    connection = parser.add_argument_group("connection")
    connection.add_argument("--base-url", metavar="URL", help="Frigate base URL (default: $FRIGATE_URL)")
    connection.add_argument(
        "--tz", metavar="ZONE", dest="tz",
        help="IANA timezone for the day window and the lower-third clock "
             "(default: this machine's zone; e.g. Europe/London, America/New_York)",
    )

    parser.add_argument("--version", action="version", version=f"frigate-recap {__version__}")
    return parser


def _labels(value: str | None) -> tuple[str, ...]:
    if not value:
        return ()
    return tuple(label.strip() for label in value.split(",") if label.strip())


def main(argv: list[str] | None = None) -> int:
    # Windows consoles default to a legacy code page; camera and label names can
    # be any unicode and a print raising after a successful render would turn a
    # good run into exit 1
    for stream in (sys.stdout, sys.stderr):
        try:
            stream.reconfigure(encoding="utf-8", errors="replace")
        except (AttributeError, ValueError):
            pass

    parser = build_parser()
    args = parser.parse_args(argv)

    if args.source == "events" and args.severity is not None:
        print("error: --severity can only be used with --source review", file=sys.stderr)
        return 1
    if args.min_score is not None and not 0.0 <= args.min_score <= 1.0:
        print("error: --min-score must be between 0.0 and 1.0", file=sys.stderr)
        return 1
    if not math.isfinite(args.max_clip_seconds) or args.max_clip_seconds <= 0:
        print("error: --max-clip-seconds must be positive", file=sys.stderr)
        return 1
    if args.max_clips is not None and args.max_clips <= 0:
        print("error: --max-clips must be a positive integer", file=sys.stderr)
        return 1
    if args.max_size_mb is not None and (not math.isfinite(args.max_size_mb) or args.max_size_mb <= 0):
        print("error: --max-size-mb must be positive", file=sys.stderr)
        return 1
    if not math.isfinite(args.pre_capture_seconds) or args.pre_capture_seconds < 0:
        print("error: --pre-capture-seconds must be zero or positive", file=sys.stderr)
        return 1
    if not math.isfinite(args.snapshot_seconds) or args.snapshot_seconds < MIN_CLIP_SECONDS:
        print(f"error: --snapshot-seconds must be at least {MIN_CLIP_SECONDS:g}", file=sys.stderr)
        return 1

    base_url = args.base_url or base_url_from_env()
    if not base_url:
        print("error: FRIGATE_URL is not set and --base-url was not given "
              "(for example: --base-url http://frigate.lan:5000)", file=sys.stderr)
        return 1

    try:
        tz = resolve_tz(args.tz)
        start_day, end_day = resolve_date_range(
            args.day, args.from_day, args.to_day, args.days, tz=tz
        )
        since_time = parse_time_of_day(args.since, "--since") if args.since is not None else None
        until_time = parse_time_of_day(args.until, "--until") if args.until is not None else None
        if since_time is not None and until_time is not None and since_time == until_time:
            raise ValueError("--since and --until must not be identical")
        hwaccel = args.hwaccel if args.hwaccel is not None else hwaccel_from_env()
        hwdecode = args.hwdecode if args.hwdecode is not None else hwdecode_from_env()
        vaapi_device = (
            validate_vaapi_device(args.vaapi_device)
            if args.vaapi_device is not None
            else vaapi_device_from_env()
        )
        mqtt_broker = args.mqtt_broker if args.mqtt_broker is not None else mqtt_broker_from_env()
        mqtt_topic = args.mqtt_topic if args.mqtt_topic is not None else mqtt_topic_from_env()
        mqtt_retain = args.mqtt_retain if args.mqtt_retain is not None else mqtt_retain_from_env()
        mqtt_ha_discovery = (
            args.mqtt_ha_discovery
            if args.mqtt_ha_discovery is not None
            else mqtt_ha_discovery_from_env()
        )
    except ValueError as exc:
        print(f"error: {exc}", file=sys.stderr)
        return 1

    cfg = RecapConfig(
        base_url=base_url,
        day=start_day,
        end_day=end_day if end_day > start_day else None,
        since_time=since_time,
        until_time=until_time,
        api_key=api_key_from_env(),
        bearer_token=bearer_from_env(),
        source=args.source,
        severity=args.severity,
        camera=args.camera,
        split_by_camera=args.split_by_camera,
        labels=_labels(args.label),
        zone=args.zone,
        min_score=args.min_score,
        max_clip_seconds=args.max_clip_seconds,
        max_clips=args.max_clips,
        max_size_mb=args.max_size_mb,
        trim_overlaps=args.trim_overlaps,
        pre_capture_seconds=args.pre_capture_seconds,
        snapshot_fallback=args.snapshot_fallback,
        snapshot_seconds=args.snapshot_seconds,
        out_dir=args.out,
        font_path=args.font,
        ffmpeg=args.ffmpeg,
        ffprobe=args.ffprobe,
        hwaccel=hwaccel,
        hwdecode=hwdecode,
        vaapi_device=vaapi_device,
        tz_name=args.tz,
        deliver_telegram=args.deliver_telegram,
        deliver_discord=args.deliver_discord,
        deliver_webhook=args.deliver_webhook,
        mqtt_broker=mqtt_broker,
        mqtt_topic=mqtt_topic,
        mqtt_retain=mqtt_retain,
        mqtt_ha_discovery=mqtt_ha_discovery,
    )

    if not args.plan:
        try:
            resolve_delivery_targets(
                cfg.deliver_telegram, cfg.deliver_discord, cfg.deliver_webhook, strict=True
            )
            resolve_mqtt_target(
                cfg.mqtt_broker,
                cfg.mqtt_topic,
                retain=cfg.mqtt_retain,
                ha_discovery=cfg.mqtt_ha_discovery,
            )
        except (DeliveryError, MqttError) as exc:
            print(f"error: {exc}", file=sys.stderr)
            return 1

    client = FrigateClient(cfg.base_url, cfg.api_key, cfg.bearer_token)
    try:
        if args.plan:
            plan = plan_recap(cfg, client)
            json.dump(plan, sys.stdout, indent=2, ensure_ascii=False)
            sys.stdout.write("\n")
            return 0
        render_recap(cfg, client, keep_work=args.keep_work)
        return 0
    except (FrigateAuthError, FrigateUnreachableError) as exc:
        print(str(exc), file=sys.stderr)
        return 2
    except (FrigateError, RenderError, CardsError, ProbeError, DeliveryError, MqttError) as exc:
        print(f"error: {exc}", file=sys.stderr)
        return 1
    except KeyboardInterrupt:
        print("interrupted", file=sys.stderr)
        return 130
    except Exception as exc:  # a cron job deserves a line, not a traceback
        if os.environ.get("FRIGATE_RECAP_DEBUG"):
            raise
        print(f"error: {type(exc).__name__}: {exc}", file=sys.stderr)
        return 1
    finally:
        client.close()


if __name__ == "__main__":
    sys.exit(main())
