package today

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/igor/trackmate/internal/domain"
	"github.com/igor/trackmate/internal/storage/postgres"
	"github.com/igor/trackmate/internal/telegram"
	"github.com/igor/trackmate/internal/ui"
)

// ReserveCard commits with the entry. A crash at any point after that must
// leave an operator-visible hold, never an automatically repeatable send.
func ReserveCard(ctx context.Context, q *postgres.Queries, id int64) error {
	return q.RecordDeliveryFailure(ctx, postgres.DailyCardOperation, id, "unconfirmed first send", true, 0)
}

func CardKeyboard(task postgres.DailyTask) *telegram.InlineKeyboardMarkup {
	if !task.Status.IsOpen() {
		return nil
	}
	if task.Kind.IsSummary() {
		return ui.DailySummaryStatusKeyboard(task.ID)
	}
	return ui.DailyTaskKeyboard(task.ID)
}

func SendReservedCard(ctx context.Context, store *postgres.Store, tg telegram.API, task postgres.DailyTask, chatID, threadID int64, user telegram.User) error {
	return sendCard(ctx, store, tg, task, chatID, threadID, telegram.DisplayName(user), user.Username, true)
}

func sendCard(ctx context.Context, store *postgres.Store, tg telegram.API, task postgres.DailyTask, chatID, threadID int64, name, username string, first bool) error {
	card, sendErr := tg.SendMessage(ctx, telegram.SendMessageRequest{
		ChatID:              chatID,
		MessageThreadID:     threadID,
		DisableNotification: true,
		Text:                ui.FormatDailyTaskCard(task, name, username, "", chatID),
		ReplyMarkup:         CardKeyboard(task),
	})
	saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	err := store.InTx(saveCtx, func(q *postgres.Queries) error {
		held, err := q.LockDailyCardHold(saveCtx, task.ID)
		if err != nil || !held {
			return err
		}
		if sendErr == nil {
			return q.ConfirmDailyCard(saveCtx, task.ID, card.MessageID)
		}
		var apiErr *telegram.Error
		if !errors.As(sendErr, &apiErr) || apiErr.Ambiguous {
			// The existing hold is durable. Never release it on a lost response.
			return nil
		}
		// The initial hold isn't a previous refusal. Only replace it when
		// Telegram definitely rejected the send.
		if first {
			if err := q.ClearDeliveryRetry(saveCtx, postgres.DailyCardOperation, task.ID); err != nil {
				return err
			}
		}
		return q.RecordDeliveryFailure(saveCtx, postgres.DailyCardOperation, task.ID, sendErr.Error(), false, apiErr.RetryAfter)
	})
	if err != nil {
		return fmt.Errorf("reconcile daily card task=%d message=%d: %w", task.ID, card.MessageID, err)
	}
	if sendErr != nil {
		slog.WarnContext(ctx, "daily_card_unconfirmed", "task_id", task.ID, "error", sendErr)
	}
	return nil
}

func RetryCards(ctx context.Context, store *postgres.Store, tg telegram.API, now time.Time) error {
	q := store.Queries()
	ids, err := q.DeliveryRetryIDs(ctx, postgres.DailyCardOperation, now)
	if err != nil {
		return err
	}
	for _, id := range ids {
		task, found, err := q.GetTask(ctx, id)
		if err != nil {
			return err
		}
		if !found || task.TodayCardMessageID != nil || !task.Status.IsOpen() {
			if err := q.ClearDeliveryRetry(ctx, postgres.DailyCardOperation, id); err != nil {
				return err
			}
			continue
		}
		w, found, err := q.GetWorkspaceByID(ctx, task.WorkspaceGroupID)
		if err != nil {
			return err
		}
		if !found {
			continue
		}
		p, found, err := q.GetParticipantByID(ctx, task.ParticipantID)
		if err != nil {
			return err
		}
		if !found {
			continue
		}
		topic, found, err := q.GetTopicBinding(ctx, w.ID, domain.TopicToday)
		if err != nil {
			return err
		}
		if !found {
			if err := q.RecordDeliveryFailure(ctx, postgres.DailyCardOperation, id, "Today topic missing", false, 0); err != nil {
				return err
			}
			continue
		}
		claimed, err := q.ClaimDailyCardRetry(ctx, id, now)
		if err != nil {
			return err
		}
		if !claimed {
			continue
		}
		username := ""
		if p.Username != nil {
			username = *p.Username
		}
		if err := sendCard(ctx, store, tg, task, w.ChatID, topic.ThreadID, p.DisplayName, username, false); err != nil {
			return err
		}
	}
	return nil
}
