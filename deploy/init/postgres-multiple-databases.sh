#!/bin/bash
# Creates one database per service.
#
# Each service owns its schema and nobody reads another service's tables — the
# same boundary production enforces with separate instances. Sharing one
# Postgres locally keeps the dev environment small without blurring that line.

set -euo pipefail

create_database() {
  local database=$1
  echo "creating database '$database'"
  psql -v ON_ERROR_STOP=1 --username "$POSTGRES_USER" <<-EOSQL
      CREATE DATABASE "$database";
      GRANT ALL PRIVILEGES ON DATABASE "$database" TO $POSTGRES_USER;
EOSQL
}

if [ -n "${POSTGRES_MULTIPLE_DATABASES:-}" ]; then
  for db in $(echo "$POSTGRES_MULTIPLE_DATABASES" | tr ',' ' '); do
    create_database "$db"
  done
  echo "all databases created"
fi
