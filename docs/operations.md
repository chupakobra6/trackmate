# Operations

This document covers current operational workflows for the Go runtime: local
validation, logical PostgreSQL backup/restore, production update safety, and
Telegram E2E.

Do not run these commands against production by accident. Check the current
`.env`, `docker context`, and git commit before touching a long-lived bot.

## NL resource limits

В Compose у API 192 МиБ RAM, у worker 256 МиБ, у PostgreSQL 768 МиБ.
Сверх каждого лимита доступно до 64 МиБ swap, только если он есть на хосте.
Это потолки, а не резервы. Бюджет БД рассчитан на shared_buffers 128 МиБ,
два пула по 8 соединений, work_mem 4 МиБ и обслуживание (до трёх процессов
autovacuum с maintenance_work_mem 64 МиБ). Это не верхняя оценка для
произвольной нагрузки: один запрос может выполнить несколько сортировок.
При росте БД или параллелизма сверяй доступную RAM хоста, memory.current,
memory.peak и memory.events всей cgroup, в том числе во время резервирования.

API и worker запускаются как 10001:10001 без capabilities, с запретом
повышения привилегий и корневой ФС только для чтения. В production для них
не нужен том. Локально единственная запись приложения – отметка готовности
в отдельном tmpfs каждого контейнера; при смене UID/GID обнови и владельца
tmpfs в `docker-compose.local.yml`. CLI отчётов принимает текст через stdin.
Данные PostgreSQL остаются на отдельном записываемом томе.

## Local Docker

Fresh local start:

```bash
cp .env.example .env
# Укажи в .env токен разрешённого тестового бота в TRACKMATE__BOT_TOKEN.
make docker-up
docker compose ps
docker compose logs --tail=200 migrate api worker
```

Local Make targets apply `docker-compose.local.yml`, where services use
`restart: "no"`, so starting Docker Desktop alone does not start Trackmate.
Run `make down` after local or E2E work to remove the stopped containers while
preserving the PostgreSQL volume and built images. The base Compose file keeps
`restart: unless-stopped` for the production VPS.

`make docker-up` и `make dev` ждут завершения миграций и проверок готовности
обоих приложений. После запуска сервисов Compose отводит до 60 секунд на
проверки. API отмечает готовность после получения данных бота из Telegram.
Worker с включённым E2E-управлением отмечает готовность после открытия своего
HTTP-порта. Каждое приложение также проверяет подключение к БД. При перезапуске
контейнера отметка сбрасывается. При ошибке посмотри `make logs`.

После успешного запуска `make docker-up` ограничивает неиспользуемый кэш
BuildKit 2 ГБ. Эту очистку можно отдельно запустить через `make docker-cache-prune`.
Она сохраняет образы, контейнеры, сети и тома. Compose ротирует журналы сервисов
по достижении 10 МБ и хранит по три файла.

Full local database reset:

```bash
make docker-reset
```

`docker-reset` removes the local PostgreSQL Docker volume. Do not use it on a
machine where the Docker volume contains data you need.

## Logical Backups

Use logical PostgreSQL dumps, not Docker volume copies.

Routine backup while the bot is running:

```bash
make docker-db-backup
```

Final backup before moving or replacing a running bot:

```bash
make docker-db-backup-stop
```

`docker-db-backup-stop` stops `api` and `worker`, writes the dump, verifies it,
and leaves application services stopped after success. This prevents the old
polling process from writing new data after the final dump.

Обе команды используют запущенный PostgreSQL напрямую. При холодном запуске
Compose запускает PostgreSQL с `--no-recreate`, сохраняя существующий контейнер.

Backups are written under `backups/` by default. That directory is ignored by
git. The backup script uses `umask 077`, so new dump, metadata, and checksum
files are readable only by the account that creates them.

Скрипт готовит комплект в закрытом каталоге `<путь к дампу>.lock` рядом с
назначением. Второй запуск на тот же путь завершится до вызова Docker.
После проверки оглавления через `pg_restore --list` скрипт готовит метаданные
и SHA-256, публикует сопутствующие файлы и затем дамп. Для SHA-256 нужен
`sha256sum`, `shasum` или `openssl`. Путь `--output` с переводом строки
отклоняется до подготовки комплекта и вызова Docker.

