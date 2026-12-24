#!/bin/bash
# CI job body: run the whole manual HTTPyac suite against a real API.
# The API runs without RUN_WORKER on purpose: files assert exact
# statuses, so the reconciler must not create offers mid-suite.
set -euo pipefail

: "${DATABASE_URL:?DATABASE_URL must point at the CI Postgres}"
: "${REDIS_ADDR:?REDIS_ADDR must point at the CI Redis}"

# pinned exactly: httpyac@6 would fetch whatever the latest 6.x is on
# each run, so the suite would not be reproducible
HTTPYAC_VERSION=6.16.7

# the seed and the API both load the full config, so the job needs the
# same secrets the test job uses unless the caller set its own
export JWT_SECRET=${JWT_SECRET:-ci-secret-that-is-long-enough-for-hmac-keys}
export WEBHOOK_SECRET=${WEBHOOK_SECRET:-whsec_aiopen_r2_test}

cd "$(dirname "$0")/.."

echo "== building cmd/api"
go build -o /tmp/tomato-httpyac-api ./cmd/api

echo "== restoring the development seed"
SEED_DEVELOPMENT=true APP_ENV=development SEED_ALLOWED_DATABASE=tomato \
	go run ./cmd/seed --reset

echo "== starting the API (dev, no in-process worker)"
API_LOG=/tmp/tomato-httpyac-api.log
APP_ENV=development RUN_WORKER=false HTTP_ADDR=127.0.0.1:8080 \
	/tmp/tomato-httpyac-api >"$API_LOG" 2>&1 &
API_PID=$!
trap 'kill "$API_PID" 2>/dev/null || true' EXIT

for _ in $(seq 1 60); do
	if curl -fsS http://127.0.0.1:8080/healthz >/dev/null 2>&1; then break; fi
	if ! kill -0 "$API_PID" 2>/dev/null; then
		echo "the API exited during startup:"; cat "$API_LOG"; exit 1
	fi
	sleep 1
done
curl -fsS http://127.0.0.1:8080/healthz >/dev/null

echo "== running the manual HTTPyac suite"
npx --yes "httpyac@${HTTPYAC_VERSION}" send 'test/manual/*.http' -e dev -a

kill "$API_PID"
wait "$API_PID" 2>/dev/null || true
trap - EXIT
echo "httpyac: all files passed"
