.PHONY: run build test lint deploy docker-up docker-down db-up db-down migrate

run:
	go run ./cmd/api

build:
	go build -o bin/api ./cmd/api
	go build -o bin/migrate ./cmd/migrate
	go build -o bin/aura-admin ./cmd/aura-admin

# Needs Docker (testcontainers), or TEST_DATABASE_URL pointing at a superuser DSN.
test:
	go test ./...

# Local PostgreSQL in Docker (the db service of docker-compose.yml).
db-up:
	docker compose up -d --wait db

db-down:
	docker compose stop db

migrate: export DATABASE_MIGRATE_URL ?= postgres://aura_migrator:dev@127.0.0.1:5432/aura?sslmode=disable
migrate:
	go run ./cmd/migrate up

lint:
	golangci-lint run

deploy:
	./scripts/deploy.sh

docker-up:
	docker compose up --build -d --wait --wait-timeout 1800

docker-down:
	docker compose down
