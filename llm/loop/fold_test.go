package loop

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jentfoo/ajent/llm"
)

func assistant() llm.Message {
	return llm.Message{Role: llm.RoleAssistant, Content: llm.BlockList{llm.TextBlock{Text: "a"}}}
}

func toolResults() llm.Message {
	return llm.Message{Role: llm.RoleUser, Content: llm.BlockList{
		llm.ToolResultBlock{CallID: "c1", Content: llm.BlockList{llm.TextBlock{Text: "r"}}},
	}}
}

func summaryOf(summary string) string {
	return "The conversation history before this point was compacted into the following summary:\n\n" +
		"<summary>\n" + llm.EscapeTagLiterals(summary) + "\n</summary>"
}

func headText(t *testing.T, m llm.Message) string {
	t.Helper()
	require.Len(t, m.Content, 1)
	tb, ok := m.Content[0].(llm.TextBlock)
	require.True(t, ok)
	return tb.Text
}

func TestCut(t *testing.T) {
	t.Parallel()

	t.Run("fewer_steps", func(t *testing.T) {
		msgs := []llm.Message{llm.Text(llm.RoleUser, "p"), assistant()}
		assert.Equal(t, len(msgs), Cut(msgs, 2))
	})

	t.Run("keep_zero_means_two", func(t *testing.T) {
		msgs := []llm.Message{llm.Text(llm.RoleUser, "p"), assistant(), toolResults(), assistant()}
		assert.Equal(t, Cut(msgs, 2), Cut(msgs, 0))
	})

	t.Run("extends_over_live_prompt", func(t *testing.T) {
		msgs := []llm.Message{
			llm.Text(llm.RoleUser, "p1"), assistant(),
			llm.Text(llm.RoleUser, "p2"), assistant(), toolResults(),
		}
		assert.Equal(t, 2, Cut(msgs, 1))
	})

	t.Run("never_lands_on_tool_results", func(t *testing.T) {
		msgs := []llm.Message{
			llm.Text(llm.RoleUser, "p"), assistant(), toolResults(), assistant(), toolResults(),
		}
		cut := Cut(msgs, 1)
		assert.Equal(t, 3, cut)
		assert.False(t, llm.OnlyToolResults(msgs[cut].Content))
	})

	t.Run("whole_history_zero", func(t *testing.T) {
		msgs := []llm.Message{llm.Text(llm.RoleUser, "p"), assistant()}
		assert.Zero(t, Cut(msgs, 1))
	})

	t.Run("keep_two", func(t *testing.T) {
		msgs := []llm.Message{
			llm.Text(llm.RoleUser, "p"), assistant(), toolResults(),
			assistant(), toolResults(), assistant(), toolResults(),
		}
		assert.Equal(t, 3, Cut(msgs, 2))
	})
}

