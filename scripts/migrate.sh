#!/bin/sh
# Usage: scripts/migrate.sh up|down
#   up    applies every migrations/*.up.sql not yet recorded in schema_migrations
#   down  reverts only the most recently applied migration
# Each migration and its bookkeeping row run in ONE transaction.
# Override PSQL / MIGRATIONS_DIR to target another database or folder.
set -eu

PSQL=${PSQL:-docker compose exec -T postgres psql -U tomato -d tomato}
DIR=${MIGRATIONS_DIR:-$(dirname "$0")/../migrations}

run() { $PSQL -v ON_ERROR_STOP=1 -q "$@"; }
# the files carry their own BEGIN/COMMIT; strip them so we can add the bookkeeping inside one transaction
body() { sed -e '/^BEGIN;$/d' -e '/^COMMIT;$/d' "$1"; }

run -c "SET client_min_messages = warning;
CREATE TABLE IF NOT EXISTS schema_migrations (
  version TEXT PRIMARY KEY, applied_at TIMESTAMPTZ NOT NULL DEFAULT now())"

case "${1:-}" in
up)
  for f in $(ls "$DIR"/*.up.sql | sort); do
    v=$(basename "$f" .up.sql)
    applied=$(run -tA -c "SELECT 1 FROM schema_migrations WHERE version = '$v'")
    if [ -n "$applied" ]; then continue; fi
    echo "applying $v"
    { echo "BEGIN;"; body "$f"
      echo "INSERT INTO schema_migrations (version) VALUES ('$v');"
      echo "COMMIT;"; } | run
  done
  echo "up to date"
  ;;
down)
  v=$(run -tA -c "SELECT version FROM schema_migrations ORDER BY version DESC LIMIT 1")
  if [ -z "$v" ]; then echo "nothing to revert"; exit 0; fi
  echo "reverting $v"
  { echo "BEGIN;"; body "$DIR/$v.down.sql"
    echo "DELETE FROM schema_migrations WHERE version = '$v';"
    echo "COMMIT;"; } | run
  ;;
*)
  echo "usage: $0 up|down" >&2; exit 2
  ;;
esac
