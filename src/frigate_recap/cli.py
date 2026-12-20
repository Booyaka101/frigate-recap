"""Command line entry point."""
from __future__ import annotations

import argparse
import json
import math
import os
import sys
from datetime import date, timedelta

from . import __version__
from .cards import CardsError
from .config import (
    DEFAULT_MAX_CLIP_SECONDS,
    RecapConfig,
    VALID_SEVERITIES,
    VALID_SOURCES,
    api_key_from_env,
    base_url_from_env,
    bearer_from_env,
    parse_day,
    resolve_tz,
)
from .deliver import DeliveryError, resolve_delivery_targets
from .frigate import (
    FrigateAuthError,
    FrigateClient,
    FrigateError,
    FrigateUnreachableError,
)
from .normalize import ProbeError
from .render import RenderError, plan_recap, render_recap

EPILOG = """\
examples:
  frigate-recap --day 2026-10-04                      recap one day, all cameras
  frigate-recap --day 2026-10-04 --camera front_door --min-score 0.7
  frigate-recap --day 2026-10-04 --plan               preview the render as JSON
  frigate-recap --day 2026-12-19 --source review --severity alert --max-clips 20 \\
      --max-size-mb 45 --deliver-telegram --out /data

environment:
  FRIGATE_URL                 server address (same as --base-url; required)
  FRIGATE_API_KEY             sent as the x-api-key header (reverse-proxy auth)
  FRIGATE_TOKEN               sent as "Authorization: Bearer ..." (Frigate login JWT)
  FRIGATE_RECAP_FONT          TrueType font for the cards (same as --font)
  TELEGRAM_BOT_TOKEN          bot token for --deliver-telegram
  TELEGRAM_CHAT_ID            target chat id for --deliver-telegram
  TELEGRAM_API_BASE           optional Telegram Bot API base URL
  DISCORD_WEBHOOK_URL         webhook URL for --deliver-discord
  FRIGATE_RECAP_WEBHOOK_URL   fallback URL for --deliver-webhook
  FRIGATE_RECAP_WEBHOOK_TOKEN optional bearer token for --deliver-webhook

exit codes: 0 a recap was written, 1 an error, 2 auth failure or unreachable API
"""


def build_parser() -> argparse.ArgumentParser:
    parser = argparse.ArgumentParser(
        prog="frigate-recap",
        description="Turn one day of Frigate NVR events into a single digest MP4: "
                    "title card, every clip normalized to 1080p30 with a burned-in "
                    "lower third, 0.4s crossfades, and a stats end card.",
        epilog=EPILOG,
        formatter_class=argparse.RawDescriptionHelpFormatter,
    )
    parser.add_argument(
        "--day",
        metavar="YYYY-MM-DD",
        default=(date.today() - timedelta(days=1)).isoformat(),
        help="day to recap; events belong to the day they start in, local time "
             "(default: yesterday)",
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

    output = parser.add_argument_group("output")
    output.add_argument("--out", default=".", metavar="DIR",
                        help="directory for recap-<day>.mp4 and .json (default: current directory)")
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
        "--plan", action="store_true",
        help="print the render plan as JSON and exit; writes nothing, renders nothing",
    )
    output.add_argument(
        "--keep-work", action="store_true",
        help="keep the temporary render working directory (downloaded clips, cards, segments)",
    )

    delivery = parser.add_argument_group("delivery (opt-in, skipped under --plan)")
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

    base_url = args.base_url or base_url_from_env()
    if not base_url:
        print("error: FRIGATE_URL is not set and --base-url was not given "
              "(for example: --base-url http://frigate.lan:5000)", file=sys.stderr)
        return 1

    try:
        day = parse_day(args.day)
        resolve_tz(args.tz)
    except ValueError as exc:
        print(f"error: {exc}", file=sys.stderr)
        return 1

    cfg = RecapConfig(
        base_url=base_url,
        day=day,
        api_key=api_key_from_env(),
        bearer_token=bearer_from_env(),
        source=args.source,
        severity=args.severity,
        camera=args.camera,
        labels=_labels(args.label),
        zone=args.zone,
        min_score=args.min_score,
        max_clip_seconds=args.max_clip_seconds,
        max_clips=args.max_clips,
        max_size_mb=args.max_size_mb,
        out_dir=args.out,
        font_path=args.font,
        ffmpeg=args.ffmpeg,
        ffprobe=args.ffprobe,
        tz_name=args.tz,
        deliver_telegram=args.deliver_telegram,
        deliver_discord=args.deliver_discord,
        deliver_webhook=args.deliver_webhook,
    )

    if not args.plan:
        try:
            resolve_delivery_targets(
                cfg.deliver_telegram, cfg.deliver_discord, cfg.deliver_webhook, strict=True
            )
        except DeliveryError as exc:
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
    except (FrigateError, RenderError, CardsError, ProbeError, DeliveryError) as exc:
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