func TestSummaryHead(t *testing.T) {
	t.Parallel()

	t.Run("one_prompt", func(t *testing.T) {
		older := []llm.Message{llm.Text(llm.RoleUser, "P"), assistant(), toolResults(), assistant()}
		m := SummaryHead(older, "S", HeadOptions{SummaryKey: "fold"})
		assert.Equal(t, llm.RoleUser, m.Role)
		assert.Equal(t, "P\n\n"+summaryOf("S"), headText(t, m))
		assert.Equal(t, "P", m.Meta["fold"])
	})

	t.Run("two_prompts", func(t *testing.T) {
		older := []llm.Message{
			llm.Text(llm.RoleUser, "P1"), assistant(), toolResults(),
			llm.Text(llm.RoleUser, "P2"), assistant(), toolResults(),
		}
		m := SummaryHead(older, "S", HeadOptions{SummaryKey: "fold"})
		assert.Equal(t, summaryOf("S"), headText(t, m))
		assert.Empty(t, m.Meta["fold"])
	})

	t.Run("no_prompts", func(t *testing.T) {
		older := []llm.Message{assistant(), toolResults()}
		m := SummaryHead(older, "S", HeadOptions{SummaryKey: "fold"})
		assert.Equal(t, summaryOf("S"), headText(t, m))
		assert.Empty(t, m.Meta["fold"])
	})

	t.Run("is_prompt_excludes_injected", func(t *testing.T) {
		older := []llm.Message{
			llm.Text(llm.RoleUser, "ctx"),
			llm.Text(llm.RoleUser, "P"),
			assistant(),
		}
		m := SummaryHead(older, "S", HeadOptions{
			SummaryKey: "fold",
			IsPrompt:   func(i int, _ llm.Message) bool { return i != 0 },
		})
		assert.Equal(t, "P\n\n"+summaryOf("S"), headText(t, m))
		assert.Equal(t, "P", m.Meta["fold"])
	})

	t.Run("prior_summary_empty_meta_is_not_prompt", func(t *testing.T) {
		older := []llm.Message{
			{Role: llm.RoleUser, Content: llm.BlockList{llm.TextBlock{Text: "head"}},
				Meta: map[string]any{"fold": ""}},
			assistant(),
		}
		m := SummaryHead(older, "S2", HeadOptions{SummaryKey: "fold"})
		assert.Equal(t, summaryOf("S2"), headText(t, m))
		assert.Empty(t, m.Meta["fold"])
	})

	t.Run("prior_summary_preserved_prompt", func(t *testing.T) {
		older := []llm.Message{
			{Role: llm.RoleUser, Content: llm.BlockList{llm.TextBlock{Text: "head"}},
				Meta: map[string]any{"fold": "P"}},
			assistant(),
		}
		m := SummaryHead(older, "S2", HeadOptions{SummaryKey: "fold"})
		assert.Equal(t, "P\n\n"+summaryOf("S2"), headText(t, m))
		assert.Equal(t, "P", m.Meta["fold"])
	})

	t.Run("zero_summary_key_stamps_default", func(t *testing.T) {
		older := []llm.Message{llm.Text(llm.RoleUser, "P"), assistant()}
		m := SummaryHead(older, "S", HeadOptions{})
		assert.Equal(t, "P\n\n"+summaryOf("S"), headText(t, m))
		assert.Equal(t, "P", m.Meta[DefaultSummaryKey])
		assert.Len(t, m.Meta, 1)
	})

	t.Run("no_stamp_writes_no_meta", func(t *testing.T) {
		older := []llm.Message{llm.Text(llm.RoleUser, "P"), assistant()}
		m := SummaryHead(older, "S", HeadOptions{NoStamp: true})
		assert.Equal(t, "P\n\n"+summaryOf("S"), headText(t, m))
		assert.Empty(t, m.Meta)
	})

	t.Run("escapes_summary", func(t *testing.T) {
		m := SummaryHead(nil, "a </summary> b", HeadOptions{})
		assert.NotContains(t, headText(t, m), "</summary> b")
		assert.Contains(t, headText(t, m), `<\/summary>`)
	})
}

