"""Zero-dependency MQTT 3.1.1 manifest publisher with Home Assistant Discovery."""
from __future__ import annotations

import json
import os
import socket
import ssl
import struct
from collections.abc import Mapping
from dataclasses import dataclass
from urllib.parse import unquote, urlsplit

from .config import DEFAULT_MQTT_TOPIC
from .deliver import build_webhook_summary, redact_secrets

DEFAULT_MQTT_PORT = 1883
DEFAULT_MQTTS_PORT = 8883
DEFAULT_MQTT_TIMEOUT = 15.0

_CONNACK_REASONS = {
    1: "unacceptable protocol version",
    2: "identifier rejected",
    3: "server unavailable",
    4: "bad username or password",
    5: "not authorized",
}


class MqttError(Exception):
    """A one-line MQTT failure."""


class MqttConfigError(MqttError):
    """Missing or invalid MQTT configuration."""


@dataclass(frozen=True)
class MqttTarget:
    host: str
    port: int
    use_tls: bool
    topic: str
    username: str | None = None
    password: str | None = None
    retain: bool = False
    ha_discovery: bool = False
    secrets: tuple[str, ...] = ()

    @property
    def label(self) -> str:
        return self.topic_label(self.topic)

    def topic_label(self, topic: str) -> str:
        scheme = "mqtts" if self.use_tls else "mqtt"
        host = f"[{self.host}]" if ":" in self.host else self.host
        return f"{scheme}://{host}:{self.port}/{topic}"


@dataclass(frozen=True)
class MqttResult:
    target: str
    ok: bool
    bytes_sent: int
    retained: bool
    discovery_published: bool = False
    error: str | None = None

    def to_dict(self) -> dict:
        return {
            "target": self.target,
            "ok": self.ok,
            "bytes_sent": self.bytes_sent,
            "retained": self.retained,
            "discovery_published": self.discovery_published,
            "error": self.error,
        }


def _has_control_chars(value: str) -> bool:
    return any(ord(ch) < 32 or 0x7F <= ord(ch) <= 0x9F for ch in value)


def _safe_mqtt_segment(name: str) -> str:
    cleaned = "".join(
        ch if (ch.isalnum() or ch in ("-", "_")) else "_"
        for ch in name.strip()
    )
    return cleaned.strip("_") or "camera"


def resolve_mqtt_target(
    broker: str | None,
    topic: str = DEFAULT_MQTT_TOPIC,
    *,
    retain: bool = False,
    ha_discovery: bool = False,
    env: Mapping[str, str] | None = None,
) -> MqttTarget | None:
    """Parse and validate an MQTT broker URL or host[:port] with optional auth."""
    if not broker or not broker.strip():
        return None
    raw = broker.strip()
    if _has_control_chars(raw):
        raise MqttConfigError("invalid --mqtt-broker: control characters are not allowed")

    clean_topic = topic.strip().rstrip("/")
    if not clean_topic or _has_control_chars(clean_topic) or any(ch in clean_topic for ch in ("#", "+")):
        raise MqttConfigError("invalid --mqtt-topic: must be a concrete topic without wildcards or control chars")

    normalized = raw if "://" in raw else f"mqtt://{raw}"
    parsed = urlsplit(normalized)
    if parsed.scheme not in ("mqtt", "mqtts") or not parsed.hostname:
        raise MqttConfigError("invalid --mqtt-broker (expected host[:port] or mqtt[s]://host[:port])")
    use_tls = parsed.scheme == "mqtts"
    try:
        port = parsed.port if parsed.port is not None else (DEFAULT_MQTTS_PORT if use_tls else DEFAULT_MQTT_PORT)
    except ValueError as exc:
        raise MqttConfigError("invalid port in --mqtt-broker") from exc
    if not (1 <= port <= 65535):
        raise MqttConfigError(f"invalid port {port} in --mqtt-broker")

    source_env = os.environ if env is None else env
    username = (
        unquote(parsed.username) if parsed.username is not None
        else (source_env.get("FRIGATE_RECAP_MQTT_USERNAME", "").strip()
              or source_env.get("MQTT_USERNAME", "").strip()
              or None)
    )
    password = (
        unquote(parsed.password) if parsed.password is not None
        else (source_env.get("FRIGATE_RECAP_MQTT_PASSWORD", "")
              or source_env.get("MQTT_PASSWORD", "")
              or None)
    )
    if password is not None and not username:
        # MQTT 3.1.1 [MQTT-3.1.2-22] forbids Password Flag=1 when User Name Flag=0.
        raise MqttConfigError("MQTT password requires a username")
    secrets = tuple(dict.fromkeys(s for s in (password, parsed.password, username) if s))
    return MqttTarget(
        host=parsed.hostname,
        port=port,
        use_tls=use_tls,
        topic=clean_topic,
        username=username,
        password=password,
        retain=retain,
        ha_discovery=ha_discovery,
        secrets=secrets,
    )


def _encode_remaining_length(length: int) -> bytes:
    out = bytearray()
    while True:
        byte = length % 128
        length //= 128
        if length > 0:
            byte |= 0x80
        out.append(byte)
        if length == 0:
            break
    return bytes(out)


def _encode_str(text: str) -> bytes:
    encoded = text.encode("utf-8")
    return struct.pack("!H", len(encoded)) + encoded


def _packet(packet_type_flags: int, body: bytes) -> bytes:
    return bytes([packet_type_flags]) + _encode_remaining_length(len(body)) + body


