#!/usr/bin/env bash
# Safe local updater for a Fork-published LoopForge container image.
#
# Guardrails before restarting the running platform container:
#   1. Compare remote manifest digest against the running container digest; exit 0 if unchanged.
#   2. Pull the candidate image without touching the running container and compare its
#      io.loopforge.migrations-list label against the recorded baseline; abort (exit 2)
#      if new manual SQL migrations appeared.
#   3. Query MySQL runs table; skip (exit 0) when any run is currently running or queued.
#   4. Take a compressed mysqldump backup into .local/backups/ (retaining newest 10).
#   5. Run ./start.sh pull (preserves compose.override.yaml hostname) and verify /api/health.
#
# Usage:
#   scripts/fork-safe-upgrade.sh [--dry-run] [--force] [--image <ref>] [--ack-migrations]
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT_DIR"

source scripts/docker-access.sh
source scripts/ghcr-mirror.sh

DRY_RUN=0
FORCE=0
ACK_MIGRATIONS=0
TARGET_IMAGE=""

while [[ $# -gt 0 ]]; do
  case "$1" in
    --dry-run) DRY_RUN=1; shift ;;
    --force) FORCE=1; shift ;;
    --ack-migrations) ACK_MIGRATIONS=1; shift ;;
    --image)
      [[ $# -ge 2 ]] || { echo "Missing argument for --image" >&2; exit 1; }
      TARGET_IMAGE="$2"
      shift 2
      ;;
    -h|--help)
      sed -n '2,16p' "$0" | sed 's/^# \{0,1\}//'
      exit 0
      ;;
    *)
      echo "Unknown option: $1" >&2
      exit 1
      ;;
  esac
done

log() {
  printf '[%s] %s\n' "$(date '+%Y-%m-%d %H:%M:%S')" "$*"
}

notify_mac() {
  local title="$1"
  local message="$2"
  if command -v osascript >/dev/null 2>&1; then
    osascript -e "display notification \"${message//\"/\\\"}\" with title \"${title//\"/\\\"}\"" >/dev/null 2>&1 || true
  fi
}

[[ -f .env ]] || { log "ERROR: .env not found in $ROOT_DIR"; exit 1; }
select_docker_access || docker_access_fail "Docker is not running or inaccessible."

if [[ -z "$TARGET_IMAGE" ]]; then
  TARGET_IMAGE="$(python3 - <<'PY'
import pathlib, re
text = pathlib.Path('.env').read_text()
m = re.findall(r'(?m)^LOOPFORGE_IMAGE=(.*)$', text)
val = m[-1].strip() if m else ''
if len(val) >= 2 and val[0] == val[-1] and val[0] in "'\"":
    val = val[1:-1]
print(val)
PY
)"
fi
[[ -n "$TARGET_IMAGE" ]] || { log "ERROR: LOOPFORGE_IMAGE is empty in .env"; exit 1; }

(umask 077 && mkdir -p .local .local/backups)
exec 8>>.local/fork-upgrade.lock
python3 -c 'import fcntl; fcntl.flock(8, fcntl.LOCK_EX | fcntl.LOCK_NB)' 2>/dev/null || {
  log "Another fork-safe-upgrade instance is already running; exiting."
  exit 0
}

compose() {
  docker_access compose --profile platform "$@"
}

query_active_runs() {
  local mysql_cid
  mysql_cid="$(compose ps -q mysql 2>/dev/null || true)"
  [[ -n "$mysql_cid" ]] || { echo "error"; return 0; }
  docker_access exec "$mysql_cid" sh -c 'MYSQL_PWD="$MYSQL_PASSWORD" mysql --batch --skip-column-names -u loopforge loopforge -e "SELECT COUNT(*) FROM runs WHERE status IN (\"running\", \"queued\");"' 2>/dev/null | tr -d '[:space:]' || echo "error"
}

dump_mysql_backup() {
  local mysql_cid
  mysql_cid="$(compose ps -q mysql 2>/dev/null || true)"
  [[ -n "$mysql_cid" ]] || return 1
  docker_access exec "$mysql_cid" sh -c 'MYSQL_PWD="$MYSQL_PASSWORD" exec mysqldump --single-transaction --quick --no-tablespaces --set-gtid-purged=OFF --hex-blob -u loopforge loopforge'
}

# Resolve currently running platform container and its image ID/digest.
platform_cid="$(compose ps -q platform 2>/dev/null || true)"
running_image_id=""
running_digests=""
running_migrations=""
if [[ -n "$platform_cid" ]]; then
  running_image_id="$(docker_access inspect --format '{{.Image}}' "$platform_cid" 2>/dev/null || true)"
  if [[ -n "$running_image_id" ]]; then
    running_digests="$(docker_access image inspect --format '{{range .RepoDigests}}{{.}} {{end}}' "$running_image_id" 2>/dev/null || true)"
    running_migrations="$(docker_access image inspect --format '{{index .Config.Labels "io.loopforge.migrations-list"}}' "$running_image_id" 2>/dev/null || true)"
  fi
fi

