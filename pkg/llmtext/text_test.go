package llmtext

import (
	"testing"

	"github.com/jentfoo/ajent/llm"

	"github.com/stretchr/testify/assert"
)

func TestJoinText(t *testing.T) {
	t.Parallel()

	t.Run("joins_non_blank_text", func(t *testing.T) {
		blocks := llm.BlockList{llm.TextBlock{Text: "one"}, llm.TextBlock{}, llm.TextBlock{Text: "two"}}
		assert.Equal(t, "one\ntwo", JoinText(blocks))
	})

	t.Run("skips_other_blocks", func(t *testing.T) {
		blocks := llm.BlockList{llm.ThinkingBlock{Text: "hmm"}, llm.TextBlock{Text: "out"}}
		assert.Equal(t, "out", JoinText(blocks))
	})

	t.Run("blank_is_empty", func(t *testing.T) {
		assert.Empty(t, JoinText(llm.BlockList{llm.TextBlock{Text: "  "}}))
		assert.Empty(t, JoinText(nil))
	})
}

func TestJoinThinking(t *testing.T) {
	t.Parallel()

	t.Run("joins_non_blank_thinking", func(t *testing.T) {
		blocks := llm.BlockList{llm.ThinkingBlock{Text: "a"}, llm.ThinkingBlock{}, llm.ThinkingBlock{Text: "b"}}
		assert.Equal(t, "a\nb", JoinThinking(blocks))
	})

	t.Run("skips_other_blocks", func(t *testing.T) {
		blocks := llm.BlockList{llm.TextBlock{Text: "out"}, llm.ThinkingBlock{Text: "hmm"}}
		assert.Equal(t, "hmm", JoinThinking(blocks))
	})

	t.Run("blank_is_empty", func(t *testing.T) {
		assert.Empty(t, JoinThinking(llm.BlockList{llm.ThinkingBlock{Text: "  "}}))
		assert.Empty(t, JoinThinking(nil))
	})
}
