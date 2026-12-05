#!/usr/bin/env bash
set -euo pipefail

DB_SERVICE="${DB_SERVICE:-postgres}"
DB_USER="${DB_USER:-chirp}"
DB_NAME="${DB_NAME:-chirp}"
SEED_FILE="${SEED_FILE:-data/seed_tweets.csv}"

psql_exec() {
  docker compose exec -T "$DB_SERVICE" \
    psql -v ON_ERROR_STOP=1 -U "$DB_USER" -d "$DB_NAME" "$@"
}

import_seed() {
  psql_exec -c "TRUNCATE TABLE staging_tweets;"
  psql_exec -c "\copy staging_tweets (id, username, name, text, date, likes, retweets, comments) FROM STDIN WITH (FORMAT csv, HEADER true)" \
    < "$SEED_FILE"
  psql_exec < app/import_seed.sql
}

get_counts() {
  psql_exec -At -F',' -c "
    SELECT
      (SELECT count(*) FROM users),
      (SELECT count(*) FROM tweets),
      (SELECT count(*) FROM staging_tweets),
      (SELECT count(*) FROM tweets) - (SELECT count(DISTINCT id) FROM tweets),
      (SELECT count(*) FROM users) - (SELECT count(DISTINCT username) FROM users);
  "
}

echo "Applying app/schema.sql..."
psql_exec < app/schema.sql

echo "Running first import from $SEED_FILE..."
import_seed
FIRST_RUN="$(get_counts)"
echo "Pass 1 (users,tweets,staging,dup_tweets,dup_users): $FIRST_RUN"

echo "Running second import (idempotency check)..."
import_seed
SECOND_RUN="$(get_counts)"
echo "Pass 2 (users,tweets,staging,dup_tweets,dup_users): $SECOND_RUN"

IFS=',' read -r u1 t1 s1 dt1 du1 <<< "$FIRST_RUN"
IFS=',' read -r u2 t2 s2 dt2 du2 <<< "$SECOND_RUN"

if [[ "$u1" != "$u2" || "$t1" != "$t2" || "$s2" != "0" || "$dt2" != "0" || "$du2" != "0" ]]; then
  echo "ERROR: Idempotency check failed." >&2
  exit 1
fi

echo "OK: Double-import produced identical counts ($u2 users, $t2 tweets) and zero duplicates."
