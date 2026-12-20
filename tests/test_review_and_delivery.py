"""Offline tests for Review API, GenAI lower thirds, budgets, and delivery."""
from __future__ import annotations

import json
from datetime import date, datetime

import httpx
import pytest
from fastapi import FastAPI, Request
from fastapi.responses import JSONResponse, Response

from frigate_recap import frigate as frigate_mod
from frigate_recap.config import (
    AUDIO_BITRATE_BPS,
    MAX_VIDEO_BITRATE_BPS,
    MIN_VIDEO_BITRATE_BPS,
    RecapConfig,
    day_window,
)
from frigate_recap.deliver import (
    DeliveryConfigError,
    DeliveryError,
    deliver_recap,
    redact_secrets,
    redact_url,
    resolve_delivery_targets,
)
from frigate_recap.frigate import (
    FrigateClient,
    RecapEvent,
    SKIP_MAX_CLIPS,
    SKIP_SEVERITY_FILTER,
    apply_max_clips,
    parse_retry_after,
    select_events,
)
from frigate_recap.normalize import compute_video_bitrate
from frigate_recap.render import (
    drawtext_filter,
    escape_drawtext,
    final_command,
    lower_third,
    plan_recap,
    render_recap,
    sanitize_caption,
)
from tests.conftest import requires_ffmpeg, run_cli

REVIEW_DAY = date(2026, 12, 19)
REVIEW_WINDOW = day_window(REVIEW_DAY)


def _ts(hour: int, minute: int, second: int = 0, day: date = REVIEW_DAY) -> float:
    return datetime(day.year, day.month, day.day, hour, minute, second).timestamp()


def _review_item(
    item_id: str,
    camera: str = "front_door",
    severity: str = "alert",
    start: float | None = None,
    duration: float | None = 8.0,
    *,
    objects: list[str] | None = None,
    zones: list[str] | None = None,
    title: str | None = None,
    description: str | None = None,
    sub_labels: list[str] | None = None,
    score: float | None = None,
) -> dict:
    start_ts = _ts(7, 19, 0) if start is None else start
    end_ts = None if duration is None else start_ts + duration
    data: dict = {
        "objects": ["person"] if objects is None else objects,
        "zones": [] if zones is None else zones,
        "sub_labels": [] if sub_labels is None else sub_labels,
    }
    if title is not None:
        data["metadata"] = {"title": title}
    if description is not None:
        data["description"] = description
    if score is not None:
        data["score"] = score
    return {
        "id": item_id,
        "camera": camera,
        "severity": severity,
        "start_time": start_ts,
        "end_time": end_ts,
        "thumb_path": f"/media/frigate/clips/review/{item_id}.webp",
        "data": data,
    }


def _make_client(handler, **over) -> FrigateClient:
    defaults = dict(
        transport=httpx.MockTransport(handler),
        attempts=3,
        sleep=lambda _s: None,
        trust_env=False,
    )
    defaults.update(over)
    return FrigateClient("http://frigate.test", **defaults)


def _json_resp(payload, status: int = 200, headers: dict | None = None) -> httpx.Response:
    return httpx.Response(
        status,
        json=payload,
        headers=headers or {},
        request=httpx.Request("GET", "http://frigate.test"),
    )


@pytest.fixture(autouse=True)
def _clean_delivery_env(monkeypatch):
    for var in (
        "FRIGATE_URL",
        "FRIGATE_API_KEY",
        "FRIGATE_TOKEN",
        "TELEGRAM_BOT_TOKEN",
        "TELEGRAM_CHAT_ID",
        "TELEGRAM_API_BASE",
        "DISCORD_WEBHOOK_URL",
        "FRIGATE_RECAP_WEBHOOK_URL",
        "FRIGATE_RECAP_WEBHOOK_TOKEN",
    ):
        monkeypatch.delenv(var, raising=False)


