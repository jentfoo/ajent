package llmtext

import (
	"strings"

	"github.com/jentfoo/ajent/llm"
)

// LastAssistantMessage returns the newest assistant message in msgs, or nil
// when the context holds none.
func LastAssistantMessage(msgs []llm.Message) *llm.Message {
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == llm.RoleAssistant {
			return &msgs[i]
		}
	}
	return nil
}

// FinalAnswer returns the joined text of the last assistant message's non-blank
// text blocks, or "" when the turn produced none.
func FinalAnswer(msgs []llm.Message) string {
	m := LastAssistantMessage(msgs)
	if m == nil {
		return ""
	}
	return strings.TrimSpace(JoinText(m.Content))
}

// LastAssistantText returns the text of the newest assistant message that has
// any text, empty when the context holds none.
func LastAssistantText(msgs []llm.Message) string {
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role != llm.RoleAssistant {
			continue
		}

		var b strings.Builder
		for _, blk := range msgs[i].Content {
			if tb, ok := blk.(llm.TextBlock); ok {
				b.WriteString(tb.Text)
			}
		}
		if text := strings.TrimSpace(b.String()); text != "" {
			return text
		}
	}
	return ""
}
