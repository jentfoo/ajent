package llm

import (
	"context"
	"errors"
	"strings"
)

// ErrTruncated reports a response the provider stopped at its output token cap.
// Its text is partial and must never be persisted or acted on.
var ErrTruncated = errors.New("generation stopped at the output token cap: the response is incomplete")

// CompleteText drives one model call and returns its assistant text plus the
// usage the provider reported, including whatever a failed call already billed
// after the stream opened. A response stopped at the output token cap is an
// error, never partial text.
func CompleteText(ctx context.Context, p Provider, req Request) (string, Usage, error) {
	c, err := Complete(ctx, p, req)
	if err != nil {
		return "", c.Usage, err
	}
	if c.Stop == StopMaxTokens {
		return "", c.Usage, ErrTruncated
	}

	var sb strings.Builder
	for _, b := range c.Message.Content {
		if tb, ok := b.(TextBlock); ok {
			sb.WriteString(tb.Text)
		}
	}
	return sb.String(), c.Usage, nil
}

// BlocksText joins a block list's non-empty text blocks with newlines. Empty
// blocks are skipped and remaining text passes through verbatim, so wire bodies
// carry tool result content unchanged.
func BlocksText(blocks BlockList) string {
	var texts []string
	for _, blk := range blocks {
		if t, ok := blk.(TextBlock); ok && t.Text != "" {
			texts = append(texts, t.Text)
		}
	}
	return strings.Join(texts, "\n")
}
