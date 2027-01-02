package telegram

// Reports use a text-only subset of the Bot API's RichMessage blocks.
// Text is a JSON string, a rich text object or an array of the two.
type RichMessage struct {
	Blocks []RichBlock `json:"blocks"`
}

type RichBlock struct {
	Type     string        `json:"type"`
	Text     any           `json:"text,omitempty"`
	Size     int           `json:"size,omitempty"`
	Items    []RichMessage `json:"items,omitempty"`
	Cells    [][]RichCell  `json:"cells,omitempty"`
	Bordered bool          `json:"is_bordered,omitempty"`
	Compact  bool          `json:"is_compact,omitempty"`
}

type RichCell struct {
	Text   any    `json:"text"`
	Header bool   `json:"is_header,omitempty"`
	Align  string `json:"align"`
	Valign string `json:"valign"`
}

type InputRichMessage struct {
	RichMessage
	SkipEntityDetection bool `json:"skip_entity_detection"`
}

type SendRichMessageRequest struct {
	ChatID          int64            `json:"chat_id"`
	MessageThreadID int64            `json:"message_thread_id"`
	RichMessage     InputRichMessage `json:"rich_message"`
}
