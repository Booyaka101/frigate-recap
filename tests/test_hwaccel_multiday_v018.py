"""Tests for v0.3.0: hardware encoding, multi-day ranges, and Frigate 0.18 review clips."""
from __future__ import annotations

import json
import subprocess
from datetime import date, datetime, timezone
from zoneinfo import ZoneInfo

import httpx
import pytest
from fastapi import FastAPI
from fastapi.responses import Response

from frigate_recap import cards as cards_mod
from frigate_recap import normalize as normalize_mod
from frigate_recap.config import (
    DEFAULT_VAAPI_DEVICE,
    MAX_VIDEO_BITRATE_BPS,
    MIN_VIDEO_BITRATE_BPS,
    RecapConfig,
    date_range_window,
    resolve_date_range,
)
from frigate_recap.frigate import FrigateClient, RecapEvent
from frigate_recap.manifest import filter_summary_rows
from frigate_recap.normalize import (
    RenderError,
    SOFTWARE_ENCODER,
    VideoEncoder,
    encoder_for_mode,
    normalize_command,
    probe_hwaccel,
)
from frigate_recap.render import (
    card_command,
    drawtext_filter,
    final_command,
    lower_third,
    plan_recap,
    xfade_graphs,
)
from tests.conftest import requires_ffmpeg, run_cli, serve


@pytest.fixture(autouse=True)
def _clean_v030_env(monkeypatch):
    for var in (
        "FRIGATE_URL",
        "FRIGATE_API_KEY",
        "FRIGATE_TOKEN",
        "FRIGATE_RECAP_HWACCEL",
        "FRIGATE_RECAP_VAAPI_DEVICE",
        "HTTP_PROXY",
        "HTTPS_PROXY",
        "http_proxy",
        "https_proxy",
    ):
        monkeypatch.delenv(var, raising=False)
    monkeypatch.setenv("NO_PROXY", "localhost,127.0.0.1,::1")


def _make_client(handler) -> FrigateClient:
    return FrigateClient(
        "http://frigate.test",
        transport=httpx.MockTransport(handler),
        attempts=2,
        sleep=lambda _s: None,
        trust_env=False,
    )


def _review_event(
    event_id: str,
    camera: str,
    start: float,
    duration: float = 8.0,
    label: str = "person",
    title: str | None = None,
) -> RecapEvent:
    return RecapEvent(
        id=event_id,
        camera=camera,
        label=label,
        zones=(),
        start_time=start,
        end_time=start + duration,
        has_clip=True,
        has_snapshot=True,
        score=0.92,
        source="review",
        severity="alert",
        objects=(label,),
        title=title,
    )


