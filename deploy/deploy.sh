#!/usr/bin/env bash
# Update the lastmile app on this server, safely.
#
#   ./deploy.sh              deploy the latest approved main from GitHub
#   ./deploy.sh --to REF     deploy a given commit or tag (use this to roll back)
#   ./deploy.sh --status     show what is running now and recent deploys
#
# Steps: check the checkout is clean, fetch, back up the database, build the
# image (tagged with the commit, so an old one can be reused), run migrations
# while the old version keeps running, restart the app, then wait until Docker reports it healthy and the API
# answers. If any step fails it stops, prints the app's last log lines and the
# command to roll back. It never rolls back by itself: migrations only add
# (expand/contract), so the previous version still runs on the new schema.
#
# Settings (environment):
#   DEPLOY_LOG      where each deploy is recorded (default: ~/lastmile-deploy.log)
#   SKIP_BACKUP=1   skip the pre-deploy backup (first deploy only, when there is no database yet)
#   WAIT_SECONDS    how long to wait for the app to become healthy (default: 120)
set -euo pipefail

cd "$(dirname "$0")"
DEPLOY_LOG="${DEPLOY_LOG:-$HOME/lastmile-deploy.log}"
WAIT_SECONDS="${WAIT_SECONDS:-120}"
compose() { docker compose -f compose.yaml "$@"; }
# The monitoring stack shares this project name; it is not an orphan.
export COMPOSE_IGNORE_ORPHANS=1
say() { echo "$(date -u +%FT%TZ) $*"; }
die() { echo "deploy FAILED: $*" >&2; exit 1; }

target="origin/main"
case "${1:-}" in
  "") ;;
  --to)
    [ -n "${2:-}" ] || die "usage: ./deploy.sh --to <commit or tag>"
    target="$2" ;;
  --status)
    echo "checked out: $(git log -1 --format='%h %s (%cr)')"
    compose ps
    echo
    echo "recent deploys:"
    tail -n 10 "$DEPLOY_LOG" 2>/dev/null || echo "  (none recorded)"
    exit 0 ;;
  -h|--help)
    sed -n '2,19p' "$0" | sed 's/^# \{0,1\}//'
    exit 0 ;;
  *) die "unknown option $1 (try --help)" ;;
esac

# ---- 1. Preconditions -------------------------------------------------------
[ -f .env ] || die "deploy/.env is missing (copy .env.example and fill it in)"
[ -d secrets ] || die "deploy/secrets is missing (run ./gen-secrets.sh first)"
command -v docker >/dev/null || die "docker is not installed"
docker info >/dev/null 2>&1 || die "cannot reach Docker. Try: sudo systemctl start docker"
if ! git diff --quiet || ! git diff --cached --quiet; then
  git status --short
  die "the checkout has local changes to tracked files: commit, stash or discard them first"
fi

# One deploy at a time.
exec 9>"${TMPDIR:-/tmp}/lastmile-deploy.$(id -u).lock"
flock -n 9 || die "another deploy is running"

previous="$(git rev-parse HEAD)"
say "fetching from GitHub"
git fetch --quiet --tags origin
new="$(git rev-parse --verify --quiet "$target^{commit}")" || die "no such commit or tag: $target"

if [ "$target" = "origin/main" ]; then
  # Only ever move forward along main; never deploy a branch by accident.
  git merge-base --is-ancestor "$previous" "$new" ||
    die "origin/main does not contain the current commit (were you on another branch?). Use --to to choose explicitly."
fi

short="$(git rev-parse --short=12 "$new")"
if [ "$new" = "$previous" ]; then
  say "already at $short; rebuilding and restarting anyway"
else
  echo "changes to deploy:"
  git log --oneline "$previous..$new" 2>/dev/null | sed 's/^/  /' || true
  if git merge-base --is-ancestor "$new" "$previous"; then
    echo "  (this is a ROLL BACK from $(git rev-parse --short=12 "$previous"))"
  fi
fi

# ---- 2. Back up first -------------------------------------------------------
if [ "${SKIP_BACKUP:-}" = 1 ]; then
  say "skipping backup (SKIP_BACKUP=1)"
elif docker volume inspect lastmile_pgdata >/dev/null 2>&1; then
  if [ -z "$(compose ps -q --status running postgres)" ]; then
    say "the database is stopped, starting it"
    compose up -d --wait postgres || die "the database did not start, nothing was changed"
  fi
  say "backing up the database"
  ./backup.sh || die "backup failed, nothing was changed"
else
  die "this server has no lastmile database yet. If it is a new server run: SKIP_BACKUP=1 ./deploy.sh"