class TestReviewApiAndMetadata:
    def test_reviews_query_params_and_severity_all_omitted(self):
        seen_params: list[dict[str, str]] = []

        def handler(request: httpx.Request) -> httpx.Response:
            seen_params.append(dict(request.url.params))
            return _json_resp([])

        client = _make_client(handler)
        after, before = REVIEW_WINDOW
        client.reviews(after, before, camera="front_door", labels=("person", "car"), severity="alert")
        client.reviews(after, before, severity="all")
        client.close()

        assert seen_params[0]["cameras"] == "front_door"
        assert seen_params[0]["labels"] == "person,car"
        assert seen_params[0]["severity"] == "alert"
        assert int(seen_params[0]["limit"]) == frigate_mod.PAGE_SIZE
        assert "severity" not in seen_params[1]

    def test_reviews_pagination_across_multiple_pages(self, monkeypatch):
        monkeypatch.setattr(frigate_mod, "PAGE_SIZE", 2)
        items = [
            _review_item("rev-3", start=_ts(12, 0), duration=6.0),
            _review_item("rev-2", start=_ts(10, 0), duration=5.0),
            _review_item("rev-1", start=_ts(8, 0), duration=7.0),
        ]

        def handler(request: httpx.Request) -> httpx.Response:
            before = float(request.url.params["before"])
            after = float(request.url.params["after"])
            limit = int(request.url.params["limit"])
            matched = [i for i in items if after < i["start_time"] < before]
            matched.sort(key=lambda i: i["start_time"], reverse=True)
            return _json_resp(matched[:limit])

        client = _make_client(handler)
        got, note = client.reviews(*REVIEW_WINDOW, severity="alert")
        client.close()

        assert [i["id"] for i in got] == ["rev-3", "rev-2", "rev-1"]
        assert note is None

    def test_reviews_detects_ignored_before_cursor(self, monkeypatch):
        monkeypatch.setattr(frigate_mod, "PAGE_SIZE", 2)
        items = [
            _review_item("rev-2", start=_ts(10, 0)),
            _review_item("rev-1", start=_ts(8, 0)),
        ]

        client = _make_client(lambda _req: _json_resp(items))
        got, note = client.reviews(*REVIEW_WINDOW)
        client.close()

        assert len(got) == 2
        assert note and "capped" in note

    def test_from_review_and_legacy_event_metadata_parsing(self):
        raw_review = _review_item(
            "rev-1",
            camera="front_door",
            severity="alert",
            start=_ts(7, 19),
            duration=11.5,
            objects=["person", "package"],
            zones=["porch"],
            title="Delivery driver drops package",
            description="A courier walks up to the porch",
            sub_labels=["UPS", "FedEx"],
            score=0.93,
        )
        ev = RecapEvent.from_review(raw_review)
        assert ev.source == "review"
        assert ev.severity == "alert"
        assert ev.label == "person"
        assert ev.objects == ("person", "package")
        assert ev.zones == ("porch",)
        assert ev.title == "Delivery driver drops package"
        assert ev.description == "A courier walks up to the porch"
        assert ev.sub_labels == ("UPS", "FedEx")
        assert ev.score == 0.93
        assert ev.has_clip is True

        raw_legacy = {
            "id": "evt-1",
            "camera": "front_door",
            "label": "person",
            "zones": ["porch"],
            "start_time": _ts(7, 20),
            "end_time": _ts(7, 20, 8),
            "has_clip": True,
            "has_snapshot": True,
            "sub_label": ["Postal Carrier", 0.89],
            "description": "Mail carrier placed letters in mailbox",
            "data": {"score": 0.91},
        }
        legacy = RecapEvent.from_api(raw_legacy)
        assert legacy.source == "events"
        assert legacy.description == "Mail carrier placed letters in mailbox"
        assert legacy.sub_labels == ("Postal Carrier",)

    def test_select_events_review_filtering(self):
        raw = [
            _review_item("r-alert", camera="front_door", severity="alert", objects=["person", "dog"], zones=["porch"]),
            _review_item("r-detect", camera="front_door", severity="detection", objects=["car"], zones=["street"]),
            _review_item("r-other-cam", camera="backyard", severity="alert", objects=["dog"], zones=["lawn"]),
            _review_item("r-live", camera="front_door", severity="alert", duration=None),
        ]

        included, skipped = select_events(
            raw, REVIEW_WINDOW, labels=("dog",), source="review", severity="alert"
        )
        assert [e.id for e in included] == ["r-alert", "r-other-cam"]
        reasons = {s.event.id: s.reason for s in skipped}
        assert reasons["r-detect"] == SKIP_SEVERITY_FILTER

        all_sev, _ = select_events(raw, REVIEW_WINDOW, source="review", severity="all")
        assert {e.id for e in all_sev} == {"r-alert", "r-detect", "r-other-cam"}

    def test_review_clip_openapi_probe_and_fallback_and_retries(self, tmp_path):
        seen_paths: list[str] = []
        seen_headers: list[dict[str, str]] = []
        calls = {"clip": 0}

        def handler_with_openapi(request: httpx.Request) -> httpx.Response:
            seen_paths.append(request.url.path)
            if request.url.path == "/api/openapi.json":
                return httpx.Response(
                    200,
                    json={"paths": {"/{camera_name}/start/{start_ts}/end/{end_ts}/clip.mp4": {"get": {}}}},
                    headers={"content-type": "application/json"},
                    request=request,
                )
            seen_headers.append(dict(request.headers))
            calls["clip"] += 1
            if calls["clip"] == 1:
                return httpx.Response(429, headers={"retry-after": "0"}, request=request)
            if calls["clip"] == 2:
                return httpx.Response(503, request=request)
            return httpx.Response(
                200,
                content=b"review-mp4",
                headers={"content-length": "10"},
                request=request,
            )

        client = _make_client(handler_with_openapi)
        dest = tmp_path / "rev.mp4"
        assert client.download_review_clip("front_door", 1700000000.0, 1700000010.5, str(dest)) is True
        client.close()

        assert dest.read_bytes() == b"review-mp4"
        assert "/api/front_door/start/1700000000/end/1700000010.5/clip.mp4" in seen_paths
        assert seen_headers[0].get("accept-encoding") == "identity"
        assert calls["clip"] == 3

        # Fallback when OpenAPI is absent
        fallback_client = _make_client(lambda req: httpx.Response(404, request=req))
        url = fallback_client.review_clip_url("side yard", 1700000100.0, 1700000112.0)
        fallback_client.close()
        assert url == "/api/side%20yard/start/1700000100/end/1700000112/clip.mp4"

    def test_cli_rejects_severity_with_events_source(self):
        code, _out, err = run_cli([
            "--day", REVIEW_DAY.isoformat(),
            "--base-url", "http://127.0.0.1:1",
            "--severity", "alert",
        ])
        assert code == 1
        assert "--severity can only be used with --source review" in err