class TestHwaccelProbingAndCommands:
    def test_none_mode_returns_libx264_without_spawning_ffmpeg(self, monkeypatch):
        def should_not_run(*_args, **_kwargs):
            raise AssertionError("subprocess.run must not be called for hwaccel=none")

        monkeypatch.setattr(subprocess, "run", should_not_run)
        enc = probe_hwaccel("ffmpeg", "none")
        assert enc == SOFTWARE_ENCODER
        assert enc.name == "libx264"

    def test_auto_probe_order_linux_selects_first_working_encoder(self, monkeypatch):
        tried: list[str] = []

        def fake_run(cmd, **_kwargs):
            codec = cmd[cmd.index("-c:v") + 1]
            tried.append(codec)
            if codec == "h264_vaapi":
                return subprocess.CompletedProcess(cmd, 0, "", "")
            return subprocess.CompletedProcess(cmd, 1, "", f"[{codec}] init failed")

        monkeypatch.setattr(subprocess, "run", fake_run)
        enc = probe_hwaccel("ffmpeg", "auto", "/dev/dri/renderD129", platform_name="Linux")
        assert tried == ["h264_nvenc", "h264_vaapi"]
        assert enc == VideoEncoder(name="h264_vaapi", mode="vaapi", vaapi_device="/dev/dri/renderD129")

    def test_auto_probe_order_macos_and_windows_and_fallback_log(self, monkeypatch):
        def run_fail(tried: list[str]):
            def fake_run(cmd, **_kwargs):
                codec = cmd[cmd.index("-c:v") + 1]
                tried.append(codec)
                return subprocess.CompletedProcess(cmd, 1, "", "no device")

            return fake_run

        tried_mac: list[str] = []
        logs_mac: list[str] = []
        monkeypatch.setattr(subprocess, "run", run_fail(tried_mac))
        enc_mac = probe_hwaccel("ffmpeg", "auto", platform_name="Darwin", log=logs_mac.append)
        assert tried_mac == ["h264_videotoolbox"]
        assert enc_mac == SOFTWARE_ENCODER
        assert len(logs_mac) == 1
        assert "libx264" in logs_mac[0]

        tried_win: list[str] = []
        logs_win: list[str] = []
        monkeypatch.setattr(subprocess, "run", run_fail(tried_win))
        enc_win = probe_hwaccel("ffmpeg", "auto", platform_name="Windows", log=logs_win.append)
        assert tried_win == ["h264_nvenc", "h264_qsv"]
        assert enc_win == SOFTWARE_ENCODER
        assert len(logs_win) == 1

    def test_auto_mode_handles_missing_ffmpeg_and_timeout_cleanly(self, monkeypatch):
        def raise_not_found(*_args, **_kwargs):
            raise FileNotFoundError("ffmpeg not found")

        monkeypatch.setattr(subprocess, "run", raise_not_found)
        assert probe_hwaccel("missing-ffmpeg", "auto", platform_name="Linux") == SOFTWARE_ENCODER

        def raise_timeout(cmd, **_kwargs):
            raise subprocess.TimeoutExpired(cmd, 10)

        monkeypatch.setattr(subprocess, "run", raise_timeout)
        assert probe_hwaccel("ffmpeg", "auto", platform_name="Linux") == SOFTWARE_ENCODER

    def test_explicit_nvenc_unavailable_raises_render_error_with_stderr(self, monkeypatch):
        stderr = (
            "[h264_nvenc @ 0x1] Cannot load libcuda.so.1\n"
            "[vost#0:0/h264_nvenc] Could not open encoder before EOF\n"
            "[out#0/null] Nothing was written into output file\n"
        )
        monkeypatch.setattr(
            subprocess,
            "run",
            lambda cmd, **_kw: subprocess.CompletedProcess(cmd, 1, "", stderr),
        )
        with pytest.raises(RenderError, match="Cannot load libcuda.so.1"):
            probe_hwaccel("ffmpeg", "nvenc")

    def test_explicit_vaapi_timeout_raises_render_error(self, monkeypatch):
        def raise_timeout(cmd, **_kwargs):
            raise subprocess.TimeoutExpired(cmd, 10)

        monkeypatch.setattr(subprocess, "run", raise_timeout)
        with pytest.raises(RenderError, match="timed out"):
            probe_hwaccel("ffmpeg", "vaapi", DEFAULT_VAAPI_DEVICE)

    def test_vaapi_device_rejects_control_chars_and_empty(self, monkeypatch):
        for bad in ("", "   ", "/dev/dri/renderD128\n", "/dev/dri/\x00renderD128", "/dev/dri/render\x7f"):
            with pytest.raises(RenderError, match="--vaapi-device"):
                probe_hwaccel("ffmpeg", "none", bad)

        code, _out, err = run_cli([
            "--day", "2026-12-20",
            "--base-url", "http://127.0.0.1:1",
            "--vaapi-device", "/dev/dri/renderD128\r\n",
        ])
        assert code == 1
        assert "--vaapi-device" in err

        monkeypatch.setenv("FRIGATE_RECAP_VAAPI_DEVICE", "/dev/dri/render\x07")
        code, _out, err = run_cli([
            "--day", "2026-12-20",
            "--base-url", "http://127.0.0.1:1",
        ])
        assert code == 1
        assert "--vaapi-device" in err

    def test_invalid_hwaccel_env_rejected_cleanly(self, monkeypatch):
        monkeypatch.setenv("FRIGATE_RECAP_HWACCEL", "vulkan")
        code, _out, err = run_cli([
            "--day", "2026-12-20",
            "--base-url", "http://127.0.0.1:1",
        ])
        assert code == 1
        assert "FRIGATE_RECAP_HWACCEL" in err

    def test_vaapi_command_args_across_card_normalize_and_final(self):
        enc = encoder_for_mode("vaapi", "/dev/dri/renderD128")

        card = card_command("ffmpeg", "title.png", "seg_0000.mp4", 1.5, encoder=enc)
        assert card.index("-vaapi_device") < card.index("-i")
        assert card[card.index("-vaapi_device") + 1] == "/dev/dri/renderD128"
        assert card[card.index("-vf") + 1] == "format=nv12,hwupload"
        assert card[card.index("-c:v") + 1] == "h264_vaapi"
        assert "-pix_fmt" not in card

        dt = drawtext_filter("/fonts/a.ttf", "/work/lower.txt")
        norm = normalize_command("ffmpeg", "in.mp4", "seg_0001.mp4", 5.0, True, dt, encoder=enc)
        assert norm.index("-vaapi_device") < norm.index("-i")
        vf = norm[norm.index("-vf") + 1]
        assert vf.endswith(",format=nv12,hwupload")
        assert vf.index("drawtext=") < vf.index(",format=nv12,hwupload")
        assert norm[norm.index("-c:v") + 1] == "h264_vaapi"
        assert "-pix_fmt" not in norm

        vg, ag = xfade_graphs([1.5, 5.0, 1.5], 0.4)
        final = final_command(
            "ffmpeg",
            ["seg_0000.mp4", "seg_0001.mp4", "seg_0002.mp4"],
            f"{vg};{ag}",
            "out.mp4.part",
            video_bitrate_bps=2_000_000,
            encoder=enc,
        )
        assert final.index("-vaapi_device") < final.index("-i")
        fc = final[final.index("-filter_complex") + 1]
        assert ",format=nv12,hwupload[vout]" in fc
        assert final[final.index("-c:v") + 1] == "h264_vaapi"
        assert final[final.index("-b:v") + 1] == "2000k"
        assert final[final.index("-maxrate") + 1] == "3000k"
        assert final[final.index("-bufsize") + 1] == "4000k"
        assert "-qp" not in final
        assert "-pix_fmt" not in final

    def test_nvenc_qsv_videotoolbox_and_bitrate_clamping(self):
        for mode, expected_codec, expected_pix_fmt in (
            ("nvenc", "h264_nvenc", "yuv420p"),
            ("qsv", "h264_qsv", "nv12"),
            ("videotoolbox", "h264_videotoolbox", "yuv420p"),
            ("none", "libx264", "yuv420p"),
        ):
            enc = encoder_for_mode(mode)
            cq = enc.video_args("final")
            assert cq[cq.index("-c:v") + 1] == expected_codec
            assert cq[cq.index("-pix_fmt") + 1] == expected_pix_fmt

            floor = enc.video_args("final", video_bitrate_bps=10_000)
            assert floor[floor.index("-b:v") + 1] == f"{MIN_VIDEO_BITRATE_BPS // 1000}k"

            ceil = enc.video_args("final", video_bitrate_bps=99_000_000_000)
            assert ceil[ceil.index("-b:v") + 1] == f"{MAX_VIDEO_BITRATE_BPS // 1000}k"

    def test_plan_records_encoder_and_works_offline_with_mocked_probe(self, monkeypatch, tmp_path):
        vaapi = VideoEncoder(name="h264_vaapi", mode="vaapi", vaapi_device="/dev/dri/renderD128")
        monkeypatch.setattr(normalize_mod, "probe_hwaccel", lambda *a, **kw: vaapi)

        item = {
            "id": "rev-18",
            "camera": "front_door",
            "severity": "alert",
            "start_time": datetime(2026, 12, 20, 8, 15, tzinfo=timezone.utc).timestamp(),
            "end_time": datetime(2026, 12, 20, 8, 15, 9, tzinfo=timezone.utc).timestamp(),
            "data": {"objects": ["person"], "zones": [], "sub_labels": []},
        }

        def handler(req: httpx.Request) -> httpx.Response:
            if req.url.path == "/api/openapi.json":
                return httpx.Response(
                    200,
                    json={"paths": {"/review/{review_id}/clip.mp4": {"get": {}}}},
                    headers={"content-type": "application/json"},
                    request=req,
                )
            if req.url.path == "/api/review":
                after = float(req.url.params["after"])
                before = float(req.url.params["before"])
                matched = [item] if after < item["start_time"] < before else []
                return httpx.Response(200, json=matched, request=req)
            return httpx.Response(404, request=req)

        cfg = RecapConfig(
            base_url="http://frigate.test",
            day=date(2026, 12, 20),
            end_day=date(2026, 12, 26),
            source="review",
            severity="alert",
            hwaccel="auto",
            tz_name="UTC",
            out_dir=str(tmp_path),
        )
        client = _make_client(handler)
        plan = plan_recap(cfg, client)
        client.close()

        assert plan["encoder"] == "h264_vaapi"
        assert plan["hwaccel_requested"] == "auto"
        assert plan["day"] == "2026-12-20 to 2026-12-26"
        assert plan["date_range"] == {"from": "2026-12-20", "to": "2026-12-26", "days": 7}
        assert any("/api/review/rev-18/clip.mp4" in c for c in plan["commands"])
        assert ",format=nv12,hwupload[vout]" in plan["commands"][-1]
        assert "-vaapi_device /dev/dri/renderD128" in plan["commands"][-1]
        clip_seg = next(s for s in plan["segments"] if s["kind"] == "clip")
        assert clip_seg["lower_third"] == "12-20 08:15 front_door - person"

    def test_plan_auto_offline_stdout_stays_valid_json(self, monkeypatch, tmp_path):
        monkeypatch.setattr(
            subprocess,
            "run",
            lambda *_a, **_kw: (_ for _ in ()).throw(FileNotFoundError("no ffmpeg")),
        )
        app = FastAPI()

        @app.get("/api/health")
        def health():
            return {"ok": True}

        @app.get("/api/events")
        def events():
            return []

        @app.get("/api/events/summary")
        def summary():
            return []

        with serve(app) as base_url:
            code, stdout, stderr = run_cli([
                "--day", "2026-12-20",
                "--base-url", base_url,
                "--hwaccel", "auto",
                "--plan",
            ])
        assert code == 0, stderr
        parsed = json.loads(stdout)
        assert parsed["encoder"] == "libx264"
        assert parsed["hwaccel_requested"] == "auto"


