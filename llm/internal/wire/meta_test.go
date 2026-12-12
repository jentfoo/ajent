package wire

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jentfoo/ajent/llm"
)

// metaUser is a user message carrying Meta that must survive every pass and
// never reach a provider.
func metaUser() llm.Message {
	return llm.Message{
		Role: llm.RoleUser,
		Content: llm.BlockList{
			llm.TextBlock{Text: "look"},
			llm.ImageBlock{MediaType: "image/png", Data: []byte{1}},
		},
		Meta: map[string]any{"turn": float64(3), "kind": "note"},
	}
}

func TestMetaNeverReachesTheWire(t *testing.T) {
	t.Parallel()

	req := llm.Request{
		System: llm.BlockList{llm.TextBlock{Text: "sys"}},
		Messages: []llm.Message{
			metaUser(),
			{Role: llm.RoleAssistant, Content: llm.BlockList{
				llm.ToolCallBlock{ID: "c1", Name: "read", Input: json.RawMessage(`{}`)},
			}, Meta: map[string]any{"turn": float64(4)}},
			{Role: llm.RoleUser, Content: llm.BlockList{
				llm.ToolResultBlock{CallID: "c1", Content: llm.BlockList{llm.TextBlock{Text: "out"}}},
			}, Meta: map[string]any{"turn": float64(5)}},
		},
	}
	for _, d := range contractDialects() {
		t.Run(d.name, func(t *testing.T) {
			body := string(contractBody(t, d, req))
			assert.NotContains(t, body, "meta")
			assert.NotContains(t, body, "note") // a Meta value
		})
	}
}

func TestPreparePreservesMeta(t *testing.T) {
	t.Parallel()

	m := llm.Model{Provider: "p", ID: "m", Caps: llm.Capabilities{}}

	t.Run("image_downgrade", func(t *testing.T) {
		out := llm.Prepare(llm.Request{Model: m, Messages: []llm.Message{metaUser()}}).Messages
		require.Len(t, out, 1)
		assert.Equal(t, metaUser().Meta, out[0].Meta)
	})

	t.Run("thinking_degradation", func(t *testing.T) {
		mm := llm.Model{Provider: "openai", ID: "gpt-5",
			Caps: llm.Capabilities{Dialect: llm.DialectOpenAIResponses, Reasoning: true}}
		in := llm.Message{
			Role: llm.RoleAssistant,
			Content: llm.BlockList{
				llm.ThinkingBlock{Text: "reasoned", Signature: "sig"},
				llm.TextBlock{Text: "answer"},
			},
			Meta: map[string]any{"turn": float64(2)},
		}
		out := llm.Prepare(llm.Request{Model: mm, Messages: foreignOrigin(mm, []llm.Message{in}),
			Reasoning: llm.ReasoningConfig{Retain: llm.RetainAll}}).Messages
		require.Len(t, out, 1)
		assert.Equal(t, in.Meta, out[0].Meta)
	})

	t.Run("repair_carries_meta", func(t *testing.T) {
		in := llm.Message{
			Role: llm.RoleAssistant,
			Content: llm.BlockList{
				llm.ToolCallBlock{ID: "", Name: "read", Input: json.RawMessage(`bogus`)},
				llm.TextBlock{Text: "hi"},
			},
			Meta: map[string]any{"turn": float64(2)},
		}
		out := llm.Prepare(llm.Request{Model: m, Messages: []llm.Message{in}}).Messages
		require.Len(t, out, 1)
		assert.Equal(t, in.Meta, out[0].Meta)

		fixed, changed := llm.RepairToolCallIDs(in, nil)
		require.True(t, changed)
		assert.Equal(t, in.Meta, fixed.Meta)
		assert.Equal(t, in.Meta, llm.RepairToolInputs(in).Meta)
	})
}
