package bot_test

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/igor/trackmate/internal/bot"
	"github.com/igor/trackmate/internal/domain"
	"github.com/igor/trackmate/internal/logging"
	"github.com/igor/trackmate/internal/storage/postgres"
	"github.com/igor/trackmate/internal/telegram"
	"github.com/igor/trackmate/internal/testsupport"
	"github.com/igor/trackmate/internal/ui"
	"github.com/igor/trackmate/internal/worker"
)

type cardTelegram struct {
	*fakeTelegram
	fault string
	calls int
}

func (f *cardTelegram) SendMessage(ctx context.Context, r telegram.SendMessageRequest) (telegram.Message, error) {
	f.calls++
	if f.calls == 1 && (f.fault == "rejected" || f.fault == "retryLost" || f.fault == "limited") {
		delay := time.Second
		if f.fault == "limited" {
			delay = 90 * time.Second
		}
		return telegram.Message{}, &telegram.Error{StatusCode: 429, Description: "limited", RetryAfter: delay}
	}
	m, err := f.fakeTelegram.SendMessage(ctx, r)
	if (f.calls == 1 && f.fault == "lost") || (f.calls == 2 && f.fault == "retryLost") {
		return telegram.Message{}, &telegram.Error{Ambiguous: true, Description: "response lost"}
	}
	return m, err
}