class TestMultiDayDigestRanges:
    def test_resolve_date_range_valid_modes(self):
        assert resolve_date_range("2026-12-20", None, None, None) == (date(2026, 12, 20), date(2026, 12, 20))
        assert resolve_date_range(None, "2026-12-20", "2026-12-26", None) == (date(2026, 12, 20), date(2026, 12, 26))
        assert resolve_date_range(None, "2026-12-20", "2026-12-20", None) == (date(2026, 12, 20), date(2026, 12, 20))
        assert resolve_date_range(None, None, None, 7, today=date(2026, 12, 27)) == (
            date(2026, 12, 20),
            date(2026, 12, 26),
        )
        assert resolve_date_range(None, None, None, 1, today=date(2026, 12, 27)) == (
            date(2026, 12, 26),
            date(2026, 12, 26),
        )
        assert resolve_date_range(None, None, None, 31, today=date(2026, 12, 27)) == (
            date(2026, 11, 26),
            date(2026, 12, 26),
        )
        assert resolve_date_range(None, None, None, None, today=date(2026, 12, 27)) == (
            date(2026, 12, 26),
            date(2026, 12, 26),
        )

    @pytest.mark.parametrize(
        "argv,match",
        [
            (["--day", "2026-12-20", "--days", "7"], "--day cannot be combined"),
            (["--day", "2026-12-20", "--from", "2026-12-20", "--to", "2026-12-26"], "--day cannot be combined"),
            (["--days", "7", "--from", "2026-12-20", "--to", "2026-12-26"], "--days cannot be combined"),
            (["--from", "2026-12-20"], "--from and --to must be used together"),
            (["--to", "2026-12-26"], "--from and --to must be used together"),
            (["--from", "2026-12-26", "--to", "2026-12-20"], "must not be after"),
            (["--from", "2026-11-01", "--to", "2026-12-02"], "maximum is 31"),
            (["--days", "0"], "between 1 and 31"),
            (["--days", "32"], "between 1 and 31"),
            (["--from", "bad-date", "--to", "2026-12-26"], "invalid --from"),
            (["--from", "2026-12-20", "--to", "bad-date"], "invalid --to"),
        ],
    )
    def test_cli_rejects_invalid_date_combinations(self, argv, match):
        code, _out, err = run_cli([*argv, "--base-url", "http://127.0.0.1:1"])
        assert code == 1
        assert match in err

    def test_dst_transitions_across_multi_day_windows(self):
        ny = ZoneInfo("America/New_York")
        # 2026-03-08 is US spring-forward (23-hour day)
        spring_start, spring_end = date_range_window(date(2026, 3, 7), date(2026, 3, 9), ny)
        assert spring_end - spring_start == 71 * 3600

        # 2026-11-01 is US fall-back (25-hour day)
        fall_start, fall_end = date_range_window(date(2026, 10, 31), date(2026, 11, 2), ny)
        assert fall_end - fall_start == 73 * 3600

    def test_filenames_lower_thirds_and_summary_rows_for_single_vs_multi_day(self):
        single = RecapConfig(base_url="http://x", day=date(2026, 12, 20))
        assert single.is_multi_day is False
        assert single.video_name == "recap-2026-12-20.mp4"
        assert single.manifest_name == "recap-2026-12-20.json"

        multi = RecapConfig(base_url="http://x", day=date(2026, 12, 20), end_day=date(2026, 12, 26))
        assert multi.is_multi_day is True
        assert multi.day_count == 7
        assert multi.video_name == "recap-2026-12-20_to_2026-12-26.mp4"
        assert multi.manifest_name == "recap-2026-12-20_to_2026-12-26.json"
        assert multi.date_label == "2026-12-20 to 2026-12-26"

        ev = _review_event(
            "rev-1",
            "front_door",
            datetime(2026, 12, 22, 8, 5, tzinfo=timezone.utc).timestamp(),
            title="Package left",
        )
        assert lower_third(ev, timezone.utc, include_date=False) == "08:05 front_door - person | Package left"
        assert lower_third(ev, timezone.utc, include_date=True) == "12-22 08:05 front_door - person | Package left"

        rows = [
            {"day": "2026-12-19", "camera": "front_door", "label": "person", "count": 5},
            {"day": "2026-12-20", "camera": "front_door", "label": "person", "count": 2},
            {"day": "2026-12-26", "camera": "driveway", "label": "car", "count": 3},
            {"day": "2026-12-27", "camera": "front_door", "label": "person", "count": 4},
        ]
        win = date_range_window(date(2026, 12, 20), date(2026, 12, 26), timezone.utc)
        kept = filter_summary_rows(rows, win)
        assert [r["day"] for r in kept] == ["2026-12-20", "2026-12-26"]

    def test_multi_day_cards_header_and_render(self, monkeypatch, tmp_path):
        captured: list[cards_mod.CardText] = []
        real_write = cards_mod._write_card

        def spy_write(path, text, font_path):
            captured.append(text)
            if font_path:
                real_write(path, text, font_path)

        monkeypatch.setattr(cards_mod, "_write_card", spy_write)
        font = cards_mod.resolve_font()
        cards_mod.draw_title_card(
            str(tmp_path / "title.png"),
            date(2026, 12, 20),
            12,
            3,
            font,
            end_day=date(2026, 12, 26),
        )
        cards_mod.draw_end_card(
            str(tmp_path / "end.png"),
            date(2026, 12, 20),
            12,
            1,
            {"front_door": 12},
            {"person": 12},
            font,
            end_day=date(2026, 12, 26),
        )
        cards_mod.draw_quiet_card(
            str(tmp_path / "quiet.png"),
            date(2026, 12, 20),
            font,
            end_day=date(2026, 12, 26),
        )

        assert captured[0].headline == "2026-12-20 to 2026-12-26"
        assert captured[0].subline == "7 days"
        assert captured[1].kicker == "2026-12-20 to 2026-12-26"
        assert captured[1].headline == "7 DAYS IN NUMBERS"
        assert captured[2].headline == "Quiet period"
        assert "2026-12-20 to 2026-12-26" in captured[2].subline


