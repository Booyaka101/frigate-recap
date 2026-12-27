"""Opt-in recap delivery over httpx (Telegram, Discord, and generic webhooks)."""
from __future__ import annotations

import json
import os
import time
from collections.abc import Mapping
from dataclasses import dataclass
from pathlib import Path
from urllib.parse import parse_qsl, unquote, urlsplit

import httpx

from .frigate import RETRY_ATTEMPTS, RETRY_BACKOFF_SECONDS, parse_retry_after

DEFAULT_TELEGRAM_API_BASE = "https://api.telegram.org"
TELEGRAM_CAPTION_LIMIT = 1024
DISCORD_CONTENT_LIMIT = 2000


class DeliveryError(Exception):
    """A one-line delivery failure."""


class DeliveryConfigError(DeliveryError):
    """Missing or invalid delivery configuration."""


@dataclass(frozen=True)
class DeliveryTarget:
    kind: str  # telegram | discord | webhook
    url: str
    label: str
    headers: tuple[tuple[str, str], ...] = ()
    chat_id: str | None = None
    secrets: tuple[str, ...] = ()


@dataclass(frozen=True)
class DeliveryResult:
    target: str
    ok: bool
    status_code: int | None
    bytes_sent: int
    error: str | None = None

    def to_dict(self) -> dict:
        return {
            "target": self.target,
            "ok": self.ok,
            "status_code": self.status_code,
            "bytes_sent": self.bytes_sent,
            "error": self.error,
        }


def _is_http_url(url: str) -> bool:
    parsed = urlsplit(url)
    return parsed.scheme in ("http", "https") and bool(parsed.hostname)


def redact_url(url: str) -> str:
    """Return only scheme://host[:port], stripping credentials, path and query."""
    parsed = urlsplit(url)
    if parsed.scheme and parsed.hostname:
        host = f"[{parsed.hostname}]" if ":" in parsed.hostname else parsed.hostname
        if parsed.port is not None:
            return f"{parsed.scheme}://{host}:{parsed.port}"
        return f"{parsed.scheme}://{host}"
    return "[REDACTED]"


def _url_secrets(url: str) -> tuple[str, ...]:
    if not url:
        return ()
    parsed = urlsplit(url)
    items: list[str] = [url]
    for part in (parsed.username, parsed.password, parsed.query, parsed.fragment):
        if part:
            items.append(part)
            decoded = unquote(part)
            if decoded and decoded != part:
                items.append(decoded)
    if parsed.query:
        for _key, value in parse_qsl(parsed.query, keep_blank_values=False):
            if len(value) >= 4:
                items.append(value)
    if parsed.path and parsed.path != "/":
        items.append(parsed.path)
        segments = [seg for seg in parsed.path.split("/") if seg]
        if "webhooks" in segments:
            idx = segments.index("webhooks")
            for seg in segments[idx + 2 :]:
                if len(seg) >= 4:
                    items.append(seg)
    return tuple(dict.fromkeys(items))


def redact_secrets(text: str, secrets: tuple[str, ...] | list[str]) -> str:
    """Replace any configured secret strings in text with [REDACTED]."""
    redacted = text
    for secret in sorted((s for s in secrets if s), key=len, reverse=True):
        redacted = redacted.replace(secret, "[REDACTED]")
    return redacted


