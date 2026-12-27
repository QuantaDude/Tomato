.PHONY: up down logs api worker web seed-dev reset-seed-dev ping-riders simulate test race vet fmt verify tidy migrate-up migrate-down

up:
	docker compose up --build -d

down:
	docker compose down

logs:
	docker compose logs -f --tail=100

api:
	go run ./cmd/api

worker:
	go run ./cmd/worker

# the web frontend (profile web in compose); plain-http localhost, so the
# Secure cookie flag is off for the local run
web:
	WEB_COOKIE_SECURE=false go run ./frontend/cmd/web

# Development-only dataset. cmd/seed reads .env itself (literally, no shell
# expansion) and requires the seed's own opt-in flag so it can never run
# against a stray database.
seed-dev:
	SEED_DEVELOPMENT=true go run ./cmd/seed

# Same guards as seed-dev, but restores the seed-owned scenarios after
# manual play has progressed them; unrelated records are untouched.
reset-seed-dev:
	SEED_DEVELOPMENT=true go run ./cmd/seed --reset

# Keeps the seeded riders' Redis presence fresh (every 5 s) so dispatch
# testing sees a live fleet; the same opt-in guards as the seed apply.
ping-riders:
	SEED_DEVELOPMENT=true go run ./cmd/ping-riders

# Step 8's black-box load and race test against a running API; the API
# needs EVAL_ENABLED=true and a worker (RUN_WORKER=true). Flags and the
# expected invariants are documented in the README's simulator section.
simulate:
	go run ./cmd/simulator

# -p 1: package tests share Redis logical databases (dispatch 11, httpapi
# 13, riders/support/ratelimit 14, the rate-limit countdowns from 9), so
# parallel package binaries would FlushDB each other's riders and counters
test:
	go test -p 1 ./...

race:
	go test -p 1 -race ./...

vet:
	go vet ./...

fmt:
	gofmt -w $$(find . -name '*.go' -not -path './vendor/*')

# Everything a step must pass before it is handed over (MILESTONES Step 1).
# Database-backed tests run when TEST_DATABASE_URL is set, otherwise they skip.
verify:
	@files=$$(gofmt -l $$(find . -name '*.go' -not -path './vendor/*')); \
	if [ -n "$$files" ]; then echo "gofmt needed:"; echo "$$files"; exit 1; fi
	go vet ./...
	go build ./...
	go test -p 1 -race ./...
	sh scripts/check-comments.sh
	@echo "verify: all checks passed"

tidy:
	go mod tidy

migrate-up:
	sh scripts/migrate.sh up

migrate-down:   # reverts the latest migration only
	sh scripts/migrate.sh down
