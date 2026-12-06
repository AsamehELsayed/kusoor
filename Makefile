include .env
export

.PHONY: db-up db-down migrate-up migrate-down sqlc test run-api

db-up:
	docker compose up -d --wait

db-down:
	docker compose down

migrate-up:
	goose up

migrate-down:
	goose down

sqlc:
	sqlc generate

test:
	go test -race ./...

run-api:
	go run ./cmd/api
