#!/usr/bin/env bash
# Restore drill: proves a backup can actually be restored. It restores a dump
# into a scratch database (lastmile_restore_drill) on the same Postgres,
# compares it with the live database, checks the data key still decrypts phone
# numbers, then drops the scratch database. The live database is never touched.
#
#   deploy/restore-drill.sh                 # newest dump in deploy/backups
#   deploy/restore-drill.sh path/to.dump    # a specific dump
#   KEEP=1 deploy/restore-drill.sh          # keep the scratch database afterwards
set -euo pipefail

cd "$(dirname "$0")"
BACKUP_DIR="${BACKUP_DIR:-$PWD/backups}"
DRILL=lastmile_restore_drill
compose() { docker compose -f compose.yaml "$@"; }
psql_c() { compose exec -T postgres psql -U postgres -v ON_ERROR_STOP=1 -qtA "$@"; }

newest() {
  find "$BACKUP_DIR" -maxdepth 1 -name 'lastmile-*.dump' -printf '%T@ %p\n' 2>/dev/null |
    sort -n | tail -1 | cut -d' ' -f2-
}
dump="${1:-$(newest)}"
[ -n "$dump" ] && [ -f "$dump" ] || { echo "no dump found in $BACKUP_DIR" >&2; exit 1; }
echo "dump: $dump"
start=$(date +%s)

if [ -f "$dump.sha256" ]; then
  (cd "$(dirname "$dump")" && sha256sum --quiet -c "$(basename "$dump").sha256")
  echo "checksum ok"
fi

# Decrypted phone numbers pass through this folder: only we may read it, and
# it always goes at the end.
umask 077
work="$(mktemp -d)"
cleanup() {
  rm -rf "$work"
  if [ "${KEEP:-0}" != 1 ]; then
    psql_c -d postgres -c "DROP DATABASE IF EXISTS $DRILL WITH (FORCE)" >/dev/null || true
  fi
}
trap cleanup EXIT

psql_c -d postgres -c "DROP DATABASE IF EXISTS $DRILL WITH (FORCE)"
psql_c -d postgres -c "CREATE DATABASE $DRILL OWNER lastmile_owner"
compose exec -T postgres pg_restore -U postgres -d "$DRILL" --exit-on-error < "$dump"
# A new database lets everyone connect; the live one does not. Match it.
psql_c -d "$DRILL" -c "REVOKE ALL ON DATABASE $DRILL FROM PUBLIC; GRANT CONNECT ON DATABASE $DRILL TO lastmile_app" >/dev/null
echo "restored into $DRILL"

# Same migrations, and the same rows (the live side may have moved on since
# the dump was taken, so counts are shown, not required to match).
live_v="$(psql_c -d lastmile -c "SELECT string_agg(version, ',' ORDER BY version) FROM schema_migrations")"
drill_v="$(psql_c -d "$DRILL" -c "SELECT string_agg(version, ',' ORDER BY version) FROM schema_migrations")"
if [ "$live_v" != "$drill_v" ]; then
  echo "migrations differ: live $live_v, restored $drill_v (fine if a migration ran after the dump)"
fi
echo "migrations in the backup: ${drill_v##*,}"

printf '%-18s %10s %10s\n' table live restored
for t in clients api_keys probes sims test_plans test_runs messages incidents run_receipts quality_alerts; do
  l="$(psql_c -d lastmile -c "SELECT count(*) FROM $t")"
  d="$(psql_c -d "$DRILL" -c "SELECT count(*) FROM $t")"
  printf '%-18s %10s %10s\n' "$t" "$l" "$d"
done

# The real test: can the app read the restored data with our data key?
url="$(sed "s#/lastmile?#/$DRILL?#" secrets/database_url)"
if compose run --rm --no-deps -T -e LASTMILE_DATABASE_URL_FILE= -e LASTMILE_DATABASE_URL="$url" \
     lastmile admin sim list > "$work/sims.json" 2>"$work/err"; then
  n="$(grep -c '"number"' "$work/sims.json" || true)"
  echo "app read the restored copy: $n SIM number(s) decrypted with the data key"
else
  echo "app could not read the restored copy:" >&2
  cat "$work/err" >&2
  exit 1
fi

echo "restore drill passed in $(( $(date +%s) - start ))s"
