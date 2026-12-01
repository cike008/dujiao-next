#!/usr/bin/env bash

set -euo pipefail

OPS_DIR="${OPS_DIR:-/home/deploy/ops/dujiao-security}"
VERIFY_SCRIPT="${VERIFY_SCRIPT:-$OPS_DIR/verify-security-hardening-v1.4.8.sh}"
LOG_FILE="$OPS_DIR/security-monitor.log"
FAILURE_FILE="$OPS_DIR/security-monitor.failed"
LOCK_FILE="$OPS_DIR/security-monitor.lock"
MAX_LOG_LINES="${MAX_LOG_LINES:-2000}"

mkdir -p "$OPS_DIR"
exec 9>"$LOCK_FILE"
flock -n 9 || exit 0

output_file="$(mktemp)"
trimmed_log="$(mktemp)"
cleanup() {
  rm -f "$output_file" "$trimmed_log"
}
trap cleanup EXIT

started_at="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
was_failed=0
[[ -f "$FAILURE_FILE" ]] && was_failed=1

# 失败或从失败恢复时发 Telegram；发送失败只记日志，不影响监控结果。
notify() {
  local env_file="$OPS_DIR/alert.env"
  [[ -f "$env_file" ]] || return 0
  # shellcheck disable=SC1090
  source "$env_file"
  [[ -n "${TELEGRAM_BOT_TOKEN:-}" && -n "${TELEGRAM_CHAT_ID:-}" ]] || return 0
  curl -fsS -m 15 -o /dev/null "https://api.telegram.org/bot${TELEGRAM_BOT_TOKEN}/sendMessage" \
    --data-urlencode "chat_id=${TELEGRAM_CHAT_ID}" \
    --data-urlencode "text=$1" || echo "[$started_at] telegram notify failed" >>"$LOG_FILE"
}
if bash "$VERIFY_SCRIPT" >"$output_file" 2>&1; then
  {
    echo "[$started_at] status=ok"
    cat "$output_file"
  } >>"$LOG_FILE"
  rm -f "$FAILURE_FILE"
  if [[ "$was_failed" == 1 ]]; then notify "✅ [$(hostname)] 安全自检已恢复正常（$started_at）"; fi
else
  status=$?
  {
    echo "[$started_at] status=failed exit_code=$status"
    cat "$output_file"
  } >>"$LOG_FILE"
  cp "$output_file" "$FAILURE_FILE"
  logger -t dujiao-security-monitor "security verification failed; see $FAILURE_FILE" || true
  notify "❌ [$(hostname)] 安全自检失败（$started_at）
失败位置：$(grep '^== ' "$output_file" | tail -1 || true)
详情：$FAILURE_FILE"
fi

tail -n "$MAX_LOG_LINES" "$LOG_FILE" >"$trimmed_log"
mv "$trimmed_log" "$LOG_FILE"
