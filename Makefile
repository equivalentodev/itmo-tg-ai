# Локальная разработка: PostgreSQL в Docker, бот — на компьютере.
SHELL := bash
COMPOSE := docker compose --env-file .env -f compose.yaml -f compose.local.yaml

.PHONY: setup db db-stop db-logs run health test test-integration lint fmt experiment routing routing-lab3 build mcp-server inspector docker-up docker-down

setup: ## создать .env и заполнить секреты
	@bash scripts/setup.sh

db: ## запустить PostgreSQL и дождаться готовности
	@test -f .env || (echo "Сначала выполните make setup" && exit 1)
	$(COMPOSE) up -d --wait --wait-timeout 90 db

db-stop: ## остановить PostgreSQL, данные сохраняются
	$(COMPOSE) stop db

db-logs:
	$(COMPOSE) logs --tail 100 db

run: db mcp-server ## запустить бота (Ctrl+C — остановка); бот сам запустит bin/mcp-server
	go run ./cmd/bot

mcp-server: ## собрать MCP-сервер (его запускает бот через stdio)
	go build -o bin/mcp-server ./cmd/mcp-server

# Независимая проверка MCP-сервера в MCP Inspector (нужен Node.js).
# add_reminder без доверенного контекста будет отклонён — это ожидаемо. Для ручного
# создания напоминаний используйте отдельную тестовую БД и MCP_DEV_OWNER_ID.
inspector: mcp-server
	npx @modelcontextprotocol/inspector bin/mcp-server

health: ## проверить работающего бота
	go run ./cmd/bot healthcheck

test: ## модульные тесты без Telegram, LLM и БД
	go test ./...

# Интеграционные тесты на локальном PostgreSQL (каждый тест — в своей схеме):
# хранилище, идемпотентность напоминаний, повтор update и конкурентное подтверждение.
test-integration: db
	@set -a; source .env; set +a; \
	TEST_DATABASE_URL="postgres://$$POSTGRES_USER:$$POSTGRES_PASSWORD@$$POSTGRES_HOST:$$POSTGRES_PORT/$$POSTGRES_DB" \
	go test -count=1 -run Integration ./internal/storage/ ./internal/assistant/ -v

lint: ## статические проверки
	@test -z "$$(gofmt -l .)" || (echo "Не отформатированы:"; gofmt -l .; exit 1)
	go vet ./...

fmt:
	gofmt -w .

# Эксперимент по набору docs/evaluation/lab1-temperature.json.
# Один случай: make experiment ONLY=temperature
experiment:
	go run ./cmd/experiment $(if $(ONLY),-only "$(ONLY)")

# Эксперимент ЛР2 по docs/evaluation/lab2-routing.json. Повторный прогон после
# изменения одного элемента: make routing LABEL=v2-описание
routing:
	go run ./cmd/routing -label $(or $(LABEL),v1) $(if $(ONLY),-only "$(ONLY)")

routing-lab3:
	go run ./cmd/routing -lab3 -set "$(or $(DATASET),docs/evaluation/lab3-routing.json)" -label "$(or $(LABEL),v1)" $(if $(ONLY),-only "$(ONLY)") $(if $(RESUME),-resume "$(RESUME)")

build:
	go build -o bin/bot ./cmd/bot
	go build -o bin/mcp-server ./cmd/mcp-server

docker-up: ## бот и БД целиком в Docker
	$(COMPOSE) --profile bot up -d --build --wait

docker-down:
	$(COMPOSE) --profile bot down
