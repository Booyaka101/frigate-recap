#!/usr/bin/env bash
set -euo pipefail

OPTIONS_FILE="${OPTIONS_FILE:-/data/options.json}"
ENV_CACHE="/run/frigate-recap.env"

opt() {
  jq -r --arg k "$1" 'if .[$k] == null then "" else (.[$k] | tostring) end' "$OPTIONS_FILE"
}

run_once() {
  [ -f "$ENV_CACHE" ] && . "$ENV_CACHE"
  export FRIGATE_URL="$(opt frigate_url)"
  local v
  v="$(opt frigate_user)"; [ -n "$v" ] && export FRIGATE_USER="$v"
  v="$(opt frigate_password)"; [ -n "$v" ] && export FRIGATE_PASSWORD="$v"
  v="$(opt frigate_ca_cert)"; [ -n "$v" ] && export FRIGATE_CA_CERT="$v"
  [ "$(opt frigate_insecure_tls)" = "true" ] && export FRIGATE_INSECURE_TLS="1"
  v="$(opt frigate_api_key)"; [ -n "$v" ] && export FRIGATE_API_KEY="$v"
  v="$(opt frigate_token)"; [ -n "$v" ] && export FRIGATE_TOKEN="$v"

  local out_dir days source severity
  out_dir="$(opt out_dir)"; days="$(opt days)"; source="$(opt source)"; severity="$(opt severity)"
  mkdir -p "$out_dir"

  local args=(--days "${days:-1}" --source "${source:-review}" --out "$out_dir")
  [ "$source" = "review" ] && [ -n "$severity" ] && args+=(--severity "$severity")

  for pair in "since:--since" "until:--until" "camera:--camera" "labels:--label" "zone:--zone" \
      "min_score:--min-score" "max_clip_seconds:--max-clip-seconds" "max_clips:--max-clips" \
      "max_size_mb:--max-size-mb" "pre_capture_seconds:--pre-capture-seconds" \
      "snapshot_seconds:--snapshot-seconds" "hwaccel:--hwaccel" "vaapi_device:--vaapi-device" "tz:--tz"; do
    v="$(opt "${pair%%:*}")"; [ -n "$v" ] && args+=("${pair#*:}" "$v")
  done
  for pair in "trim_overlaps:--trim-overlaps" "snapshot_fallback:--snapshot-fallback" \
      "split_by_camera:--split-by-camera" "hwdecode:--hwdecode"; do
    [ "$(opt "${pair%%:*}")" = "true" ] && args+=("${pair#*:}")
  done

  if [ "$(opt deliver_telegram)" = "true" ]; then
    export TELEGRAM_BOT_TOKEN="$(opt telegram_bot_token)" TELEGRAM_CHAT_ID="$(opt telegram_chat_id)"
    args+=(--deliver-telegram)
  fi
  if [ "$(opt deliver_discord)" = "true" ]; then
    export DISCORD_WEBHOOK_URL="$(opt discord_webhook_url)"
    args+=(--deliver-discord)
  fi
  v="$(opt deliver_webhook_url)"
  if [ -n "$v" ]; then
    export FRIGATE_RECAP_WEBHOOK_URL="$v"
    local wt; wt="$(opt deliver_webhook_token)"; [ -n "$wt" ] && export FRIGATE_RECAP_WEBHOOK_TOKEN="$wt"
    args+=(--deliver-webhook)
  fi

  if [ "$(opt mqtt_enabled)" = "true" ]; then
    local broker user pass
    broker="$(opt mqtt_broker)"; user="$(opt mqtt_username)"; pass="$(opt mqtt_password)"
    if [ -z "$broker" ] && [ -n "${SUPERVISOR_TOKEN:-}" ]; then
      local svc; svc="$(curl -fsSL -H "Authorization: Bearer ${SUPERVISOR_TOKEN}" http://supervisor/services/mqtt 2>/dev/null || true)"
      if [ -n "$svc" ]; then
        local host port scheme="mqtt"
        host="$(printf '%s' "$svc" | jq -r '.data.host // empty')"
        port="$(printf '%s' "$svc" | jq -r '.data.port // 1883')"
        [ "$(printf '%s' "$svc" | jq -r '.data.ssl // false')" = "true" ] && scheme="mqtts"
        [ -n "$host" ] && broker="${scheme}://${host}:${port}"
        [ -z "$user" ] && user="$(printf '%s' "$svc" | jq -r '.data.username // empty')"
        [ -z "$pass" ] && pass="$(printf '%s' "$svc" | jq -r '.data.password // empty')"
      fi
    fi
    if [ -n "$broker" ]; then
      args+=(--mqtt-broker "$broker" --mqtt-topic "$(opt mqtt_topic)")
      [ -n "$user" ] && export FRIGATE_RECAP_MQTT_USERNAME="$user"
      [ -n "$pass" ] && export FRIGATE_RECAP_MQTT_PASSWORD="$pass"
      [ "$(opt mqtt_retain)" = "true" ] && args+=(--mqtt-retain)
      [ "$(opt mqtt_ha_discovery)" = "true" ] && args+=(--mqtt-ha-discovery)
    fi
  fi

  frigate-recap "${args[@]}"
}

if [ "${1:-}" = "--once" ]; then
  run_once
  exit 0
fi

# Persist Supervisor token and TZ for cron child processes.
umask 077
{
  [ -n "${SUPERVISOR_TOKEN:-}" ] && printf 'export SUPERVISOR_TOKEN=%q\n' "$SUPERVISOR_TOKEN"
  [ -n "${TZ:-}" ] && printf 'export TZ=%q\n' "$TZ"
} > "$ENV_CACHE"

[ "$(opt run_on_start)" = "true" ] && { run_once || true; }

schedule="$(opt schedule_cron)"
[ -z "$schedule" ] && { run_once; exit 0; }
case "$schedule" in
  *$'\n'*|*$'\r'*) echo "error: schedule_cron must be a single line" >&2; exit 1 ;;
esac

# Install into root's user crontab (not /etc/cron.d, which requires a username column).
printf '%s /run.sh --once >> /proc/1/fd/1 2>> /proc/1/fd/2\n' "$schedule" | crontab -
exec cron -f
