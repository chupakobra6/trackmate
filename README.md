# Trackmate

Trackmate is a Telegram accountability bot for one daily focus task per participant, recurring routines, seasonal goals, and a shared progress stream.

Trackmate 2.0 is Go-only. The active local runtime is:

- `trackmate-api`: Telegram long-polling API process.
- `trackmate-worker`: daily task transitions, alert dispatch, progress outbox publishing, and local-only E2E control.
- `migrate`: goose migrations.
- PostgreSQL: primary state store.

Служебные команды: `trackmate-healthcheck` проверяет готовность при локальном запуске и связь с PostgreSQL, `trackmate-report` формирует снимок и публикует [ежемесячный отчёт](docs/monthly-reports.md).

The product owns four forum topics:

- `Сегодня`
- `Рутины`
- `Цели`
- `Прогресс`

The old Materials feature was removed from runtime and schema. Migrations preserve daily tasks, reports, alerts, participants, workspaces, active product topic bindings, and non-material progress events. Material batches/items/progress and the Materials topic binding are intentionally dropped.

## Environment

Copy `.env.example` to `.env` and set `TRACKMATE__BOT_TOKEN`.

For local Docker, `docker-compose.yml` overrides `TRACKMATE__DATABASE_URL` to the Compose PostgreSQL service. PostgreSQL is published on `127.0.0.1:5432` by default.

Important variables:

- `TRACKMATE__BOT_TOKEN`
- `TRACKMATE__DATABASE_URL`
- `TRACKMATE__DEFAULT_TIMEZONE`
- `TRACKMATE__WORKER_TICK_SECONDS`
- `TRACKMATE__POLL_TIMEOUT_SECONDS`
- `TRACKMATE__ENVIRONMENT`
- `TRACKMATE__CONTROL_HTTP_ADDR` for non-production E2E control

Control endpoints are disabled when `TRACKMATE__ENVIRONMENT=production`.

## Quick Start

```bash
cp .env.example .env
# Укажи в .env токен разрешённого тестового бота в TRACKMATE__BOT_TOKEN.
make docker-up
docker compose ps
```

The local Compose override makes services start only through an explicit
command; restarting Docker Desktop does not start them automatically. Run
`make down` when the local stack is no longer needed. The base Compose file
retains the production restart policy.

`make docker-up` и `make dev` ждут миграций и готовности приложений.
При ошибке посмотри `make logs`. После успешного запуска команда ограничивает
неиспользуемый кэш BuildKit 2 ГБ, сохраняя образы, контейнеры и тома.

For local non-Docker processes:

```bash
make migrate
make api
```

In a second shell:

```bash
make worker
```

## Commands

Run `make help` for the maintained command list.

```bash
make check               # lint, vet, exhaustive, and tests
make logs                # follow api, worker, and migrate logs
```

See [Operations](docs/operations.md) for reset, backup, restore, and production update procedures.

Storage integration tests require a disposable PostgreSQL URL:

```bash
TRACKMATE_TEST_DATABASE_URL='postgres://postgres:postgres@localhost:5432/trackmate?sslmode=disable' make test
```

Тесты создают и удаляют временные схемы в этой базе. При заданном DSN `make test` и `make check` заново выполняют тесты, чтобы проверить текущее состояние базы. Без DSN они сообщают о пропуске интеграционных тестов PostgreSQL.

## Local E2E Control

When the worker runs with `TRACKMATE__CONTROL_HTTP_ADDR`, local-only endpoints are available:

```bash
curl -X POST 'http://127.0.0.1:8082/control/reset?chat_id=-1001234567890'
curl 'http://127.0.0.1:8082/control/topics?chat_id=-1001234567890'
curl -X POST 'http://127.0.0.1:8082/control/clock' \
  -H 'content-type: application/json' \
  -d '{"now":"2026-05-28T12:01:00Z"}'
curl -X POST 'http://127.0.0.1:8082/control/tick'
```

Use these only with disposable local/test Telegram groups and local databases.

## Repository Layout

- `cmd/`: process entrypoints.
- `internal/telegram/`: typed Bot API client, update structs, retry/error semantics, input extraction.
- `internal/bot/`: update routing and Telegram-facing handlers.
- `internal/app/`: setup, Today transitions, worker deliveries, and progress publishing use cases.
- `internal/storage/postgres/`: pgx storage, transactions, claims, control helpers.
- `internal/ui/`: Telegram HTML formatters and inline keyboards.
- `migrations/`: goose migrations.
- `e2e/telegram/`: Trackmate-owned JSONL scenarios for the sibling E2E runner.
- `docs/`: current architecture, operations, and ADRs.

## Documentation

- [docs/architecture.md](docs/architecture.md)
- [docs/operations.md](docs/operations.md)
- [Ежемесячные отчёты](docs/monthly-reports.md): снимок источников, подготовка в Codex, независимая проверка и одна публикация в «Прогрессе».
- [e2e/telegram/README.md](e2e/telegram/README.md)
- [docs/adr/0001-remove-materials-topic.md](docs/adr/0001-remove-materials-topic.md)

Keep machine-specific operational details out of tracked docs.