class TestFrigate018ReviewClipDiscovery:
    @pytest.mark.parametrize(
        "openapi_path",
        [
            "/review/{review_id}/clip.mp4",
            "/api/review/{review_id}/clip.mp4",
            "/review/{id}/clip.mp4",
        ],
    )
    def test_prefers_018_review_id_route_when_advertised(self, openapi_path):
        def handler(req: httpx.Request) -> httpx.Response:
            if req.url.path == "/api/openapi.json":
                return httpx.Response(
                    200,
                    json={
                        "paths": {
                            openapi_path: {"get": {}},
                            "/{camera_name}/start/{start_ts}/end/{end_ts}/clip.mp4": {"get": {}},
                            "/events/{event_id}/clip.mp4": {"get": {}},
                        }
                    },
                    headers={"content-type": "application/json"},
                    request=req,
                )
            return httpx.Response(404, request=req)

        client = _make_client(handler)
        ev = _review_event("rev/18:abc", "front_door", 1700000000.0, 10.0)
        assert client.event_clip_url(ev) == "/api/review/rev%2F18%3Aabc/clip.mp4"
        assert client.review_clip_url("front_door", 1700000000.0, 1700000010.0, review_id="rev-42") == (
            "/api/review/rev-42/clip.mp4"
        )
        # 3-arg compatibility call without review_id keeps recording-range route
        assert client.review_clip_url("front_door", 1700000000.0, 1700000010.0) == (
            "/api/front_door/start/1700000000/end/1700000010/clip.mp4"
        )
        # Legacy events still use /api/events/{event_id}/clip.mp4
        legacy = RecapEvent("evt-1", "front_door", "person", (), 1700000000.0, 1700000010.0, True, True, 0.9)
        assert client.event_clip_url(legacy) == "/api/events/evt-1/clip.mp4"
        client.close()

    def test_falls_back_to_recording_range_on_014_to_017_and_missing_openapi(self):
        def handler_017(req: httpx.Request) -> httpx.Response:
            if req.url.path == "/api/openapi.json":
                return httpx.Response(
                    200,
                    json={"paths": {"/{camera_name}/start/{start_ts}/end/{end_ts}/clip.mp4": {"get": {}}}},
                    headers={"content-type": "application/json"},
                    request=req,
                )
            return httpx.Response(404, request=req)

        ev = _review_event("rev-017", "front_door", 1700000000.0, 10.5)
        client_017 = _make_client(handler_017)
        assert client_017.event_clip_url(ev) == "/api/front_door/start/1700000000/end/1700000010.5/clip.mp4"
        client_017.close()

        client_no_spec = _make_client(lambda req: httpx.Response(404, request=req))
        assert client_no_spec.event_clip_url(ev) == "/api/front_door/start/1700000000/end/1700000010.5/clip.mp4"
        client_no_spec.close()