class TestGenAiLowerThirdAndEscaping:
    def test_lower_third_prefers_title_then_description_then_sub_labels(self):
        base_kwargs = dict(
            id="1",
            camera="front_door",
            label="person",
            zones=(),
            start_time=_ts(7, 19),
            end_time=_ts(7, 19, 10),
            has_clip=True,
            has_snapshot=True,
            score=0.9,
        )
        with_title = RecapEvent(
            **base_kwargs,
            title="Delivery driver drops package",
            description="Longer description",
            sub_labels=("UPS",),
        )
        assert lower_third(with_title) == "07:19 front_door - person | Delivery driver drops package"

        with_desc = RecapEvent(**base_kwargs, description="Mail carrier\nwalks up\tporch")
        assert lower_third(with_desc) == "07:19 front_door - person | Mail carrier walks up porch"

        with_sub = RecapEvent(**base_kwargs, sub_labels=("UPS", "Delivery"))
        assert lower_third(with_sub) == "07:19 front_door - person | UPS, Delivery"

        plain = RecapEvent(**base_kwargs)
        assert lower_third(plain) == "07:19 front_door - person"

    def test_caption_sanitizes_control_chars_and_truncates_to_60(self):
        raw = "Line1\r\nLine2\t\x07 " + ("a" * 80)
        cleaned = sanitize_caption(raw)
        assert "\n" not in cleaned
        assert "\r" not in cleaned
        assert "\t" not in cleaned
        assert "\x07" not in cleaned
        assert len(cleaned) <= 60
        assert cleaned.endswith("...")

    def test_escape_drawtext_specials_and_expansion_none(self):
        raw = r"Driver's 100% ok: C:\porch %{pts}"
        escaped = escape_drawtext(raw)
        assert escaped == r"Driver\'s 100\% ok\: C\:\\porch \%{pts}"

        event = RecapEvent(
            id="1",
            camera="front_door",
            label="person",
            zones=(),
            start_time=_ts(7, 19),
            end_time=_ts(7, 19, 5),
            has_clip=True,
            has_snapshot=True,
            score=0.9,
            title=raw,
        )
        escaped_third = lower_third(event, escape=True)
        assert r"\:" in escaped_third
        assert r"\'" in escaped_third
        assert r"\%" in escaped_third
        assert r"\\" in escaped_third

        filt = drawtext_filter("/fonts/a.ttf", "/tmp/lower.txt")
        assert "expansion=none" in filt

    @requires_ffmpeg
    def test_drawtext_filter_renders_special_chars_with_ffmpeg(self, tmp_path):
        import subprocess
        from frigate_recap import cards
        from frigate_recap.normalize import normalize_command

        font = cards.resolve_font()
        if font is None:
            pytest.skip("no TrueType font available")

        src = tmp_path / "src.mp4"
        dst = tmp_path / "out.mp4"
        textfile = tmp_path / "lower.txt"
        subprocess.run(
            [
                "ffmpeg", "-y", "-nostdin", "-v", "error",
                "-f", "lavfi", "-i", "color=c=black:s=640x360:r=30:d=1",
                "-c:v", "libx264", "-pix_fmt", "yuv420p", str(src),
            ],
            check=True,
            capture_output=True,
        )
        event = RecapEvent(
            id="sp1",
            camera="front_door",
            label="person",
            zones=(),
            start_time=_ts(7, 19),
            end_time=_ts(7, 19, 5),
            has_clip=True,
            has_snapshot=True,
            score=0.9,
            title=r"Driver's 100% on-time: C:\porch %{pts} \n next",
        )
        textfile.write_text(lower_third(event), encoding="utf-8", newline="\n")
        extra = drawtext_filter(font, str(textfile))
        proc = subprocess.run(
            normalize_command("ffmpeg", str(src), str(dst), 1.0, False, extra),
            capture_output=True,
            text=True,
        )
        assert proc.returncode == 0, proc.stderr
        assert dst.is_file() and dst.stat().st_size > 0


class TestMaxClipsAndBitrateBudget:
    def test_max_clips_ranks_by_alert_score_duration_and_restores_order(self):
        # Chronological input: t=1..5
        e1_det_high = RecapEvent("e1", "c1", "car", (), _ts(8, 0), _ts(8, 0, 20), True, True, 0.99, "review", "detection")
        e2_alert_low = RecapEvent("e2", "c1", "person", (), _ts(9, 0), _ts(9, 0, 4), True, True, 0.50, "review", "alert")
        e3_alert_high = RecapEvent("e3", "c1", "person", (), _ts(10, 0), _ts(10, 0, 5), True, True, 0.95, "review", "alert")
        e4_det_med = RecapEvent("e4", "c1", "cat", (), _ts(11, 0), _ts(11, 0, 10), True, True, 0.80, "review", "detection")
        e5_alert_long = RecapEvent("e5", "c1", "person", (), _ts(7, 0), _ts(7, 0, 12), True, True, 0.50, "review", "alert")

        kept, dropped = apply_max_clips(
            [e1_det_high, e2_alert_low, e3_alert_high, e4_det_med, e5_alert_long],
            max_clips=3,
        )
        # Top 3 should be all three alerts: e3 (alert, 0.95), e5 (alert, 0.50, 12s), e2 (alert, 0.50, 4s)
        # Restored to chronological order: e5 (07:00), e2 (09:00), e3 (10:00)
        assert [e.id for e in kept] == ["e5", "e2", "e3"]
        assert [s.event.id for s in dropped] == ["e1", "e4"]
        assert all(s.reason == SKIP_MAX_CLIPS for s in dropped)
        assert SKIP_MAX_CLIPS == "exceeded --max-clips budget"

    def test_max_clips_select_events_integration(self):
        raw = [
            _review_item("r-early-det", start=_ts(7, 0), duration=15.0, severity="detection", score=0.9),
            _review_item("r-mid-alert", start=_ts(9, 0), duration=6.0, severity="alert", score=0.8),
            _review_item("r-late-alert", start=_ts(11, 0), duration=12.0, severity="alert", score=0.8),
        ]
        included, skipped = select_events(
            raw, REVIEW_WINDOW, source="review", severity="all", max_clips=2
        )
        assert [e.id for e in included] == ["r-mid-alert", "r-late-alert"]
        assert [(s.event.id, s.reason) for s in skipped] == [
            ("r-early-det", "exceeded --max-clips budget")
        ]

    def test_max_size_mb_bitrate_math_and_floor_warning(self):
        # 45 MB over 200 seconds
        expected_bps = int((45.0 * 8 * 1024 * 1024 * 0.92) / 200.0 - AUDIO_BITRATE_BPS)
        bps, warning = compute_video_bitrate(45.0, 200.0)
        assert bps == expected_bps
        assert warning is None

        # Tiny size budget hits the 250 kbps floor + warning
        floor_bps, floor_warning = compute_video_bitrate(1.0, 600.0)
        assert floor_bps == MIN_VIDEO_BITRATE_BPS
        assert floor_warning is not None
        assert "250 kbps" in floor_warning

        # final_command passes -b:v, -maxrate (1.5x), -bufsize (2x) and drops -crf
        cmd = final_command("ffmpeg", ["a.mp4", "b.mp4"], "graph", "out.mp4", video_bitrate_bps=1_000_000)
        assert "-crf" not in cmd
        assert cmd[cmd.index("-b:v") + 1] == "1000k"
        assert cmd[cmd.index("-maxrate") + 1] == "1500k"
        assert cmd[cmd.index("-bufsize") + 1] == "2000k"

        default_cmd = final_command("ffmpeg", ["a.mp4", "b.mp4"], "graph", "out.mp4")
        assert "-crf" in default_cmd
        assert "-b:v" not in default_cmd

    def test_cli_rejects_non_positive_budgets(self):
        code, _out, err = run_cli([
            "--day", REVIEW_DAY.isoformat(), "--base-url", "http://127.0.0.1:1", "--max-clips", "0"
        ])
        assert code == 1
        assert "--max-clips" in err

        code, _out, err = run_cli([
            "--day", REVIEW_DAY.isoformat(), "--base-url", "http://127.0.0.1:1", "--max-size-mb", "-5"
        ])
        assert code == 1
        assert "--max-size-mb" in err


