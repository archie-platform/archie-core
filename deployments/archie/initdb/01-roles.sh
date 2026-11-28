#!/bin/sh
# Runs once, on an empty data directory. The owner (POSTGRES_USER) runs
# migrations; archie_app is the runtime role and holds no DDL rights.
set -eu
psql -v ON_ERROR_STOP=1 --username "$POSTGRES_USER" --dbname "$POSTGRES_DB" \
  -v app_password="$ARCHIE_APP_PASSWORD" <<'SQL'
CREATE ROLE archie_app LOGIN PASSWORD :'app_password';
GRANT CONNECT ON DATABASE archie TO archie_app;
SQL