def resolve_delivery_targets(
    deliver_telegram: bool = False,
    deliver_discord: bool = False,
    deliver_webhook: str | None = None,
    *,
    env: Mapping[str, str] | None = None,
    strict: bool = True,
) -> list[DeliveryTarget]:
    """Validate and construct configured delivery targets.

    When strict=True (render runs), missing env vars or invalid URLs raise
    DeliveryConfigError before any rendering work begins.
    When strict=False (--plan), returns redacted placeholders without failing.
    """
    source_env = os.environ if env is None else env
    targets: list[DeliveryTarget] = []

    if deliver_telegram:
        token = source_env.get("TELEGRAM_BOT_TOKEN", "").strip()
        chat_id = source_env.get("TELEGRAM_CHAT_ID", "").strip()
        api_base = (source_env.get("TELEGRAM_API_BASE", "").strip() or DEFAULT_TELEGRAM_API_BASE).rstrip("/")
        if strict:
            missing = []
            if not token:
                missing.append("TELEGRAM_BOT_TOKEN")
            if not chat_id:
                missing.append("TELEGRAM_CHAT_ID")
            if missing:
                raise DeliveryConfigError(
                    f"--deliver-telegram requires {' and '.join(missing)}"
                )
            if any(ch.isspace() or ch in "/?#" for ch in token):
                raise DeliveryConfigError("TELEGRAM_BOT_TOKEN contains invalid characters")
            if not _is_http_url(api_base):
                raise DeliveryConfigError("TELEGRAM_API_BASE must be an http(s) URL")
        label = f"telegram:{chat_id}" if chat_id else "telegram:<unconfigured>"
        url = f"{api_base}/bot{token}/sendVideo" if token else ""
        base_secrets = _url_secrets(url) + _url_secrets(api_base)
        extra_secrets = tuple(s for s in (f"bot{token}" if token else "", token) if s)
        secrets = tuple(dict.fromkeys(base_secrets + extra_secrets))
        targets.append(
            DeliveryTarget(
                kind="telegram",
                url=url,
                label=label,
                chat_id=chat_id or None,
                secrets=secrets,
            )
        )

    if deliver_discord:
        webhook_url = source_env.get("DISCORD_WEBHOOK_URL", "").strip()
        if strict:
            if not webhook_url:
                raise DeliveryConfigError("--deliver-discord requires DISCORD_WEBHOOK_URL")
            if not _is_http_url(webhook_url):
                raise DeliveryConfigError("DISCORD_WEBHOOK_URL must be an http(s) URL")
        label = redact_url(webhook_url) if webhook_url else "discord:<unconfigured>"
        targets.append(
            DeliveryTarget(
                kind="discord",
                url=webhook_url,
                label=label,
                secrets=_url_secrets(webhook_url),
            )
        )

    if deliver_webhook is not None:
        webhook_url = deliver_webhook.strip() or source_env.get("FRIGATE_RECAP_WEBHOOK_URL", "").strip()
        webhook_token = source_env.get("FRIGATE_RECAP_WEBHOOK_TOKEN", "").strip()
        if strict:
            if not webhook_url:
                raise DeliveryConfigError(
                    "--deliver-webhook requires a URL argument or FRIGATE_RECAP_WEBHOOK_URL"
                )
            if not _is_http_url(webhook_url):
                raise DeliveryConfigError("webhook URL must be an http(s) URL")
        label = redact_url(webhook_url) if webhook_url else "webhook:<unconfigured>"
        headers = (("Authorization", f"Bearer {webhook_token}"),) if webhook_token else ()
        token_secrets = (f"Bearer {webhook_token}", webhook_token) if webhook_token else ()
        secrets = tuple(dict.fromkeys(_url_secrets(webhook_url) + token_secrets))
        targets.append(
            DeliveryTarget(
                kind="webhook",
                url=webhook_url,
                label=label,
                headers=headers,
                secrets=secrets,
            )
        )

    return targets


def build_caption(manifest: dict) -> str:
    """Build a concise one-line day summary suitable for chat captions."""
    day = manifest.get("day") or "unknown"
    included = manifest.get("included") or []
    skipped = manifest.get("skipped") or []
    if not included:
        noun = "quiet period" if manifest.get("date_range") else "quiet day"
        return f"Frigate Recap {day}: {noun} (no events)"

    duration = (manifest.get("output") or {}).get("duration_seconds")
    per_camera = manifest.get("per_camera") or {}
    cameras = [
        f"{name} ({counts.get('included', 0)})"
        for name, counts in per_camera.items()
        if isinstance(counts, dict) and counts.get("included", 0) > 0
    ]

    parts = [f"Frigate Recap {day}: {len(included)} clip{'s' if len(included) != 1 else ''}"]
    if duration is not None:
        parts.append(f"({float(duration):.1f}s)")
    if cameras:
        shown = cameras[:5]
        if len(cameras) > 5:
            shown.append(f"+{len(cameras) - 5} more")
        parts.append("from " + ", ".join(shown))
    caption = " ".join(parts)
    if skipped:
        caption += f", {len(skipped)} skipped"
    return caption


def build_webhook_summary(manifest: dict) -> dict:
    """Build a secret-free summary object for generic webhook payloads."""
    summary = {
        "day": manifest.get("day"),
        "timezone": manifest.get("timezone"),
        "stats": manifest.get("stats"),
        "included_count": len(manifest.get("included") or []),
        "skipped_count": len(manifest.get("skipped") or []),
        "per_camera": manifest.get("per_camera") or {},
        "per_label": manifest.get("per_label") or {},
        "output": manifest.get("output") or {},
    }
    if manifest.get("date_range"):
        summary["date_range"] = manifest["date_range"]
    if manifest.get("encoder"):
        summary["encoder"] = manifest["encoder"]
    return summary