func TestDailyCardReplay(t *testing.T) {
	for _, kind := range []string{"task", "summary"} {
		for _, fault := range []string{"ok", "lost", "save", "rejected", "retryLost", "limited"} {
			t.Run(kind+"/"+fault, func(t *testing.T) {
				ctx := t.Context()
				store, dsn := testsupport.OpenMigratedStore(t)
				q := store.Queries()
				w, err := q.GetOrCreateWorkspace(ctx, -1001234567890, "Group", "UTC")
				if err != nil {
					t.Fatal(err)
				}
				if _, err = q.UpsertTopicBinding(ctx, w.ID, domain.TopicToday, 10, "Сегодня"); err != nil {
					t.Fatal(err)
				}
				now := time.Date(2026, 7, 12, 10, 0, 0, 0, time.UTC)
				user := telegram.User{ID: 42, FirstName: "Test"}
				msg := telegram.Message{MessageID: 90, MessageThreadID: 10, Chat: telegram.Chat{ID: w.ChatID, Type: "supergroup"}, From: &user, Text: "plan"}
				u := telegram.Update{UpdateID: 55, Message: &msg}
				if kind == "summary" {
					now = now.Add(10 * time.Hour)
					u = telegram.Update{UpdateID: 55, Callback: &telegram.CallbackQuery{ID: "add", From: user, Data: "today:add", Message: &msg}}
				} else if _, err = q.UpsertPendingInput(ctx, w.ID, user.ID, 10, domain.PendingDailyTaskText, map[string]any{"prompt_message_id": 7}); err != nil {
					t.Fatal(err)
				}
				if err = q.SetClockOverride(ctx, &now); err != nil {
					t.Fatal(err)
				}
				if fault == "save" {
					if _, err = store.Pool().Exec(ctx, `ALTER TABLE daily_tasks ADD CONSTRAINT reject_card CHECK (today_card_message_id IS NULL)`); err != nil {
						t.Fatal(err)
					}
				}
				tg := &cardTelegram{fakeTelegram: newFakeTelegram(), fault: fault}
				logger := logging.New("ERROR")
				_, firstErr := bot.NewService(store, tg, logger, "UTC", 99).HandleUpdate(ctx, u)
				if (fault == "save") != (firstErr != nil) {
					t.Fatalf("unexpected first error: %v", firstErr)
				}
				if fault == "save" {
					if _, err = store.Pool().Exec(ctx, "ALTER TABLE daily_tasks DROP CONSTRAINT reject_card"); err != nil {
						t.Fatal(err)
					}
				}
				reopened, err := postgres.Open(ctx, dsn, logger)
				if err != nil {
					t.Fatal(err)
				}
				defer reopened.Close()
				if _, err = bot.NewService(reopened, tg, logger, "UTC", 99).HandleUpdate(ctx, u); err != nil {
					t.Fatal(err)
				}
				r := worker.Runner{Store: reopened, TG: tg, Logger: logger}
				deadline := time.Minute
				if fault == "limited" {
					deadline = 90 * time.Second
				}
				for _, delay := range []time.Duration{deadline - time.Second, deadline, 10 * time.Minute} {
					at := now.Add(delay)
					if err = q.SetClockOverride(ctx, &at); err != nil {
						t.Fatal(err)
					}
					if err = r.Tick(ctx, at); err != nil {
						t.Fatal(err)
					}
					if delay == deadline && len(tg.sent) != 1 {
						t.Fatalf("accepted at deadline=%d", len(tg.sent))
					}
					if delay < deadline && tg.calls != 1 {
						t.Fatalf("calls before deadline=%d accepted=%d", tg.calls, len(tg.sent))
					}
				}
				var tasks, linked, held, pending int
				if err = store.Pool().QueryRow(ctx, `SELECT count(*),count(today_card_message_id),(SELECT count(*) FROM worker_delivery_retries WHERE operation='daily_card' AND exhausted),(SELECT count(*) FROM pending_inputs) FROM daily_tasks`).Scan(&tasks, &linked, &held, &pending); err != nil {
					t.Fatal(err)
				}
				wantHeld := 0
				if fault == "save" || fault == "lost" || fault == "retryLost" {
					wantHeld = 1
				}
				if tasks != 1 || linked != 1-wantHeld || held != wantHeld || pending != 0 || len(tg.sent) != 1 {
					t.Fatalf("tasks=%d linked=%d held=%d pending=%d accepted=%d", tasks, linked, held, pending, len(tg.sent))
				}
				if wantHeld == 1 {
					var id int64
					if err := store.Pool().QueryRow(ctx, "SELECT id FROM daily_tasks").Scan(&id); err != nil {
						t.Fatal(err)
					}
					svc := bot.NewService(reopened, tg, logger, "UTC", 99)
					card := telegram.Message{MessageID: tg.nextMessageID, MessageThreadID: 10, Chat: msg.Chat, From: &telegram.User{ID: 99, IsBot: true}, ReplyMarkup: tg.sent[0].ReplyMarkup}
					click := func(m telegram.Message, actor telegram.User, data string) bool {
						t.Helper()
						a, err := svc.HandleUpdate(ctx, telegram.Update{Callback: &telegram.CallbackQuery{ID: "click", From: actor, Data: data, Message: &m}})
						if err != nil {
							t.Fatal(err)
						}
						return a.Text == ""
					}
					original := card.ReplyMarkup.InlineKeyboard[0][0].CallbackData
					other := card
					other.MessageID++
					other.ReplyMarkup = ui.AlertKeyboard(id, 1)
					if click(other, user, fmt.Sprintf("task:report:%d", id)) || click(card, telegram.User{ID: 43}, original) {
						t.Fatal("untrusted recovery")
					}
					other = card
					other.MessageThreadID++
					if click(other, user, original) {
						t.Fatal("wrong topic accepted")
					}
					if !click(card, user, original) {
						t.Fatal("owner recovery failed")
					}
					if kind == "task" && !click(card, user, fmt.Sprintf("task:status:%d:done", id)) {
						t.Fatal("status failed")
					}
					report := msg
					report.MessageID++
					report.Text = "done"
					if _, err := svc.HandleUpdate(ctx, telegram.Update{Message: &report}); err != nil {
						t.Fatal(err)
					}
					task, found, err := q.GetTask(ctx, id)
					if err != nil || !found || task.TodayCardMessageID == nil || *task.TodayCardMessageID != card.MessageID || task.ReportText == nil || slices.Contains(tg.deleted, card.MessageID) {
						t.Fatalf("card lost after recovery: %+v err=%v", task, err)
					}
					if err := store.Pool().QueryRow(ctx, "SELECT count(*) FROM worker_delivery_retries WHERE operation='daily_card'").Scan(&held); err != nil || held != 0 {
						t.Fatalf("hold remains: %d %v", held, err)
					}
				}

			})
		}
	}
}
