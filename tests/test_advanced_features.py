"""Tests for GPU decode/scale, overlap trimming, intraday windows, split-by-camera,
snapshot Ken Burns fallback, MQTT publishing, and Home Assistant add-on packaging."""
from __future__ import annotations

import json
import socket
import struct
import subprocess
import threading
from datetime import date, datetime, time as dt_time, timezone
from pathlib import Path

import httpx
import pytest
from fastapi import FastAPI
from fastapi.responses import Response
from PIL import Image

from frigate_recap import __version__
from frigate_recap import normalize as normalize_mod
from frigate_recap import render as render_mod
from frigate_recap.config import (
    RecapConfig,
    date_range_window,
    parse_time_of_day,
)
from frigate_recap.frigate import (
    FrigateClient,
    RecapEvent,
    SKIP_NO_CLIP,
    SKIP_OVERLAP_SUBSUMED,
    SKIP_TIME_WINDOW,
    select_events,
)
from frigate_recap.mqtt import (
    MqttConfigError,
    MqttError,
    publish_manifest,
    resolve_mqtt_target,
)
from frigate_recap.normalize import (
    RenderError,
    encoder_for_mode,
    normalize_command,
    probe_hwaccel,
    snapshot_command,
)
from frigate_recap.render import (
    drawtext_filter,
    plan_recap,
    plan_segments,
    render_recap,
)
from tests.conftest import PROJECT_ROOT, requires_ffmpeg, run_cli, serve