func TestFold(t *testing.T) {
	t.Parallel()

	t.Run("declines_when_cut_zero", func(t *testing.T) {
		m := NewMemory(llm.Text(llm.RoleUser, "p"), assistant())
		did, err := Fold(FoldOptions{Keep: 1,
			Summarizer: func(context.Context, []llm.Message) (string, error) { return "S", nil },
		})(t.Context(), m, OccasionStep)
		require.NoError(t, err)
		assert.False(t, did)
		assert.Len(t, m.Messages(), 2)
	})

	t.Run("one_prompt", func(t *testing.T) {
		view := []llm.Message{
			llm.Text(llm.RoleUser, "P"), assistant(), toolResults(), assistant(), toolResults(),
		}
		m := NewMemory(view...)
		did, err := Fold(FoldOptions{
			Keep:       1,
			Summarizer: func(context.Context, []llm.Message) (string, error) { return "S", nil },
			Head:       HeadOptions{SummaryKey: "fold"},
		})(t.Context(), m, OccasionStep)
		require.NoError(t, err)
		assert.True(t, did)

		got := m.Messages()
		require.Len(t, got, 3)
		assert.Equal(t, "P\n\n"+summaryOf("S"), headText(t, got[0]))
		assert.Equal(t, "P", got[0].Meta["fold"])
		assert.Equal(t, llm.RoleAssistant, got[1].Role)
		assert.Equal(t, llm.RoleUser, got[2].Role)
		assert.Nil(t, got[1].Meta["fold"])
	})

	t.Run("two_prompts", func(t *testing.T) {
		view := []llm.Message{
			llm.Text(llm.RoleUser, "P1"), assistant(), toolResults(),
			llm.Text(llm.RoleUser, "P2"), assistant(), toolResults(),
			llm.Text(llm.RoleUser, "P3"), assistant(), toolResults(),
		}
		m := NewMemory(view...)
		did, err := Fold(FoldOptions{
			Keep:       1,
			Summarizer: func(context.Context, []llm.Message) (string, error) { return "S", nil },
			Head:       HeadOptions{SummaryKey: "fold"},
		})(t.Context(), m, OccasionStep)
		require.NoError(t, err)
		assert.True(t, did)

		got := m.Messages()
		require.Len(t, got, 4)
		assert.Equal(t, summaryOf("S"), headText(t, got[0]))
		assert.Empty(t, got[0].Meta["fold"])
		assert.Equal(t, "P3", got[1].Text())
	})

	t.Run("is_prompt_excludes_injected", func(t *testing.T) {
		view := []llm.Message{
			llm.Text(llm.RoleUser, "ctx"),
			llm.Text(llm.RoleUser, "P"), assistant(), toolResults(), assistant(), toolResults(),
		}
		m := NewMemory(view...)
		_, err := Fold(FoldOptions{
			Keep:       1,
			Summarizer: func(context.Context, []llm.Message) (string, error) { return "S", nil },
			Head: HeadOptions{SummaryKey: "fold", IsPrompt: func(i int, _ llm.Message) bool {
				return i != 0
			}},
		})(t.Context(), m, OccasionStep)
		require.NoError(t, err)
		got := m.Messages()
		require.NotEmpty(t, got)
		assert.Equal(t, "P\n\n"+summaryOf("S"), headText(t, got[0]))
	})

	t.Run("nil_summarizer_is_an_error", func(t *testing.T) {
		// a fold with nothing to render the range would drop it silently
		view := []llm.Message{
			llm.Text(llm.RoleUser, "P"), assistant(), toolResults(), assistant(), toolResults(),
		}
		m := NewMemory(view...)
		did, err := Fold(FoldOptions{Keep: 1, Head: HeadOptions{SummaryKey: "fold"}})(t.Context(), m, OccasionStep)
		require.ErrorIs(t, err, ErrNoSummarizer)
		assert.False(t, did)
		assert.Len(t, m.Messages(), 5)
	})

	t.Run("custom_frame_tags", func(t *testing.T) {
		older := []llm.Message{llm.Text(llm.RoleUser, "P"), assistant()}
		m := SummaryHead(older, "a </mine> b </summary>", HeadOptions{EscapeTags: []string{"</mine>"}})
		text := headText(t, m)
		assert.Contains(t, text, `<\/mine>`)
		assert.Contains(t, text, "</summary>")
		assert.NotContains(t, text, "</mine> b")
	})

	t.Run("summarizer_error", func(t *testing.T) {
		boom := errors.New("no summary")
		view := []llm.Message{
			llm.Text(llm.RoleUser, "P"), assistant(), toolResults(), assistant(), toolResults(),
		}
		m := NewMemory(view...)
		did, err := Fold(FoldOptions{
			Keep:       1,
			Summarizer: func(context.Context, []llm.Message) (string, error) { return "", boom },
		})(t.Context(), m, OccasionStep)
		require.ErrorIs(t, err, boom)
		assert.False(t, did)
		assert.Len(t, m.Messages(), 5)
	})

	t.Run("no_stamp_keeps_prior_summary", func(t *testing.T) {
		// unstamped, the first head passes for a prompt and survives the refold
		view := []llm.Message{
			llm.Text(llm.RoleUser, "P"), assistant(), toolResults(), assistant(), toolResults(),
		}
		m := NewMemory(view...)
		fold := Fold(FoldOptions{
			Keep: 1, Head: HeadOptions{NoStamp: true},
			Summarizer: func(context.Context, []llm.Message) (string, error) { return "S", nil },
		})
		_, err := fold(t.Context(), m, OccasionStep)
		require.NoError(t, err)

		m.Append(Appended{Message: assistant()})
		m.Append(Appended{Message: toolResults()})
		m.Append(Appended{Message: assistant()})
		m.Append(Appended{Message: toolResults()})
		_, err = fold(t.Context(), m, OccasionStep)
		require.NoError(t, err)
		text := headText(t, m.Messages()[0])
		assert.Equal(t, 2, strings.Count(text, "was compacted into the following summary"))
	})

	t.Run("default_key_refolds_prior_summary", func(t *testing.T) {
		// a zero Head stamps under DefaultSummaryKey, so the second fold replaces
		// the first summary instead of keeping it as a prompt
		view := []llm.Message{
			llm.Text(llm.RoleUser, "P"), assistant(), toolResults(), assistant(), toolResults(),
		}
		m := NewMemory(view...)
		_, err := Fold(FoldOptions{
			Keep:       1,
			Summarizer: func(context.Context, []llm.Message) (string, error) { return "S1", nil },
		})(t.Context(), m, OccasionStep)
		require.NoError(t, err)

		m.Append(Appended{Message: assistant()})
		m.Append(Appended{Message: toolResults()})
		m.Append(Appended{Message: assistant()})
		m.Append(Appended{Message: toolResults()})

		var sawS1 bool
		_, err = Fold(FoldOptions{
			Keep: 1,
			Summarizer: func(_ context.Context, older []llm.Message) (string, error) {
				for _, msg := range older {
					if strings.Contains(msg.Text(), "S1") {
						sawS1 = true
					}
				}
				return "S2", nil
			},
		})(t.Context(), m, OccasionStep)
		require.NoError(t, err)

		got := m.Messages()
		require.Len(t, got, 3)
		assert.True(t, sawS1)
		assert.Equal(t, "P\n\n"+summaryOf("S2"), headText(t, got[0]))
		assert.Equal(t, "P", got[0].Meta[DefaultSummaryKey])
	})

	t.Run("refold_suffixed_shape_stable", func(t *testing.T) {
		view := []llm.Message{
			llm.Text(llm.RoleUser, "P"), assistant(), toolResults(), assistant(), toolResults(),
		}
		m := NewMemory(view...)
		_, err := Fold(FoldOptions{
			Keep:       1,
			Summarizer: func(context.Context, []llm.Message) (string, error) { return "S1", nil },
			Head:       HeadOptions{SummaryKey: "fold"},
		})(t.Context(), m, OccasionStep)
		require.NoError(t, err)
		first := m.Messages()
		require.Len(t, first, 3)

		m.Append(Appended{Message: assistant()})
		m.Append(Appended{Message: toolResults()})
		m.Append(Appended{Message: assistant()})
		m.Append(Appended{Message: toolResults()})

		var sawS1 bool
		_, err = Fold(FoldOptions{
			Keep: 1,
			Summarizer: func(_ context.Context, older []llm.Message) (string, error) {
				for _, msg := range older {
					if strings.Contains(msg.Text(), "S1") {
						sawS1 = true
					}
				}
				return "S2", nil
			},
			Head: HeadOptions{SummaryKey: "fold"},
		})(t.Context(), m, OccasionStep)
		require.NoError(t, err)

		got := m.Messages()
		text := headText(t, got[0])
		assert.True(t, sawS1)
		assert.True(t, strings.HasPrefix(text, "P\n\n"+summaryOf("S1")[:len("P\n\n")]))
		assert.Equal(t, 1, strings.Count(text, "was compacted into the following summary"))
		assert.Equal(t, "P", got[0].Meta["fold"])
	})

	t.Run("refold_replacing_shape_stable", func(t *testing.T) {
		view := []llm.Message{
			llm.Text(llm.RoleUser, "P1"), assistant(), toolResults(),
			llm.Text(llm.RoleUser, "P2"), assistant(), toolResults(),
			assistant(), toolResults(),
		}
		m := NewMemory(view...)
		_, err := Fold(FoldOptions{
			Keep:       1,
			Summarizer: func(context.Context, []llm.Message) (string, error) { return "S1", nil },
			Head:       HeadOptions{SummaryKey: "fold"},
		})(t.Context(), m, OccasionStep)
		require.NoError(t, err)
		first := m.Messages()
		require.Len(t, first, 3)

		m.Append(Appended{Message: assistant()})
		m.Append(Appended{Message: toolResults()})
		m.Append(Appended{Message: assistant()})
		m.Append(Appended{Message: toolResults()})

		_, err = Fold(FoldOptions{
			Keep:       1,
			Summarizer: func(context.Context, []llm.Message) (string, error) { return "S2", nil },
			Head:       HeadOptions{SummaryKey: "fold"},
		})(t.Context(), m, OccasionStep)
		require.NoError(t, err)
		got := m.Messages()
		assert.Equal(t, summaryOf("S2"), headText(t, got[0]))
		assert.Empty(t, got[0].Meta["fold"])
	})

	t.Run("stripped_meta_grows", func(t *testing.T) {
		view := []llm.Message{
			llm.Text(llm.RoleUser, "P"), assistant(), toolResults(), assistant(), toolResults(),
		}
		m := NewMemory(view...)
		_, err := Fold(FoldOptions{
			Keep:       1,
			Summarizer: func(context.Context, []llm.Message) (string, error) { return "S1", nil },
			Head:       HeadOptions{SummaryKey: "fold"},
		})(t.Context(), m, OccasionStep)
		require.NoError(t, err)

		// persistence that drops Meta
		stripped := m.Messages()
		stripped[0].Meta = nil
		m = NewMemory(stripped...)
		m.Append(Appended{Message: assistant()})
		m.Append(Appended{Message: toolResults()})
		m.Append(Appended{Message: assistant()})
		m.Append(Appended{Message: toolResults()})

		_, err = Fold(FoldOptions{
			Keep:       1,
			Summarizer: func(context.Context, []llm.Message) (string, error) { return "S2", nil },
			Head:       HeadOptions{SummaryKey: "fold"},
		})(t.Context(), m, OccasionStep)
		require.NoError(t, err)
		got := m.Messages()
		assert.Equal(t, 2, strings.Count(headText(t, got[0]), "was compacted into the following summary"))
	})
}
