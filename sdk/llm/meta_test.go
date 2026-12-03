package llm

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// metaUser is a user message carrying Meta that must survive every pass and
// never reach a provider.
func metaUser() Message {
	return Message{
		Role: RoleUser,
		Content: BlockList{
			TextBlock{Text: "look"},
			ImageBlock{MediaType: "image/png", Data: []byte{1}},
		},
		Meta: map[string]any{"turn": float64(3), "kind": "note"},
	}
}

func TestMetaNeverReachesTheWire(t *testing.T) {
	t.Parallel()

	req := Request{
		System: BlockList{TextBlock{Text: "sys"}},
		Messages: []Message{
			metaUser(),
			{Role: RoleAssistant, Content: BlockList{
				ToolCallBlock{ID: "c1", Name: "read", Input: json.RawMessage(`{}`)},
			}, Meta: map[string]any{"turn": float64(4)}},
			{Role: RoleUser, Content: BlockList{
				ToolResultBlock{CallID: "c1", Content: BlockList{TextBlock{Text: "out"}}},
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

	m := Model{Provider: "p", ID: "m", Caps: Capabilities{}}

	t.Run("image_downgrade", func(t *testing.T) {
		out := Prepare(Request{Model: m, Messages: []Message{metaUser()}}).Messages
		require.Len(t, out, 1)
		assert.Equal(t, metaUser().Meta, out[0].Meta)
	})

	t.Run("thinking_degradation", func(t *testing.T) {
		mm := Model{Provider: "openai", ID: "gpt-5",
			Caps: Capabilities{Dialect: DialectOpenAIResponses, Reasoning: true}}
		in := Message{
			Role: RoleAssistant,
			Content: BlockList{
				ThinkingBlock{Text: "reasoned", Signature: "sig"},
				TextBlock{Text: "answer"},
			},
			Meta: map[string]any{"turn": float64(2)},
		}
		out := Prepare(Request{Model: mm, Messages: foreignOrigin(mm, []Message{in}),
			Reasoning: ReasoningConfig{Retain: RetainAll}}).Messages
		require.Len(t, out, 1)
		assert.Equal(t, in.Meta, out[0].Meta)
	})

	t.Run("turn_repair", func(t *testing.T) {
		in := Message{
			Role: RoleAssistant,
			Content: BlockList{
				ToolCallBlock{ID: "", Name: "read", Input: json.RawMessage(`{}`)},
				TextBlock{Text: "hi"},
			},
			Meta: map[string]any{"turn": float64(2)},
		}
		out := Prepare(Request{Model: m, Messages: []Message{in}}).Messages
		require.Len(t, out, 1)
		assert.Equal(t, in.Meta, out[0].Meta)
	})

	t.Run("repair_helpers", func(t *testing.T) {
		in := Message{
			Role: RoleAssistant,
			Content: BlockList{
				ToolCallBlock{ID: "", Name: "read", Input: json.RawMessage(`bogus`)},
			},
			Meta: map[string]any{"turn": float64(2)},
		}
		fixed, changed := RepairToolCallIDs(in, nil)
		require.True(t, changed)
		assert.Equal(t, in.Meta, fixed.Meta)

		inputs := RepairToolInputs(in)
		assert.Equal(t, in.Meta, inputs.Meta)
	})
}
