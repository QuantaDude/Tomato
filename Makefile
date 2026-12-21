.PHONY: up down logs api worker test race vet fmt tidy migrate-up migrate-down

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

test:
	go test ./...

race:
	go test -race ./...

vet:
	go vet ./...

fmt:
	gofmt -w $$(find . -name '*.go' -not -path './vendor/*')

tidy:
	go mod tidy

migrate-up:
	docker compose exec -T postgres psql -v ON_ERROR_STOP=1 -U tomato -d tomato < migrations/000001_init.up.sql

migrate-down:
	docker compose exec -T postgres psql -v ON_ERROR_STOP=1 -U tomato -d tomato < migrations/000001_init.down.sql


