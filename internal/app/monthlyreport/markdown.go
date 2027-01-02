package monthlyreport

import (
	"fmt"
	"strings"

	"github.com/igor/trackmate/internal/telegram"
)

// Keep the authored Markdown for hashing. Build the exact outgoing blocks locally:
// currency signs, angle brackets and names must never turn into formulas or links.
func richReport(source string) (telegram.RichMessage, error) {
	var result telegram.RichMessage
	count := 0
	for _, section := range strings.Split(source, "\n\n") {
		if section = strings.Trim(section, "\n"); section == "" {
			continue
		}
		lines := strings.Split(section, "\n")
		var block telegram.RichBlock
		var err error
		switch {
		case section == "---":
			block.Type = "divider"
		case strings.HasPrefix(section, "|"):
			block, err = table(lines)
			count += len(block.Cells)
		case strings.HasPrefix(section, "- "):
			block.Type = "list"
			for _, line := range lines {
				text, ok := strings.CutPrefix(line, "- ")
				if !ok || strings.TrimSpace(text) == "" {
					return result, fmt.Errorf("each list item must start with '- ' and contain text")
				}
				item, e := paragraph(text)
				if e != nil {
					return result, e
				}
				block.Items = append(block.Items, telegram.RichMessage{Blocks: []telegram.RichBlock{item}})
				count += 2 // item plus its paragraph
			}
		default:
			body := strings.TrimLeft(section, "#")
			size := len(section) - len(body)
			if size > 0 && strings.HasPrefix(body, " ") {
				if size > 3 || len(lines) != 1 || strings.TrimSpace(body) == "" {
					return result, fmt.Errorf("use a separate heading of level 1–3")
				}
				block, err = paragraph(body[1:])
				block.Type, block.Size = "heading", size
			} else {
				block, err = paragraph(section)
			}
		}
		if err != nil {
			return result, err
		}
		count++
		if count > 500 {
			return result, fmt.Errorf("report exceeds 500 rich blocks including items and rows")
		}
		result.Blocks = append(result.Blocks, block)
	}
	return result, nil
}

func paragraph(s string) (telegram.RichBlock, error) {
	text, err := inline(s)
	return telegram.RichBlock{Type: "paragraph", Text: text}, err
}

func inline(s string) (any, error) {
	parts := strings.Split(s, "**")
	if len(parts) == 1 {
		return s, nil
	}
	if len(parts)%2 == 0 {
		return nil, fmt.Errorf("unclosed bold text")
	}
	var values []any
	for i, part := range parts {
		if i%2 == 1 {
			if strings.TrimSpace(part) == "" {
				return nil, fmt.Errorf("empty bold text")
			}
			values = append(values, map[string]any{"type": "bold", "text": part})
		} else if part != "" {
			values = append(values, part)
		}
	}
	if len(values) == 1 {
		return values[0], nil
	}
	return values, nil
}

func table(lines []string) (telegram.RichBlock, error) {
	block := telegram.RichBlock{Type: "table", Bordered: true, Compact: true}
	if len(lines) < 3 {
		return block, fmt.Errorf("table requires header, separator and rows")
	}
	columns := func(row string) []string {
		return strings.Split(strings.TrimSuffix(strings.TrimPrefix(row, "|"), "|"), "|")
	}
	separators := columns(lines[1])
	if len(separators) > 20 {
		return block, fmt.Errorf("table exceeds 20 columns")
	}
	align := make([]string, len(separators))
	for i, s := range separators {
		s = strings.TrimSpace(s)
		left, right := strings.HasPrefix(s, ":"), strings.HasSuffix(s, ":")
		dashes := strings.TrimPrefix(strings.TrimSuffix(s, ":"), ":")
		if len(dashes) < 3 || strings.Trim(dashes, "-") != "" {
			return block, fmt.Errorf("invalid table separator")
		}
		align[i] = "left"
		if right {
			align[i] = "right"
		}
		if left && right {
			align[i] = "center"
		}
	}
	for i, row := range lines {
		if !strings.HasPrefix(row, "|") || !strings.HasSuffix(row, "|") {
			return block, fmt.Errorf("table rows must start and end with |")
		}
		if i == 1 {
			continue
		}
		parts := columns(row)
		if len(parts) != len(align) {
			return block, fmt.Errorf("inconsistent table width")
		}
		cells := make([]telegram.RichCell, len(parts))
		for j, value := range parts {
			text, err := inline(strings.TrimSpace(value))
			if err != nil {
				return block, err
			}
			cells[j] = telegram.RichCell{Text: text, Header: i == 0, Align: align[j], Valign: "middle"}
		}
		block.Cells = append(block.Cells, cells)
	}
	return block, nil
}
