package bot_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	appprogress "github.com/igor/trackmate/internal/app/progress"
	"github.com/igor/trackmate/internal/bot"
	"github.com/igor/trackmate/internal/domain"
	"github.com/igor/trackmate/internal/logging"
	"github.com/igor/trackmate/internal/telegram"
	"github.com/igor/trackmate/internal/testsupport"
)

func TestSetupCreatesTodayRoutineGoalsAndProgress(t *testing.T) {
	store, _ := testsupport.OpenMigratedStore(t)
	fake := newFakeTelegram()
	service := bot.NewService(store, fake, logging.New("ERROR"), "UTC", 99)
	answer, err := service.HandleUpdate(context.Background(), telegram.Update{Callback: &telegram.CallbackQuery{
		ID:   "cb-1",
		From: telegram.User{ID: 10, FirstName: "Admin"},
		Data: "setup:start",
		Message: &telegram.Message{
			MessageID: 1,
			Chat:      telegram.Chat{ID: -1001234567890, Type: "supergroup", Title: "Group", IsForum: true},
		},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if answer.Text != "" {
		t.Fatalf("unexpected callback answer: %q", answer.Text)
	}
	if len(fake.createdTopics) != 4 {
		t.Fatalf("expected four active topics, got %v", fake.createdTopics)
	}
	if fake.createdTopics[0] != "Сегодня" || fake.createdTopics[1] != "Рутины" || fake.createdTopics[2] != "Цели" || fake.createdTopics[3] != "Прогресс" {
		t.Fatalf("unexpected topics: %v", fake.createdTopics)
	}
	workspace, found, err := store.Queries().GetWorkspaceByChatID(context.Background(), -1001234567890)
	if err != nil || !found {
		t.Fatalf("workspace found=%v err=%v", found, err)
	}
	bindings, err := store.Queries().ListTopicBindings(context.Background(), workspace.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := bindings[domain.TopicToday]; !ok {
		t.Fatal("today binding missing")
	}
	if _, ok := bindings[domain.TopicProgress]; !ok {
		t.Fatal("progress binding missing")
	}
	if _, ok := bindings[domain.TopicRoutine]; !ok {
		t.Fatal("routine binding missing")
	}
	if _, ok := bindings[domain.TopicGoals]; !ok {
		t.Fatal("goals binding missing")
	}
}

func TestPhotoAlbumReportConsumesPendingInputOnce(t *testing.T) {
	store, _ := testsupport.OpenMigratedStore(t)
	fake := newFakeTelegram()
	service := bot.NewService(store, fake, logging.New("ERROR"), "UTC", 99)
	ctx := context.Background()
	q := store.Queries()

	workspace, err := q.GetOrCreateWorkspace(ctx, -1001234567890, "Group", "UTC")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := q.UpsertTopicBinding(ctx, workspace.ID, domain.TopicToday, 10, "Сегодня"); err != nil {
		t.Fatal(err)
	}
	if _, err := q.UpsertTopicBinding(ctx, workspace.ID, domain.TopicProgress, 11, "Прогресс"); err != nil {
		t.Fatal(err)
	}
	participant, err := q.RegisterParticipant(ctx, workspace.ID, 42, "igor", "Игорь")
	if err != nil {
		t.Fatal(err)
	}
	task, created, err := q.CreateDailyTask(ctx, workspace.ID, participant.ID, participant.UserID, time.Date(2026, 5, 28, 0, 0, 0, 0, time.UTC), "Приложить фото к итогу", 200, 10)
	if err != nil || !created {
		t.Fatalf("task created=%v err=%v", created, err)
	}
	if err := q.SetDailyTaskCardMessageID(ctx, task.ID, 100); err != nil {
		t.Fatal(err)
	}
	if _, err := q.UpsertPendingInput(ctx, workspace.ID, participant.UserID, 10, domain.PendingDailyTaskReport, map[string]any{
		"thread_id":         10,
		"task_id":           task.ID,
		"status":            string(domain.DailyTaskDone),
		"prompt_message_id": 101,
	}); err != nil {
		t.Fatal(err)
	}

	first := telegram.Message{
		MessageID:       201,
		MessageThreadID: 10,
		DateUnix:        time.Now().Unix(),
		From:            &telegram.User{ID: participant.UserID, Username: "igor", FirstName: "Игорь"},
		Chat:            telegram.Chat{ID: workspace.ChatID, Type: "supergroup", Title: "Group", IsForum: true},
		Caption:         "Фото к итогу: задача закрыта двумя изображениями.",
		MediaGroupID:    "album-1",
		Photo:           []telegram.PhotoSize{{}},
	}
	second := first
	second.MessageID = 202

	if _, err := service.HandleUpdate(ctx, telegram.Update{UpdateID: 1, Message: &first}); err != nil {
		t.Fatal(err)
	}
	if _, err := service.HandleUpdate(ctx, telegram.Update{UpdateID: 2, Message: &second}); err != nil {
		t.Fatal(err)
	}

	updated, found, err := q.GetTask(ctx, task.ID)
	if err != nil || !found {
		t.Fatalf("task found=%v err=%v", found, err)
	}
	if updated.Status != domain.DailyTaskDone || updated.ReportText == nil || *updated.ReportText != "Фото к итогу: задача закрыта двумя изображениями." {
		t.Fatalf("unexpected report state: %+v", updated)
	}
	if _, found, err := q.GetPendingInput(ctx, workspace.ID, participant.UserID, 10); err != nil || found {
		t.Fatalf("pending input found=%v err=%v", found, err)
	}
	var progressCount int
	if err := store.Pool().QueryRow(ctx, `
SELECT count(*)
FROM progress_events
WHERE workspace_group_id = $1 AND daily_task_id = $2 AND event_type = 'daily_task.closed'
`, workspace.ID, task.ID).Scan(&progressCount); err != nil {
		t.Fatal(err)
	}
	if progressCount != 1 {
		t.Fatalf("progress events = %d, want 1", progressCount)
	}
}

func TestEditedTaskMessageUpdatesStoredTextAndCard(t *testing.T) {
	store, _ := testsupport.OpenMigratedStore(t)
	fake := newFakeTelegram()
	service := bot.NewService(store, fake, logging.New("ERROR"), "UTC", 99)
	ctx := context.Background()
	q := store.Queries()

	workspace, err := q.GetOrCreateWorkspace(ctx, -1001234567890, "Group", "UTC")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := q.UpsertTopicBinding(ctx, workspace.ID, domain.TopicToday, 10, "Сегодня"); err != nil {
		t.Fatal(err)
	}
	participant, err := q.RegisterParticipant(ctx, workspace.ID, 42, "igor", "Игорь")
	if err != nil {
		t.Fatal(err)
	}
	task, created, err := q.CreateDailyTask(ctx, workspace.ID, participant.ID, participant.UserID, time.Date(2026, 5, 28, 0, 0, 0, 0, time.UTC), "Старая задача", 201, 10)
	if err != nil || !created {
		t.Fatalf("task created=%v err=%v", created, err)
	}
	if err := q.SetDailyTaskCardMessageID(ctx, task.ID, 100); err != nil {
		t.Fatal(err)
	}

	edited := telegram.Message{
		MessageID:       201,
		MessageThreadID: 10,
		DateUnix:        time.Now().Unix(),
		From:            &telegram.User{ID: participant.UserID, Username: "igor", FirstName: "Игорь"},
		Chat:            telegram.Chat{ID: workspace.ChatID, Type: "supergroup", Title: "Group", IsForum: true},
		Text:            "Новая задача",
	}
	if _, err := service.HandleUpdate(ctx, telegram.Update{UpdateID: 3, EditedMessage: &edited}); err != nil {
		t.Fatal(err)
	}

	updated, found, err := q.GetTask(ctx, task.ID)
	if err != nil || !found {
		t.Fatalf("task found=%v err=%v", found, err)
	}
	if updated.Text != "Новая задача" {
		t.Fatalf("task text = %q", updated.Text)
	}
	edit, ok := fake.findEdit(100)
	if !ok || !strings.Contains(edit.Text, "Новая задача") {
		t.Fatalf("task card edit missing new text: found=%v edit=%+v", ok, edit)
	}
}

func TestEditedReportMessageUpdatesPublishedProgress(t *testing.T) {
	store, _ := testsupport.OpenMigratedStore(t)
	fake := newFakeTelegram()
	service := bot.NewService(store, fake, logging.New("ERROR"), "UTC", 99)
	ctx := context.Background()
	q := store.Queries()

	workspace, err := q.GetOrCreateWorkspace(ctx, -1001234567890, "Group", "UTC")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := q.UpsertTopicBinding(ctx, workspace.ID, domain.TopicToday, 10, "Сегодня"); err != nil {
		t.Fatal(err)
	}
	if _, err := q.UpsertTopicBinding(ctx, workspace.ID, domain.TopicProgress, 11, "Прогресс"); err != nil {
		t.Fatal(err)
	}
	participant, err := q.RegisterParticipant(ctx, workspace.ID, 42, "igor", "Игорь")
	if err != nil {
		t.Fatal(err)
	}
	task, created, err := q.CreateDailyTask(ctx, workspace.ID, participant.ID, participant.UserID, time.Date(2026, 5, 28, 0, 0, 0, 0, time.UTC), "План дня", 201, 10)
	if err != nil || !created {
		t.Fatalf("task created=%v err=%v", created, err)
	}
	if err := q.SetDailyTaskCardMessageID(ctx, task.ID, 100); err != nil {
		t.Fatal(err)
	}
	submitted, err := q.SubmitTaskReport(ctx, task.ID, participant.UserID, domain.DailyTaskDone, "Старый итог", "Игорь", 301, 10)
	if err != nil || !submitted {
		t.Fatalf("submitted=%v err=%v", submitted, err)
	}
	events, err := q.ListPendingProgressEvents(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 {
		t.Fatalf("progress events = %d, want 1", len(events))
	}
	claimedEvent, ok, err := q.ClaimProgressEvent(ctx)
	if err != nil || !ok || claimedEvent.ID != events[0].ID {
		t.Fatalf("progress claim=%+v ok=%v err=%v", claimedEvent, ok, err)
	}
	if err := q.MarkProgressEventPublished(ctx, claimedEvent.ID, 500, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}

	edited := telegram.Message{
		MessageID:       301,
		MessageThreadID: 10,
		DateUnix:        time.Now().Unix(),
		From:            &telegram.User{ID: participant.UserID, Username: "igor", FirstName: "Игорь"},
		Chat:            telegram.Chat{ID: workspace.ChatID, Type: "supergroup", Title: "Group", IsForum: true},
		Text:            "Новый итог",
	}
	if _, err := service.HandleUpdate(ctx, telegram.Update{UpdateID: 4, EditedMessage: &edited}); err != nil {
		t.Fatal(err)
	}

	updated, found, err := q.GetTask(ctx, task.ID)
	if err != nil || !found {
		t.Fatalf("task found=%v err=%v", found, err)
	}
	if updated.ReportText == nil || *updated.ReportText != "Новый итог" {
		t.Fatalf("report text = %v", updated.ReportText)
	}
	cardEdit, ok := fake.findEdit(100)
	if !ok || !strings.Contains(cardEdit.Text, "Новый итог") {
		t.Fatalf("task card edit missing new report: found=%v edit=%+v", ok, cardEdit)
	}
	progressEdit, ok := fake.findEdit(500)
	if !ok || !strings.Contains(progressEdit.Text, "Новый итог") || !strings.Contains(progressEdit.Text, `<a href="https://t.me/c/1234567890/301?thread=10">выполнил</a>`) || strings.Contains(progressEdit.Text, "Старый итог") {
		t.Fatalf("progress edit mismatch: found=%v edit=%+v", ok, progressEdit)
	}
	var reportHTML, reportLink string
	if err := store.Pool().QueryRow(ctx, `
SELECT payload ->> 'report_html', payload ->> 'report_link'
FROM progress_events
WHERE id = $1
`, events[0].ID).Scan(&reportHTML, &reportLink); err != nil {
		t.Fatal(err)
	}
	if reportHTML != "Новый итог" {
		t.Fatalf("progress payload report_html = %q", reportHTML)
	}
	if reportLink != "https://t.me/c/1234567890/301?thread=10" {
		t.Fatalf("progress payload report_link = %q", reportLink)
	}
}

func TestEditedReportMessageQueuesProgressAlertWhenPublishedEditFails(t *testing.T) {
	store, _ := testsupport.OpenMigratedStore(t)
	fake := newFakeTelegram()
	fake.editErrors = map[int64]error{500: errors.New("Bad Request: message to edit not found")}
	service := bot.NewService(store, fake, logging.New("ERROR"), "UTC", 99)
	ctx := context.Background()
	q := store.Queries()

	workspace, err := q.GetOrCreateWorkspace(ctx, -1001234567890, "Group", "UTC")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := q.UpsertTopicBinding(ctx, workspace.ID, domain.TopicToday, 10, "Сегодня"); err != nil {
		t.Fatal(err)
	}
	if _, err := q.UpsertTopicBinding(ctx, workspace.ID, domain.TopicProgress, 11, "Прогресс"); err != nil {
		t.Fatal(err)
	}
	participant, err := q.RegisterParticipant(ctx, workspace.ID, 42, "igor", "Игорь")
	if err != nil {
		t.Fatal(err)
	}
	task, created, err := q.CreateDailyTask(ctx, workspace.ID, participant.ID, participant.UserID, time.Date(2026, 5, 28, 0, 0, 0, 0, time.UTC), "План дня", 201, 10)
	if err != nil || !created {
		t.Fatalf("task created=%v err=%v", created, err)
	}
	if err := q.SetDailyTaskCardMessageID(ctx, task.ID, 100); err != nil {
		t.Fatal(err)
	}
	submitted, err := q.SubmitTaskReport(ctx, task.ID, participant.UserID, domain.DailyTaskDone, "Старый итог", "Игорь", 301, 10)
	if err != nil || !submitted {
		t.Fatalf("submitted=%v err=%v", submitted, err)
	}
	events, err := q.ListPendingProgressEvents(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 {
		t.Fatalf("progress events = %d, want 1", len(events))
	}
	claimedEvent, ok, err := q.ClaimProgressEvent(ctx)
	if err != nil || !ok || claimedEvent.ID != events[0].ID {
		t.Fatalf("progress claim=%+v ok=%v err=%v", claimedEvent, ok, err)
	}
	if err := q.MarkProgressEventPublished(ctx, claimedEvent.ID, 500, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}

	edited := telegram.Message{
		MessageID:       301,
		MessageThreadID: 10,
		DateUnix:        time.Now().Unix(),
		From:            &telegram.User{ID: participant.UserID, Username: "igor", FirstName: "Игорь"},
		Chat:            telegram.Chat{ID: workspace.ChatID, Type: "supergroup", Title: "Group", IsForum: true},
		Text:            "Новый итог",
	}
	if _, err := service.HandleUpdate(ctx, telegram.Update{UpdateID: 4, EditedMessage: &edited}); err != nil {
		t.Fatal(err)
	}
	pending, err := q.ListPendingProgressEvents(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 1 || pending[0].EventType != domain.ProgressSystemAlert || pending[0].Payload["kind"] != "edit_failed" {
		t.Fatalf("edit failure alert was not queued: %+v", pending)
	}

	if err := appprogress.PublishPending(ctx, store, fake); err != nil {
		t.Fatal(err)
	}
	if !fake.hasSentToThread(11, "Не удалось обновить сообщение") || !fake.hasSentToThread(11, "сообщение в Прогрессе") || !fake.hasSentToThread(11, "Bad Request: message to edit not found") {
		t.Fatalf("progress alert was not published clearly: %+v", fake.sent)
	}
}

func TestRoutinePlanSaveKeepsUserListAndSendsDismissibleConfirmation(t *testing.T) {
	store, _ := testsupport.OpenMigratedStore(t)
	fake := newFakeTelegram()
	service := bot.NewService(store, fake, logging.New("ERROR"), "UTC", 99)
	ctx := context.Background()
	q := store.Queries()

	workspace, err := q.GetOrCreateWorkspace(ctx, -1001234567890, "Group", "UTC")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := q.UpsertTopicBinding(ctx, workspace.ID, domain.TopicRoutine, 13, "Рутины"); err != nil {
		t.Fatal(err)
	}
	if _, err := service.HandleUpdate(ctx, telegram.Update{Callback: &telegram.CallbackQuery{
		ID:   "routine-configure",
		From: telegram.User{ID: 42, Username: "igor", FirstName: "Игорь"},
		Data: "routine:configure",
		Message: &telegram.Message{
			MessageID:       200,
			MessageThreadID: 13,
			Chat:            telegram.Chat{ID: workspace.ChatID, Type: "supergroup", Title: "Group", IsForum: true},
		},
	}}); err != nil {
		t.Fatal(err)
	}
	if len(fake.sent) != 1 || !strings.Contains(fake.sent[0].Text, "Пришли список рутин") {
		t.Fatalf("expected routine setup prompt, got %+v", fake.sent)
	}

	input := telegram.Message{
		MessageID:       301,
		MessageThreadID: 13,
		DateUnix:        time.Now().Unix(),
		From:            &telegram.User{ID: 42, Username: "igor", FirstName: "Игорь"},
		Chat:            telegram.Chat{ID: workspace.ChatID, Type: "supergroup", Title: "Group", IsForum: true},
		Text:            "1. Зарядка\n5. Работа\n2) Сон до 12",
	}
	if _, err := service.HandleUpdate(ctx, telegram.Update{Message: &input}); err != nil {
		t.Fatal(err)
	}
	if !fake.wasDeleted(1001) {
		t.Fatalf("routine setup prompt should be deleted, deleted=%+v", fake.deleted)
	}
	if fake.wasDeleted(301) {
		t.Fatalf("routine list message should remain as an artifact, deleted=%+v", fake.deleted)
	}
	if len(fake.edits) != 0 {
		t.Fatalf("routine save should not leave confirmation edits: %+v", fake.edits)
	}
	if len(fake.sent) != 2 {
		t.Fatalf("routine save should send setup prompt and confirmation, sent=%+v", fake.sent)
	}
	confirmation := fake.sent[1]
	if !strings.Contains(confirmation.Text, "Список сохранён") ||
		!strings.Contains(confirmation.Text, "Каждый день буду присылать его сюда.") ||
		!strings.Contains(confirmation.Text, `https://t.me/c/1234567890/301?thread=13`) ||
		confirmation.ReplyMarkup == nil ||
		!confirmation.DisableNotification {
		t.Fatalf("routine save confirmation should be silent, dismissible, and linked: %+v", confirmation)
	}
	if got := confirmation.ReplyMarkup.InlineKeyboard[0][0].CallbackData; got != "notice:dismiss:42" {
		t.Fatalf("routine confirmation dismiss callback = %q", got)
	}
	participant, err := q.RegisterParticipant(ctx, workspace.ID, 42, "igor", "Игорь")
	if err != nil {
		t.Fatal(err)
	}
	plan, found, err := q.GetRoutinePlan(ctx, workspace.ID, participant.ID)
	if err != nil || !found {
		t.Fatalf("routine plan found=%v err=%v", found, err)
	}
	want := []string{"Зарядка", "Работа", "Сон до 12"}
	if len(plan.Items) != len(want) {
		t.Fatalf("routine items = %v want %v", plan.Items, want)
	}
	for i := range want {
		if plan.Items[i] != want[i] {
			t.Fatalf("routine items = %v want %v", plan.Items, want)
		}
	}
	if plan.SourceMessageID == nil || *plan.SourceMessageID != 301 || plan.SourceMessageThreadID == nil || *plan.SourceMessageThreadID != 13 {
		t.Fatalf("routine source message was not stored: %+v", plan)
	}
}

func TestRoutinePlanChangeSnapshotsPreviousRoutineBeforeSavingNewList(t *testing.T) {
	store, _ := testsupport.OpenMigratedStore(t)
	fake := newFakeTelegram()
	service := bot.NewService(store, fake, logging.New("ERROR"), "UTC", 99)
	ctx := context.Background()
	q := store.Queries()

	workspace, err := q.GetOrCreateWorkspace(ctx, -1001234567890, "Group", "UTC")
	if err != nil {
		t.Fatal(err)
	}
	participant, err := q.RegisterParticipant(ctx, workspace.ID, 42, "igor", "Игорь")
	if err != nil {
		t.Fatal(err)
	}
	oldPlan, err := q.UpsertRoutinePlan(ctx, workspace.ID, participant.ID, participant.UserID, []string{"старая зарядка", "старый сон"}, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Pool().Exec(ctx, `UPDATE routine_plans SET created_at = $2 WHERE id = $1`, oldPlan.ID, time.Date(2026, 6, 23, 12, 0, 0, 0, time.UTC)); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 6, 24, 7, 30, 0, 0, time.UTC)
	if err := q.SetClockOverride(ctx, &now); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = q.SetClockOverride(ctx, nil) }()
	if _, err := q.UpsertPendingInput(ctx, workspace.ID, participant.UserID, 13, domain.PendingRoutinePlan, map[string]any{
		"thread_id":         13,
		"prompt_message_id": 100,
	}); err != nil {
		t.Fatal(err)
	}

	input := telegram.Message{
		MessageID:       301,
		MessageThreadID: 13,
		DateUnix:        now.Unix(),
		From:            &telegram.User{ID: participant.UserID, Username: "igor", FirstName: "Игорь"},
		Chat:            telegram.Chat{ID: workspace.ChatID, Type: "supergroup", Title: "Group", IsForum: true},
		Text:            "- новая работа\n- новый спорт",
	}
	if _, err := service.HandleUpdate(ctx, telegram.Update{Message: &input}); err != nil {
		t.Fatal(err)
	}

	yesterday, found, err := q.GetRoutineCheckinForDate(ctx, workspace.ID, participant.ID, time.Date(2026, 6, 23, 0, 0, 0, 0, time.UTC))
	if err != nil || !found {
		t.Fatalf("previous checkin found=%v err=%v", found, err)
	}
	if got := []string{yesterday.Items[0].Text, yesterday.Items[1].Text}; fmt.Sprint(got) != "[старая зарядка старый сон]" {
		t.Fatalf("previous checkin should keep old routine, got %v", got)
	}
	newPlan, found, err := q.GetRoutinePlan(ctx, workspace.ID, participant.ID)
	if err != nil || !found {
		t.Fatalf("new plan found=%v err=%v", found, err)
	}
	if fmt.Sprint(newPlan.Items) != "[новая работа новый спорт]" {
		t.Fatalf("new routine was not saved: %v", newPlan.Items)
	}
	if newPlan.SourceMessageID == nil || *newPlan.SourceMessageID != 301 || newPlan.SourceMessageThreadID == nil || *newPlan.SourceMessageThreadID != 13 {
		t.Fatalf("new routine should keep source message: %+v", newPlan)
	}
}

func TestRoutineCheckinFlowStaysInRoutineTopic(t *testing.T) {
	store, _ := testsupport.OpenMigratedStore(t)
	fake := newFakeTelegram()
	service := bot.NewService(store, fake, logging.New("ERROR"), "UTC", 99)
	ctx := context.Background()
	q := store.Queries()

	workspace, err := q.GetOrCreateWorkspace(ctx, -1001234567890, "Group", "UTC")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := q.UpsertTopicBinding(ctx, workspace.ID, domain.TopicRoutine, 13, "Рутины"); err != nil {
		t.Fatal(err)
	}
	routineTableMessageID := int64(900)
	if err := q.SetTopicMessages(ctx, workspace.ID, domain.TopicRoutine, &routineTableMessageID, nil, false, false); err != nil {
		t.Fatal(err)
	}
	participant, err := q.RegisterParticipant(ctx, workspace.ID, 42, "igor", "Игорь")
	if err != nil {
		t.Fatal(err)
	}
	plan, err := q.UpsertRoutinePlan(ctx, workspace.ID, participant.ID, participant.UserID, []string{"зарядка", "йога"}, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	checkin, err := q.GetOrCreateRoutineCheckin(ctx, plan, time.Date(2026, 6, 24, 0, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	if err := q.SetRoutineCheckinCardMessageID(ctx, checkin.ID, 100, 13); err != nil {
		t.Fatal(err)
	}

	cardMessage := &telegram.Message{
		MessageID:       100,
		MessageThreadID: 13,
		Chat:            telegram.Chat{ID: workspace.ChatID, Type: "supergroup", Title: "Group", IsForum: true},
	}
	if _, err := service.HandleUpdate(ctx, telegram.Update{Callback: &telegram.CallbackQuery{
		ID:      "routine-done",
		From:    telegram.User{ID: participant.UserID, Username: "igor", FirstName: "Игорь"},
		Data:    fmt.Sprintf("routine:item:%d:0:done", checkin.ID),
		Message: cardMessage,
	}}); err != nil {
		t.Fatal(err)
	}
	edit, ok := fake.findEdit(100)
	if !ok || !strings.Contains(edit.Text, "✅ зарядка") || strings.Contains(edit.Text, "йога?") {
		t.Fatalf("expected routine status-only edit, found=%v edit=%+v", ok, edit)
	}

	if _, err := service.HandleUpdate(ctx, telegram.Update{Callback: &telegram.CallbackQuery{
		ID:      "routine-partial",
		From:    telegram.User{ID: participant.UserID, Username: "igor", FirstName: "Игорь"},
		Data:    fmt.Sprintf("routine:item:%d:1:partial", checkin.ID),
		Message: cardMessage,
	}}); err != nil {
		t.Fatal(err)
	}
	statusEdit, ok := fake.findEdit(100)
	if !ok || !strings.Contains(statusEdit.Text, "🔸 йога") || strings.Contains(statusEdit.Text, "Что помешало?") {
		t.Fatalf("expected main routine card to only mark status, found=%v edit=%+v", ok, statusEdit)
	}
	if len(fake.sent) != 1 {
		t.Fatalf("expected separate routine reason prompt, got %+v", fake.sent)
	}
	for _, part := range []string{"Что помешало?", "йога"} {
		if !strings.Contains(fake.sent[0].Text, part) {
			t.Fatalf("routine reason prompt missing %q: %s", part, fake.sent[0].Text)
		}
	}
	if fake.sent[0].ReplyToMessageID != 0 {
		t.Fatalf("routine reason prompt should stay in topic root, got reply: %+v", fake.sent[0])
	}
	if pending, found, err := q.GetPendingInput(ctx, workspace.ID, participant.UserID, 13); err != nil || !found || pending.Kind != domain.PendingRoutineReason {
		t.Fatalf("routine reason pending found=%v pending=%+v err=%v", found, pending, err)
	}

	reason := telegram.Message{
		MessageID:       301,
		MessageThreadID: 13,
		DateUnix:        time.Now().Unix(),
		From:            &telegram.User{ID: participant.UserID, Username: "igor", FirstName: "Игорь"},
		Chat:            telegram.Chat{ID: workspace.ChatID, Type: "supergroup", Title: "Group", IsForum: true},
		Text:            "Сорвался график",
	}
	if _, err := service.HandleUpdate(ctx, telegram.Update{Message: &reason}); err != nil {
		t.Fatal(err)
	}
	if _, found, err := q.GetPendingInput(ctx, workspace.ID, participant.UserID, 13); err != nil || found {
		t.Fatalf("routine pending should be cleared found=%v err=%v", found, err)
	}
	updated, found, err := q.GetRoutineCheckin(ctx, checkin.ID)
	if err != nil || !found {
		t.Fatalf("routine checkin found=%v err=%v", found, err)
	}
	if updated.CompletedAt == nil || updated.ReflectionText != nil {
		t.Fatalf("routine not completed: %+v", updated)
	}
	if !fake.wasDeleted(1001) || !fake.wasDeleted(301) {
		t.Fatalf("routine reason prompt and answer should be deleted, deleted=%+v", fake.deleted)
	}
	if fake.wasDeleted(100) {
		t.Fatalf("completed routine card should remain as an artifact, deleted=%+v", fake.deleted)
	}
	finalEdit, ok := fake.findEdit(100)
	if !ok || !strings.Contains(finalEdit.Text, "Игорь выполнил всю рутину") || !strings.Contains(finalEdit.Text, "кроме:") || !strings.Contains(finalEdit.Text, "🔸 йога") || !strings.Contains(finalEdit.Text, "Сорвался график") || strings.Contains(finalEdit.Text, "✅ зарядка") {
		t.Fatalf("partial routine card should summarize exceptions: found=%v edit=%+v", ok, finalEdit)
	}
	tableEdit, ok := fake.findEdit(900)
	if !ok || !strings.Contains(tableEdit.Text, "Лидерборд") {
		t.Fatalf("routine table edit missing: found=%v edit=%+v", ok, tableEdit)
	}
	var progressCount int
	if err := store.Pool().QueryRow(ctx, `SELECT count(*) FROM progress_events WHERE workspace_group_id = $1`, workspace.ID).Scan(&progressCount); err != nil {
		t.Fatal(err)
	}
	if progressCount != 0 {
		t.Fatalf("routine flow must not publish progress events, got %d", progressCount)
	}
}

func TestRoutineCheckinAllDoneLeavesShortFinalCard(t *testing.T) {
	store, _ := testsupport.OpenMigratedStore(t)
	fake := newFakeTelegram()
	service := bot.NewService(store, fake, logging.New("ERROR"), "UTC", 99)
	ctx := context.Background()
	q := store.Queries()

	workspace, err := q.GetOrCreateWorkspace(ctx, -1001234567890, "Group", "UTC")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := q.UpsertTopicBinding(ctx, workspace.ID, domain.TopicRoutine, 13, "Рутины"); err != nil {
		t.Fatal(err)
	}
	routineTableMessageID := int64(900)
	if err := q.SetTopicMessages(ctx, workspace.ID, domain.TopicRoutine, &routineTableMessageID, nil, false, false); err != nil {
		t.Fatal(err)
	}
	participant, err := q.RegisterParticipant(ctx, workspace.ID, 42, "igor", "Игорь")
	if err != nil {
		t.Fatal(err)
	}
	plan, err := q.UpsertRoutinePlan(ctx, workspace.ID, participant.ID, participant.UserID, []string{"зарядка", "йога"}, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	checkin, err := q.GetOrCreateRoutineCheckin(ctx, plan, time.Date(2026, 6, 24, 0, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	if err := q.SetRoutineCheckinCardMessageID(ctx, checkin.ID, 100, 13); err != nil {
		t.Fatal(err)
	}
	cardMessage := &telegram.Message{
		MessageID:       100,
		MessageThreadID: 13,
		Chat:            telegram.Chat{ID: workspace.ChatID, Type: "supergroup", Title: "Group", IsForum: true},
	}
	for index := range []int{0, 1} {
		if _, err := service.HandleUpdate(ctx, telegram.Update{Callback: &telegram.CallbackQuery{
			ID:      fmt.Sprintf("routine-done-%d", index),
			From:    telegram.User{ID: participant.UserID, Username: "igor", FirstName: "Игорь"},
			Data:    fmt.Sprintf("routine:item:%d:%d:done", checkin.ID, index),
			Message: cardMessage,
		}}); err != nil {
			t.Fatal(err)
		}
	}
	if fake.wasDeleted(100) {
		t.Fatalf("completed routine card should not be deleted, deleted=%+v", fake.deleted)
	}
	finalEdit, ok := fake.findEdit(100)
	if !ok || !strings.Contains(finalEdit.Text, "🌿 <b>Игорь выполнил всю рутину за среду, 24 июня!</b>") || strings.Contains(finalEdit.Text, "зарядка") || strings.Contains(finalEdit.Text, "йога") {
		t.Fatalf("all-done routine should use short final card: found=%v edit=%+v", ok, finalEdit)
	}
	if finalEdit.ReplyMarkup == nil || len(finalEdit.ReplyMarkup.InlineKeyboard) != 0 {
		t.Fatalf("final routine card should not keep action buttons: %+v", finalEdit.ReplyMarkup)
	}
}

func TestRoutineReasonRollbackKeepsPendingWhenReasonNotAccepted(t *testing.T) {
	store, _ := testsupport.OpenMigratedStore(t)
	fake := newFakeTelegram()
	service := bot.NewService(store, fake, logging.New("ERROR"), "UTC", 99)
	ctx := context.Background()
	q := store.Queries()

	workspace, err := q.GetOrCreateWorkspace(ctx, -1001234567890, "Group", "UTC")
	if err != nil {
		t.Fatal(err)
	}
	owner, err := q.RegisterParticipant(ctx, workspace.ID, 42, "igor", "Игорь")
	if err != nil {
		t.Fatal(err)
	}
	plan, err := q.UpsertRoutinePlan(ctx, workspace.ID, owner.ID, owner.UserID, []string{"зарядка"}, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	checkin, err := q.GetOrCreateRoutineCheckin(ctx, plan, time.Date(2026, 6, 29, 0, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := q.UpsertPendingInput(ctx, workspace.ID, 43, 13, domain.PendingRoutineReason, map[string]any{
		"checkin_id":        checkin.ID,
		"item_index":        0,
		"status":            string(domain.RoutineItemFailed),
		"card_message_id":   100,
		"prompt_message_id": 101,
	}); err != nil {
		t.Fatal(err)
	}

	reason := telegram.Message{
		MessageID:       301,
		MessageThreadID: 13,
		DateUnix:        time.Now().Unix(),
		From:            &telegram.User{ID: 43, Username: "wrong", FirstName: "Другой"},
		Chat:            telegram.Chat{ID: workspace.ChatID, Type: "supergroup", Title: "Group", IsForum: true},
		Text:            "Не мой чек-ин",
	}
	if _, err := service.HandleUpdate(ctx, telegram.Update{Message: &reason}); err == nil {
		t.Fatal("expected routine reason to fail and keep pending input")
	}
	if pending, found, err := q.GetPendingInput(ctx, workspace.ID, 43, 13); err != nil || !found || pending.Kind != domain.PendingRoutineReason {
		t.Fatalf("routine pending should remain found=%v pending=%+v err=%v", found, pending, err)
	}
	updated, found, err := q.GetRoutineCheckin(ctx, checkin.ID)
	if err != nil || !found {
		t.Fatalf("routine checkin found=%v err=%v", found, err)
	}
	if updated.Items[0].Status != nil || updated.Items[0].ReasonText != nil {
		t.Fatalf("routine item should not be changed: %+v", updated.Items[0])
	}
	if len(fake.deleted) != 0 || len(fake.edits) != 0 {
		t.Fatalf("routine failure should not touch Telegram messages: deleted=%+v edits=%+v", fake.deleted, fake.edits)
	}
}

func TestWrongTopicPendingInputIsIgnoredAndKept(t *testing.T) {
	store, _ := testsupport.OpenMigratedStore(t)
	fake := newFakeTelegram()
	service := bot.NewService(store, fake, logging.New("ERROR"), "UTC", 99)
	ctx := context.Background()
	q := store.Queries()

	workspace, err := q.GetOrCreateWorkspace(ctx, -1001234567890, "Group", "UTC")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := q.UpsertPendingInput(ctx, workspace.ID, 42, 13, domain.PendingRoutinePlan, map[string]any{
		"thread_id":         13,
		"prompt_message_id": 100,
	}); err != nil {
		t.Fatal(err)
	}

	message := telegram.Message{
		MessageID:       301,
		MessageThreadID: 14,
		DateUnix:        time.Now().Unix(),
		From:            &telegram.User{ID: 42, Username: "igor", FirstName: "Игорь"},
		Chat:            telegram.Chat{ID: workspace.ChatID, Type: "supergroup", Title: "Group", IsForum: true},
		Text:            "1. Работа\n— Результат: проверить цели",
	}
	if _, err := service.HandleUpdate(ctx, telegram.Update{Message: &message}); err != nil {
		t.Fatal(err)
	}
	pending, found, err := q.GetPendingInput(ctx, workspace.ID, 42, 13)
	if err != nil || !found || pending.Kind != domain.PendingRoutinePlan {
		t.Fatalf("routine pending should remain found=%v pending=%+v err=%v", found, pending, err)
	}
	if len(fake.deleted) != 0 {
		t.Fatalf("wrong-topic input should not delete messages, got %+v", fake.deleted)
	}
}

func TestConfigureGoalsDoesNotTouchUnfinishedRoutineDraft(t *testing.T) {
	store, _ := testsupport.OpenMigratedStore(t)
	fake := newFakeTelegram()
	service := bot.NewService(store, fake, logging.New("ERROR"), "UTC", 99)
	ctx := context.Background()
	q := store.Queries()

	workspace, err := q.GetOrCreateWorkspace(ctx, -1001234567890, "Group", "UTC")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := q.UpsertTopicBinding(ctx, workspace.ID, domain.TopicGoals, 14, "Цели"); err != nil {
		t.Fatal(err)
	}
	autumnNow := time.Date(2026, 9, 4, 12, 0, 0, 0, time.UTC)
	if err := q.SetClockOverride(ctx, &autumnNow); err != nil {
		t.Fatal(err)
	}
	if _, err := q.UpsertPendingInput(ctx, workspace.ID, 42, 13, domain.PendingRoutinePlan, map[string]any{
		"thread_id":         13,
		"prompt_message_id": 100,
	}); err != nil {
		t.Fatal(err)
	}

	answer, err := service.HandleUpdate(ctx, telegram.Update{Callback: &telegram.CallbackQuery{
		ID:   "goals-configure",
		From: telegram.User{ID: 42, Username: "igor", FirstName: "Игорь"},
		Data: "goals:configure",
		Message: &telegram.Message{
			MessageID:       200,
			MessageThreadID: 14,
			Chat:            telegram.Chat{ID: workspace.ChatID, Type: "supergroup", Title: "Group", IsForum: true},
		},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if answer.Text != "" {
		t.Fatalf("callback answer = %q", answer.Text)
	}
	if len(fake.deleted) != 0 {
		t.Fatalf("goals configure should not delete routine prompt: %+v", fake.deleted)
	}
	routinePending, found, err := q.GetPendingInput(ctx, workspace.ID, 42, 13)
	if err != nil || !found || routinePending.Kind != domain.PendingRoutinePlan {
		t.Fatalf("routine pending should remain found=%v pending=%+v err=%v", found, routinePending, err)
	}
	goalsPending, found, err := q.GetPendingInput(ctx, workspace.ID, 42, 14)
	if err != nil || !found || goalsPending.Kind != domain.PendingSeasonalGoals || goalsPending.Payload["thread_id"] != float64(14) {
		t.Fatalf("unexpected goals pending found=%v pending=%+v err=%v", found, goalsPending, err)
	}
	if len(fake.sent) != 1 || !strings.Contains(fake.sent[0].Text, "Пришли цели на сезон") || !strings.Contains(fake.sent[0].Text, "Осень 2026") || !strings.Contains(fake.sent[0].Text, "01.12.2026") {
		t.Fatalf("expected one goals prompt, got %+v", fake.sent)
	}
}

func TestSeasonalGoalsSaveUsesConciseConfirmationWithoutEcho(t *testing.T) {
	store, _ := testsupport.OpenMigratedStore(t)
	fake := newFakeTelegram()
	service := bot.NewService(store, fake, logging.New("ERROR"), "UTC", 99)
	ctx := context.Background()
	q := store.Queries()

	workspace, err := q.GetOrCreateWorkspace(ctx, -1001234567890, "Group", "UTC")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := q.UpsertTopicBinding(ctx, workspace.ID, domain.TopicGoals, 14, "Цели"); err != nil {
		t.Fatal(err)
	}
	if _, err := service.HandleUpdate(ctx, telegram.Update{Callback: &telegram.CallbackQuery{
		ID:   "goals-configure",
		From: telegram.User{ID: 42, Username: "igor", FirstName: "Игорь"},
		Data: "goals:configure",
		Message: &telegram.Message{
			MessageID:       200,
			MessageThreadID: 14,
			Chat:            telegram.Chat{ID: workspace.ChatID, Type: "supergroup", Title: "Group", IsForum: true},
		},
	}}); err != nil {
		t.Fatal(err)
	}

	input := telegram.Message{
		MessageID:       301,
		MessageThreadID: 14,
		DateUnix:        time.Now().Unix(),
		From:            &telegram.User{ID: 42, Username: "igor", FirstName: "Игорь"},
		Chat:            telegram.Chat{ID: workspace.ChatID, Type: "supergroup", Title: "Group", IsForum: true},
		Text:            "1. Работа\n— Результат: получить предложение о работе",
	}
	if _, err := service.HandleUpdate(ctx, telegram.Update{Message: &input}); err != nil {
		t.Fatal(err)
	}
	if len(fake.sent) != 2 {
		t.Fatalf("goals save should send prompt and separate confirmation only, sent=%+v", fake.sent)
	}
	if _, ok := fake.findEdit(1001); ok {
		t.Fatalf("goals save should not edit old prompt into confirmation: %+v", fake.edits)
	}
	if !fake.wasDeleted(1001) {
		t.Fatalf("goals prompt should be deleted after save: %+v", fake.deleted)
	}
	confirmation := fake.sent[1]
	if confirmation.ReplyToMessageID != 0 {
		t.Fatalf("goals confirmation should not reply with quoted input: %+v", confirmation)
	}
	if !confirmation.DisableNotification {
		t.Fatalf("goals confirmation should be silent: %+v", confirmation)
	}
	if confirmation.ReplyMarkup == nil || confirmation.ReplyMarkup.InlineKeyboard[0][0].CallbackData != "notice:dismiss:42" {
		t.Fatalf("goals confirmation dismiss callback must belong to its author: %+v", confirmation.ReplyMarkup)
	}
	for _, part := range []string{`<a href="https://t.me/c/1234567890/301?thread=14">Цели на сезон</a> сохранены`, "Вопросы по целям будут приходить"} {
		if !strings.Contains(confirmation.Text, part) {
			t.Fatalf("confirmation missing %q: %s", part, confirmation.Text)
		}
	}
	if strings.Contains(confirmation.Text, "получить предложение") {
		t.Fatalf("confirmation should not echo goals: %s", confirmation.Text)
	}
	if _, found, err := q.GetPendingInput(ctx, workspace.ID, 42, 14); err != nil || found {
		t.Fatalf("pending input found=%v err=%v", found, err)
	}
	if fake.wasDeleted(301) {
		t.Fatalf("goals input message should stay as source link: %+v", fake.deleted)
	}
	participant, err := q.RegisterParticipant(ctx, workspace.ID, 42, "igor", "Игорь")
	if err != nil {
		t.Fatal(err)
	}
	var goalCount int
	var sourceMessageID, sourceThreadID int64
	if err := store.Pool().QueryRow(ctx, `
SELECT count(*), coalesce(max(source_message_id), 0), coalesce(max(source_message_thread_id), 0)
FROM seasonal_goal_sets
WHERE workspace_group_id = $1 AND participant_id = $2
`, workspace.ID, participant.ID).Scan(&goalCount, &sourceMessageID, &sourceThreadID); err != nil {
		t.Fatal(err)
	}
	if goalCount != 1 {
		t.Fatalf("goal sets = %d, want 1", goalCount)
	}
	if sourceMessageID != 301 || sourceThreadID != 14 {
		t.Fatalf("goals source message not stored: message=%d thread=%d", sourceMessageID, sourceThreadID)
	}
}

func TestGoalWeeklyReviewRollbackKeepsPendingWhenReviewNotAccepted(t *testing.T) {
	store, _ := testsupport.OpenMigratedStore(t)
	fake := newFakeTelegram()
	service := bot.NewService(store, fake, logging.New("ERROR"), "UTC", 99)
	ctx := context.Background()
	q := store.Queries()

	workspace, err := q.GetOrCreateWorkspace(ctx, -1001234567890, "Group", "UTC")
	if err != nil {
		t.Fatal(err)
	}
	owner, err := q.RegisterParticipant(ctx, workspace.ID, 42, "igor", "Игорь")
	if err != nil {
		t.Fatal(err)
	}
	period, err := domain.CurrentGoalPeriod(workspace.Timezone, time.Date(2026, 6, 29, 12, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	goalSet, err := q.UpsertSeasonalGoalSet(ctx, workspace.ID, owner.ID, owner.UserID, period, "1. Работа", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	review, err := q.GetOrCreateGoalWeeklyReview(ctx, goalSet.ID, time.Date(2026, 7, 6, 0, 0, 0, 0, time.UTC), time.Date(2026, 7, 5, 20, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	if updated, err := q.SetGoalWeeklyReviewPrompt(ctx, review.ID, 701, 14, time.Date(2026, 7, 5, 20, 0, 0, 0, time.UTC)); err != nil || !updated {
		t.Fatal(err)
	}
	if _, err := q.UpsertPendingInput(ctx, workspace.ID, 43, 14, domain.PendingGoalWeeklyReview, map[string]any{
		"review_id":         review.ID,
		"goal_set_id":       goalSet.ID,
		"prompt_message_id": 701,
	}); err != nil {
		t.Fatal(err)
	}

	response := telegram.Message{
		MessageID:       801,
		MessageThreadID: 14,
		DateUnix:        time.Now().Unix(),
		From:            &telegram.User{ID: 43, Username: "wrong", FirstName: "Другой"},
		Chat:            telegram.Chat{ID: workspace.ChatID, Type: "supergroup", Title: "Group", IsForum: true},
		Text:            "Шаги: не мои цели",
	}
	if _, err := service.HandleUpdate(ctx, telegram.Update{Message: &response}); err == nil {
		t.Fatal("expected weekly review to fail and keep pending input")
	}
	if pending, found, err := q.GetPendingInput(ctx, workspace.ID, 43, 14); err != nil || !found || pending.Kind != domain.PendingGoalWeeklyReview {
		t.Fatalf("goal pending should remain found=%v pending=%+v err=%v", found, pending, err)
	}
	var responseText *string
	if err := store.Pool().QueryRow(ctx, `SELECT response_text FROM seasonal_goal_weekly_reviews WHERE id = $1`, review.ID).Scan(&responseText); err != nil {
		t.Fatal(err)
	}
	if responseText != nil {
		t.Fatalf("weekly review should not be saved: %q", *responseText)
	}
	if len(fake.edits) != 0 {
		t.Fatalf("weekly failure should not edit prompt: %+v", fake.edits)
	}
}

func TestGoalWeeklyReviewSendsFallbackWhenPromptEditFails(t *testing.T) {
	store, _ := testsupport.OpenMigratedStore(t)
	fake := newFakeTelegram()
	fake.editErrors = map[int64]error{701: errors.New("message to edit not found")}
	service := bot.NewService(store, fake, logging.New("ERROR"), "UTC", 99)
	ctx := context.Background()
	q := store.Queries()

	workspace, err := q.GetOrCreateWorkspace(ctx, -1001234567890, "Group", "UTC")
	if err != nil {
		t.Fatal(err)
	}
	owner, err := q.RegisterParticipant(ctx, workspace.ID, 42, "igor", "Игорь")
	if err != nil {
		t.Fatal(err)
	}
	period, err := domain.CurrentGoalPeriod(workspace.Timezone, time.Date(2026, 6, 29, 12, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	goalSet, err := q.UpsertSeasonalGoalSet(ctx, workspace.ID, owner.ID, owner.UserID, period, "1. Работа", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	review, err := q.GetOrCreateGoalWeeklyReview(ctx, goalSet.ID, time.Date(2026, 7, 6, 0, 0, 0, 0, time.UTC), time.Date(2026, 7, 5, 20, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	if updated, err := q.SetGoalWeeklyReviewPrompt(ctx, review.ID, 701, 14, time.Date(2026, 7, 5, 20, 0, 0, 0, time.UTC)); err != nil || !updated {
		t.Fatal(err)
	}
	if _, err := q.UpsertPendingInput(ctx, workspace.ID, owner.UserID, 14, domain.PendingGoalWeeklyReview, map[string]any{
		"review_id":         review.ID,
		"goal_set_id":       goalSet.ID,
		"prompt_message_id": 701,
	}); err != nil {
		t.Fatal(err)
	}

	response := telegram.Message{
		MessageID:       801,
		MessageThreadID: 14,
		DateUnix:        time.Now().Unix(),
		From:            &telegram.User{ID: owner.UserID, Username: "igor", FirstName: "Игорь"},
		Chat:            telegram.Chat{ID: workspace.ChatID, Type: "supergroup", Title: "Group", IsForum: true},
		Text:            "Шаги: обновил резюме",
	}
	if _, err := service.HandleUpdate(ctx, telegram.Update{Message: &response}); err != nil {
		t.Fatal(err)
	}
	if _, found, err := q.GetPendingInput(ctx, workspace.ID, owner.UserID, 14); err != nil || found {
		t.Fatalf("goal pending should be cleared found=%v err=%v", found, err)
	}
	var responseText *string
	if err := store.Pool().QueryRow(ctx, `SELECT response_text FROM seasonal_goal_weekly_reviews WHERE id = $1`, review.ID).Scan(&responseText); err != nil {
		t.Fatal(err)
	}
	if responseText == nil || !strings.Contains(*responseText, "обновил резюме") {
		t.Fatalf("weekly review was not saved: %v", responseText)
	}
	if len(fake.sent) != 1 || !strings.Contains(fake.sent[0].Text, "Ответы по целям сохранены") || !fake.sent[0].DisableNotification {
		t.Fatalf("expected silent fallback confirmation, got %+v", fake.sent)
	}
}

func TestGoalFinalReviewAccumulatesMessagesUntilExplicitCompletion(t *testing.T) {
	store, _ := testsupport.OpenMigratedStore(t)
	fake := newFakeTelegram()
	service := bot.NewService(store, fake, logging.New("ERROR"), "UTC", 99)
	ctx := context.Background()
	q := store.Queries()

	workspace, err := q.GetOrCreateWorkspace(ctx, -1001234567890, "Group", "UTC")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := q.UpsertTopicBinding(ctx, workspace.ID, domain.TopicGoals, 14, "Цели"); err != nil {
		t.Fatal(err)
	}
	owner, err := q.RegisterParticipant(ctx, workspace.ID, 42, "igor", "Игорь")
	if err != nil {
		t.Fatal(err)
	}
	period := domain.GoalPeriod{
		Key:      "summer-2026",
		Title:    "Лето 2026",
		StartsOn: time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC),
		EndsOn:   time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC),
	}
	goalSet, err := q.UpsertSeasonalGoalSet(ctx, workspace.ID, owner.ID, owner.UserID, period, "1. Работа", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	final, err := q.GetOrCreateGoalFinalReview(ctx, goalSet.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := q.SetGoalFinalReviewPrompt(ctx, final.ID, 702, 14); err != nil {
		t.Fatal(err)
	}
	callbackMessage := &telegram.Message{
		MessageID:       702,
		MessageThreadID: 14,
		Chat:            telegram.Chat{ID: workspace.ChatID, Type: "supergroup", Title: "Group", IsForum: true},
	}
	if _, err := service.HandleUpdate(ctx, telegram.Update{Callback: &telegram.CallbackQuery{
		ID: "goal-status", From: telegram.User{ID: owner.UserID, Username: "igor", FirstName: "Игорь"},
		Data: fmt.Sprintf("goals:final:%d:partial", goalSet.ID), Message: callbackMessage,
	}}); err != nil {
		t.Fatal(err)
	}
	answer, err := service.HandleUpdate(ctx, telegram.Update{Callback: &telegram.CallbackQuery{
		ID: "goal-empty-complete", From: telegram.User{ID: owner.UserID, Username: "igor", FirstName: "Игорь"},
		Data: fmt.Sprintf("goals:final:%d:complete", goalSet.ID), Message: callbackMessage,
	}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(answer.Text, "хотя бы одно сообщение") {
		t.Fatalf("empty completion answer=%q", answer.Text)
	}

	firstText := strings.Repeat("Первый результат. ", 180)
	for _, input := range []telegram.Message{
		{MessageID: 801, MessageThreadID: 14, DateUnix: time.Now().Unix(), From: &telegram.User{ID: owner.UserID, Username: "igor", FirstName: "Игорь"}, Chat: callbackMessage.Chat, Text: firstText},
		{MessageID: 802, MessageThreadID: 14, DateUnix: time.Now().Unix(), From: &telegram.User{ID: owner.UserID, Username: "igor", FirstName: "Игорь"}, Chat: callbackMessage.Chat, Text: "Вторую цель переношу на осень."},
	} {
		if _, err := service.HandleUpdate(ctx, telegram.Update{Message: &input}); err != nil {
			t.Fatal(err)
		}
		if _, found, err := q.GetPendingInput(ctx, workspace.ID, owner.UserID, 14); err != nil || !found {
			t.Fatalf("final pending closed before explicit completion found=%v err=%v", found, err)
		}
	}
	if edit, found := fake.findEdit(702); !found || !strings.Contains(edit.Text, "Сохранено частей:</b> 2") || edit.ReplyMarkup == nil || edit.ReplyMarkup.InlineKeyboard[0][0].CallbackData != fmt.Sprintf("goals:final:%d:complete", goalSet.ID) {
		t.Fatalf("draft card mismatch found=%v edit=%+v", found, edit)
	}

	answer, err = service.HandleUpdate(ctx, telegram.Update{Callback: &telegram.CallbackQuery{
		ID: "goal-complete", From: telegram.User{ID: owner.UserID, Username: "igor", FirstName: "Игорь"},
		Data: fmt.Sprintf("goals:final:%d:complete", goalSet.ID), Message: callbackMessage,
	}})
	if err != nil {
		t.Fatal(err)
	}
	if answer.Text != "" {
		t.Fatalf("completion answer=%q", answer.Text)
	}
	if _, found, err := q.GetPendingInput(ctx, workspace.ID, owner.UserID, 14); err != nil || found {
		t.Fatalf("final pending remained after completion found=%v err=%v", found, err)
	}
	var completedAt *time.Time
	var partCount int
	if err := store.Pool().QueryRow(ctx, `SELECT completed_at, cardinality(summary_message_ids) FROM seasonal_goal_final_reviews WHERE goal_set_id = $1`, goalSet.ID).Scan(&completedAt, &partCount); err != nil {
		t.Fatal(err)
	}
	if completedAt == nil || partCount != 2 {
		t.Fatalf("completed_at=%v part_count=%d", completedAt, partCount)
	}
	edit, found := fake.findEdit(702)
	if !found || !strings.Contains(edit.Text, "🏁 <b>Итог периода: Лето 2026</b> · Игорь") || !strings.Contains(edit.Text, "часть 1") || !strings.Contains(edit.Text, "часть 2") || !strings.Contains(edit.Text, "/801?thread=14") || !strings.Contains(edit.Text, "/802?thread=14") {
		t.Fatalf("final card mismatch found=%v edit=%+v", found, edit)
	}
	if strings.Contains(edit.Text, "Первый результат") || len(edit.Text) >= 4096 {
		t.Fatalf("final card should link instead of echoing long content: len=%d text=%s", len(edit.Text), edit.Text)
	}
}

func TestGoalFinalStatusFallsBackToNewPromptWhenEditFails(t *testing.T) {
	store, _ := testsupport.OpenMigratedStore(t)
	fake := newFakeTelegram()
	fake.editErrors = map[int64]error{702: errors.New("message to edit not found")}
	service := bot.NewService(store, fake, logging.New("ERROR"), "UTC", 99)
	ctx := context.Background()
	q := store.Queries()
	workspace, err := q.GetOrCreateWorkspace(ctx, -1001234567890, "Group", "UTC")
	if err != nil {
		t.Fatal(err)
	}
	owner, err := q.RegisterParticipant(ctx, workspace.ID, 42, "igor", "Игорь")
	if err != nil {
		t.Fatal(err)
	}
	period, err := domain.CurrentGoalPeriod("UTC", time.Date(2026, 8, 31, 12, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	goalSet, err := q.UpsertSeasonalGoalSet(ctx, workspace.ID, owner.ID, owner.UserID, period, "1. Работа", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	final, err := q.GetOrCreateGoalFinalReview(ctx, goalSet.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := q.SetGoalFinalReviewPrompt(ctx, final.ID, 702, 14); err != nil {
		t.Fatal(err)
	}
	if _, err := service.HandleUpdate(ctx, telegram.Update{Callback: &telegram.CallbackQuery{
		ID:   "goal-status-fallback",
		From: telegram.User{ID: owner.UserID, Username: "igor", FirstName: "Игорь"},
		Data: fmt.Sprintf("goals:final:%d:partial", goalSet.ID),
		Message: &telegram.Message{
			MessageID:       702,
			MessageThreadID: 14,
			Chat:            telegram.Chat{ID: workspace.ChatID, Type: "supergroup", Title: "Group", IsForum: true},
		},
	}}); err != nil {
		t.Fatal(err)
	}
	if len(fake.sent) != 1 || !strings.Contains(fake.sent[0].Text, "Опиши конкретные результаты") || fake.sent[0].ReplyMarkup == nil {
		t.Fatalf("fallback final prompt mismatch: %+v", fake.sent)
	}
	pending, found, err := q.GetPendingInput(ctx, workspace.ID, owner.UserID, 14)
	pendingPromptID, _ := pending.Payload["prompt_message_id"].(float64)
	if err != nil || !found || int64(pendingPromptID) != 1001 {
		t.Fatalf("fallback pending found=%v pending=%+v err=%v", found, pending, err)
	}
	var promptMessageID int64
	if err := store.Pool().QueryRow(ctx, `SELECT prompt_message_id FROM seasonal_goal_final_reviews WHERE goal_set_id = $1`, goalSet.ID).Scan(&promptMessageID); err != nil {
		t.Fatal(err)
	}
	if promptMessageID != 1001 {
		t.Fatalf("final prompt_message_id=%d want=1001", promptMessageID)
	}
	if len(fake.replyMarkupEdits) != 1 || fake.replyMarkupEdits[0].MessageID != 702 {
		t.Fatalf("old status keyboard was not removed: %+v", fake.replyMarkupEdits)
	}
}

func TestNoticeDismissDeletesMessage(t *testing.T) {
	store, _ := testsupport.OpenMigratedStore(t)
	fake := newFakeTelegram()
	service := bot.NewService(store, fake, logging.New("ERROR"), "UTC", 99)

	answer, err := service.HandleUpdate(context.Background(), telegram.Update{Callback: &telegram.CallbackQuery{
		ID:   "notice-dismiss",
		From: telegram.User{ID: 42, Username: "igor", FirstName: "Игорь"},
		Data: "notice:dismiss:42",
		Message: &telegram.Message{
			MessageID:       777,
			MessageThreadID: 13,
			Chat:            telegram.Chat{ID: -1001234567890, Type: "supergroup", Title: "Group", IsForum: true},
		},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if answer.Text != "" {
		t.Fatalf("dismiss should be silent, got %q", answer.Text)
	}
	if !fake.wasDeleted(777) {
		t.Fatalf("notice message was not deleted: %+v", fake.deleted)
	}
}

func TestNoticeDismissReplacesMessageWhenTelegramCannotDeleteIt(t *testing.T) {
	store, _ := testsupport.OpenMigratedStore(t)
	fake := newFakeTelegram()
	fake.deleteErrors = map[int64]error{777: errors.New("Bad Request: message can't be deleted")}
	service := bot.NewService(store, fake, logging.New("ERROR"), "UTC", 99)

	answer, err := service.HandleUpdate(context.Background(), telegram.Update{Callback: &telegram.CallbackQuery{
		ID:   "notice-dismiss-fallback",
		From: telegram.User{ID: 42, Username: "igor", FirstName: "Игорь"},
		Data: "notice:dismiss:42",
		Message: &telegram.Message{
			MessageID:       777,
			MessageThreadID: 13,
			Chat:            telegram.Chat{ID: -1001234567890, Type: "supergroup", Title: "Group", IsForum: true},
		},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if answer.Text != "" {
		t.Fatalf("dismiss should be silent, got %q", answer.Text)
	}
	edit, found := fake.findEdit(777)
	if !found || !strings.Contains(edit.Text, "Уведомление закрыто") || edit.ReplyMarkup == nil || len(edit.ReplyMarkup.InlineKeyboard) != 0 {
		t.Fatalf("notice was not replaced with a closed tombstone: found=%v edit=%+v", found, edit)
	}
	if len(fake.replyMarkupEdits) != 0 {
		t.Fatalf("keyboard-only fallback should not run after a successful tombstone: %+v", fake.replyMarkupEdits)
	}
}

type fakeTelegram struct {
	createdTopics     []string
	nextThreadID      int64
	nextMessageID     int64
	edits             []telegram.EditMessageTextRequest
	editErrors        map[int64]error
	replyMarkupEdits  []telegram.EditMessageReplyMarkupRequest
	replyMarkupErrors map[int64]error
	sent              []telegram.SendMessageRequest
	deleted           []int64
	deleteErrors      map[int64]error
}

func newFakeTelegram() *fakeTelegram {
	return &fakeTelegram{nextThreadID: 100, nextMessageID: 1000}
}

func (f *fakeTelegram) PollUpdates(context.Context, int64, int) ([]telegram.Update, error) {
	return nil, nil
}
func (f *fakeTelegram) AnswerCallbackQuery(context.Context, telegram.AnswerCallbackQueryRequest) error {
	return nil
}
func (f *fakeTelegram) SendMessage(_ context.Context, request telegram.SendMessageRequest) (telegram.Message, error) {
	f.nextMessageID++
	f.sent = append(f.sent, request)
	return telegram.Message{MessageID: f.nextMessageID, MessageThreadID: request.MessageThreadID, Chat: telegram.Chat{ID: request.ChatID, Type: "supergroup"}}, nil
}
func (f *fakeTelegram) EditMessageText(_ context.Context, request telegram.EditMessageTextRequest) error {
	f.edits = append(f.edits, request)
	if f.editErrors != nil && f.editErrors[request.MessageID] != nil {
		return f.editErrors[request.MessageID]
	}
	return nil
}
func (f *fakeTelegram) EditMessageReplyMarkup(_ context.Context, request telegram.EditMessageReplyMarkupRequest) error {
	f.replyMarkupEdits = append(f.replyMarkupEdits, request)
	if f.replyMarkupErrors != nil && f.replyMarkupErrors[request.MessageID] != nil {
		return f.replyMarkupErrors[request.MessageID]
	}
	return nil
}
func (f *fakeTelegram) DeleteMessage(_ context.Context, _ int64, messageID int64) error {
	f.deleted = append(f.deleted, messageID)
	if f.deleteErrors != nil && f.deleteErrors[messageID] != nil {
		return f.deleteErrors[messageID]
	}
	return nil
}
func (f *fakeTelegram) PinChatMessage(context.Context, int64, int64) error {
	return nil
}
func (f *fakeTelegram) GetMe(context.Context) (telegram.User, error) {
	return telegram.User{ID: 99, IsBot: true}, nil
}
func (f *fakeTelegram) GetChat(_ context.Context, chatID int64) (telegram.Chat, error) {
	return telegram.Chat{ID: chatID, Type: "supergroup", Title: "Group", IsForum: true}, nil
}
func (f *fakeTelegram) GetChatMember(_ context.Context, _ int64, userID int64) (telegram.ChatMember, error) {
	return telegram.ChatMember{Status: "administrator", User: telegram.User{ID: userID}, CanManageTopics: true}, nil
}
func (f *fakeTelegram) CreateForumTopic(_ context.Context, request telegram.CreateForumTopicRequest) (telegram.ForumTopic, error) {
	f.nextThreadID++
	f.createdTopics = append(f.createdTopics, request.Name)
	return telegram.ForumTopic{MessageThreadID: f.nextThreadID, Name: request.Name}, nil
}
func (f *fakeTelegram) EditForumTopic(context.Context, telegram.EditForumTopicRequest) error {
	return nil
}

func (f *fakeTelegram) findEdit(messageID int64) (telegram.EditMessageTextRequest, bool) {
	for i := len(f.edits) - 1; i >= 0; i-- {
		if f.edits[i].MessageID == messageID {
			return f.edits[i], true
		}
	}
	return telegram.EditMessageTextRequest{}, false
}

func (f *fakeTelegram) hasSentToThread(threadID int64, text string) bool {
	for _, request := range f.sent {
		if request.MessageThreadID == threadID && strings.Contains(request.Text, text) {
			return true
		}
	}
	return false
}

func (f *fakeTelegram) wasDeleted(messageID int64) bool {
	for _, deleted := range f.deleted {
		if deleted == messageID {
			return true
		}
	}
	return false
}

func TestInvalidClosedProgressDoesNotBlockNextEvent(t *testing.T) {
	store, _ := testsupport.OpenMigratedStore(t)
	ctx := context.Background()
	q := store.Queries()
	workspace, err := q.GetOrCreateWorkspace(ctx, -1001234567890, "Group", "UTC")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := q.UpsertTopicBinding(ctx, workspace.ID, domain.TopicProgress, 11, "Progress"); err != nil {
		t.Fatal(err)
	}
	invalid, err := q.CreateProgressEvent(ctx, workspace.ID, domain.ProgressDailySummaryClosed, map[string]any{"status": "future"}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := q.CreateProgressEvent(ctx, workspace.ID, domain.ProgressDailyTaskClosed, map[string]any{"status": "failed"}, nil, nil); err != nil {
		t.Fatal(err)
	}
	fake := newFakeTelegram()
	if err := appprogress.PublishPending(ctx, store, fake); err != nil {
		t.Fatal(err)
	}
	if len(fake.sent) != 1 || !fake.hasSentToThread(11, "не выполнил") {
		t.Fatalf("unexpected messages: %+v", fake.sent)
	}
	var failed bool
	if err := store.Pool().QueryRow(ctx, `SELECT publish_status = 'failed' AND publish_started_at IS NULL AND published_message_id IS NULL FROM progress_events WHERE id=$1`, invalid.ID).Scan(&failed); err != nil || !failed {
		t.Fatalf("invalid event not isolated: failed=%v err=%v", failed, err)
	}
}
