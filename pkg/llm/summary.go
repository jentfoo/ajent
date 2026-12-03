package llm

import (
	"context"
	"errors"
	"strings"
)

// ErrTruncated reports a response the provider stopped at its output token cap.
// Its text is partial and must never be persisted or acted on.
var ErrTruncated = errors.New("generation stopped at the output token cap: the response is incomplete")

// RunSummary drives one model call through an accumulator and returns its
// assistant text plus the usage the provider reported, including whatever a
// failed call already billed after the stream opened. A response stopped at
// the output token cap is an error, never partial text.
func RunSummary(ctx context.Context, p Provider, req Request) (string, Usage, error) {
	st, err := p.Stream(ctx, req)
	if err != nil {
		return "", Usage{}, err
	}
	defer func() { _ = st.Close() }()
	stop := CloseOnDone(ctx, st)
	defer stop()

	var acc Accumulator
	for ev, ok := st.Next(); ok; ev, ok = st.Next() {
		acc.Add(ev)
		if ctx.Err() != nil {
			return "", acc.Usage(), ctx.Err() // cancelled: stop consuming the response
		}
	}
	if err := ctx.Err(); err != nil {
		return "", acc.Usage(), err // deliberate close leaves st.Err nil, never return partial text
	}
	if err := st.Err(); err != nil {
		return "", acc.Usage(), err
	}
	if err := acc.Err(); err != nil {
		return "", acc.Usage(), err
	}
	if acc.StopReason() == StopMaxTokens {
		return "", acc.Usage(), ErrTruncated
	}

	var sb strings.Builder
	for _, b := range acc.Message().Content {
		if tb, ok := b.(TextBlock); ok {
			sb.WriteString(tb.Text)
		}
	}
	return sb.String(), acc.Usage(), nil
}

// BlocksText joins a block list's text blocks with newlines, whitespace-only blocks
// included, so wire bodies and the clipboard carry text verbatim. JoinText is the
// answer-text form that drops blank blocks.
func BlocksText(blocks BlockList) string {
	var texts []string
	for _, blk := range blocks {
		if t, ok := blk.(TextBlock); ok && t.Text != "" {
			texts = append(texts, t.Text)
		}
	}
	return strings.Join(texts, "\n")
}

// JoinText joins a block list's non-blank text blocks with newlines. Thinking
// and tool blocks never contribute.
func JoinText(blocks BlockList) string {
	var sb strings.Builder
	for _, b := range blocks {
		if tb, ok := b.(TextBlock); ok && strings.TrimSpace(tb.Text) != "" {
			if sb.Len() > 0 {
				sb.WriteRune('\n')
			}
			sb.WriteString(tb.Text)
		}
	}
	return sb.String()
}

// FirstBlockText returns the first non-blank text block in a list, or "".
func FirstBlockText(blocks BlockList) string {
	for _, b := range blocks {
		if tb, ok := b.(TextBlock); ok && strings.TrimSpace(tb.Text) != "" {
			return tb.Text
		}
	}
	return ""
}
