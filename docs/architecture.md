# Architecture

Trackmate is a Go Telegram bot backed by PostgreSQL. The runtime is intentionally
small: one long-polling API process, one worker process, and one migration
command.

## Processes

- `cmd/migrate`: applies goose migrations from `migrations/`.
- `cmd/trackmate-api`: polls Telegram Bot API updates and routes them through
  `internal/bot`.
- `cmd/trackmate-worker`: runs periodic ticks for task transitions, alert
  dispatch, progress publishing, and non-production E2E control.
- `cmd/trackmate-healthcheck`: validates local Docker health.
- `cmd/trackmate-report`: выдаёт снимок завершённого месяца и публикует подготовленный отчёт. Генерация текста выполняется локальной автоматизацией Codex; сервер не вызывает модель. Контракт — [monthly-reports.md](monthly-reports.md).

## Runtime Boundaries

- `internal/config`: `.env` loading, defaults, and production guards.
- `internal/logging`: structured `slog` setup.
- `internal/telegram`: typed Bot API client, update models, retry/error
  classification, and input extraction.
- `internal/bot`: explicit update router for setup, Today, reports, routines,
  seasonal goals, and alert acknowledgements.
- `internal/app/setup`: forum/admin checks and product topic repair.
- `internal/app/today`: daily task rules and report state transitions.
- `internal/app/progress`: progress outbox formatting and publishing.
- `internal/app/routine`: routine check-in dispatch and leaderboard refresh.
- `internal/app/goals`: seasonal goal review/final dispatch and throttled goal
  nudges.
- `internal/storage/postgres`: pgx storage, transactions, idempotency, DB
  claims, advisory worker lock, and E2E control state.
- `internal/ui`: Telegram HTML formatters and inline keyboards.
- `internal/control`: local-only reset/clock/tick/topics HTTP endpoints.

## Delivery And Concurrency

Клиент проверяет `ok` независимо от HTTP-статуса и наличия `description`. Для `sendMessage` отсутствие `ok` или положительного `result.message_id` при `ok=true` означает неопределённый исход: клиент не повторяет запрос, а `internal/app/delivery` оставляет запись для сверки. Явный `ok=false` означает отказ. Каждая попытка разбирается в новую структуру.

Telegram `retry_after` задаёт минимальную задержку повторного запроса. Клиент сохраняет срок ожидания между вызовами, включая повтор обработчика после исчерпания его трёх попыток. Отмена context прерывает ожидание. Ежемесячная публикация использует `SendMessageOnce`: после неопределённого сетевого исхода автоматического повтора нет.

The API handles Telegram updates in the order returned by `getUpdates`. The
polling offset advances only after an update handler succeeds. A failed update
therefore remains unacknowledged and is retried with backoff; already completed
updates before it form the acknowledged prefix. Trackmate intentionally has no
second in-memory dispatch queue, so process shutdown cannot strand fetched work
behind an already advanced cursor.

