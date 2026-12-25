#!/bin/bash
# CI job body: boot the API as production with RUN_WORKER=true on an
# empty database (the binary applies its own schema) and smoke it.
# No dev seed: it refuses outside development, so no HTTPyac here.
set -euo pipefail

: "${DATABASE_URL:?DATABASE_URL must point at the CI Postgres}"
: "${REDIS_ADDR:?REDIS_ADDR must point at the CI Redis}"
BASE_URL=${BASE_URL:-http://127.0.0.1:8080}
# the organisers' documented secret (docs/PROBLEM.md), so the smoke
# signs its own webhooks the way their tests will
: "${WEBHOOK_SECRET:=whsec_aiopen_r2_test}"

cd "$(dirname "$0")/.."

echo "== building cmd/api"
go build -o /tmp/tomato-prod-api ./cmd/api

echo "== starting the API (production, RUN_WORKER=true)"
API_LOG=/tmp/tomato-prod-api.log
APP_ENV=production RUN_WORKER=true HTTP_ADDR=127.0.0.1:8080 \
	JWT_SECRET=ci-production-smoke-secret-32-bytes-long \
	WEBHOOK_SECRET="$WEBHOOK_SECRET" \
	ADMIN_EMAIL=ops@tomato.example ADMIN_PASSWORD=ci-ops-password-1234 \
	/tmp/tomato-prod-api >"$API_LOG" 2>&1 &
API_PID=$!
trap 'kill "$API_PID" 2>/dev/null || true' EXIT

wait_up() {
	for _ in $(seq 1 60); do
		if curl -fsS "$BASE_URL/healthz" >/dev/null 2>&1; then return 0; fi
		if ! kill -0 "$API_PID" 2>/dev/null; then
			echo "the API exited during startup:"; cat "$API_LOG"; exit 1
		fi
		sleep 1
	done
	echo "the API never became healthy:"; cat "$API_LOG"; exit 1
}
wait_up

assert_status() { # method url expected body [token] [extra header]
	local method=$1 url=$2 expected=$3 body=$4 token=${5:-} header=${6:-}
	local args=(-sS -o /tmp/smoke-body.json -w '%{http_code}' -X "$method" \
		"$BASE_URL$url" -H 'Content-Type: application/json')
	[ -n "$token" ] && args+=(-H "Authorization: Bearer $token")
	[ -n "$header" ] && args+=(-H "$header")
	[ -n "$body" ] && args+=(-d "$body")
	local status
	status=$(curl "${args[@]}")
	if [ "$status" != "$expected" ]; then
		echo "assertion failed: $method $url answered $status, want $expected"
		echo "body: $(cat /tmp/smoke-body.json)"; tail -5 "$API_LOG"; exit 1
	fi
}

# sign_webhook sets WEBHOOK_SIGNATURE for exactly the bytes of $1: the
# HMAC covers "<t>.<raw body>", the brief's format (ARCHITECTURE 9)
sign_webhook() {
	local t digest
	t=$(date +%s)
	digest=$(printf '%s.%s' "$t" "$1" |
		openssl dgst -sha256 -hmac "$WEBHOOK_SECRET" | awk '{print $NF}')
	WEBHOOK_SIGNATURE="t=$t,v1=$digest"
}

echo "== health and readiness"
curl -fsS "$BASE_URL/healthz" | grep -q '"ok"'
curl -fsS "$BASE_URL/readyz" | grep -q '"ready"'

echo "== admin login with the configured credentials"
assert_status POST /api/auth/login 200 \
	'{"email":"ops@tomato.example","password":"ci-ops-password-1234"}'

echo "== registering one actor per role"
assert_status POST /api/auth/register 201 \
	'{"email":"smoke-customer@tomato.example","password":"smoke-pass-1234","role":"customer","name":"Smoke Customer"}'
assert_status POST /api/auth/register 201 \
	'{"email":"smoke-restaurant@tomato.example","password":"smoke-pass-1234","role":"restaurant","name":"Smoke Restaurant","lat":28.61,"lng":77.20}'
RESTAURANT_ID=$(jq -r .id /tmp/smoke-body.json)
assert_status POST /api/auth/register 201 \
	'{"email":"smoke-rider@tomato.example","password":"smoke-pass-1234","role":"rider","name":"Smoke Rider"}'
RIDER_ID=$(jq -r .id /tmp/smoke-body.json)

assert_status POST /api/auth/login 200 \
	'{"email":"smoke-customer@tomato.example","password":"smoke-pass-1234"}'
CUSTOMER_TOKEN=$(jq -r .token /tmp/smoke-body.json)
assert_status POST /api/auth/login 200 \
	'{"email":"smoke-restaurant@tomato.example","password":"smoke-pass-1234"}'
RESTAURANT_TOKEN=$(jq -r .token /tmp/smoke-body.json)
assert_status POST /api/auth/login 200 \
	'{"email":"smoke-rider@tomato.example","password":"smoke-pass-1234"}'
RIDER_TOKEN=$(jq -r .token /tmp/smoke-body.json)

echo "== rider location ingestion"
assert_status POST "/api/riders/$RIDER_ID/location" 204 \
	'{"lat":28.611,"lng":77.201}' "$RIDER_TOKEN"

echo "== order creation and the payment gate"
assert_status POST /api/orders 201 \
	'{"restaurant_id":"'"$RESTAURANT_ID"'","items":[{"name":"Biryani","qty":1,"price":250.00}]}' \
	"$CUSTOMER_TOKEN" 'Idempotency-Key: smoke-'"$RANDOM$RANDOM"
ORDER_ID=$(jq -r .id /tmp/smoke-body.json)
assert_status POST "/api/orders/$ORDER_ID/status" 409 \
	'{"status":"ACCEPTED"}' "$RESTAURANT_TOKEN"
grep -q 'payment_required' /tmp/smoke-body.json

echo "== the signed webhook pays the order"
# a provider-style id, deliberately not a UUID: the brief only says "id"
# (DECISIONS 60), so the smoke proves that spelling works end to end
EVENT_ID="evt_smoke_$RANDOM$RANDOM"
WEBHOOK_BODY='{"id":"'"$EVENT_ID"'","type":"payment.succeeded","data":{"order_id":"'"$ORDER_ID"'","amount":250.00}}'
sign_webhook "$WEBHOOK_BODY"
assert_status POST /api/payments/webhook 200 "$WEBHOOK_BODY" "" "X-Signature: $WEBHOOK_SIGNATURE"
grep -q '"payment_status":"SUCCEEDED"' /tmp/smoke-body.json

echo "== forged and replayed webhooks leave state unchanged"
assert_status POST /api/payments/webhook 401 "$WEBHOOK_BODY" "" \
	"X-Signature: t=$(date +%s),v1=0000000000000000000000000000000000000000000000000000000000000000"
grep -q 'invalid_signature' /tmp/smoke-body.json
assert_status POST /api/payments/webhook 200 "$WEBHOOK_BODY" "" "X-Signature: $WEBHOOK_SIGNATURE"
grep -q '"duplicate":true' /tmp/smoke-body.json

echo "== the paid order: accept, READY, and dispatch through the live worker"
assert_status POST "/api/orders/$ORDER_ID/status" 200 \
	'{"status":"ACCEPTED"}' "$RESTAURANT_TOKEN"
assert_status POST "/api/orders/$ORDER_ID/status" 200 \
	'{"status":"READY"}' "$RESTAURANT_TOKEN"

echo "== the in-process worker offers the order to the online rider"
OFFER_ID=""
for _ in $(seq 1 30); do
	# keep the rider fresh: riders silent for 60 s leave the seen set
	assert_status POST "/api/riders/$RIDER_ID/location" 204 \
		'{"lat":28.611,"lng":77.201}' "$RIDER_TOKEN"
	OFFERS=$(curl -fsS -H "Authorization: Bearer $RIDER_TOKEN" \
		"$BASE_URL/api/riders/$RIDER_ID/offers")
	if [ "$(echo "$OFFERS" | jq -r '.offers | length')" -gt 0 ]; then
		OFFER_ID=$(echo "$OFFERS" | jq -r '.offers[0].offer_id')
		break
	fi
	sleep 1
done
if [ -z "$OFFER_ID" ]; then
	echo "the worker never offered the READY order to the rider"
	tail -10 "$API_LOG"; exit 1
fi
echo "   offer $OFFER_ID appeared"

echo "== the rider accepts, picks up and delivers"
assert_status POST "/api/riders/$RIDER_ID/offers/$OFFER_ID/accept" 200 '' "$RIDER_TOKEN"
assert_status POST "/api/orders/$ORDER_ID/status" 200 \
	'{"status":"PICKED_UP"}' "$RIDER_TOKEN"
assert_status POST "/api/orders/$ORDER_ID/status" 200 \
	'{"status":"DELIVERED"}' "$RIDER_TOKEN"

echo "== the delivered order's stream answers a snapshot and closes"
STREAM_BODY=$(curl -NsS --max-time 10 \
	-H "Authorization: Bearer $CUSTOMER_TOKEN" \
	"$BASE_URL/api/orders/$ORDER_ID/track")
echo "$STREAM_BODY" | grep -q '"type":"snapshot"'
echo "$STREAM_BODY" | grep -q '"status":"DELIVERED"'

echo "== the in-process worker is running"
grep -q 'RUN_WORKER is on: dispatch worker running in-process' "$API_LOG"

echo "== graceful shutdown under SIGTERM"
kill -TERM "$API_PID"
wait "$API_PID"
trap - EXIT
grep -q 'shutting down worker' "$API_LOG"
echo "production smoke: passed"
