.PHONY: up down logs api worker seed-dev reset-seed-dev ping-riders test race vet fmt verify tidy migrate-up migrate-down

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

# Development-only dataset. Sources .env when present, then requires the
# seed's own opt-in flag so it can never run against a stray database.
seed-dev:
	@set -a; [ -f .env ] && . ./.env; set +a; \
	SEED_DEVELOPMENT=true go run ./cmd/seed

# Same guards as seed-dev, but restores the seed-owned scenarios after
# manual play has progressed them; unrelated records are untouched.
reset-seed-dev:
	@set -a; [ -f .env ] && . ./.env; set +a; \
	SEED_DEVELOPMENT=true go run ./cmd/seed --reset

# Keeps the seeded riders' Redis presence fresh (every 5 s) so dispatch
# testing sees a live fleet; the same opt-in guards as the seed apply.
ping-riders:
	@set -a; [ -f .env ] && . ./.env; set +a; \
	SEED_DEVELOPMENT=true go run ./cmd/ping-riders

test:
	go test ./...

race:
	go test -race ./...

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
	go test -race ./...
	sh scripts/check-comments.sh
	@echo "verify: all checks passed"

tidy:
	go mod tidy

migrate-up:
	sh scripts/migrate.sh up

migrate-down:   # reverts the latest migration only
	sh scripts/migrate.sh down
