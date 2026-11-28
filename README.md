# Trackmate

Trackmate is a Telegram accountability bot for one daily focus task per participant, recurring routines, seasonal goals, and a shared progress stream.

Trackmate 2.0 is Go-only. The active local runtime is:

- `trackmate-api`: Telegram long-polling API process.
- `trackmate-worker`: daily task transitions, alert dispatch, progress outbox publishing, and local-only E2E control.
- `migrate`: goose migrations.
- PostgreSQL: primary state store.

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
make setup
cp .env.example .env
make docker-up
docker compose ps
```

The local Compose override makes services start only through an explicit
command; restarting Docker Desktop does not start them automatically. Run
`make down` when the local stack is no longer needed. `make docker-up` also
caps unused BuildKit cache at 2 GB after a successful build without removing
images, containers, or volumes. The base Compose file retains the production
restart policy.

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

```bash
make setup               # go mod tidy
make test                # Go tests; PostgreSQL coverage requires TRACKMATE_TEST_DATABASE_URL
make lint                # gofmt drift check
make vet                 # Go vet under cmd/ and internal/
make check               # lint, vet, and tests
make migrate             # apply goose migrations
make api                 # run Telegram poller
make worker              # run background worker
make docker-up           # build and start Docker services
make docker-cache-prune  # cap unused local BuildKit cache at 2 GB
make docker-reset        # remove Docker volume and restart stack
make docker-db-backup    # create logical PostgreSQL dump
make docker-db-backup-stop  # backup after stopping api and worker
make docker-db-restore FILE=backups/trackmate.dump
make down                # stop Docker services
make logs                # follow api, worker, and migrate logs
make logs-all            # follow all Docker Compose logs
make logs-db             # follow PostgreSQL logs
make clean               # remove generated local artifacts
```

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
