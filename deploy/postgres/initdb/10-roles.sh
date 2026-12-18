#!/bin/sh
# Runs once, on first start with an empty data volume.
set -eu

owner_pw=$(cat /run/secrets/pg_owner_password)
app_pw=$(cat /run/secrets/pg_app_password)

psql -v ON_ERROR_STOP=1 --username "$POSTGRES_USER" --dbname postgres \
  -v owner_pw="$owner_pw" -v app_pw="$app_pw" <<'SQL'
CREATE ROLE lastmile_owner LOGIN PASSWORD :'owner_pw'
  NOSUPERUSER NOBYPASSRLS NOCREATEDB NOCREATEROLE;
CREATE ROLE lastmile_app LOGIN PASSWORD :'app_pw'
  NOSUPERUSER NOBYPASSRLS NOCREATEDB NOCREATEROLE;
CREATE DATABASE lastmile OWNER lastmile_owner;
REVOKE ALL ON DATABASE lastmile FROM PUBLIC;
GRANT CONNECT ON DATABASE lastmile TO lastmile_app;
SQL