fi

# ---- 3. Check out and build -------------------------------------------------
say "checking out $short"
if [ "$target" = "origin/main" ]; then
  git checkout --quiet main
  git merge --quiet --ff-only "$new"
else
  git checkout --quiet --detach "$new"
fi

# Compose reads the version from .env. It is saved there too, so that later
# commands (restore-drill.sh, the monitoring stack, a manual "up") use this
# version and not an old image.
old_version="$(sed -n 's/^LASTMILE_VERSION=//p' .env | tail -n 1)"
save_version() {
  local tmp
  tmp="$(mktemp .env.XXXXXX)"
  { grep -v '^LASTMILE_VERSION=' .env || true; echo "LASTMILE_VERSION=$1"; } > "$tmp"
  chmod --reference=.env "$tmp"
  mv -f "$tmp" .env
}
export LASTMILE_VERSION="$short"
if docker image inspect "lastmile:$short" >/dev/null 2>&1; then
  say "image lastmile:$short already built, reusing it"
else
  say "building lastmile:$short"
  compose build --quiet migrate
fi

# ---- 4. Migrate and restart -------------------------------------------------
fail() {
  echo
  echo "---- last app log lines ----"
  compose logs --tail 40 migrate lastmile 2>&1 || true
  echo "----------------------------"
  echo "$(date -u +%FT%TZ) FAILED $short (was $(git rev-parse --short=12 "$previous"))" >> "$DEPLOY_LOG"
  echo
  # Suggest the last version that deployed cleanly, else the one we replaced.
  back="$(awk '$2 == "OK" { v = $3 } END { print v }' "$DEPLOY_LOG" 2>/dev/null || true)"
  [ -n "$back" ] && [ "$back" != "$short" ] || back="$(git rev-parse --short=12 "$previous")"
  if [ "$back" = "$short" ]; then
    echo "This version was already running before; fix the cause (see the log above) and run ./deploy.sh again."
  else
    echo "To roll back:  ./deploy.sh --to $back"
    echo "To move forward again after a roll back:  git checkout main && ./deploy.sh"
  fi
  die "$1"
}

# Migrations first, on their own: "up" would stop the running app before
# migrating, so a failed migration would take the service down.
say "running migrations"
compose up -d --wait postgres || fail "the database did not start"
if ! compose run --rm --no-deps -T migrate; then
  echo "$(date -u +%FT%TZ) FAILED $short (migrations; still running ${old_version:-the old version})" >> "$DEPLOY_LOG"
  die "migrations failed (see above). The app was not touched and the old version is still running"
fi

say "restarting the app"
save_version "$short"
# No --remove-orphans: the monitoring stack shares this project name and
# would be removed.
compose up -d || fail "docker compose up failed"

# ---- 5. Wait until healthy --------------------------------------------------
app="$(compose ps -q lastmile)"
[ -n "$app" ] || fail "the app container is not running"
say "waiting for the app to report healthy (up to ${WAIT_SECONDS}s)"
deadline=$((SECONDS + WAIT_SECONDS))
while :; do
  health="$(docker inspect -f '{{if .State.Health}}{{.State.Health.Status}}{{else}}none{{end}}' "$app" 2>/dev/null || echo gone)"
  running_image="$(docker inspect -f '{{.Config.Image}}' "$app" 2>/dev/null || true)"
  case "$health" in
    healthy) break ;;
    none) # versions from before the health check existed
      say "this version has no health check; checking the API only"
      sleep 5
      break ;;
    gone) fail "the app container stopped" ;;
  esac
  [ "$SECONDS" -lt "$deadline" ] || fail "the app did not become healthy within ${WAIT_SECONDS}s (status: $health)"
  sleep 3
done
[ "$running_image" = "lastmile:$short" ] || fail "the app is running $running_image, not lastmile:$short"

port="$(sed -n 's/^LASTMILE_HOST_PORT=//p' .env | tail -n 1)"
port="${port:-8080}"
curl -fsS -m 5 "http://127.0.0.1:$port/healthz" >/dev/null ||
  fail "the API does not answer on 127.0.0.1:$port/healthz"

# ---- 6. Done ---------------------------------------------------------------
echo "$(date -u +%FT%TZ) OK $short (was $(git rev-parse --short=12 "$previous"))" >> "$DEPLOY_LOG"
# Remove build leftovers; tagged images stay so you can roll back without a rebuild.
docker image prune -f >/dev/null 2>&1 || true
say "deployed $short: healthy, API answering on 127.0.0.1:$port"
