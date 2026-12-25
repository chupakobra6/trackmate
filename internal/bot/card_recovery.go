package bot

import (
	"context"
	"slices"

	"github.com/igor/trackmate/internal/app/today"
	"github.com/igor/trackmate/internal/domain"
	"github.com/igor/trackmate/internal/storage/postgres"
	"github.com/igor/trackmate/internal/telegram"
)

// Called only after ownership and workspace authorization. Persist the
// evidence before editing the original keyboard, even if the edit fails.
func (s *Service) recoverDailyCard(ctx context.Context, cb telegram.CallbackQuery, task postgres.DailyTask) (bool, error) {
	m := cb.Message
	allowed := false
	err := s.Store.InTx(ctx, func(q *postgres.Queries) error {
		held, err := q.LockDailyCardHold(ctx, task.ID)
		if err != nil {
			return err
		}
		if !held {
			allowed = true
			return nil
		}
		alerts, err := q.ListAlertsForTask(ctx, task.ID)
		if err != nil {
			return err
		}
		for _, a := range alerts {
			if a.TelegramMessageID != nil && *a.TelegramMessageID == m.MessageID {
				allowed = true
				return nil
			}
		}
		if m.MessageID <= 0 || m.From == nil || !m.From.IsBot || m.From.ID != s.Setup.BotID || m.ForwardOrigin != nil || !matchesDailyCard(cb, today.CardKeyboard(task)) {
			return nil
		}
		topic, found, err := q.GetTopicBinding(ctx, task.WorkspaceGroupID, domain.TopicToday)
		if err != nil || !found || topic.ThreadID != m.MessageThreadID {
			return err
		}
		allowed = true
		return q.ConfirmDailyCard(ctx, task.ID, m.MessageID)
	})
	return allowed, err
}

// An alert shares the report callback, but not the original one-row keyboard.
func matchesDailyCard(cb telegram.CallbackQuery, want *telegram.InlineKeyboardMarkup) bool {
	got := cb.Message.ReplyMarkup
	if want == nil || got == nil || len(got.InlineKeyboard) != 1 || len(want.InlineKeyboard) != 1 || !slices.Equal(got.InlineKeyboard[0], want.InlineKeyboard[0]) {
		return false
	}
	for _, b := range got.InlineKeyboard[0] {
		if b.CallbackData == cb.Data {
			return true
		}
	}
	return false
}