class TestDeliveryAndRedaction:
    def _sample_manifest(self) -> dict:
        return {
            "day": "2026-12-19",
            "timezone": "UTC",
            "stats": {"events": 2, "cameras": 1, "source": "review"},
            "included": [
                {"id": "r1", "camera": "front_door", "label": "person"},
                {"id": "r2", "camera": "front_door", "label": "person"},
            ],
            "skipped": [{"id": "r3", "camera": "driveway", "label": "car", "reason": SKIP_MAX_CLIPS}],
            "per_camera": {"front_door": {"included": 2, "skipped": 0}},
            "per_label": {"person": 2},
            "output": {"file": "recap-2026-12-19.mp4", "duration_seconds": 18.4},
        }

    def test_telegram_discord_webhook_payloads_and_redaction(self, tmp_path):
        video = tmp_path / "recap-2026-12-19.mp4"
        video.write_bytes(b"\x00\x00\x00\x18ftypmp42fake-video-bytes")
        manifest = self._sample_manifest()

        bot_token = "999999:SUPER_SECRET_BOT_TOKEN"
        discord_secret = "DISCORD_SECRET_PART_98765"
        webhook_token = "BEARER_SECRET_XYZ"
        webhook_url = "https://ntfy.example.org:8443/private-topic?key=secret99"

        env = {
            "TELEGRAM_BOT_TOKEN": bot_token,
            "TELEGRAM_CHAT_ID": "-1001234567890",
            "TELEGRAM_API_BASE": "https://tg-proxy.example.com",
            "DISCORD_WEBHOOK_URL": f"https://discord.com/api/webhooks/111222/{discord_secret}",
            "FRIGATE_RECAP_WEBHOOK_TOKEN": webhook_token,
        }
        targets = resolve_delivery_targets(
            deliver_telegram=True,
            deliver_discord=True,
            deliver_webhook=webhook_url,
            env=env,
            strict=True,
        )

        captured: list[tuple[str, dict[str, str], bytes]] = []

        def handler(request: httpx.Request) -> httpx.Response:
            captured.append((str(request.url), dict(request.headers), request.read()))
            if "sendVideo" in str(request.url):
                return httpx.Response(200, json={"ok": True, "result": {"message_id": 42}}, request=request)
            if "discord.com" in str(request.url):
                return httpx.Response(204, request=request)
            return httpx.Response(200, json={"received": True}, request=request)

        logs: list[str] = []
        results = deliver_recap(
            targets,
            video,
            manifest,
            transport=httpx.MockTransport(handler),
            sleep=lambda _s: None,
            trust_env=False,
            log=logs.append,
        )

        assert len(results) == 3
        assert all(r.ok for r in results)
        assert [r.target for r in results] == [
            "telegram:-1001234567890",
            "https://discord.com",
            "https://ntfy.example.org:8443",
        ]
        assert all(r.bytes_sent == video.stat().st_size for r in results)

        # Verify Telegram multipart request
        tg_url, _tg_hdrs, tg_body = captured[0]
        assert tg_url == f"https://tg-proxy.example.com/bot{bot_token}/sendVideo"
        assert b'name="chat_id"' in tg_body and b"-1001234567890" in tg_body
        assert b'name="supports_streaming"' in tg_body and b"true" in tg_body
        assert b'name="video"' in tg_body and b"fake-video-bytes" in tg_body
        assert b"Frigate Recap 2026-12-19: 2 clips (18.4s)" in tg_body

        # Verify Discord multipart request
        dc_url, _dc_hdrs, dc_body = captured[1]
        assert discord_secret in dc_url
        assert b'name="payload_json"' in dc_body
        assert b"Frigate Recap 2026-12-19" in dc_body
        assert b'name="files[0]"' in dc_body and b"fake-video-bytes" in dc_body

        # Verify generic Webhook request + Bearer header + manifest summary
        wh_url, wh_hdrs, wh_body = captured[2]
        assert wh_url == webhook_url
        assert wh_hdrs.get("authorization") == f"Bearer {webhook_token}"
        assert b'name="manifest"' in wh_body and b'"included_count": 2' in wh_body
        assert b'name="file"' in wh_body and b"fake-video-bytes" in wh_body

        # Verify NO secret leaks into logs or serialized results
        dumped = json.dumps([r.to_dict() for r in results]) + "\n" + "\n".join(logs)
        for secret in (bot_token, discord_secret, webhook_token, "private-topic", "secret99"):
            assert secret not in dumped

    def test_telegram_ok_false_is_treated_as_failure_without_retry(self, tmp_path):
        video = tmp_path / "recap.mp4"
        video.write_bytes(b"mp4")
        calls = {"n": 0}

        def handler(request: httpx.Request) -> httpx.Response:
            calls["n"] += 1
            return httpx.Response(
                200,
                json={"ok": False, "description": "Bad Request: chat not found"},
                request=request,
            )

        targets = resolve_delivery_targets(
            deliver_telegram=True,
            env={"TELEGRAM_BOT_TOKEN": "123:ABC", "TELEGRAM_CHAT_ID": "99"},
            strict=True,
        )
        results = deliver_recap(
            targets,
            video,
            self._sample_manifest(),
            transport=httpx.MockTransport(handler),
            attempts=3,
            sleep=lambda _s: None,
            trust_env=False,
            log=lambda _m: None,
        )
        assert calls["n"] == 1
        assert results[0].ok is False
        assert results[0].bytes_sent == 0
        assert "chat not found" in (results[0].error or "")

    def test_delivery_retries_429_and_5xx_and_rewinds_file(self, tmp_path):
        video = tmp_path / "recap-2026-12-19.mp4"
        payload = b"0123456789" * 50
        video.write_bytes(payload)

        targets = resolve_delivery_targets(
            deliver_webhook="https://hook.example.com/upload",
            env={},
            strict=True,
        )
        attempts_seen: list[bytes] = []
        sleeps: list[float] = []

        def handler(request: httpx.Request) -> httpx.Response:
            attempts_seen.append(request.read())
            if len(attempts_seen) == 1:
                return httpx.Response(429, headers={"retry-after": "2"}, request=request)
            if len(attempts_seen) == 2:
                return httpx.Response(502, request=request)
            return httpx.Response(200, request=request)

        results = deliver_recap(
            targets,
            video,
            self._sample_manifest(),
            transport=httpx.MockTransport(handler),
            attempts=3,
            sleep=sleeps.append,
            trust_env=False,
            log=lambda _m: None,
        )

        assert results[0].ok is True
        assert results[0].status_code == 200
        assert len(attempts_seen) == 3
        # Every retry must send the complete video bytes, never an exhausted stream
        assert all(payload in body for body in attempts_seen)
        # Attempt 1 sleeps Retry-After (2.0s) instead of double-sleeping; attempt 2 uses backoff (2.0s)
        assert sleeps == [2.0, 2.0]

    def test_delivery_redacts_secrets_in_network_errors(self, tmp_path):
        video = tmp_path / "recap.mp4"
        video.write_bytes(b"mp4")
        secret_token = "12345:LEAK_CHECK_TOKEN"
        targets = resolve_delivery_targets(
            deliver_telegram=True,
            env={"TELEGRAM_BOT_TOKEN": secret_token, "TELEGRAM_CHAT_ID": "42"},
            strict=True,
        )

        def handler(request: httpx.Request) -> httpx.Response:
            raise httpx.ConnectError(f"failed connecting to {request.url}", request=request)

        results = deliver_recap(
            targets,
            video,
            self._sample_manifest(),
            transport=httpx.MockTransport(handler),
            attempts=1,
            sleep=lambda _s: None,
            trust_env=False,
            log=lambda _m: None,
        )

        assert results[0].ok is False
        assert results[0].target == "telegram:42"
        assert results[0].error is not None
        assert secret_token not in results[0].error
        assert "[REDACTED]" in results[0].error

    def test_redact_url_and_secrets_helpers(self):
        assert redact_url("https://user:pw@example.com:8443/hook/secret?a=1") == "https://example.com:8443"
        assert redact_url("https://discord.com/api/webhooks/1/abc") == "https://discord.com"
        assert redact_secrets("tok=abc123", ("abc123",)) == "tok=[REDACTED]"
        assert parse_retry_after("5") == 5.0
        assert parse_retry_after("999") == 30.0
        assert parse_retry_after("-3") == 0.0
        assert parse_retry_after("nan") is None
        assert parse_retry_after("inf") is None
        assert parse_retry_after("not-a-number") is None

    def test_plan_skips_delivery_even_when_env_unset_and_cli_webhook_env_flag(self, monkeypatch, tmp_path):
        from frigate_recap.cli import build_parser

        # --deliver-webhook without explicit URL parses as "" (enables env lookup)
        parsed = build_parser().parse_args(["--deliver-webhook", "--out", str(tmp_path)])
        assert parsed.deliver_webhook == ""
        monkeypatch.setenv("FRIGATE_RECAP_WEBHOOK_URL", "https://ntfy.example.com/secret-topic")
        targets = resolve_delivery_targets(deliver_webhook=parsed.deliver_webhook, strict=True)
        assert targets[0].label == "https://ntfy.example.com"

        # --plan with --deliver-telegram and unset env vars succeeds without raising or sending
        cfg = RecapConfig(
            base_url="http://frigate.test",
            day=REVIEW_DAY,
            source="review",
            severity="alert",
            out_dir=str(tmp_path),
            deliver_telegram=True,
        )
        client = _make_client(lambda _req: _json_resp([]))
        plan = plan_recap(cfg, client)
        client.close()
        assert plan["delivery_targets"] == ["telegram:<unconfigured>"]

    def test_missing_env_preflight_errors(self):
        with pytest.raises(DeliveryConfigError, match="TELEGRAM_BOT_TOKEN"):
            resolve_delivery_targets(deliver_telegram=True, env={}, strict=True)

        with pytest.raises(DeliveryConfigError, match="TELEGRAM_CHAT_ID"):
            resolve_delivery_targets(
                deliver_telegram=True, env={"TELEGRAM_BOT_TOKEN": "tok"}, strict=True
            )

        with pytest.raises(DeliveryConfigError, match="DISCORD_WEBHOOK_URL"):
            resolve_delivery_targets(deliver_discord=True, env={}, strict=True)

        with pytest.raises(DeliveryConfigError, match="FRIGATE_RECAP_WEBHOOK_URL"):
            resolve_delivery_targets(deliver_webhook="", env={}, strict=True)

        # CLI exits 1 before contacting Frigate when required delivery env vars are missing
        code, _out, err = run_cli([
            "--day", REVIEW_DAY.isoformat(),
            "--base-url", "http://127.0.0.1:1",
            "--deliver-telegram",
        ])
        assert code == 1
        assert "TELEGRAM_BOT_TOKEN" in err

    def test_worked_example_plan_with_review_budgets_and_redacted_delivery(self, monkeypatch, tmp_path):
        monkeypatch.setenv("TELEGRAM_BOT_TOKEN", "777777:SECRET_PLAN_TOKEN")
        monkeypatch.setenv("TELEGRAM_CHAT_ID", "555111")
        items = [
            _review_item(
                "rev-01",
                camera="front_door",
                severity="alert",
                start=_ts(7, 19),
                duration=9.0,
                objects=["person"],
                title="Delivery driver drops package",
                score=0.94,
            ),
            _review_item(
                "rev-02",
                camera="driveway",
                severity="alert",
                start=_ts(8, 30),
                duration=12.0,
                objects=["car"],
                description="White van backs into driveway",
                score=0.88,
            ),
        ]

        def handler(request: httpx.Request) -> httpx.Response:
            if request.url.path == "/api/review":
                before = float(request.url.params["before"])
                after = float(request.url.params["after"])
                page = [i for i in items if after < i["start_time"] < before]
                return _json_resp(page)
            return httpx.Response(404, request=request)

        cfg = RecapConfig(
            base_url="http://frigate.test",
            day=REVIEW_DAY,
            source="review",
            severity="alert",
            max_clips=20,
            max_size_mb=45.0,
            out_dir=str(tmp_path),
            deliver_telegram=True,
        )
        client = _make_client(handler)
        plan = plan_recap(cfg, client)
        client.close()

        assert plan["filters"]["source"] == "review"
        assert plan["filters"]["severity"] == "alert"
        assert plan["filters"]["max_clips"] == 20
        assert plan["filters"]["max_size_mb"] == 45.0
        assert plan["delivery_targets"] == ["telegram:555111"]
        assert "SECRET_PLAN_TOKEN" not in json.dumps(plan)
        thirds = [s["lower_third"] for s in plan["segments"] if s["kind"] == "clip"]
        assert thirds == [
            "07:19 front_door - person | Delivery driver drops package",
            "08:30 driveway - car | White van backs into driveway",
        ]
        assert "-b:v" in plan["commands"][-1]
        assert "-maxrate" in plan["commands"][-1]
        assert "-bufsize" in plan["commands"][-1]

    @requires_ffmpeg
    def test_delivery_failure_keeps_mp4_writes_manifest_and_raises(self, monkeypatch, tmp_path):
        monkeypatch.setenv("TELEGRAM_BOT_TOKEN", "12345:KEEP_MP4_SECRET")
        monkeypatch.setenv("TELEGRAM_CHAT_ID", "999")

        frigate_client = _make_client(lambda _req: _json_resp([]))
        fail_transport = httpx.MockTransport(
            lambda req: httpx.Response(500, text="upstream down", request=req)
        )
        cfg = RecapConfig(
            base_url="http://frigate.test",
            day=REVIEW_DAY,
            source="review",
            severity="alert",
            out_dir=str(tmp_path),
            deliver_telegram=True,
        )

        with pytest.raises(DeliveryError, match="telegram:999"):
            render_recap(cfg, frigate_client, log=lambda _m: None, delivery_transport=fail_transport)
        frigate_client.close()

        # MP4 must still be kept on disk and manifest must record delivery failure without leaking secrets
        mp4 = tmp_path / f"recap-{REVIEW_DAY.isoformat()}.mp4"
        manifest_path = tmp_path / f"recap-{REVIEW_DAY.isoformat()}.json"
        assert mp4.is_file() and mp4.stat().st_size > 0
        assert manifest_path.is_file()
        raw_manifest = manifest_path.read_text(encoding="utf-8")
        assert "KEEP_MP4_SECRET" not in raw_manifest
        manifest = json.loads(raw_manifest)
        assert manifest["delivery"] == [
            {
                "target": "telegram:999",
                "ok": False,
                "status_code": 500,
                "bytes_sent": 0,
                "error": "HTTP 500",
            }
        ]