@pytest.fixture(autouse=True)
def _clean_env(monkeypatch):
    for var in (
        "FRIGATE_URL",
        "FRIGATE_API_KEY",
        "FRIGATE_TOKEN",
        "FRIGATE_RECAP_HWACCEL",
        "FRIGATE_RECAP_HWDECODE",
        "FRIGATE_RECAP_VAAPI_DEVICE",
        "FRIGATE_RECAP_MQTT_BROKER",
        "FRIGATE_RECAP_MQTT_TOPIC",
        "FRIGATE_RECAP_MQTT_USERNAME",
        "FRIGATE_RECAP_MQTT_PASSWORD",
        "FRIGATE_RECAP_MQTT_RETAIN",
        "FRIGATE_RECAP_MQTT_HA_DISCOVERY",
        "MQTT_HOST",
        "MQTT_PORT",
        "MQTT_USERNAME",
        "MQTT_PASSWORD",
        "MQTT_TLS",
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


def _utc(day: date, hour: int, minute: int, second: int = 0) -> float:
    return datetime(day.year, day.month, day.day, hour, minute, second, tzinfo=timezone.utc).timestamp()


def _raw_event(
    event_id: str,
    camera: str,
    label: str,
    start: float,
    duration: float | None = 8.0,
    *,
    has_clip: bool = True,
    has_snapshot: bool = True,
    score: float = 0.9,
) -> dict:
    return {
        "id": event_id,
        "camera": camera,
        "label": label,
        "zones": [],
        "start_time": start,
        "end_time": None if duration is None else start + duration,
        "has_clip": has_clip,
        "has_snapshot": has_snapshot,
        "data": {"score": score},
    }


class TestHwdecodeAndGpuScaling:
    def test_hwdecode_command_args_for_cuda_and_vaapi(self):
        dt = drawtext_filter("/fonts/a.ttf", "/work/lower.txt")

        nvenc = encoder_for_mode("nvenc", hwdecode=True)
        cmd_cuda = normalize_command("ffmpeg", "in.mp4", "seg.mp4", 5.0, True, dt, encoder=nvenc)
        assert cmd_cuda.index("-hwaccel") < cmd_cuda.index("-i")
        assert cmd_cuda[cmd_cuda.index("-hwaccel") + 1] == "cuda"
        assert cmd_cuda[cmd_cuda.index("-hwaccel_output_format") + 1] == "cuda"
        vf_cuda = cmd_cuda[cmd_cuda.index("-vf") + 1]
        assert vf_cuda.startswith("scale_cuda=1920:1080:force_original_aspect_ratio=decrease:format=nv12,hwdownload,format=nv12,pad=")
        assert "drawtext=" in vf_cuda

        vaapi = encoder_for_mode("vaapi", "/dev/dri/renderD128", hwdecode=True)
        cmd_vaapi = normalize_command("ffmpeg", "in.mp4", "seg.mp4", 5.0, True, dt, encoder=vaapi)
        assert cmd_vaapi.index("-vaapi_device") < cmd_vaapi.index("-i")
        assert cmd_vaapi[cmd_vaapi.index("-hwaccel") + 1] == "vaapi"
        assert cmd_vaapi[cmd_vaapi.index("-hwaccel_output_format") + 1] == "vaapi"
        vf_vaapi = cmd_vaapi[cmd_vaapi.index("-vf") + 1]
        assert vf_vaapi.startswith("scale_vaapi=w=1920:h=1080:force_original_aspect_ratio=decrease:format=nv12,hwdownload,format=nv12,pad=")
        assert vf_vaapi.index("drawtext=") < vf_vaapi.index(",format=nv12,hwupload")

    def test_probe_hwaccel_verifies_gpu_scale_and_falls_back_cleanly(self, monkeypatch):
        calls: list[list[str]] = []

        def fake_run(cmd, **_kw):
            calls.append(cmd)
            # First call is encoder probe (succeeds), second is GPU scale probe (fails)
            if len(calls) == 1:
                return subprocess.CompletedProcess(cmd, 0, "", "")
            return subprocess.CompletedProcess(cmd, 1, "", "No such filter: 'scale_cuda'")

        monkeypatch.setattr(subprocess, "run", fake_run)
        logs: list[str] = []
        enc = probe_hwaccel("ffmpeg", "nvenc", hwdecode=True, log=logs.append)
        assert enc.name == "h264_nvenc"
        assert enc.hwdecode is False
        assert any("software decode" in line for line in logs)

        calls.clear()
        monkeypatch.setattr(subprocess, "run", lambda cmd, **_kw: subprocess.CompletedProcess(cmd, 0, "", ""))
        enc_ok = probe_hwaccel("ffmpeg", "nvenc", hwdecode=True)
        assert enc_ok.hwdecode is True

    def test_hwdecode_per_clip_fallback_to_software_decode(self, monkeypatch, tmp_path):
        # Verify render_recap retries with software decode when hwdecode fails on a single clip.
        enc_hw = encoder_for_mode("nvenc", hwdecode=True)
        monkeypatch.setattr(normalize_mod, "probe_hwaccel", lambda *a, **kw: enc_hw)
        monkeypatch.setattr(render_mod, "probe_clip", lambda _fp, p: normalize_mod.ClipInfo(p, 5.0, 1280, 720, False))
        monkeypatch.setattr(render_mod, "ffmpeg_version", lambda _f: "ffmpeg test")

        seen_cmds: list[list[str]] = []

        def fake_run(cmd, what):
            seen_cmds.append(cmd)
            if what.startswith("normalize") and "-hwaccel" in cmd:
                raise RenderError("hwdecode unsupported codec")
            Path(cmd[-1]).write_bytes(b"fake-mp4")

        monkeypatch.setattr(render_mod, "_run", fake_run)
        day = date(2026, 12, 20)
        ev = _raw_event("e1", "front_door", "person", _utc(day, 8, 0), 5.0)

        def handler(req: httpx.Request) -> httpx.Response:
            if req.url.path == "/api/events":
                after = float(req.url.params["after"])
                before = float(req.url.params["before"])
                offset = int(req.url.params.get("offset", 0))
                matched = [ev] if (offset == 0 and after < ev["start_time"] < before) else []
                return httpx.Response(200, json=matched, request=req)
            if req.url.path == "/api/events/summary":
                return httpx.Response(200, json=[], request=req)
            if req.url.path.endswith("/clip.mp4"):
                return httpx.Response(200, content=b"clip", headers={"content-length": "4"}, request=req)
            return httpx.Response(404, request=req)

        cfg = RecapConfig(
            base_url="http://frigate.test",
            day=day,
            tz_name="UTC",
            hwaccel="nvenc",
            hwdecode=True,
            out_dir=str(tmp_path),
        )
        client = _make_client(handler)
        logs: list[str] = []
        manifest = render_recap(cfg, client, log=logs.append)
        client.close()

        assert manifest["hwdecode"] is True
        assert any("retrying with software decode" in line for line in logs)
        norm_cmds = [c for c in seen_cmds if "-vf" in c]
        assert len(norm_cmds) == 2
        assert "-hwaccel" in norm_cmds[0]
        assert "-hwaccel" not in norm_cmds[1]


class TestOverlapTrimming:
    def test_overlap_trim_same_camera_different_camera_and_subsumed(self):
        day = date(2026, 12, 20)
        t0 = _utc(day, 8, 0, 0)
        e1 = RecapEvent("e1", "front_door", "person", (), t0, t0 + 10.0, True, True, 0.9)
        # 2s after e1 ends -> with 5s pre-capture, 3s of e2 duplicates e1
        e2 = RecapEvent("e2", "front_door", "person", (), t0 + 12.0, t0 + 20.0, True, True, 0.9)
        # Different camera at the exact same moment -> must NOT be trimmed
        e3 = RecapEvent("e3", "driveway", "car", (), t0 + 12.0, t0 + 18.0, True, True, 0.9)
        # Fully inside e2's span [12..20] -> subsumed and skipped
        e4 = RecapEvent("e4", "front_door", "person", (), t0 + 14.0, t0 + 18.0, True, True, 0.9)

        segments, skipped = plan_segments(
            [e1, e2, e3, e4],
            max_clip_seconds=15.0,
            tz=timezone.utc,
            trim_overlaps=True,
            pre_capture_seconds=5.0,
        )
        clips = [s for s in segments if s.kind == "clip"]
        assert [(c.event.id, c.trim_start) for c in clips] == [
            ("e1", 0.0),
            ("e2", 3.0),
            ("e3", 0.0),
        ]
        assert [(s.event.id, s.reason) for s in skipped] == [("e4", SKIP_OVERLAP_SUBSUMED)]

        cmd = normalize_command("ffmpeg", "in.mp4", "out.mp4", 8.0, True, trim_start=3.0)
        assert cmd.index("-ss") < cmd.index("-i")
        assert cmd[cmd.index("-ss") + 1] == "3.000"


class TestIntradayAndSplitByCamera:
    def test_intraday_windows_daytime_overnight_and_multiday_filter(self):
        day = date(2026, 12, 20)
        # Single-day daytime window: 08:00..18:00 -> 10h
        s1, e1 = date_range_window(day, day, timezone.utc, dt_time(8, 0), dt_time(18, 0))
        assert e1 - s1 == 10 * 3600

        # Single-day overnight window: 22:00..06:00 next day -> 8h
        s2, e2 = date_range_window(day, day, timezone.utc, dt_time(22, 0), dt_time(6, 0))
        assert e2 - s2 == 8 * 3600

        # Multi-day overnight time-of-day filter: keeps 23:00 and 02:00, skips 13:00
        d1, d2 = date(2026, 12, 20), date(2026, 12, 22)
        win = date_range_window(d1, d2, timezone.utc)
        raw = [
            _raw_event("night1", "front_door", "person", _utc(d1, 23, 15)),
            _raw_event("noon", "front_door", "person", _utc(date(2026, 12, 21), 13, 0)),
            _raw_event("night2", "front_door", "person", _utc(d2, 2, 30)),
        ]
        inc, skip = select_events(
            raw,
            win,
            since_time=dt_time(22, 0),
            until_time=dt_time(6, 0),
            tz=timezone.utc,
            apply_time_filter=True,
        )
        assert [e.id for e in inc] == ["night1", "night2"]
        assert [(s.event.id, s.reason) for s in skip] == [("noon", SKIP_TIME_WINDOW)]

    def test_cli_rejects_bad_since_until(self):
        for argv in (
            ["--day", "2026-12-20", "--since", "25:00", "--base-url", "http://127.0.0.1:1"],
            ["--day", "2026-12-20", "--until", "bad", "--base-url", "http://127.0.0.1:1"],
            ["--day", "2026-12-20", "--since", "08:00", "--until", "08:00", "--base-url", "http://127.0.0.1:1"],
        ):
            code, _out, err = run_cli(argv)
            assert code == 1
            assert "error:" in err
        assert parse_time_of_day("08:30:15") == dt_time(8, 30, 15)

    def test_plan_split_by_camera_returns_per_camera_plans(self, tmp_path):
        day = date(2026, 12, 20)
        events = [
            _raw_event("e1", "front_door", "person", _utc(day, 8, 0), 6.0),
            _raw_event("e2", "driveway", "car", _utc(day, 9, 0), 7.0),
        ]

        def handler(req: httpx.Request) -> httpx.Response:
            if req.url.path == "/api/events":
                offset = int(req.url.params.get("offset", 0))
                return httpx.Response(200, json=events if offset == 0 else [], request=req)
            if req.url.path == "/api/events/summary":
                return httpx.Response(200, json=[], request=req)
            return httpx.Response(404, request=req)

        cfg = RecapConfig(
            base_url="http://frigate.test",
            day=day,
            tz_name="UTC",
            split_by_camera=True,
            out_dir=str(tmp_path),
        )
        client = _make_client(handler)
        plan = plan_recap(cfg, client)
        client.close()

        assert plan["split_by_camera"] is True
        assert set(plan["cameras"].keys()) == {"driveway", "front_door"}
        assert "recap-2026-12-20-front_door.mp4" in plan["cameras"]["front_door"]["commands"][-1]
        assert "recap-2026-12-20-driveway.mp4" in plan["cameras"]["driveway"]["commands"][-1]

    def test_split_by_camera_disambiguates_colliding_slugs_and_intraday_uses_event_stats(self, tmp_path):
        day = date(2026, 12, 20)
        events = [
            _raw_event("e1", "front door", "person", _utc(day, 8, 0), 6.0),
            _raw_event("e2", "front:door", "car", _utc(day, 9, 0), 7.0),
        ]
        whole_day_summary = [
            {"day": day.isoformat(), "camera": "front door", "label": "person", "count": 50},
        ]

        def handler(req: httpx.Request) -> httpx.Response:
            if req.url.path == "/api/events":
                offset = int(req.url.params.get("offset", 0))
                return httpx.Response(200, json=events if offset == 0 else [], request=req)
            if req.url.path == "/api/events/summary":
                return httpx.Response(200, json=whole_day_summary, request=req)
            return httpx.Response(404, request=req)

        cfg = RecapConfig(
            base_url="http://frigate.test",
            day=day,
            since_time=dt_time(7, 0),
            until_time=dt_time(10, 0),
            tz_name="UTC",
            split_by_camera=True,
            out_dir=str(tmp_path),
        )
        client = _make_client(handler)
        plan = plan_recap(cfg, client)
        client.close()

        assert "recap-2026-12-20-front_door.mp4" in plan["cameras"]["front door"]["commands"][-1]
        assert "recap-2026-12-20-front_door_2.mp4" in plan["cameras"]["front:door"]["commands"][-1]
        # Intraday stats must reflect the window's 1 event, not the whole-day summary's 50
        assert plan["cameras"]["front door"]["stats"] == {"events": 1, "cameras": 1, "source": "events"}


class TestSnapshotKenBurnsFallback:
    def test_select_events_snapshot_fallback_flag_and_urls(self):
        day = date(2026, 12, 20)
        win = date_range_window(day, day, timezone.utc)
        raw = [
            _raw_event("snap-only", "front_door", "person", _utc(day, 8, 0), 4.0, has_clip=False, has_snapshot=True),
            _raw_event("nothing", "front_door", "person", _utc(day, 9, 0), 4.0, has_clip=False, has_snapshot=False),
        ]

        inc_off, skip_off = select_events(raw, win, snapshot_fallback=False)
        assert inc_off == []
        assert [s.reason for s in skip_off] == [SKIP_NO_CLIP, SKIP_NO_CLIP]

        inc_on, skip_on = select_events(raw, win, snapshot_fallback=True)
        assert [e.id for e in inc_on] == ["snap-only"]
        assert inc_on[0].uses_snapshot is True
        assert [(s.event.id, s.reason) for s in skip_on] == [("nothing", SKIP_NO_CLIP)]

        def openapi_handler(req: httpx.Request) -> httpx.Response:
            if req.url.path == "/api/openapi.json":
                return httpx.Response(
                    200,
                    json={
                        "paths": {
                            "/events/{event_id}/snapshot.jpg": {"get": {}},
                            "/{camera_name}/recordings/{frame_time}/snapshot.{format}": {"get": {}},
                        }
                    },
                    headers={"content-type": "application/json"},
                    request=req,
                )
            return httpx.Response(404, request=req)

        client = _make_client(openapi_handler)
        assert client.event_snapshot_url(inc_on[0]) == "/api/events/snap-only/snapshot.jpg"
        rev_with_det = RecapEvent.from_review({
            "id": "r1",
            "camera": "porch",
            "severity": "alert",
            "start_time": 1700000000.0,
            "end_time": 1700000005.0,
            "has_clip": False,
            "data": {"objects": ["person"], "detections": ["det-99"]},
        })
        assert client.event_snapshot_url(rev_with_det) == "/api/events/det-99/snapshot.jpg"
        rev_no_det = RecapEvent.from_review({
            "id": "r2",
            "camera": "porch",
            "severity": "alert",
            "start_time": 1700000000.0,
            "end_time": 1700000005.0,
            "has_clip": False,
            "has_snapshot": True,
            "data": {"objects": ["person"]},
        })
        assert client.event_snapshot_url(rev_no_det) == "/api/porch/recordings/1700000000/snapshot.jpg"
        client.close()

    def test_snapshot_command_supports_vaapi_and_zoompan(self):
        vaapi = encoder_for_mode("vaapi", "/dev/dri/renderD128")
        cmd = snapshot_command("ffmpeg", "snap.jpg", "seg.mp4", 3.0, "drawtext=...", encoder=vaapi)
        assert cmd.index("-vaapi_device") < cmd.index("-i")
        vf = cmd[cmd.index("-vf") + 1]
        assert "zoompan=" in vf
        assert vf.endswith(",format=nv12,hwupload")
        assert "-pix_fmt" not in cmd


class _MiniMqttBroker:
    """Minimal real TCP MQTT 3.1.1 broker for loopback integration tests."""

    def __init__(self, connack_rc: int = 0):
        self.connack_rc = connack_rc
        self.connect_auth: tuple[str | None, str | None] = (None, None)
        self.published: list[tuple[str, bytes, bool]] = []
        self._sock = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
        self._sock.bind(("127.0.0.1", 0))
        self.port = self._sock.getsockname()[1]
        self._sock.listen(5)
        self._sock.settimeout(5.0)
        self._stop = threading.Event()
        self._thread = threading.Thread(target=self._serve, daemon=True)

    def __enter__(self):
        self._thread.start()
        return self

    def __exit__(self, *_exc):
        self._stop.set()
        try:
            self._sock.close()
        except OSError:
            pass
        self._thread.join(timeout=3)

    @staticmethod
    def _read_exact(conn: socket.socket, n: int) -> bytes:
        buf = bytearray()
        while len(buf) < n:
            chunk = conn.recv(n - len(buf))
            if not chunk:
                raise EOFError
            buf.extend(chunk)
        return bytes(buf)

    @classmethod
    def _read_packet(cls, conn: socket.socket) -> tuple[int, bytes]:
        first = cls._read_exact(conn, 1)[0]
        mult, rem = 1, 0
        while True:
            b = cls._read_exact(conn, 1)[0]
            rem += (b & 0x7F) * mult
            if not (b & 0x80):
                break
            mult *= 128
        return first, cls._read_exact(conn, rem)

    def _serve(self):
        while not self._stop.is_set():
            try:
                conn, _ = self._sock.accept()
            except TimeoutError:
                continue
            except OSError:
                break
            with conn:
                conn.settimeout(5.0)
                try:
                    header, body = self._read_packet(conn)
                    if (header >> 4) != 1:
                        continue
                    proto_len = struct.unpack("!H", body[0:2])[0]
                    idx = 2 + proto_len
                    _level, flags = body[idx], body[idx + 1]
                    idx += 4  # level + flags + keepalive
                    cid_len = struct.unpack("!H", body[idx:idx + 2])[0]
                    idx += 2 + cid_len
                    user = passwd = None
                    if flags & 0x80:
                        u_len = struct.unpack("!H", body[idx:idx + 2])[0]
                        user = body[idx + 2:idx + 2 + u_len].decode("utf-8")
                        idx += 2 + u_len
                    if flags & 0x40:
                        p_len = struct.unpack("!H", body[idx:idx + 2])[0]
                        passwd = body[idx + 2:idx + 2 + p_len].decode("utf-8")
                        idx += 2 + p_len
                    self.connect_auth = (user, passwd)
                    conn.sendall(bytes([0x20, 0x02, 0x00, self.connack_rc]))
                    if self.connack_rc != 0:
                        continue
                    while True:
                        hdr, pbody = self._read_packet(conn)
                        ptype = hdr >> 4
                        if ptype == 14:  # DISCONNECT
                            break
                        if ptype == 3:  # PUBLISH
                            retain = bool(hdr & 0x01)
                            qos = (hdr >> 1) & 0x03
                            tlen = struct.unpack("!H", pbody[0:2])[0]
                            topic = pbody[2:2 + tlen].decode("utf-8")
                            pos = 2 + tlen
                            if qos == 1:
                                pid = struct.unpack("!H", pbody[pos:pos + 2])[0]
                                pos += 2
                                conn.sendall(bytes([0x40, 0x02]) + struct.pack("!H", pid))
                            self.published.append((topic, pbody[pos:], retain))
                except (EOFError, OSError):
                    continue


class TestMqttAndHomeAssistantAddon:
    def test_mqtt_publish_over_real_tcp_with_auth_retain_and_ha_discovery(self):
        manifest = {
            "generated_at": "2026-12-27T00:15:00+00:00",
            "day": "2026-12-26",
            "timezone": "UTC",
            "encoder": "h264_nvenc",
            "stats": {"events": 3, "cameras": 2, "source": "review"},
            "included": [{"id": "1"}, {"id": "2"}],
            "skipped": [],
            "per_camera": {"front_door": {"included": 2, "skipped": 0}},
            "per_label": {"person": 2},
            "output": {"file": "/media/recap-2026-12-26.mp4", "duration_seconds": 18.2},
        }
        with _MiniMqttBroker() as broker:
            target = resolve_mqtt_target(
                f"mqtt://ha_user:SUPER_SECRET_MQTT_PW@127.0.0.1:{broker.port}",
                "frigate_recap/status",
                retain=True,
                ha_discovery=True,
            )
            assert target is not None
            assert "SUPER_SECRET_MQTT_PW" not in target.label
            logs: list[str] = []
            res = publish_manifest(target, manifest, log=logs.append)

        assert res.ok is True
        assert res.retained is True
        assert res.discovery_published is True
        assert broker.connect_auth == ("ha_user", "SUPER_SECRET_MQTT_PW")
        assert len(broker.published) == 2

        disc_topic, disc_raw, disc_retain = broker.published[0]
        assert disc_topic == "homeassistant/sensor/frigate_recap/last_recap/config"
        assert disc_retain is True
        disc_json = json.loads(disc_raw.decode("utf-8"))
        assert disc_json["state_topic"] == "frigate_recap/status"

        status_topic, status_raw, status_retain = broker.published[1]
        assert status_topic == "frigate_recap/status"
        assert status_retain is True
        status_json = json.loads(status_raw.decode("utf-8"))
        assert status_json["included_count"] == 2
        assert status_json["encoder"] == "h264_nvenc"
        assert "SUPER_SECRET_MQTT_PW" not in ("\n".join(logs) + json.dumps(res.to_dict()))

    def test_mqtt_auth_rejection_and_invalid_config(self):
        with _MiniMqttBroker(connack_rc=4) as broker:
            target = resolve_mqtt_target(f"127.0.0.1:{broker.port}", "frigate_recap/status")
            assert target is not None
            res = publish_manifest(target, {"day": "2026-12-26"}, log=lambda _m: None)
        assert res.ok is False
        assert "bad username or password" in (res.error or "")

        with pytest.raises(MqttConfigError, match="wildcards"):
            resolve_mqtt_target("broker.lan", "frigate/#")

        with pytest.raises(MqttConfigError, match="control characters"):
            resolve_mqtt_target("broker.lan\n1883", "frigate_recap/status")

        # MQTT 3.1.1 forbids password without username
        with pytest.raises(MqttConfigError, match="requires a username"):
            resolve_mqtt_target("broker.lan", "frigate_recap/status", env={"MQTT_PASSWORD": "secret"})

        # Bad broker port error must never leak embedded password
        with pytest.raises(MqttConfigError) as excinfo:
            resolve_mqtt_target("mqtt://admin:LEAK_TEST_PW@broker.lan:99999", "frigate_recap/status")
        assert "LEAK_TEST_PW" not in str(excinfo.value)

        # Control chars in topic rejected, trailing slash trimmed, camera wildcards sanitized
        with pytest.raises(MqttConfigError, match="control chars"):
            resolve_mqtt_target("broker.lan", "frigate_recap/\nstatus")
        trimmed = resolve_mqtt_target("broker.lan", "frigate_recap/status/")
        assert trimmed is not None and trimmed.topic == "frigate_recap/status"

        with _MiniMqttBroker() as broker:
            t_cam = resolve_mqtt_target(f"127.0.0.1:{broker.port}", "frigate_recap/status/")
            assert t_cam is not None
            res_cam = publish_manifest(t_cam, {"day": "2026-12-26"}, camera="front/yard+1#", log=lambda _m: None)
        assert res_cam.ok is True
        assert broker.published[0][0] == "frigate_recap/status/front_yard_1"

    def test_home_assistant_addon_files_are_valid_and_synced(self):
        repo_yaml = (PROJECT_ROOT / "repository.yaml").read_text(encoding="utf-8")
        assert "Christo Bosch" in repo_yaml
        assert "Booyaka101/frigate-recap" in repo_yaml

        addon_dir = PROJECT_ROOT / "addon" / "frigate_recap"
        cfg_text = (addon_dir / "config.yaml").read_text(encoding="utf-8")
        assert f'version: "{__version__}"' in cfg_text
        assert 'slug: "frigate_recap"' in cfg_text
        assert "mqtt:want" in cfg_text
        assert "video: true" in cfg_text
        for required_file in ("build.yaml", "Dockerfile", "run.sh", "DOCS.md"):
            assert (addon_dir / required_file).is_file()
        dockerfile_text = (addon_dir / "Dockerfile").read_text(encoding="utf-8")
        assert f"FRIGATE_RECAP_VERSION={__version__}" in dockerfile_text
        run_sh_bytes = (addon_dir / "run.sh").read_bytes()
        assert b"\r\n" not in run_sh_bytes
        assert b"| crontab -" in run_sh_bytes
        assert b"/etc/cron.d/" not in run_sh_bytes


@requires_ffmpeg
def test_e2e_split_by_camera_snapshot_ken_burns_overlap_trim_hwdecode_and_mqtt(tmp_path):
    # Generate a real 4-second clip and a real JPEG snapshot
    clip_src = tmp_path / "fixture.mp4"
    subprocess.run(
        [
            "ffmpeg", "-y", "-nostdin", "-v", "error",
            "-f", "lavfi", "-i", "testsrc2=duration=4:size=640x360:rate=30",
            "-f", "lavfi", "-i", "sine=frequency=440:duration=4",
            "-t", "4", "-c:v", "libx264", "-pix_fmt", "yuv420p",
            "-c:a", "aac", "-b:a", "128k", str(clip_src),
        ],
        check=True,
        capture_output=True,
    )
    clip_bytes = clip_src.read_bytes()

    snap_src = tmp_path / "snap.jpg"
    Image.new("RGB", (640, 360), (30, 80, 140)).save(snap_src, format="JPEG")
    snap_bytes = snap_src.read_bytes()

    day = date(2026, 12, 20)
    t0 = _utc(day, 8, 0, 0)
    events = [
        # Two overlapping clips on front_door (e2 starts 1.5s before e1 ends)
        _raw_event("e1", "front_door", "person", t0, 4.0, has_clip=True, has_snapshot=True),
        _raw_event("e2", "front_door", "person", t0 + 2.5, 4.0, has_clip=True, has_snapshot=True),
        # Snapshot-only event on driveway (has_clip=False, has_snapshot=True)
        _raw_event("e3", "driveway", "car", t0 + 60.0, 3.0, has_clip=False, has_snapshot=True),
        # Outside --since 07:00 --until 12:00 window
        _raw_event("e4", "driveway", "car", _utc(day, 15, 0, 0), 4.0, has_clip=True, has_snapshot=True),
    ]

    app = FastAPI()

    @app.get("/api/health")
    def health():
        return {"ok": True}

    @app.get("/api/openapi.json")
    def openapi():
        return {
            "paths": {
                "/events/{event_id}/clip.mp4": {"get": {}},
                "/events/{event_id}/snapshot.jpg": {"get": {}},
            }
        }

    @app.get("/api/events")
    def list_events(after: float, before: float, offset: int = 0):
        if offset > 0:
            return []
        return [e for e in events if after < e["start_time"] < before]

    @app.get("/api/events/summary")
    def summary():
        return []

    @app.get("/api/events/{event_id}/clip.mp4")
    def get_clip(event_id: str):
        return Response(
            content=clip_bytes,
            media_type="video/mp4",
            headers={"content-length": str(len(clip_bytes))},
        )

    @app.get("/api/events/{event_id}/snapshot.jpg")
    def get_snap(event_id: str):
        return Response(
            content=snap_bytes,
            media_type="image/jpeg",
            headers={"content-length": str(len(snap_bytes))},
        )

    out_dir = tmp_path / "out"
    with _MiniMqttBroker() as broker, serve(app) as base_url:
        code, stdout, stderr = run_cli([
            "--day", day.isoformat(),
            "--since", "07:00",
            "--until", "12:00",
            "--tz", "UTC",
            "--base-url", base_url,
            "--hwaccel", "auto",
            "--hwdecode",
            "--trim-overlaps",
            "--pre-capture-seconds", "0",
            "--snapshot-fallback",
            "--snapshot-seconds", "2.0",
            "--split-by-camera",
            "--mqtt-broker", f"127.0.0.1:{broker.port}",
            "--mqtt-topic", "frigate_recap/status",
            "--mqtt-retain",
            "--mqtt-ha-discovery",
            "--out", str(out_dir),
        ])

    assert code == 0, f"STDOUT:\n{stdout}\nSTDERR:\n{stderr}"
    fd_mp4 = out_dir / "recap-2026-12-20-front_door.mp4"
    dw_mp4 = out_dir / "recap-2026-12-20-driveway.mp4"
    assert fd_mp4.is_file() and fd_mp4.stat().st_size > 0
    assert dw_mp4.is_file() and dw_mp4.stat().st_size > 0

    fd_manifest = json.loads((out_dir / "recap-2026-12-20-front_door.json").read_text(encoding="utf-8"))
    dw_manifest = json.loads((out_dir / "recap-2026-12-20-driveway.json").read_text(encoding="utf-8"))

    # front_door: e2 was trimmed by 1.5s overlap!
    assert [e["id"] for e in fd_manifest["included"]] == ["e1", "e2"]
    assert fd_manifest["included"][1]["trim_start_seconds"] == pytest.approx(1.5, abs=0.05)
    assert fd_manifest["mqtt"]["ok"] is True

    # driveway: e3 rendered as Ken Burns snapshot, e4 filtered out by --until 12:00
    assert [e["id"] for e in dw_manifest["included"]] == ["e3"]
    assert dw_manifest["included"][0]["media"] == "snapshot"
    assert dw_manifest["included"][0]["clip_seconds"] == pytest.approx(2.0, abs=0.05)
    assert dw_manifest["mqtt"]["ok"] is True

    # MQTT broker received HA discovery + retained status for both cameras
    topics = [t for t, _p, _r in broker.published]
    assert "frigate_recap/status/front_door" in topics
    assert "frigate_recap/status/driveway" in topics
    assert "homeassistant/sensor/frigate_recap/last_recap_front_door/config" in topics
    assert "homeassistant/sensor/frigate_recap/last_recap_driveway/config" in topics