Перед остановкой для финальной копии скрипт подтверждает состояние `api` и
`worker` по Compose. При ошибке чтения или переходном состоянии он завершает
работу без остановки приложений. При обычной ошибке после остановки он
проверяет готовность прежнего контейнера БД и запускает по ID только ранее
работавшие приложения без пересоздания зависимостей. В режиме `--force` ошибка до публикации
дампа сохраняет прежний комплект. Если после аварийного завершения остался
рабочий каталог, перед повтором проверь, что прежний процесс завершился,
сверь комплект и сохрани оставшиеся внутри материалы восстановления.

Production-копии переданы общему контуру `starskyproject/ops/backup`:
согласованный online `pg_dump` на NL каждые 6 часов, шифрование age, независимая
доставка на RU и ежедневная точка на Яндекс Диске. 17 ноября 2026 облачная копия
восстановлена в изолированный PostgreSQL 17.11: 18 таблиц, без сети и портов;
проверочный контейнер удалён. Эта приёмка включала ручные запуски штатных заданий
systemd на обоих VPS и проверку включённых таймеров с ближайшим календарным
запуском.

4 декабря 2026 подтверждены создание по расписанию на NL и доставка на RU
поколения `20261204T012531Z`. Копия с RU восстановлена в одноразовый PostgreSQL
17.12 через Unix-сокет без TCP. Проверены 18 таблиц, все 21 миграция и
целостность схемы. Временный кластер удалён.

Источник текущего состояния и процедур –
[общий backup owner](../../starskyproject/ops/backup/README.md), частоты и сроки
хранения – его [единый реестр](../../starskyproject/ops/backup/retention.json).
Прежний `trackmate-db-backup.timer` выключен после включения нового NL timer;
старые NL-архивы сохранены, правило weekly/90 days больше не задаёт новую
production-ротацию. Команды локального dump, финального снимка с остановкой
записи и восстановления ниже сохраняются. Backup провайдера остаётся
дополнительным слоем. Перед обслуживанием пакетов, сети, хранилища или reboot
по-прежнему нужна свежая проверенная копия вне production-хоста.

## Restore

Эта команда восстанавливает локальный Trackmate с теми же файлами Compose, что
и `make docker-up`. Для отдельного локального проекта можно задать
`COMPOSE_PROJECT_NAME`. Используются `postgres/trackmate` и стандартные имена
сервисов. За production-копии и их проверку отвечает общий backup owner выше.

```bash
make docker-db-restore FILE=backups/trackmate_20260528T120000Z.dump
```

Относительный `FILE` отсчитывается от корня проекта. Используй доверенный
логический архив Trackmate. Если рядом есть `FILE.sha256`, скрипт сверяет
контрольную сумму скопированного архива. Архив без sidecar тоже поддерживается,
например уже проверенный дамп из общего контура резервного копирования.

1. Скрипт сохраняет существующий контейнер PostgreSQL и загружает архив в
   отдельную БД одной транзакцией. Он проверяет основные таблицы Trackmate и
   историю Goose или поддерживаемого Alembic до остановки `api` и `worker`.
   Для этой проверки на томе должно хватать места на обе базы. Образ штатного
   мигратора собирается и проверяется до остановки приложений.
2. После остановки приложений скрипт одной транзакцией переключает имена баз.
   Предыдущая БД остаётся под именем `trackmate_restore_<суффикс>_previous`.
   Затем штатный мигратор обновляет восстановленную БД в именованном контейнере.
   Скрипт проверяет состояние именно этого контейнера, даже если Compose не
   вернул успешный ответ. При отказе до старта приложений скрипт возвращает
   прежнее состояние, если мигратор уже завершился или ещё не вызывался.
   После подтверждённого отката скрипт запускает по ID только ранее работавшие
   контейнеры, без запуска зависимостей Compose, и проверяет их готовность.
3. Скрипт запускает приложения и ждёт готовности. Если попытка запуска уже
   началась и проверка завершилась ошибкой, скрипт пытается остановить сервисы
   и сохраняет обе версии базы. Перед откатом сверяй записи и возможные внешние
   эффекты новой версии. Удаление прежней БД – отдельное решение после проверки.

