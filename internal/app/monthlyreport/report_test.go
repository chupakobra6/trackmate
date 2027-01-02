package monthlyreport

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/igor/trackmate/internal/telegram"
)

func TestMonth(t *testing.T) {
	now := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	p, err := Month("2026-12", "Asia/Tokyo", now)
	if err != nil {
		t.Fatal(err)
	}
	if p.Start.UTC() != time.Date(2026, 11, 30, 15, 0, 0, 0, time.UTC) || p.End.UTC() != time.Date(2026, 12, 31, 15, 0, 0, 0, time.UTC) {
		t.Fatalf("%+v", p)
	}
	for _, month := range []string{"2027-01", "2027-02", "2026-1", "bad"} {
		if _, err = Month(month, "Asia/Tokyo", now); err == nil {
			t.Fatalf("accepted %s", month)
		}
	}
	if _, err = Month("2026-12", "Asia/Tokyo", p.End.Add(-time.Nanosecond)); err == nil {
		t.Fatal("accepted incomplete month")
	}
	if _, err = Month("2026-12", "Asia/Tokyo", p.End); err != nil {
		t.Fatal("exclusive boundary rejected", err)
	}
}
func TestPrepareCanonicalMarkdown(t *testing.T) {
	const text = "# Декабрь\n\n**Вывод.** <&> 😀 $6 и $8\n\n- один\n- два\n\n| | Итог |\n|---|---:|\n| **A** | 7 |\n\n---"
	r, err := Prepare(" \r\n" + strings.ReplaceAll(text, "\n", "\r\n") + "\t")
	if err != nil || r.Text != text || len(r.Hash) != 64 {
		t.Fatalf("prepare: %+v %v", r, err)
	}
	again, err := Prepare(text)
	if err != nil || r.Hash != again.Hash {
		t.Fatal("non-canonical hash")
	}
	b := r.Rich.Blocks
	if len(b) != 5 || b[0].Type != "heading" || b[0].Size != 1 || b[0].Text != "Декабрь" ||
		b[1].Text.([]any)[0].(map[string]any)["type"] != "bold" || b[1].Text.([]any)[1] != " <&> 😀 $6 и $8" ||
		b[2].Items[1].Blocks[0].Text != "два" || !b[3].Cells[0][0].Header || b[3].Cells[1][1].Align != "right" ||
		b[3].Cells[1][0].Text.(map[string]any)["text"] != "A" || b[4].Type != "divider" {
		t.Fatalf("%+v", b)
	}
}

func TestPrepareLimits(t *testing.T) {
	for _, text := range []string{"", "  ", string([]byte{255}), "**broken", "****", "- one\ntwo", "#### title", "|a|\n|---|\n|1|2|", "|a|\n|bad|\n|1|", strings.Repeat("😀", 32769), strings.Repeat("x\n\n", 501), strings.Repeat("- item\n", 250), strings.Repeat("|a", 21) + "|\n" + strings.Repeat("|---", 21) + "|\n" + strings.Repeat("|a", 21) + "|"} {
		if _, err := Prepare(text); err == nil {
			t.Fatalf("accepted invalid report (bytes: %d)", len(text))
		}
	}
	for _, text := range []string{strings.Repeat("a", 4097), strings.Repeat("😀", 32768) + "\n", strings.Repeat("x\n\n", 500), strings.Repeat("- item\n", 249)} {
		if _, err := Prepare(text); err != nil {
			t.Fatal(err)
		}
	}
}

type receiptSender struct{ reply telegram.Message }

func (s receiptSender) SendRichMessageOnce(_ context.Context, req telegram.SendRichMessageRequest) (telegram.Message, error) {
	if !req.RichMessage.SkipEntityDetection || req.ChatID != -1 || req.MessageThreadID != 7 {
		return telegram.Message{}, fmt.Errorf("unexpected request")
	}
	return s.reply, nil
}

func TestBlankHeaderAndRichReceipt(t *testing.T) {
	r, err := Prepare("| | Сумма |\n|---|---:|\n| **Тест** | 7 |")
	if err != nil {
		t.Fatal(err)
	}
	r.ThreadID, r.ChatID = 7, -1
	raw, err := json.Marshal(r.Rich)
	if err != nil {
		t.Fatal(err)
	}
	var answer telegram.RichMessage
	if err = json.Unmarshal(raw, &answer); err != nil {
		t.Fatal(err)
	}
	answer.Blocks[0].Cells[0][0].Text = nil
	s := receiptSender{telegram.Message{MessageID: 8, Chat: telegram.Chat{ID: -1}, MessageThreadID: 7, RichMessage: &answer}}
	if _, err = r.sendOnce(t.Context(), s); err != nil {
		t.Fatal(err)
	}
	answer.Blocks[0].Cells[1][0].Text = "Тест"
	if _, err = r.sendOnce(t.Context(), s); err == nil {
		t.Fatal("lost formatting accepted")
	}
	answer.Blocks[0].Cells[1][0].Text = map[string]any{"type": "bold", "text": "Тест"}
	answer.Blocks[0].Cells[1][1].Text = nil
	if _, err = r.sendOnce(t.Context(), s); err == nil {
		t.Fatal("missing value accepted")
	}
}