# Check remote digest without pulling full layers first.
remote_digest="$(docker_access buildx imagetools inspect "$TARGET_IMAGE" 2>/dev/null | awk '/^Digest:/{print $2; exit}' || true)"
if [[ -n "$remote_digest" && -n "$running_digests" && "$running_digests" == *"$remote_digest"* ]]; then
  log "Up to date: $TARGET_IMAGE ($remote_digest)"
  exit 0
fi

log "Candidate image differs from running container (target=$TARGET_IMAGE remote_digest=${remote_digest:-unknown})."

# Check active runs in MySQL BEFORE pulling or touching containers.
active_runs="$(query_active_runs)"
if [[ "$active_runs" == "error" ]]; then
  log "ERROR: failed to query active runs from MySQL; aborting upgrade."
  exit 1
fi
if [[ "$active_runs" != "0" && "$FORCE" != "1" ]]; then
  log "Deferred upgrade: $active_runs run(s) currently running or queued. Will retry next cycle."
  exit 0
fi

if [[ "$DRY_RUN" == "1" ]]; then
  log "[DRY-RUN] Would pull $TARGET_IMAGE, verify migrations, back up MySQL, and run ./start.sh pull (active_runs=$active_runs)."
  exit 0
fi

# Pull candidate image while current platform container stays up.
log "Pulling candidate image $TARGET_IMAGE ..."
if ! mirror_published_ghcr always "$TARGET_IMAGE"; then
  docker_access pull --quiet "$TARGET_IMAGE" >/dev/null
fi
candidate_image_id="$(docker_access image inspect --format '{{.Id}}' "$TARGET_IMAGE")"
if [[ -n "$running_image_id" && "$candidate_image_id" == "$running_image_id" ]]; then
  log "Pulled image ID matches running container ($candidate_image_id); no restart needed."
  exit 0
fi

# Check for newly added manual SQL migrations via image label.
candidate_migrations="$(docker_access image inspect --format '{{index .Config.Labels "io.loopforge.migrations-list"}}' "$TARGET_IMAGE" 2>/dev/null || true)"
baseline_file=".local/applied-migrations.list"
baseline_migrations="$running_migrations"
if [[ -z "$baseline_migrations" && -f "$baseline_file" ]]; then
  baseline_migrations="$(tr -d '[:space:]' < "$baseline_file")"
fi
if [[ -z "$baseline_migrations" && -d migrations ]]; then
  baseline_migrations="$(find migrations -maxdepth 1 -type f -name '*.sql' -exec basename {} \; | sort | paste -sd, -)"
fi

if [[ -n "$candidate_migrations" && -n "$baseline_migrations" && "$ACK_MIGRATIONS" != "1" ]]; then
  new_migrations="$(python3 - "$baseline_migrations" "$candidate_migrations" <<'PY'
import sys
old = {x.strip() for x in sys.argv[1].split(',') if x.strip()}
new = {x.strip() for x in sys.argv[2].split(',') if x.strip()}
# Migration 041 is handled automatically by start.sh pull.
added = sorted(x for x in (new - old) if x != '041_native_sandbox_inline_assets.sql')
print(', '.join(added))
PY
)"
  if [[ -n "$new_migrations" ]]; then
    log "BLOCKED: candidate image introduces new manual SQL migration(s): $new_migrations"
    log "Review migrations, apply if required, then re-run with --ack-migrations."
    notify_mac "LoopForge 升级已拦截" "发现新 SQL 迁移: $new_migrations"
    exit 2
  fi
fi

# Re-check active runs right before backup and restart.
active_runs="$(query_active_runs)"
if [[ "$active_runs" != "0" && "$FORCE" != "1" ]]; then
  log "Deferred upgrade right before restart: $active_runs active run(s) started."
  exit 0
fi

# Take compressed MySQL backup and retain newest 10.
backup_ts="$(date -u +%Y%m%dT%H%M%SZ)"
backup_file=".local/backups/loopforge-${backup_ts}.sql.gz"
log "Backing up MySQL to $backup_file ..."
(
  umask 077
  dump_mysql_backup | gzip -c > "${backup_file}.partial"
  mv "${backup_file}.partial" "$backup_file"
)
while IFS= read -r old_backup; do
  [[ -n "$old_backup" ]] && rm -f -- "$old_backup"
done < <(ls -1t .local/backups/loopforge-*.sql.gz 2>/dev/null | tail -n +11 || true)

# Apply upgrade via official start.sh pull path (preserves hostname + sandbox catalog check).
log "Applying upgrade via ./start.sh pull ..."
./start.sh pull

# Verify health endpoint.
log "Verifying http://127.0.0.1:8090/api/health ..."
curl -fsS --max-time 10 http://127.0.0.1:8090/api/health >/dev/null

if [[ -n "$candidate_migrations" ]]; then
  printf '%s\n' "$candidate_migrations" > "$baseline_file"
fi

new_cid="$(compose ps -q platform)"
new_commit="$(docker_access image inspect --format '{{index .Config.Labels "io.loopforge.fork-commit"}}' "$TARGET_IMAGE" 2>/dev/null || true)"
log "Upgrade succeeded: container=$new_cid image=$TARGET_IMAGE commit=${new_commit:-unknown} backup=$backup_file"
notify_mac "LoopForge 已自动升级" "已更新至 ${TARGET_IMAGE} (${new_commit:0:8})"
