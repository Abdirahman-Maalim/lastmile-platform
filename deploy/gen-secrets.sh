#!/bin/sh
# Creates deploy/secrets once. Refuses to overwrite: a lost data key makes
# encrypted fields unreadable.
set -eu

dir="$(cd "$(dirname "$0")" && pwd)/secrets"
if [ -e "$dir" ]; then
  echo "refusing to overwrite $dir" >&2
  exit 1
fi

umask 077
mkdir "$dir"
chmod 700 "$dir"

rand() { openssl rand -hex 32; }
super_pw=$(rand)
owner_pw=$(rand)
app_pw=$(rand)

printf '%s\n' "$super_pw" > "$dir/pg_superuser_password"
printf '%s\n' "$owner_pw" > "$dir/pg_owner_password"
printf '%s\n' "$app_pw" > "$dir/pg_app_password"
printf 'postgres://lastmile_owner:%s@postgres:5432/lastmile?sslmode=disable\n' "$owner_pw" > "$dir/migration_database_url"
printf 'postgres://lastmile_app:%s@postgres:5432/lastmile?sslmode=disable\n' "$app_pw" > "$dir/database_url"
openssl rand -base64 32 > "$dir/data_key"
: > "$dir/smtp_password"
rand > "$dir/grafana_admin_password"
: > "$dir/alertmanager_smtp_password"

# Readable inside the containers (non-root UIDs); the 700 directory keeps
# other host users out.
chmod 644 "$dir"/*

echo "secrets written to $dir"
echo "back up $dir/data_key separately from the database"