def _request_fields(target: DeliveryTarget, caption: str, manifest: dict) -> tuple[dict[str, str], str]:
    """Return (form data dict, multipart file field name) for a delivery target."""
    if target.kind == "telegram":
        return (
            {
                "chat_id": target.chat_id or "",
                "caption": caption[:TELEGRAM_CAPTION_LIMIT],
                "supports_streaming": "true",
            },
            "video",
        )
    if target.kind == "discord":
        return (
            {"payload_json": json.dumps({"content": caption[:DISCORD_CONTENT_LIMIT]})},
            "files[0]",
        )
    return (
        {
            "summary": caption,
            "manifest": json.dumps(build_webhook_summary(manifest)),
        },
        "file",
    )


def _check_response_error(target: DeliveryTarget, resp: httpx.Response) -> str | None:
    body = None
    try:
        parsed = resp.json()
        if isinstance(parsed, dict):
            body = parsed
    except ValueError:
        body = None

    if not (200 <= resp.status_code < 300):
        detail = None
        if body is not None:
            if target.kind == "telegram" and body.get("description"):
                detail = str(body["description"])
            elif target.kind == "discord" and body.get("message"):
                detail = str(body["message"])
        return f"HTTP {resp.status_code}: {detail}" if detail else f"HTTP {resp.status_code}"

    if target.kind == "telegram" and body is not None and body.get("ok") is False:
        desc = body.get("description") or "Telegram API returned ok=false"
        return str(desc)
    return None


def _deliver_one(
    client: httpx.Client,
    target: DeliveryTarget,
    video_path: Path,
    caption: str,
    manifest: dict,
    attempts: int,
    sleep,
) -> DeliveryResult:
    file_size = video_path.stat().st_size
    data, file_field = _request_fields(target, caption, manifest)
    headers = dict(target.headers)

    max_attempts = max(1, attempts)
    last_status: int | None = None
    last_error: str | None = None
    next_delay: float | None = None

    for attempt in range(max_attempts):
        if attempt:
            sleep(next_delay if next_delay is not None else RETRY_BACKOFF_SECONDS * attempt)
        next_delay = None
        try:
            with open(video_path, "rb") as fh:
                files = {file_field: (video_path.name, fh, "video/mp4")}
                resp = client.post(target.url, data=data, files=files, headers=headers)
        except httpx.HTTPError as exc:
            last_status = None
            last_error = redact_secrets(str(exc), target.secrets)
            continue

        last_status = resp.status_code
        if resp.status_code == 429 or resp.status_code >= 500:
            last_error = f"HTTP {resp.status_code}"
            if attempt + 1 < max_attempts:
                next_delay = parse_retry_after(resp.headers.get("retry-after"))
            continue

        err = _check_response_error(target, resp)
        if err is None:
            return DeliveryResult(
                target=target.label,
                ok=True,
                status_code=resp.status_code,
                bytes_sent=file_size,
                error=None,
            )
        return DeliveryResult(
            target=target.label,
            ok=False,
            status_code=resp.status_code,
            bytes_sent=0,
            error=redact_secrets(err, target.secrets),
        )

    return DeliveryResult(
        target=target.label,
        ok=False,
        status_code=last_status,
        bytes_sent=0,
        error=redact_secrets(last_error or "delivery failed", target.secrets),
    )


def deliver_recap(
    targets: list[DeliveryTarget],
    video_path: str | Path,
    manifest: dict,
    *,
    transport: httpx.BaseTransport | None = None,
    timeout: float = 120.0,
    attempts: int = RETRY_ATTEMPTS,
    sleep=time.sleep,
    trust_env: bool = True,
    log=print,
) -> list[DeliveryResult]:
    """Deliver a rendered recap MP4 to every configured target."""
    if not targets:
        return []

    path = Path(video_path)
    caption = build_caption(manifest)
    results: list[DeliveryResult] = []

    with httpx.Client(
        timeout=timeout,
        transport=transport,
        trust_env=trust_env,
        follow_redirects=True,
    ) as client:
        for target in targets:
            result = _deliver_one(client, target, path, caption, manifest, attempts, sleep)
            results.append(result)
            if result.ok:
                log(
                    f"delivered to {result.target} "
                    f"(HTTP {result.status_code}, {result.bytes_sent} bytes)"
                )
            else:
                log(f"delivery failed for {result.target}: {result.error}")

    return results