class TestReviewCleanHardening:
    def test_from_review_supports_metadata_short_summary_and_null_has_clip(self):
        raw = {
            "id": "rev-genai-1",
            "camera": "front_door",
            "severity": "alert",
            "start_time": _ts(9, 15),
            "end_time": _ts(9, 15, 10),
            "has_clip": None,
            "data": {
                "objects": ["person"],
                "zones": ["porch"],
                "metadata": {
                    "shortSummary": "Courier leaves a cardboard box by the door",
                },
            },
        }
        ev = RecapEvent.from_review(raw)
        assert ev.has_clip is True
        assert ev.description == "Courier leaves a cardboard box by the door"
        assert lower_third(ev) == "09:15 front_door - person | Courier leaves a cardboard box by the door"

    def test_concurrent_openapi_probe_runs_only_once(self):
        from concurrent.futures import ThreadPoolExecutor

        probe_count = {"n": 0}

        def handler(request: httpx.Request) -> httpx.Response:
            if request.url.path == "/api/openapi.json":
                probe_count["n"] += 1
                return httpx.Response(
                    200,
                    json={"paths": {"/{camera_name}/start/{start_ts}/end/{end_ts}/clip.mp4": {}}},
                    headers={"content-type": "application/json"},
                    request=request,
                )
            return httpx.Response(404, request=request)

        client = _make_client(handler)
        with ThreadPoolExecutor(max_workers=4) as pool:
            urls = list(
                pool.map(
                    lambda i: client.review_clip_url(f"cam_{i}", 1700000000.0, 1700000010.0),
                    range(8),
                )
            )
        client.close()
        assert probe_count["n"] == 1
        assert len(urls) == 8

    def test_sanitize_strips_del_and_c1_control_chars(self):
        cleaned = sanitize_caption("Hello\x7fWorld\x85Next\x90End")
        assert cleaned == "Hello World Next End"

    def test_cli_rejects_nan_and_inf_float_flags(self):
        for flag in ("--max-size-mb", "--max-clip-seconds"):
            for bad in ("nan", "inf", "-inf"):
                code, _out, err = run_cli([
                    "--day", REVIEW_DAY.isoformat(),
                    "--base-url", "http://127.0.0.1:1",
                    f"{flag}={bad}",
                ])
                assert code == 1
                assert flag in err

    def test_huge_max_size_mb_clamps_below_libx264_int32_limit(self):
        bps, warning = compute_video_bitrate(10_000.0, 1.0)
        assert warning is None
        assert bps == MAX_VIDEO_BITRATE_BPS
        cmd = final_command("ffmpeg", ["a.mp4", "b.mp4"], "graph", "out.mp4", video_bitrate_bps=10_000_000_000)
        assert cmd[cmd.index("-b:v") + 1] == f"{MAX_VIDEO_BITRATE_BPS // 1000}k"
        assert int(cmd[cmd.index("-bufsize") + 1].rstrip("k")) * 1000 < 2_147_483_647

    def test_delivery_redacts_api_base_creds_discord_token_segment_and_4xx_json(self, tmp_path):
        video = tmp_path / "recap.mp4"
        video.write_bytes(b"mp4")

        # Telegram API base with embedded credentials + 413 JSON response echoing secret
        tg_targets = resolve_delivery_targets(
            deliver_telegram=True,
            env={
                "TELEGRAM_BOT_TOKEN": "111:TG_SECRET_999",
                "TELEGRAM_CHAT_ID": "42",
                "TELEGRAM_API_BASE": "https://proxyuser:proxypass@tg.example.com/gw-secret",
            },
            strict=True,
        )
        assert tg_targets[0].label == "telegram:42"

        def tg_handler(request: httpx.Request) -> httpx.Response:
            return httpx.Response(
                413,
                json={"ok": False, "description": "Request Entity Too Large at /gw-secret for proxypass"},
                request=request,
            )

        sample_manifest = {
            "day": "2026-12-19",
            "included": [{"id": "r1", "camera": "front_door", "label": "person"}],
            "skipped": [],
            "per_camera": {"front_door": {"included": 1, "skipped": 0}},
            "output": {"duration_seconds": 5.0},
        }
        tg_results = deliver_recap(
            tg_targets, video, sample_manifest,
            transport=httpx.MockTransport(tg_handler),
            attempts=1, sleep=lambda _s: None, trust_env=False, log=lambda _m: None,
        )
        assert tg_results[0].ok is False
        assert tg_results[0].status_code == 413
        assert "Request Entity Too Large" in (tg_results[0].error or "")
        assert "proxypass" not in (tg_results[0].error or "")
        assert "gw-secret" not in (tg_results[0].error or "")

        # Discord webhook token segment redacted even when echoed standalone
        dc_secret = "VERY_SECRET_DISCORD_TOKEN_ABC"
        dc_targets = resolve_delivery_targets(
            deliver_discord=True,
            env={"DISCORD_WEBHOOK_URL": f"https://discord.com/api/webhooks/123456/{dc_secret}"},
            strict=True,
        )
        dc_results = deliver_recap(
            dc_targets, video, sample_manifest,
            transport=httpx.MockTransport(
                lambda req: httpx.Response(400, json={"message": f"bad token {dc_secret}"}, request=req)
            ),
            attempts=1, sleep=lambda _s: None, trust_env=False, log=lambda _m: None,
        )
        assert dc_results[0].ok is False
        assert dc_secret not in (dc_results[0].error or "")
        assert "HTTP 400:" in (dc_results[0].error or "")

        # Whitespace or path separators in Telegram token rejected at preflight
        with pytest.raises(DeliveryConfigError, match="invalid characters"):
            resolve_delivery_targets(
                deliver_telegram=True,
                env={"TELEGRAM_BOT_TOKEN": "123:bad/token", "TELEGRAM_CHAT_ID": "42"},
                strict=True,
            )

    @requires_ffmpeg
    def test_drawtext_path_with_single_quote_and_utf8_renders(self, tmp_path):
        import subprocess

        from frigate_recap import cards
        from frigate_recap.normalize import normalize_command

        font = cards.resolve_font()
        if font is None:
            pytest.skip("no TrueType font available")

        src = tmp_path / "src.mp4"
        dst = tmp_path / "out.mp4"
        quoted_dir = tmp_path / "O'Brien"
        quoted_dir.mkdir()
        textfile = quoted_dir / "lower.txt"
        subprocess.run(
            [
                "ffmpeg", "-y", "-nostdin", "-v", "error",
                "-f", "lavfi", "-i", "color=c=black:s=640x360:r=30:d=1",
                "-c:v", "libx264", "-pix_fmt", "yuv420p", str(src),
            ],
            check=True,
            capture_output=True,
        )
        textfile.write_text(
            "07:19 café_entrée - person | Livreur dépose colis 100%: 'ok' \\ %{pts}",
            encoding="utf-8",
            newline="\n",
        )
        proc = subprocess.run(
            normalize_command("ffmpeg", str(src), str(dst), 1.0, False, drawtext_filter(font, str(textfile))),
            check=False,
            capture_output=True,
            text=True,
        )
        assert proc.returncode == 0, proc.stderr
        assert dst.is_file() and dst.stat().st_size > 0

    @requires_ffmpeg
    def test_e2e_review_render_with_max_clips_max_size_and_live_http_delivery(self, monkeypatch, tmp_path):
        import subprocess
        from tests.conftest import serve

        clip_src = tmp_path / "fixture.mp4"
        subprocess.run(
            [
                "ffmpeg", "-y", "-nostdin", "-v", "error",
                "-f", "lavfi", "-i", "color=c=navy:s=640x360:r=30:d=2",
                "-f", "lavfi", "-i", "anullsrc=r=48000:cl=stereo",
                "-t", "2", "-c:v", "libx264", "-pix_fmt", "yuv420p",
                "-c:a", "aac", "-b:a", "128k", str(clip_src),
            ],
            check=True,
            capture_output=True,
        )
        clip_bytes = clip_src.read_bytes()

        items = [
            _review_item(
                "rev/unsafe:id-1",
                camera="front_door",
                severity="alert",
                start=_ts(8, 0),
                duration=2.0,
                objects=["person"],
                title="Driver's 100% delivery: C:\\porch %{pts}",
                score=0.95,
            ),
            _review_item(
                "rev-2",
                camera="driveway",
                severity="alert",
                start=_ts(9, 0),
                duration=2.0,
                objects=["car"],
                score=0.40,
            ),
        ]
        delivered_uploads: list[tuple[str, dict[str, str], bytes]] = []
        app = FastAPI()

        @app.get("/api/health")
        def health():
            return {"ok": True}

        @app.get("/api/openapi.json")
        def openapi():
            return {"paths": {"/{camera_name}/start/{start_ts}/end/{end_ts}/clip.mp4": {"get": {}}}}

        @app.get("/api/review")
        def review(after: float, before: float):
            return [i for i in items if after < i["start_time"] < before]

        @app.get("/api/{camera}/start/{start_ts}/end/{end_ts}/clip.mp4")
        def review_clip(camera: str, start_ts: float, end_ts: float):
            return Response(
                content=clip_bytes,
                media_type="video/mp4",
                headers={"content-length": str(len(clip_bytes))},
            )

        @app.post("/hook/super-secret-path")
        async def webhook(request: Request):
            body = await request.body()
            delivered_uploads.append((str(request.url), dict(request.headers), body))
            return JSONResponse({"ok": True})

        out_dir = tmp_path / "out"
        bearer = "TOP_SECRET_BEARER_987"
        with serve(app) as base_url:
            monkeypatch.setenv("FRIGATE_RECAP_WEBHOOK_TOKEN", bearer)

            # 1. --plan verifies review source, max-clips budget, bitrate flags, and no delivery
            plan_code, plan_out, plan_err = run_cli([
                "--day", REVIEW_DAY.isoformat(),
                "--base-url", base_url,
                "--source", "review",
                "--severity", "alert",
                "--max-clips", "1",
                "--max-size-mb", "10",
                "--deliver-webhook", f"{base_url}/hook/super-secret-path?token=mysecretquery",
                "--plan",
            ])
            assert plan_code == 0, plan_err
            assert "super-secret-path" not in plan_out
            assert "mysecretquery" not in plan_out
            assert bearer not in plan_out
            assert len(delivered_uploads) == 0
            plan = json.loads(plan_out)
            assert len([s for s in plan["segments"] if s["kind"] == "clip"]) == 1
            assert "-b:v" in plan["commands"][-1]

            # 2. Real render + real HTTP delivery against local FastAPI server
            code, out, err = run_cli([
                "--day", REVIEW_DAY.isoformat(),
                "--base-url", base_url,
                "--source", "review",
                "--severity", "alert",
                "--max-clips", "1",
                "--max-size-mb", "10",
                "--deliver-webhook", f"{base_url}/hook/super-secret-path?token=mysecretquery",
                "--out", str(out_dir),
            ])
            assert code == 0, f"STDOUT:\n{out}\nSTDERR:\n{err}"

        mp4 = out_dir / f"recap-{REVIEW_DAY.isoformat()}.mp4"
        manifest_path = out_dir / f"recap-{REVIEW_DAY.isoformat()}.json"
        assert mp4.is_file() and mp4.stat().st_size > 0
        assert len(delivered_uploads) == 1
        _url, hdrs, body = delivered_uploads[0]
        assert hdrs.get("authorization") == f"Bearer {bearer}"
        assert mp4.read_bytes() in body

        raw_manifest = manifest_path.read_text(encoding="utf-8")
        combined_text = out + "\n" + err + "\n" + raw_manifest
        for secret in ("super-secret-path", "mysecretquery", bearer):
            assert secret not in combined_text
        manifest = json.loads(raw_manifest)
        assert [e["id"] for e in manifest["included"]] == ["rev/unsafe:id-1"]
        assert manifest["delivery"][0]["ok"] is True
        assert manifest["delivery"][0]["bytes_sent"] == mp4.stat().st_size
