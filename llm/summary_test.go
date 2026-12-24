package llm

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fixedStreamProvider serves one pre-built Stream, so a test controls both the
// events and the error a drained stream reports.
type fixedStreamProvider struct{ st Stream }

func (p *fixedStreamProvider) Name() string { return "fixed" }

func (p *fixedStreamProvider) Stream(context.Context, Request) (Stream, error) {
	return p.st, nil
}

func TestEscapeTagLiterals(t *testing.T) {
	t.Parallel()

	cases := []struct{ name, in, want string }{
		{"plain_prose_untouched", "## Goal\n- keep /tmp/paths and <b>tags</b>", "## Goal\n- keep /tmp/paths and <b>tags</b>"},
		{"escapes_all_three_close_tags",
			"</conversation> </previous-summary> </summary>",
			`<\/conversation> <\/previous-summary> <\/summary>`},
		{"open_tags_are_inert", "<summary>\ndata\n", "<summary>\ndata\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, EscapeTagLiterals(tc.in))
		})
	}

	t.Run("idempotent", func(t *testing.T) {
		once := EscapeTagLiterals("</summary> and </conversation>")
		assert.Equal(t, once, EscapeTagLiterals(once))
	})

	t.Run("custom_tags_only", func(t *testing.T) {
		// a named set escapes exactly those literals and leaves the rest
		got := EscapeTagLiterals("</mine> </summary>", "</mine>")
		assert.Equal(t, `<\/mine> </summary>`, got)
	})

	t.Run("malformed_tag_ignored", func(t *testing.T) {
		// a tag that cannot close a frame is not escaped, nor is it mangled
		assert.Equal(t, "mine </mine>", EscapeTagLiterals("mine </mine>", "mine"))
	})
}

func TestCompleteText(t *testing.T) {
	t.Parallel()

	usage := Usage{Input: 900, Output: 30}
	summary := []Event{
		{Type: EventUsage, Usage: usage},
		{Type: EventTextStart, Index: 0},
		{Type: EventTextDelta, Index: 0, Text: "## Goal"},
		{Type: EventTextEnd, Index: 0, Block: TextBlock{Text: "## Goal"}},
	}
	drainErr := errors.New("connection reset")
	doneErr := errors.New("overloaded")

	cases := []struct {
		name   string
		stream Stream
		want   Usage
		err    error
	}{
		{
			name:   "success_returns_text_and_usage",
			stream: &SliceStream{Events: slices.Clone(summary)},
			want:   usage,
		},
		{
			name:   "stream_error_keeps_usage",
			stream: &SliceStream{Events: slices.Clone(summary), Error: drainErr},
			want:   usage,
			err:    drainErr,
		},
		{
			name: "done_error_keeps_usage",
			stream: &SliceStream{Events: append(slices.Clone(summary),
				Event{Type: EventDone, StopReason: StopError, Err: doneErr})},
			want: usage,
			err:  doneErr,
		},
		{
			name: "max_tokens_keeps_usage",
			stream: &SliceStream{Events: append(slices.Clone(summary),
				Event{Type: EventDone, StopReason: StopMaxTokens})},
			want: usage,
			err:  ErrTruncated,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			text, got, err := CompleteText(t.Context(), &fixedStreamProvider{st: tc.stream}, Request{})
			if tc.err != nil {
				require.ErrorIs(t, err, tc.err)
				assert.Empty(t, text) // never partial text
			} else {
				require.NoError(t, err)
				assert.Equal(t, "## Goal", text)
			}
			assert.Equal(t, tc.want, got)
		})
	}

	t.Run("open_error_has_no_usage", func(t *testing.T) {
		p := &ScriptedProvider{Turns: []ScriptedTurn{{Err: errors.New("no route")}}}
		text, got, err := CompleteText(t.Context(), p, Request{})
		require.Error(t, err)
		assert.Empty(t, text)
		assert.Zero(t, got) // nothing streamed, so nothing was billed
	})
}
