#!/usr/bin/env bash
set -euo pipefail

# SpendBox Sync Wrapper (runs as unprivileged user `spendbox` via spendbox-sync.service)
# - Acquires state/sync.lock (flock) so rclone bisync never races with SpendBox's Inbox scanner.
# - Uses /var/lib/spendbox/rclone.conf (writable by spendbox for OAuth token refreshes).
# - Writes state/sync-status.json so the Web UI alerts on stalled/failed syncs.
# - Triggers SpendBox's in-process /api/scan via local internal token (no second spendbox process).

DATA_DIR="${SPENDBOX_DATA_DIR:-/data/finance}"
SYNC_DIR="${SPENDBOX_SYNC_DIR:-${DATA_DIR}/sync}"
RCLONE_CONF="${SPENDBOX_RCLONE_CONF:-/var/lib/spendbox/rclone.conf}"
REMOTE="${SPENDBOX_RCLONE_REMOTE:-gdrive:}"
API_URL="${SPENDBOX_INTERNAL_URL:-http://127.0.0.1:8766/api/scan}"
INTERNAL_TOKEN="${SPENDBOX_INTERNAL_TOKEN:-}"

LOCK_FILE="${DATA_DIR}/state/sync.lock"
STATUS_FILE="${DATA_DIR}/state/sync-status.json"
mkdir -p "${DATA_DIR}/state" "${DATA_DIR}/backups/sync-trash"

write_status() {
  local state="$1"
  local msg="$2"
  local ts
  ts="$(date -u +"%Y-%m-%dT%H:%M:%SZ")"
  local tmp="${STATUS_FILE}.tmp"
  jq -n --arg state "$state" --arg msg "$msg" --arg ts "$ts" \
    '{state: $state, message: $msg, updated_at: $ts}' > "$tmp"
  mv "$tmp" "$STATUS_FILE"
}

exec 9>"$LOCK_FILE"
if ! flock -w 30 9; then
  write_status "failed" "Could not acquire sync.lock within 30s"
  exit 1
fi

ERR_LOG="$(mktemp)"
trap 'rm -f "$ERR_LOG"' EXIT

if /usr/bin/rclone bisync "$REMOTE" "$SYNC_DIR" \
  --config "$RCLONE_CONF" \
  --check-access \
  --max-delete 10 \
  --conflict-resolve newer \
  --backup-dir1 "${REMOTE}/.rclone-backup" \
  --backup-dir2 "${DATA_DIR}/backups/sync-trash" 2>"$ERR_LOG"; then
  write_status "ok" "Sync completed cleanly"
else
  ERR_MSG="$(tail -n 3 "$ERR_LOG" | tr '\n' ' ' | cut -c1-240)"
  write_status "failed" "${ERR_MSG:-rclone bisync failed; inspect journalctl -u spendbox-sync.service}"
  exit 1
fi

# Release lock before asking spendbox.service to scan Inbox
flock -u 9

if [[ -n "$INTERNAL_TOKEN" ]]; then
  curl -fsS -X POST -H "X-SpendBox-Internal-Token: ${INTERNAL_TOKEN}" "$API_URL" >/dev/null || true
fi