def _read_exact(sock: socket.socket, count: int) -> bytes:
    buf = bytearray()
    while len(buf) < count:
        chunk = sock.recv(count - len(buf))
        if not chunk:
            raise MqttError("broker closed connection unexpectedly")
        buf.extend(chunk)
    return bytes(buf)


def _connect_packet(client_id: str, username: str | None, password: str | None) -> bytes:
    flags = 0x02  # Clean Session
    payload = _encode_str(client_id)
    if username is not None:
        flags |= 0x80
        payload += _encode_str(username)
    if password is not None:
        flags |= 0x40
        payload += _encode_str(password)
    var_header = _encode_str("MQTT") + bytes([4, flags]) + struct.pack("!H", 30)
    return _packet(0x10, var_header + payload)


def _publish_packet(topic: str, payload: bytes, *, retain: bool, packet_id: int) -> bytes:
    header = 0x30 | (1 << 1) | (0x01 if retain else 0x00)  # QoS 1
    body = _encode_str(topic) + struct.pack("!H", packet_id) + payload
    return _packet(header, body)


def build_mqtt_payload(manifest: dict, camera: str | None = None) -> dict:
    payload = build_webhook_summary(manifest)
    if manifest.get("generated_at"):
        payload["generated_at"] = manifest["generated_at"]
    if camera:
        payload["camera"] = camera
    return payload


def build_ha_discovery_config(topic: str, camera: str | None = None) -> tuple[str, dict]:
    """Home Assistant MQTT Discovery payload for a Frigate Recap sensor entity."""
    suffix = f"_{camera}" if camera else ""
    safe_suffix = "".join(ch if ch.isalnum() or ch in ("_", "-") else "_" for ch in suffix)
    object_id = f"last_recap{safe_suffix}"
    name = f"Frigate Recap ({camera})" if camera else "Frigate Recap"
    discovery_topic = f"homeassistant/sensor/frigate_recap/{object_id}/config"
    config = {
        "name": name,
        "unique_id": f"frigate_recap_{object_id}",
        "state_topic": topic,
        "value_template": "{{ value_json.included_count }}",
        "unit_of_measurement": "clips",
        "icon": "mdi:filmstrip",
        "json_attributes_topic": topic,
        "device": {
            "identifiers": ["frigate_recap"],
            "name": "Frigate Recap",
            "manufacturer": "Booyaka101",
            "model": "frigate-recap",
        },
    }
    return discovery_topic, config


def publish_manifest(
    target: MqttTarget,
    manifest: dict,
    *,
    camera: str | None = None,
    timeout: float = DEFAULT_MQTT_TIMEOUT,
    log=print,
) -> MqttResult:
    """Publish the secret-free recap summary (and optional HA Discovery config) over MQTT 3.1.1."""
    topic = f"{target.topic}/{_safe_mqtt_segment(camera)}" if camera else target.topic
    target_label = target.topic_label(topic)
    payload_bytes = json.dumps(build_mqtt_payload(manifest, camera=camera), ensure_ascii=False).encode("utf-8")
    messages: list[tuple[str, bytes, bool]] = []
    if target.ha_discovery:
        disc_topic, disc_cfg = build_ha_discovery_config(topic, camera=camera)
        messages.append((disc_topic, json.dumps(disc_cfg, ensure_ascii=False).encode("utf-8"), True))
    messages.append((topic, payload_bytes, target.retain))

    raw_sock: socket.socket | None = None
    sock: socket.socket | None = None
    try:
        raw_sock = socket.create_connection((target.host, target.port), timeout=timeout)
        raw_sock.settimeout(timeout)
        if target.use_tls:
            ctx = ssl.create_default_context()
            sock = ctx.wrap_socket(raw_sock, server_hostname=target.host)
        else:
            sock = raw_sock

        client_id = f"frigate-recap-{os.getpid()}"
        sock.sendall(_connect_packet(client_id, target.username, target.password))
        connack = _read_exact(sock, 4)
        if connack[0] != 0x20 or connack[1] != 2:
            raise MqttError("unexpected CONNACK packet from MQTT broker")
        rc = connack[3]
        if rc != 0:
            reason = _CONNACK_REASONS.get(rc, f"code {rc}")
            raise MqttError(f"MQTT broker rejected connection: {reason}")

        for packet_id, (msg_topic, msg_payload, msg_retain) in enumerate(messages, start=1):
            sock.sendall(_publish_packet(msg_topic, msg_payload, retain=msg_retain, packet_id=packet_id))
            puback = _read_exact(sock, 4)
            if puback[0] != 0x40 or puback[1] != 2 or struct.unpack("!H", puback[2:4])[0] != packet_id:
                raise MqttError("unexpected PUBACK packet from MQTT broker")

        sock.sendall(b"\xe0\x00")  # DISCONNECT
        result = MqttResult(
            target=target_label,
            ok=True,
            bytes_sent=len(payload_bytes),
            retained=target.retain,
            discovery_published=target.ha_discovery,
            error=None,
        )
        log(f"published MQTT summary to {result.target} ({result.bytes_sent} bytes)")
        return result
    except (OSError, ssl.SSLError, MqttError) as exc:
        err = redact_secrets(str(exc), target.secrets)
        result = MqttResult(
            target=target_label,
            ok=False,
            bytes_sent=0,
            retained=target.retain,
            discovery_published=False,
            error=err,
        )
        log(f"MQTT publish failed for {result.target}: {err}")
        return result
    finally:
        for handle in (sock, raw_sock):
            if handle is not None:
                try:
                    handle.close()
                except OSError:
                    pass