Через 24 часа без продвижения позиции poller запрашивает обновления с `offset=0`.
К этому моменту бот уже обработал все обновления со старыми ID до прежней
позиции, а Telegram хранит каждое обновление до 24 часов. Это позволяет прочитать
новую последовательность ID после недельной паузы. Неуспешный обработчик
по-прежнему оставляет своё обновление неподтверждённым. [Telegram Bot API](https://core.telegram.org/bots/api#getupdates)

The worker serializes ticks with a schema-namespaced PostgreSQL session
advisory lock. The lock owns one acquired `pgxpool.Conn` from
`pg_try_advisory_lock` through
`pg_advisory_unlock`; releasing it uses a bounded background context so a
cancelled tick cannot return a locked session to the pool.

Alert and Progress outbox claims persist their start time. A process may
reclaim `dispatching` or `publishing` rows after five minutes, including legacy
rows with no start time. Completion and requeue operations require the claimed
state and report a lost claim instead of silently succeeding. Telegram sends
still cross an external-system boundary, so when the following database write
fails, worker flows make a bounded attempt to delete the just-sent message
before making the row retryable.

## Product Surface

Trackmate owns four Telegram forum topics:

- `today`: title `Сегодня`; contains the control message, task cards, report
  prompts, and alerts.
- `routine`: title `Рутины`; contains routine setup, daily check-in cards, and
  the routine leaderboard.
- `goals`: title `Цели`; contains seasonal goal setup, reviews every two weeks, and final
  period reviews.
- `progress`: title `Прогресс`; contains published progress events.

Setup is idempotent. It creates or repairs only these topics, stores their
thread IDs and message IDs in PostgreSQL, and does not create a Materials topic.

Materials is deleted from runtime and schema. The bot does not parse
`material:*` callbacks as product actions, does not store material rows, and does
not publish material progress.

## Callback Access

Every parsed inline-button callback passes one access gate before its handler.
The gate is deny-by-default: adding a parser/handler branch without an explicit
access policy leaves the new callback unusable rather than public.

- Setup repair and the Today/Routine/Goals control buttons are public because
  they create or resume state for the participant who pressed them.
- Group setup remains administrator-only.
- Task, alert, routine-item, and goal-final callbacks load their persisted
  entity, verify its owner, and verify that its workspace is the chat containing
  the pressed button.
- Stateless temporary notices encode their owner in
  `notice:dismiss:<owner_user_id>`. Ownerless `notice:dismiss` data is invalid.

An unauthorized, missing-entity, or cross-workspace callback returns a short
callback answer and does not call a mutating handler. Handler/storage owner
conditions remain a second guard around domain writes.

## Today Flow

`today:add` is local-time aware. Before 20:00 it creates one pending
`daily_task_text` input scoped to the Today thread. The next message from that
user is accepted only if it arrives in that thread.

At or after 20:00, when the participant has no entry for the local date, the
same button creates an open `summary` entry instead of a retrospective task.
Its card asks for one of three outcomes: `Хорошо`, `Средне`, or `Плохо`.

Daily entry creation is protected by:

- one pending input per workspace/user/thread;
- one entry per participant per local day: either a task or a summary;
- a block on creating a new task while the previous regular task is still open.

Task cards stay in Today and include a report button while the task is open.
Summary cards stay in Today and show their three status buttons while open.
At the noon deadline, the worker edits an overdue task card in place to its
failed state and removes the card button. The separate overdue alert keeps
`Результат` and `Понял`: its report flow accepts one retrospective result,
adds it to the failed task card and its existing auto-fail Progress event, but
does not change the task from `failed` or create a second closed event.

Если Telegram сообщает, что карточка задачи удалена и больше не может быть родителем ответа, worker один раз отправляет alert без reply в ту же тему, сохраняя кнопки и уведомление.

`task:report:<task_id>` opens the report flow by editing the pressed task card
or alert in place into the status chooser. Replayed callbacks edit that same
message and never send another chooser, so repeated taps cannot stack duplicate
`Выбери итог дня` messages.
`task:status:<task_id>:<done|partial|failed>` stores pending
`daily_task_report` or `daily_summary_report`. The next Today message is
claimed through the database, updates the card, and creates a
`daily_task.closed` or `daily_summary.closed` progress event. Summary status
`partial` is rendered as `Средне`; it is never shown as `Частично`.

Alert and notice dismissal first tries to delete the Telegram message. If an
older message can no longer be deleted, Trackmate replaces it with an inert
`Уведомление закрыто` tombstone and no buttons; keyboard removal is the final
fallback. An alert is acknowledged and detached from its Telegram message in
the database only after one of those UI transitions succeeds. The callback
message ID is retained as a recovery path for alerts affected by older versions
that cleared the stored message ID too early.

Only the task owner may acknowledge a persisted task alert. Other temporary
notices use the owner encoded in their dismiss callback, so another participant
cannot hide someone else's reminder or confirmation.

Wrong-topic daily task/report input is ignored without consuming pending state.

When Telegram sends `edited_message` for an already accepted user input,
Trackmate matches it by the stored source `message_id`/thread/user in
`daily_tasks`. Task text edits update the stored task, the Today card, and any
existing task progress payload. Task and summary report edits update the stored
report, the Today card, pending progress payloads, and already published
Progress messages. On the normal path this stays silent. If Telegram refuses to
edit an old bot message, Trackmate preserves the database update and queues a
`system_alert` in `Прогресс` with a link to the message and the Telegram error.

## Длина карточек Telegram

Карточки задачи/итога дня в «Сегодня» и их события в «Прогрессе» остаются одним сообщением. Если видимый текст превышает 4096 единиц UTF-16, `internal/ui/preview.go` распределяет доступное место между исходными разделами до сборки HTML: сохраняет заголовок, статус, подписи разделов, уведомление и ссылки, а длинные фрагменты показывает сокращённо. Теги и entities остаются целыми; составные эмодзи не обрываются. HTML-разметка и адреса ссылок не расходуют бюджет видимого текста. Короткий результат остаётся без изменений.

Под сокращённым просмотром показаны `Сокращённый просмотр. Полный текст сохранён.` и ссылки `План`/`Результат` на исходные сообщения. В progress payload `task_link` ведёт на карточку, `task_source_link` – на исходный план, `report_link` – на исходный результат; у источника сохраняется его собственная тема. Создание, закрытие и правка источников используют один renderer. Полные HTML-тексты в `daily_tasks` и progress payload не сокращаются, сообщения-источники сохраняются, IDs карточек не меняются.

Тот же механизм ограничивает тексты пунктов, причин и сохранённой рефлексии рутины, вопрос о причине и представление сезонных целей. В рутине бюджет делится между пунктами и причинами: статус и начало каждого пункта остаются видимыми вместе с существующими кнопками. Длинная карточка рутины ссылается на исходный план, карточка целей – на исходные цели. Обычная настройка целей по-прежнему отвечает коротким подтверждением со ссылкой, без копии полного текста.

## Routine Flow

`routine:configure` creates one pending `routine_plan` input scoped to the
Routines thread. The user sends a text list, one item per line. The parser
accepts lines that start with `-`, `—`, `1.`, or `1)`, and caps the list at 9
daily items. Plain lines and unsupported bullet symbols are rejected so the setup
format stays unambiguous.

Before replacing a plan, preserve any due check-in for the previous day using
the old list. An existing check-in keeps its snapshot; later dates use the new list.

Routine and Goals setup share one recoverable prompt lifecycle. Repeated
configure callbacks verify and reuse the stored prompt instead of sending a
second copy. A replacement is sent and attached to the existing pending input
only when Telegram explicitly reports that the stored message no longer
exists; transient edit failures are returned without creating a duplicate.

Pending input is isolated by Telegram topic thread. A Routine draft does not
block Today or Goals, and a message from another thread does not consume or
cancel the Routine draft. Worker cleanup removes pending inputs older than 24
hours, deleting the stored bot prompt and known process messages silently.

The worker creates one routine check-in card per participant after 08:00 local
time for the previous local day. A plan created today can first produce a card
tomorrow morning for today's routine. The card is advanced in place with
`routine:item:<checkin_id>:<index>:<done|partial|failed>`.

`partial` and `failed` mark the item in the main card and send a separate short
reason prompt. After the user answers, Trackmate deletes that prompt and the
user reply, stores the reason, and advances the main card. After all items are
answered, the routine check-in closes immediately without a separate day
reflection.

Routine results stay in `Рутины`. They do not create `progress_events`.

If a routine card is still open at 20:00 local time on the check-in day,
Trackmate sends a single reminder in `Рутины`. At 00:00 the next local day,
missing items are marked as `failed` and the existing check-in card is edited
in place to its final state without buttons. A short auto-close alert names the
participant, links the source routine, and is posted as a reply to that card.
If the card was removed outside Trackmate, the source routine message becomes
the reply fallback. Failed Telegram delivery remains eligible for a later
worker retry; a delivered alert is not recreated after its temporary message
is dismissed or cleaned up. Reminder and auto-close alerts are cleaned up after
about 24 hours if the user does not dismiss them first.

Срок закрытия действует и для карточки, которую не удалось доставить: недостающие пункты становятся `failed`, а повторы доставки карточки и напоминания удаляются. Если карточка ни разу не была отправлена, устаревшая карточка и уведомление о закрытии не создаются; результат учитывается в лидерборде.

В теме «Рутины» находится таблица с долей выполнения за 7 дней, текущей и лучшей сериями и числом пунктов. Завершённый день без `failed` увеличивает стрик: `done` и `partial` учитываются одинаково. День с `failed` или календарный пропуск сбрасывает серию; открытая карточка нейтральна до срока завершения. Рейтинг сначала учитывает долю выполнения, затем стрик, поэтому рутина из одного пункта не получает преимущество только за длину серии. Действующий продуктовый контракт — [Рутины и цели](product/routines-goals.md).

Completion scoring assigns `done=1`, `partial=0.5`, and `failed=0`. The configured
personal alert variant targets only `@whysoxxx` through a stable 30% bucket for
routine reminders and missed-task alerts; routine auto-close uses the common copy.

## Goals Flow

`goals:configure` creates one pending `seasonal_goals` input scoped to the Goals
thread. Goals are stored as raw Telegram HTML for the current season. The setup
confirmation is intentionally short and does not echo the full goals text back
into the topic. The instruction asks for a measurable format:

- `Результат`
- `Метрика`
- `Еженедельный шаг`
- `Почему важно`

Saving goals removes the old setup prompt and sends a new silent confirmation
after the user's message, without replying to it; `Цели` links to that source.
The source message stays available and the complete goals text is not echoed.

The setup prompt derives its title and end date from the current workspace-local
calendar season; the long-lived pinned control message contains no date that can
become stale.

Every second Sunday after 20:00 local time, the worker sends one goals review
prompt in `Цели` and stores both the response and its Telegram source message.
The prompt links to the goals and shows days and remaining reviews before the
period ends. The final prompt also links to the goals and replies to their source
message; a missing reply target permits one send without the reply.
On and after the period end date, interpreted as a workspace-local calendar
date, the worker sends a final review prompt with buttons
`done|partial|failed`. After choosing a status, the user can send one or more
text messages and explicitly finishes them with `Завершить итог`. The permanent
final card links to every source message instead of echoing an arbitrarily long
summary.
Its title identifies both the period and participant. Existing completed cards
are not duplicated merely to change their reply parent.
An unanswered two-week review has its own persisted lifecycle: after 24 hours
the first prompt is removed and sent once again; 71 hours after the first
successful delivery, the retry is removed before Telegram's 48-hour delete
window closes and the review is stored as skipped. A failed Telegram deletion
falls back to an inert closed message and never blocks the persisted skip or
later worker stages. The generic pending-input cleanup does not own weekly or
final goal inputs: weekly prompts follow this lifecycle, while a final input
waits for explicit completion. A final period review waits until an open
two-week review is answered or skipped.

Today can show a rare deterministic goal nudge when a participant already has
seasonal goals for the current period. Nudges are pseudo-random by seed, but
persist a per-user cooldown in PostgreSQL and cannot appear more than once every
72 hours.

## Worker Flow

Each tick takes a PostgreSQL advisory lock before transitions.

Transitions for both task and summary entries:

- after local midnight: `active` to `awaiting_report`, plus
  `day_closed_pending_report` alert;
- after local noon: `active` or `awaiting_report` to `failed`, plus
  `overdue_task_failed` alert and a `daily_task.auto_failed` or
  `daily_summary.auto_failed` progress event. The original card is finalized
  without buttons; a regular task may still receive one retrospective report
  while keeping its failed status.

Alerts and progress events are claimed with `FOR UPDATE SKIP LOCKED`. Telegram
transient failures are requeued; permanent failures are marked failed.

Alert acknowledgement deletes the visible alert card, marks `acknowledged_at`,
and clears the stored Telegram message ID.

The same tick also dispatches due routine check-ins, goals reviews, and
final goal reviews. These are idempotent through stored Telegram message IDs and
do not pass through the Progress outbox.

### Граница изоляции ошибок

События закрытия задачи и итога дня требуют статуса `done`, `partial` или `failed`. Неизвестный вид события или недопустимый статус закрытия не превращается в сообщение об успехе. Worker отмечает такое событие `failed` без отправки и продолжает очередь. При правке уже опубликованный текст остаётся прежним. В обоих случаях ошибка записывается с ID события без содержимого сообщения.

Для первой карточки задачи и итога дня API в одной транзакции создаёт запись дня и блокирует повтор `daily_card` в `worker_delivery_retries`. Для задачи здесь же потребляется ожидающий ввод. После фиксации API отправляет карточку без открытой транзакции. При успехе ID сообщения и снятие блокировки фиксируются вместе. После явного отказа worker повторяет отправку с задержкой, блокируя новый повтор до сетевого вызова. Потеря ответа, HTTP 408/5xx при отправке, ошибка сохранения или остановка между фиксацией и отправкой оставляют задачу для сверки, без автоматической второй карточки. Гарантия относится к карточкам, а не к первичному приглашению ввести текст.

Нажатие владельцем на исходной карточке может подтвердить результат: после проверки владельца и рабочей области бот сверяет отправителя, тему, исходную клавиатуру и действие, исключает напоминания. Привязка фиксируется до смены клавиатуры. Если этого недостаточно, см. [сверку карточек](operations.md#карточки-сегодня-daily_card).

Ошибки отдельной отправки Telegram (400/403) сохраняются в `worker_delivery_retries` по виду операции и ID сущности. Следующие независимые карточки и этапы Tick продолжаются. PostgreSQL отсчитывает паузу с момента записи каждой ошибки, а не с начала прохода worker. Для записи и захвата действует одно тестовое время из `app_clock`, если оно задано. Паузы составляют 1, 2, 4, 8, 16, 32 и 64 минуты, но не меньше полученного `retry_after` даже при переходе из API в worker; после восьмой неудачи запись приостанавливается для разбора. Успех подтверждается существующей предметной записью, затем технический повтор удаляется. Захват alert/progress/auto-close сразу исключает отложенные и приостановленные записи, поэтому цикл не захватывает один отказ снова без ожидания.

Механизм покрывает карточки, напоминания и автоматическое закрытие рутин, обновление лидерборда, начальные и повторные вопросы по целям, итог периода, alerts и progress. Продуктовые сроки проверяются до технического повтора: истёкший вопрос закрывается даже без первой доставки, отложенное напоминание сохраняет прежнюю карточку. Очистка через `messagecleanup` по-прежнему работает best effort; сбои БД, неизвестные ошибки, отмена и общая недоступность Telegram остаются явными ошибками прохода.

Запрос, заведомо не записанный в соединение, допускает обычный ограниченный повтор. Если `sendMessage` мог дойти, а подтверждение оборвалось, автоматический повтор приостанавливается: сначала нужно сопоставить чат и сохранённое состояние. Даже при отмене worker пытается сохранить такой исход отдельным коротким контекстом. Доставка и PostgreSQL не образуют общей транзакции: аварийное завершение процесса или недоступность БД между отправкой и сохранением оставляют окно неопределённости. Существующие leases и компенсационное удаление сохранены; это не обещание exactly-once. Разбор и возобновление — в [операциях](operations.md#повторы-фоновой-доставки).

## Data Model

Core tables:

- `workspace_groups`
- `topic_bindings`
- `participants`
- `daily_tasks`
- `daily_task_alerts`
- `pending_inputs`
  - one active input per `workspace_group_id`, `user_id`, `message_thread_id`
  - ordinary stale inputs older than 24 hours are removed by the worker
  - weekly and final goal inputs use their own lifecycle
- `progress_events`
- `routine_plans`
- `routine_checkins`
- `routine_checkin_items`
- `seasonal_goal_sets`
- `seasonal_goal_weekly_reviews`
- `seasonal_goal_final_reviews`
- `goal_nudge_cooldowns`
- `app_clock`

Important enum values:

- `topickey`: `today`, `progress`, `routine`, `goals`
- `dailytaskstatus`: `active`, `awaiting_report`, `done`, `partial`, `failed`
- `dailyentrykind`: `task`, `summary`
- `routineitemstatus`: `done`, `partial`, `failed`
- `goalfinalstatus`: `done`, `partial`, `failed`
- `alertkind`: `day_closed_pending_report`, `overdue_task_failed`
- `alertdispatchstatus`: `pending`, `dispatching`, `sent`
- `progresseventtype`: `daily_task.closed`, `daily_task.auto_failed`,
  `daily_summary.closed`, `daily_summary.auto_failed`, `system_alert`,
  `custom_update`
- `progresspublishstatus`: `pending`, `publishing`, `published`, `failed`

Material tables and material enum values are intentionally absent after
`202605280002_drop_materials.sql`.

## Local E2E Control

The worker can expose control endpoints in non-production environments:

- `POST /control/reset?chat_id=...`
- `GET /control/topics?chat_id=...`
- `POST /control/clock`
- `POST /control/tick`

These endpoints make Telegram E2E deterministic for reset, time travel, worker
transitions, alert dispatch, and progress publishing. They are disabled when
`TRACKMATE__ENVIRONMENT=production`.
