# Локальная разработка: PostgreSQL в Docker, бот — на компьютере.
SHELL := bash
COMPOSE := docker compose --env-file .env -f compose.yaml -f compose.local.yaml

.PHONY: setup db db-stop db-logs run health test test-integration lint fmt experiment build docker-up docker-down

setup: ## создать .env и заполнить секреты
	@bash scripts/setup.sh

db: ## запустить PostgreSQL и дождаться готовности
	@test -f .env || (echo "Сначала выполните make setup" && exit 1)
	$(COMPOSE) up -d --wait --wait-timeout 90 db

db-stop: ## остановить PostgreSQL, данные сохраняются
	$(COMPOSE) stop db

db-logs:
	$(COMPOSE) logs --tail 100 db

run: db ## запустить бота (Ctrl+C — остановка)
	go run ./cmd/bot

health: ## проверить работающего бота
	go run ./cmd/bot healthcheck

test: ## модульные тесты без Telegram, LLM и БД
	go test ./...

# Интеграционные тесты хранилища на локальном PostgreSQL (каждый тест — в своей схеме).
test-integration: db
	@set -a; source .env; set +a; \
	TEST_DATABASE_URL="postgres://$$POSTGRES_USER:$$POSTGRES_PASSWORD@$$POSTGRES_HOST:$$POSTGRES_PORT/$$POSTGRES_DB" \
	go test -count=1 ./internal/storage/ -v

lint: ## статические проверки
	@test -z "$$(gofmt -l .)" || (echo "Не отформатированы:"; gofmt -l .; exit 1)
	go vet ./...

fmt:
	gofmt -w .

# Эксперимент по набору docs/evaluation/lab1-temperature.json.
# Один случай: make experiment ONLY=temperature
experiment:
	go run ./cmd/experiment $(if $(ONLY),-only "$(ONLY)")

build:
	go build -o bin/bot ./cmd/bot

docker-up: ## бот и БД целиком в Docker
	$(COMPOSE) --profile bot up -d --build --wait

docker-down:
	$(COMPOSE) --profile bot down