@requires_ffmpeg
def test_e2e_multiday_review_018_and_hwaccel_auto(tmp_path):
    clip_src = tmp_path / "fixture.mp4"
    subprocess.run(
        [
            "ffmpeg", "-y", "-nostdin", "-v", "error",
            "-f", "lavfi", "-i", "testsrc2=duration=2:size=640x360:rate=30",
            "-f", "lavfi", "-i", "sine=frequency=440:duration=2",
            "-t", "2", "-c:v", "libx264", "-pix_fmt", "yuv420p",
            "-c:a", "aac", "-b:a", "128k", str(clip_src),
        ],
        check=True,
        capture_output=True,
    )
    clip_bytes = clip_src.read_bytes()

    t1 = datetime(2026, 12, 20, 9, 10, tzinfo=timezone.utc).timestamp()
    t2 = datetime(2026, 12, 26, 17, 45, tzinfo=timezone.utc).timestamp()
    items = [
        {
            "id": "rev-day1",
            "camera": "front_door",
            "severity": "alert",
            "start_time": t1,
            "end_time": t1 + 2.0,
            "data": {"objects": ["person"], "zones": ["porch"], "metadata": {"title": "Courier arrives"}},
        },
        {
            "id": "rev-day7",
            "camera": "driveway",
            "severity": "alert",
            "start_time": t2,
            "end_time": t2 + 2.0,
            "data": {"objects": ["car"], "zones": ["driveway"], "sub_labels": ["SUV"]},
        },
    ]
    requested_clip_paths: list[str] = []
    app = FastAPI()

    @app.get("/api/health")
    def health():
        return {"ok": True}

    @app.get("/api/openapi.json")
    def openapi():
        return {
            "paths": {
                "/review/{review_id}/clip.mp4": {"get": {}},
                "/{camera_name}/start/{start_ts}/end/{end_ts}/clip.mp4": {"get": {}},
            }
        }

    @app.get("/api/review")
    def review(after: float, before: float):
        return [i for i in items if after < i["start_time"] < before]

    @app.get("/api/review/{review_id}/clip.mp4")
    def review_clip_by_id(review_id: str):
        requested_clip_paths.append(f"/api/review/{review_id}/clip.mp4")
        return Response(
            content=clip_bytes,
            media_type="video/mp4",
            headers={"content-length": str(len(clip_bytes))},
        )

    out_dir = tmp_path / "out"
    with serve(app) as base_url:
        code, stdout, stderr = run_cli([
            "--from", "2026-12-20",
            "--to", "2026-12-26",
            "--tz", "UTC",
            "--source", "review",
            "--severity", "alert",
            "--hwaccel", "auto",
            "--max-clips", "30",
            "--max-size-mb", "45",
            "--base-url", base_url,
            "--out", str(out_dir),
        ])

    assert code == 0, f"STDOUT:\n{stdout}\nSTDERR:\n{stderr}"
    assert set(requested_clip_paths) == {"/api/review/rev-day1/clip.mp4", "/api/review/rev-day7/clip.mp4"}
    assert "12-20 09:10 front_door - person | Courier arrives" in stdout
    assert "12-26 17:45 driveway - car | SUV" in stdout

    mp4 = out_dir / "recap-2026-12-20_to_2026-12-26.mp4"
    manifest_path = out_dir / "recap-2026-12-20_to_2026-12-26.json"
    assert mp4.is_file() and mp4.stat().st_size > 0
    manifest = json.loads(manifest_path.read_text(encoding="utf-8"))
    assert manifest["day"] == "2026-12-20 to 2026-12-26"
    assert manifest["date_range"] == {"from": "2026-12-20", "to": "2026-12-26", "days": 7}
    assert manifest["hwaccel_requested"] == "auto"
    assert manifest["encoder"] in ("libx264", "h264_nvenc", "h264_vaapi", "h264_qsv", "h264_videotoolbox")
    assert [e["id"] for e in manifest["included"]] == ["rev-day1", "rev-day7"]

    probed = subprocess.run(
        ["ffprobe", "-v", "error", "-print_format", "json", "-show_streams", "-show_format", str(mp4)],
        check=True,
        capture_output=True,
        text=True,
    )
    meta = json.loads(probed.stdout)
    vs = next(s for s in meta["streams"] if s["codec_type"] == "video")
    assert (vs["width"], vs["height"]) == (1920, 1080)
    assert vs["codec_name"] == "h264"
    assert vs["r_frame_rate"] == "30/1"
