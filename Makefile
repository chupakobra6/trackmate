.DEFAULT_GOAL := help

LOCAL_COMPOSE_FILES := docker-compose.yml:docker-compose.local.yml
LOCAL_COMPOSE := COMPOSE_FILE=$(LOCAL_COMPOSE_FILES) docker compose
LOCAL_UP := $(LOCAL_COMPOSE) up --build --wait --wait-timeout 60
GO_PACKAGES := ./cmd/... ./internal/...

.PHONY: help setup tidy fmt fmt-check lint vet test check migrate api worker e2e-render dev docker-up docker-cache-prune docker-reset docker-db-backup docker-db-backup-stop docker-db-restore clean down logs logs-all logs-db

help:
	@printf "Available commands:\n"
	@printf "  make setup              # go mod tidy\n"
	@printf "  make test               # Go tests, including PostgreSQL with TRACKMATE_TEST_DATABASE_URL\n"
	@printf "  make lint               # fail on gofmt drift under cmd/ and internal/\n"
	@printf "  make vet                # Go vet under cmd/ and internal/\n"
	@printf "  make check              # lint, vet, exhaustive, and test\n"
	@printf "  make migrate            # apply Go goose migrations\n"
	@printf "  make api                # run Go Telegram poller locally\n"
	@printf "  make worker             # run Go worker locally\n"
	@printf "  make e2e-render         # подготовить сценарии Trackmate для заданного чата\n"
	@printf "  make docker-up          # собрать локальный Docker-стек и дождаться готовности\n"
	@printf "  make docker-cache-prune # cap unused local BuildKit cache at 2 GB\n"
	@printf "  make docker-reset       # remove local Docker DB volume and restart stack\n"
	@printf "  make docker-db-backup   # create logical PostgreSQL dump\n"
	@printf "  make docker-db-backup-stop  # backup after stopping api and worker\n"
	@printf "  make docker-db-restore FILE=backups/trackmate.dump  # restore a local Trackmate project\n"
	@printf "  make down               # stop local Docker stack\n"
	@printf "  make logs               # follow api, worker, and migrate logs\n"
	@printf "  make logs-all           # follow all Docker Compose logs\n"
	@printf "  make logs-db            # follow PostgreSQL logs\n"
	@printf "  make clean              # remove generated local artifacts\n"

setup: tidy

tidy:
	go mod tidy

fmt:
	gofmt -w ./cmd ./internal

fmt-check:
	@out="$$(gofmt -l ./cmd ./internal)" || exit $$?; \
	if [ -n "$$out" ]; then \
		echo "gofmt drift detected:"; \
		echo "$$out"; \
		exit 1; \
	fi

lint: fmt-check

vet:
	go vet $(GO_PACKAGES)

test:
	@if [ -n "$$TRACKMATE_TEST_DATABASE_URL" ]; then \
		go test -count=1 $(GO_PACKAGES); \
	else \
		go test $(GO_PACKAGES) && printf '%s\n' 'PostgreSQL integration tests skipped. Set TRACKMATE_TEST_DATABASE_URL to a disposable database to run them.'; \
	fi

check: lint vet test
	go tool exhaustive $(GO_PACKAGES)

migrate:
	go run ./cmd/migrate

api:
	go run ./cmd/trackmate-api

worker:
	go run ./cmd/trackmate-worker

e2e-render:
	@sh scripts/render_telegram_e2e.sh

dev: docker-up

docker-up:
	$(LOCAL_UP)
	$(MAKE) docker-cache-prune

docker-cache-prune:
	docker buildx prune --force --max-used-space 2GB

docker-reset:
	@printf 'Resetting docker postgres volume...\n'
	$(LOCAL_COMPOSE) down -v
	$(LOCAL_UP)
	$(LOCAL_COMPOSE) ps
	@printf 'Docker database reset complete.\n'

docker-db-backup:
	sh scripts/backup_docker_db.sh

docker-db-backup-stop:
	sh scripts/backup_docker_db.sh --stop-app

docker-db-restore: export TRACKMATE_RESTORE_FILE := $(value FILE)
docker-db-restore:
	@test -n "$$TRACKMATE_RESTORE_FILE" || (echo "FILE is required. Example: make docker-db-restore FILE=backups/trackmate.dump" && exit 1)
	sh scripts/restore_docker_db.sh "$$TRACKMATE_RESTORE_FILE"

clean:
	rm -rf tmp

down:
	$(LOCAL_COMPOSE) down

logs:
	$(LOCAL_COMPOSE) logs --tail=200 -f api worker migrate

logs-all:
	$(LOCAL_COMPOSE) logs --tail=200 -f

logs-db:
	$(LOCAL_COMPOSE) logs --tail=200 -f postgres
