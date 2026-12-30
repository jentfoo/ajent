package llmtext

import (
	"strings"

	"github.com/jentfoo/ajent/llm"
)

// AsText returns every block's text joined with newlines when all blocks are
// text, reporting false when any block is another kind.
func AsText(blocks llm.BlockList) (string, bool) {
	parts := make([]string, 0, len(blocks))
	for _, b := range blocks {
		tb, ok := b.(llm.TextBlock)
		if !ok {
			return "", false
		}
		parts = append(parts, tb.Text)
	}
	return strings.Join(parts, "\n"), true
}

// JoinText joins a block list's non-blank text blocks with newlines. Thinking
// and tool blocks never contribute.
func JoinText(blocks llm.BlockList) string {
	var sb strings.Builder
	for _, b := range blocks {
		if tb, ok := b.(llm.TextBlock); ok && strings.TrimSpace(tb.Text) != "" {
			if sb.Len() > 0 {
				sb.WriteRune('\n')
			}
			sb.WriteString(tb.Text)
		}
	}
	return sb.String()
}

// JoinThinking joins a block list's non-blank thinking blocks with newlines.
// Text and tool blocks never contribute.
func JoinThinking(blocks llm.BlockList) string {
	var sb strings.Builder
	for _, b := range blocks {
		if tb, ok := b.(llm.ThinkingBlock); ok && strings.TrimSpace(tb.Text) != "" {
			if sb.Len() > 0 {
				sb.WriteRune('\n')
			}
			sb.WriteString(tb.Text)
		}
	}
	return sb.String()
}

// FirstBlockText returns the text of the first non-blank text block in a list, or "".
func FirstBlockText(blocks llm.BlockList) string {
	for _, b := range blocks {
		if tb, ok := b.(llm.TextBlock); ok && strings.TrimSpace(tb.Text) != "" {
			return tb.Text
		}
	}
	return ""
}