Внешняя остановка процесса может оставить закрытый каталог восстановления в
`/tmp/trackmate_restore_<имя БД>.lock` внутри контейнера. Перед повтором
убедись, что прежний процесс завершился. Имена и OID из `receipt` позволяют
сверить фактическое состояние перед ручным восстановлением. Пустой `stage_oid`
означает, что запуск прервался до подтверждения владения временной БД. Сверь
указанные имена и OID в `pg_database` перед очисткой или повтором.
Если завершение контейнера из поля `migration` не подтверждено, обе базы и
квитанция сохраняются, приложения остаются остановлены. Перед ручным откатом
проверь контейнер по указанному имени и убедись, что мигратор завершился.
[Документация PostgreSQL](https://www.postgresql.org/docs/17/app-pgrestore.html).

## Production Update Shape

For a data-preserving update on the machine that already runs the bot:

1. Confirm the current commit and Docker state.

```bash
git rev-parse --short HEAD
docker compose ps
```

2. Create a backup. Use the stop-app variant when a write freeze is required.

```bash
make docker-db-backup-stop
```

3. Сверь SHA текущей и целевой версий, сохрани прежние образы для возврата.
   Для новой версии приложения собери образы вне production, загрузи на хост
   и проверь их ID. Если изменился только Compose, используй текущие образы.
   Проверь готовность БД. Для выпуска с миграциями сначала останови запись
   и сделай финальную копию по п. 2, затем отдельно выполни
   `docker compose run --rm --no-deps --pull never migrate`. При ошибке
   миграции не запускай новую версию. Без миграций этот шаг не нужен.

```bash
git pull --ff-only
docker compose exec -T postgres pg_isready -U postgres -d trackmate
# Здесь при необходимости выполняется миграция.
docker compose up -d --no-deps --no-build --pull never --wait api
docker compose up -d --no-deps --no-build --pull never --wait worker
```

Не запускай общий `up`: он может пересоздать PostgreSQL. В частности,
`docker update` применяет бюджет памяти без перезапуска, но не меняет
записанный Compose-хеш. Для действующего контейнера при переходе на
текущий бюджет после проверки запаса памяти:

```bash
db=$(docker compose ps -q postgres)
docker update --memory 768m --memory-swap 832m "$db"
docker exec "$db" cat /sys/fs/cgroup/memory.max /sys/fs/cgroup/memory.swap.max /sys/fs/cgroup/memory.events
```

В cgroup v2 ожидаются 805306368 и 67108864 байт; сверь также неизменность
ID, времени старта, тома и здоровья. При нехватке памяти увеличь оба лимита
с учётом RAM хоста: `docker update --memory 0` не снимает ограничение.
Хеш обновится при следующей плановой замене контейнера БД. Для возврата
приложений без изменения схемы используй прежние Compose и образы с теми
же параметрами запуска по одному сервису.

4. Verify health and logs.

```bash
docker compose ps
docker compose logs --tail=200 migrate api worker
```

Verify that delivery leases and the worker lock are not stuck:

```sql
SELECT id, dispatch_status, dispatch_started_at
FROM daily_task_alerts
WHERE dispatch_status = 'dispatching'
  AND (dispatch_started_at IS NULL OR dispatch_started_at < now() - interval '5 minutes');

SELECT id, publish_status, publish_started_at
FROM progress_events
WHERE publish_status = 'publishing'
  AND (publish_started_at IS NULL OR publish_started_at < now() - interval '5 minutes');

SELECT pid, granted
FROM pg_locks
WHERE locktype = 'advisory' AND classid = 3842001 AND objsubid = 2;
```

The two stale-lease queries must be empty. The advisory-lock query may briefly
show one granted row while a worker tick is active; it must not show waiters or
multiple holders.

5. If the update is verified, keep the old backup until the next stable backup
   cycle.

Never run two Telegram polling runtimes for the same bot token at the same time.

### Минорное обновление PostgreSQL

Версия PostgreSQL и digest образа закреплены в `docker-compose.yml`. Для обновления в пределах той же основной версии сверьте [заметки PostgreSQL о выпуске](https://www.postgresql.org/docs/release/) с каталогом рабочей БД. Уточните, нужны ли действия с расширениями или конкретными индексами. Заранее загрузите новый образ по digest и проверьте восстановление свежей логической копии в отдельном контейнере без опубликованных портов. Сохраните прежний образ локально. Финальную копию снимите со старой версией Compose после остановки `api` и `worker`.

После смены образа в Compose выполните `docker compose up -d --no-deps --pull never --wait postgres`. Проверьте версию, том `postgres-data`, расширения, доступность БД и совпадение записанной и используемой версий сортировки. Запустите прежние контейнеры командой `docker compose start api worker` и проверьте их health и зависшие задачи по запросам выше.

Если проверка БД завершилась ошибкой до запуска `api` и `worker`, верните прежний digest и проверьте запуск с тем же томом. При ошибке целостности оставьте запись остановленной и проверьте восстановление финальной копии в отдельный том.

Журналы Docker ограничены тремя файлами по 10 МиБ. Не используй
`docker system prune -a`: он может удалить образы для возврата.

## Schema Checks

После поставки ежемесячных отчётов проверь миграцию `202610060001` и доступность `trackmate-report --help` внутри контейнера. `snapshot`, `status` и `validate` не пишут в БД и не отправляют сообщения. Доставка и восстановление неопределённого исхода описаны в [monthly-reports.md](monthly-reports.md).

Для диагностики Telegram429 ищи `retry_after` и `telegram_request_retrying`. Клиент соблюдает минимум из ответа Telegram даже между повторными вызовами обработчика; context может завершить ожидание раньше, но новый запрос тогда не отправляется.

Useful read-only checks after restore or update:

```sql
SELECT count(*) FROM workspace_groups;
SELECT count(*) FROM participants;
SELECT count(*) FROM daily_tasks;
SELECT count(*) FROM daily_task_alerts;
SELECT count(*) FROM progress_events;
SELECT count(*) FROM routine_plans;
SELECT count(*) FROM routine_checkins;
SELECT count(*) FROM seasonal_goal_sets;
SELECT count(*) FROM pending_inputs;
```

Materials must not exist in the active schema:

```sql
SELECT to_regclass('public.material_batches');
SELECT to_regclass('public.material_items');
SELECT to_regclass('public.material_participant_progresses');
SELECT enumlabel
FROM pg_enum e
JOIN pg_type t ON t.oid = e.enumtypid
WHERE t.typname = 'topickey';
SELECT enumlabel
FROM pg_enum e
JOIN pg_type t ON t.oid = e.enumtypid
WHERE t.typname = 'dailyentrykind';
SELECT enumlabel
FROM pg_enum e
JOIN pg_type t ON t.oid = e.enumtypid
WHERE t.typname = 'progresseventtype';
```

Expected:

- material tables return `NULL`;
- `topickey` contains `today`, `progress`, `routine`, `goals`;
- `dailyentrykind` contains `task`, `summary`;
- `progresseventtype` contains `daily_task.closed`, `daily_task.auto_failed`,
  `daily_summary.closed`, `daily_summary.auto_failed`, `system_alert`,
  `custom_update`.

## Manual Production Data Fixes

Manual data fixes are production operations, not local development. Keep them
targeted and auditable:

1. Identify the workspace, topic, row IDs, and Telegram message IDs from the
   production database or logs.
2. Stop `api` and `worker` when the operation changes live state or deletes
   rows that workers could touch.
3. Create a logical backup before any write:

```bash
make docker-db-backup-stop
```

4. Change only the scoped rows needed for the incident. Do not reset unrelated
   Today, Goals, Progress, or participant history while fixing routine data.
5. Delete Telegram messages only by known IDs from storage/logs. If Bot API says
   a message is already missing, record that and continue; do not bulk-delete a
   topic to compensate for missing IDs.
6. Verify with read-only SQL counters, restart `api` and `worker`, then check
   `docker compose ps` and recent logs.

Record the backup path, before/after counts, Telegram delete/edit results, and
service health in the project handoff or incident notes.

## Telegram E2E

Runner repository:

```bash
cd /Users/igor/projects/telegram-bot-e2e-test-tool
go test ./...
make fixtures
```

Trackmate scenarios live in `e2e/telegram/scenarios`. Подготовь комплект для
тестовой форумной группы по [инструкции E2E](../e2e/telegram/README.md#рендер-темплейтов).
Используй путь `E2E_SCENARIOS` из успешного рендера в этой же оболочке.

After a run, clean visible test messages while keeping topics and pinned
intro/control messages:

```bash
CHAT="$TRACKMATE_CHAT" go run ./cmd/tg-e2e-tool run-scenario \
  "$E2E_SCENARIOS/99-cleanup-visible-messages.jsonl"
```

For deterministic progress and alert checks, use the local-only control API:

```bash
curl -fsS -X POST 'http://127.0.0.1:8082/control/reset?chat_id=<bot-api-chat-id>'
curl -fsS -X POST 'http://127.0.0.1:8082/control/clock' \
  -H 'content-type: application/json' \
  -d '{"now":"2026-05-29T00:05:00Z"}'
curl -fsS -X POST 'http://127.0.0.1:8082/control/tick'
curl -fsS -X POST 'http://127.0.0.1:8082/control/clock' \
  -H 'content-type: application/json' \
  -d '{}'
```

Control endpoints are available only outside production.

For a full review run, finish with the runner-log, database, and app-log checks
from [Telegram E2E: Финальная Сверка Прогона](../e2e/telegram/README.md#финальная-сверка-прогона).
Scenario exit codes alone are not enough evidence for Trackmate Telegram flows.

## Повторы фоновой доставки

После обновления проверь миграцию `202609170001`, журналы `worker_delivery_deferred`/`worker_tick_failed` и состояние повторов:

```sql
SELECT operation, entity_id, attempts, next_attempt_at, exhausted, last_error
FROM worker_delivery_retries
ORDER BY exhausted DESC, next_attempt_at;
```

Обычный отказ элемента ждёт увеличивающуюся задержку; после восьми попыток автоматическая отправка прекращается. `exhausted=true` также означает приостановку неоднозначной отправки: Telegram мог принять сообщение, но ответ потерялся. Исход остаётся видимым в таблице и журнале, перезапуск процесса его не сбрасывает.

### Карточки «Сегодня»: `daily_card`

Здесь `entity_id` – ID в `daily_tasks`. Сразу после создания задачи или итога дня `exhausted=true` служит блокировкой на время запроса. Она остаётся при неизвестном результате даже после рестарта. Смотри `daily_card_unconfirmed`, `reconcile daily card`, `updated_at` и `today_card_message_id`. Не перезапускай отправку по возрасту записи. При нажатии владельцем исходной кнопки бот может сам установить связь до изменения карточки.

Если нужна ручная сверка, с разрешением на обслуживание останови **и API, и worker** через `make docker-db-backup-stop`, проверь копию и перечитай строку. Сверь рабочую область, чат, тему «Сегодня», автора-бота, дату, участника, вид записи, исходный план и task ID в кнопках через Harvest. Не путай карточку с напоминанием, в котором тоже есть кнопка отчёта. Неуверенность или несколько кандидатов – оставить блокировку.

- Доставка подтверждена: в одной транзакции заблокируй конкретную строку повтора `FOR UPDATE`, проверь `exhausted=true` и отсутствие другого ID, запиши проверенный ID в `daily_tasks.today_card_message_id` и удали только эту строку `daily_card`. Проверь по одной изменённой строке; при расхождении – откат. Если отчёт уже сдан, отдельно сверь отображение и ссылки «Прогресса».
- Отсутствие доставки доказано и причина устранена: только для открытой задачи без привязанной карточки и без активного запроса установи этой строке `exhausted=false, next_attempt_at=now()` **вместо удаления**. Это разрешит одну попытку worker с обычными правилами повторов. Закрытую запись повторно не публикуй.

Верни ранее работавшие сервисы, проверь их здоровье, журнал, строку повтора и конечный ID карточки.

### Остальные операции

Для восстановления выбери конкретные `operation` и `entity_id`, проверь предметную запись, чат и причину ошибки. При подтверждённой доставке сначала согласуй сохранённый message ID и предметное состояние; при подтверждённом отсутствии сообщения устрани причину отказа. Учитывай текущий продуктовый срок — уже завершённая работа не должна выполняться заново. После остановки worker и резервной копии удали только соответствующую строку технического повтора, затем запусти worker. Он повторно проверит предметное состояние; уже сохранённый успех повторно не отправляется. Не сбрасывай всю таблицу ради одного отказа. После восстановления проверь чат, соответствующую запись, очередь и свежие журналы.

Локальная проверка механизма не требует рабочего Telegram: `TRACKMATE_TEST_DATABASE_URL=... make check` использует отдельные временные схемы и подставной Telegram. Тесты полного Tick проверяют независимый элемент и последующий этап, ожидание повтора, перезапуск соединения, бюджет, отмену, недоступность БД/Telegram и неопределённый исход отправки. Доставку реальному клиенту подтверждает отдельный адресный сценарий тестовой группы.
