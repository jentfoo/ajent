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
// after the stream opened. Text blocks join with no separator, unlike
// Message.Text's newline join. A response stopped at the output token cap is
// an error, never partial text.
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

// defaultEscapeTags are the close-tag literals EscapeTagLiterals neutralises
// when a caller names none.
var defaultEscapeTags = []string{"</conversation>", "</previous-summary>", "</summary>"}

// EscapeTagLiterals returns s with every tag in it escaped, so a tag copied
// from data cannot close the block framing it. With no tags given, the summary
// frame tags are escaped: </conversation>, </previous-summary> and </summary>.
// Idempotent.
func EscapeTagLiterals(s string, tags ...string) string {
	return tagEscaper(tags).Replace(s)
}

// tagEscaper builds the replacer for tags, the default set when none are given.
// The backslash escape reads naturally to a model yet cannot close a frame. A
// tag not opening with "<" cannot close one either and is skipped.
func tagEscaper(tags []string) *strings.Replacer {
	if len(tags) == 0 {
		tags = defaultEscapeTags
	}
	pairs := make([]string, 0, len(tags)*2)
	for _, tag := range tags {
		if len(tag) > 1 && tag[0] == '<' {
			pairs = append(pairs, tag, `<\`+tag[1:])
		}
	}
	return strings.NewReplacer(pairs...)
}

// BlocksText joins a block list's non-empty text blocks with newlines. Empty
// blocks are skipped and remaining text passes through verbatim, so wire bodies
// carry tool result content unchanged. A pointer-held block is tolerated and
// read as its value.
func BlocksText(blocks BlockList) string {
	var texts []string
	for _, blk := range blocks {
		if t, ok := derefBlock(blk).(TextBlock); ok && t.Text != "" {
			texts = append(texts, t.Text)
		}
	}
	return strings.Join(texts, "\n")
}
