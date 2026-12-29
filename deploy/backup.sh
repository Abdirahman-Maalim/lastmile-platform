#!/usr/bin/env bash
# Nightly database backup: a compressed pg_dump of the lastmile database,
# checked and kept for KEEP_DAYS days. Run from cron or a systemd timer:
#   15 3 * * *  /home/ubuntu/lastmile-platform/deploy/backup.sh >> /home/ubuntu/lastmile-backup.log 2>&1
#
# Settings (environment):
#   BACKUP_DIR       where dumps go (default: deploy/backups, mode 700)
#   KEEP_DAYS        how many days of dumps to keep (default: 14)
#   BACKUP_PING_URL  optional: a dead-man check URL (e.g. Healthchecks) pinged
#                    on success, and with /fail on failure
#
# A dump holds client details and encrypted phone numbers, but not the data
# key: keep deploy/secrets backed up separately (see docs/runbooks.md).
set -euo pipefail

cd "$(dirname "$0")"
BACKUP_DIR="${BACKUP_DIR:-$PWD/backups}"
KEEP_DAYS="${KEEP_DAYS:-14}"
DB=lastmile
compose() { docker compose -f compose.yaml "$@"; }

ping() {
  [ -n "${BACKUP_PING_URL:-}" ] || return 0
  curl -fsS -m 10 --retry 3 "${BACKUP_PING_URL}$1" -o /dev/null || true
}
# On EXIT, not ERR: an ERR trap is skipped when the failure happens inside a
# function such as compose(), and the failure would pass unnoticed.
finish() {
  local rc=$?
  [ "$rc" -eq 0 ] && return
  rm -f "${tmp:-}"
  echo "$(date -u +%FT%TZ) backup FAILED (exit $rc)" >&2
  ping /fail
}
trap finish EXIT

umask 077
mkdir -p "$BACKUP_DIR"
chmod 700 "$BACKUP_DIR"

stamp="$(date -u +%Y-%m-%dT%H%M%SZ)"
out="$BACKUP_DIR/lastmile-$stamp.dump"
tmp="$out.partial"

echo "$(date -u +%FT%TZ) dumping $DB"
compose exec -T postgres pg_dump -U postgres -d "$DB" --format=custom --compress=6 > "$tmp"

# A dump that pg_restore cannot read is not a backup.
tables="$(compose exec -T postgres pg_restore --list < "$tmp" | grep -c ' TABLE ')"
if [ "$tables" -lt 10 ]; then
  echo "dump looks wrong: only $tables tables listed" >&2
  false
fi

mv "$tmp" "$out"
(cd "$BACKUP_DIR" && sha256sum "$(basename "$out")" > "$(basename "$out").sha256")
echo "wrote $out ($(du -h "$out" | cut -f1), $tables tables)"

# Keep KEEP_DAYS days; always keep the newest dump.
find "$BACKUP_DIR" -maxdepth 1 -name 'lastmile-*.dump*' -mtime +"$KEEP_DAYS" \
  ! -name "$(basename "$out")*" -print -delete
rm -f "$BACKUP_DIR"/*.partial

ping ""
