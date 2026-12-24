package llm

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestBlockListJSONRoundTrip drives every block type through the envelope's
// custom marshal/unmarshal, including the additive thinking fields no other
// test sets, so a replayed transcript never loses a field.
func TestBlockListJSONRoundTrip(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		blocks BlockList
	}{
		{"empty", BlockList{}},
		{"text", BlockList{TextBlock{Text: "hi"}}},
		{
			"thinking_all_tokens",
			BlockList{ThinkingBlock{
				Text:             "pondering",
				Signature:        "sig",
				Redacted:         "cmVkYWN0ZWQ=",
				ItemID:           "rs_1",
				Encrypted:        "enc",
				ReasoningDetails: []byte(`[{"type":"reasoning.text"}]`),
			}},
		},
		{"tool_call", BlockList{ToolCallBlock{ID: "t1", Name: "read", Input: json.RawMessage(`{"p":1}`)}}},
		{
			"tool_result_nested",
			BlockList{ToolResultBlock{
				CallID:  "t1",
				Content: BlockList{TextBlock{Text: "out"}, ImageBlock{MediaType: "image/png", Data: []byte{1, 2}}},
				IsError: true,
			}},
		},
		{"image", BlockList{ImageBlock{MediaType: "image/png", Data: []byte{0, 1, 2}}}},
		{
			"mixed",
			BlockList{
				ThinkingBlock{Text: "t", Signature: "s"},
				TextBlock{Text: "answer"},
				ToolCallBlock{ID: "t1", Name: "bash", Input: json.RawMessage(`{}`)},
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			data, err := json.Marshal(tc.blocks)
			require.NoError(t, err)

			var got BlockList
			require.NoError(t, json.Unmarshal(data, &got))
			assert.Equal(t, tc.blocks, got)
		})
	}
}

func TestBlockListDecodeErrors(t *testing.T) {
	t.Parallel()

	t.Run("unknown_type_errors", func(t *testing.T) {
		var got BlockList
		err := json.Unmarshal([]byte(`[{"type":"bogus","data":{}}]`), &got)
		assert.ErrorContains(t, err, "unknown block type")
	})
}

func TestMessageRebuildFieldsRoundTrip(t *testing.T) {
	t.Parallel()

	m := Message{
		Role: RoleAssistant,
		Content: BlockList{
			ThinkingBlock{Text: "hmm", Field: "reasoning_content"},
			TextBlock{Text: "hello", Signature: "msg_1.phase"},
			ToolResultBlock{CallID: "t1", Content: BlockList{TextBlock{Text: "out"}},
				AddedToolNames: []string{"read"}},
		},
		Origin: &Origin{Provider: "anthropic", Dialect: DialectAnthropic, Model: "claude"},
		Stop:   StopEndTurn,
	}

	data, err := json.Marshal(m)
	require.NoError(t, err)
	// rebuild identity must stay out of the transcript format
	assert.NotContains(t, string(data), `"origin"`)
	assert.NotContains(t, string(data), `"stop"`)
	assert.NotContains(t, string(data), "anthropic")

	var got Message
	require.NoError(t, json.Unmarshal(data, &got))
	// additive block fields survive the round trip
	think := got.Content[0].(ThinkingBlock)
	assert.Equal(t, "reasoning_content", think.Field)
	text := got.Content[1].(TextBlock)
	assert.Equal(t, "msg_1.phase", text.Signature)
	tr := got.Content[2].(ToolResultBlock)
	assert.Equal(t, []string{"read"}, tr.AddedToolNames)
}

func TestMessageMarshalJSON(t *testing.T) {
	t.Parallel()

	t.Run("role_is_plain_string", func(t *testing.T) {
		data, err := json.Marshal(Text(RoleUser, "hi"))
		require.NoError(t, err)
		assert.Contains(t, string(data), `"role":"user"`)
	})
}

func TestMessageGolden(t *testing.T) {
	t.Parallel()

	// the committed bytes are the compatibility surface: a change to them is a
	// migration for every harness that stores messages
	meta := map[string]map[string]any{
		"image.json":          {"turn": float64(7)},
		"legacy_no_meta.json": nil,
		"text.json":           {"kind": "note", "turn": float64(3)},
		"thinking.json":       {"turn": float64(4)},
		"tool_call.json":      {"turn": float64(5)},
		"tool_result.json":    {"turn": float64(6)},
	}
	for name, want := range meta {
		t.Run(name, func(t *testing.T) {
			data, err := os.ReadFile(filepath.Join("testdata", "message", name))
			require.NoError(t, err)

			var m Message
			require.NoError(t, json.Unmarshal(data, &m))
			assert.Equal(t, want, m.Meta) // pre-Meta transcripts decode with Meta nil

			out, err := json.Marshal(m)
			require.NoError(t, err)
			assert.Equal(t, strings.TrimSpace(string(data)), string(out))
		})
	}
}

func TestThinkingBlockLegacyDetails(t *testing.T) {
	t.Parallel()

	// read a stored message and re-encode it, mirroring what resume does
	roundTrip := func(name string) (Message, []byte) {
		data, err := os.ReadFile(filepath.Join("testdata", "message", name))
		require.NoError(t, err)
		var m Message
		require.NoError(t, json.Unmarshal(data, &m))
		out, err := json.Marshal(m)
		require.NoError(t, err)
		return m, out
	}

	t.Run("legacy_details_decodes_and_reencodes", func(t *testing.T) {
		m, out := roundTrip("legacy_details.json")
		think := m.Content[0].(ThinkingBlock)
		assert.Equal(t, []byte(`[{"i":1}]`), think.ReasoningDetails)
		assert.Contains(t, string(out), `"reasoningDetails":"W3siaSI6MX1d"`)
		assert.NotContains(t, string(out), `"details"`)
	})

	t.Run("current_key_wins_over_legacy", func(t *testing.T) {
		m, _ := roundTrip("legacy_details_both.json")
		think := m.Content[0].(ThinkingBlock)
		assert.Equal(t, []byte(`[new]`), think.ReasoningDetails)
	})
}

func TestText(t *testing.T) {
	t.Parallel()

	m := Text(RoleUser, "hi")
	assert.Equal(t, RoleUser, m.Role)
	require.Len(t, m.Content, 1)
	assert.Equal(t, TextBlock{Text: "hi"}, m.Content[0])
}

func TestMessageText(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		msg  Message
		want string
	}{
		{"empty", Message{}, ""},
		{"text_joins_with_newlines", Message{Content: BlockList{
			TextBlock{Text: "one"}, TextBlock{Text: "two"},
		}}, "one\ntwo"},
		{"non_text_blocks_do_not_contribute", Message{Content: BlockList{
			ThinkingBlock{Text: "pondering"},
			TextBlock{Text: "answer"},
			ToolCallBlock{ID: "c1", Name: "read", Input: json.RawMessage(`{}`)},
		}}, "answer"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, tc.msg.Text())
		})
	}
}

func TestMessageToolCalls(t *testing.T) {
	t.Parallel()

	m := Message{Content: BlockList{
		TextBlock{Text: "using tools"},
		ToolCallBlock{ID: "c1", Name: "read", Input: json.RawMessage(`{"p":1}`)},
		ThinkingBlock{Text: "hmm"},
		ToolCallBlock{ID: "c2", Name: "write", Input: json.RawMessage(`{"p":2}`)},
	}}

	// content order is the model's emit order, whatever else sits between
	assert.Equal(t, []ToolCallBlock{
		{ID: "c1", Name: "read", Input: json.RawMessage(`{"p":1}`)},
		{ID: "c2", Name: "write", Input: json.RawMessage(`{"p":2}`)},
	}, m.ToolCalls())
}

func TestMessageHasToolResults(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		msg  Message
		want bool
	}{
		{"empty", Message{}, false},
		{"text_only", Text(RoleUser, "hi"), false},
		{"tool_call_only", Message{Content: BlockList{
			ToolCallBlock{ID: "c1", Name: "read"}}}, false},
		{"carries_result", Message{Content: BlockList{
			TextBlock{Text: "note"},
			ToolResultBlock{CallID: "c1", Content: BlockList{TextBlock{Text: "out"}}}}}, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, tc.msg.HasToolResults())
		})
	}
}

func TestToolResult(t *testing.T) {
	t.Parallel()

	tr := ToolResultBlock{CallID: "c1", ToolName: "read",
		Content: BlockList{TextBlock{Text: "go1.26.5"}}, IsError: true}
	m := ToolResult(tr)

	// the canonical reply is a user turn carrying that one block verbatim
	assert.Equal(t, RoleUser, m.Role)
	assert.Equal(t, BlockList{tr}, m.Content)

	// the shape survives the transcript round trip unchanged
	data, err := json.Marshal(m)
	require.NoError(t, err)
	var got Message
	require.NoError(t, json.Unmarshal(data, &got))
	assert.Equal(t, m, got)
}

func TestBlockTypesCoversDecoder(t *testing.T) {
	t.Parallel()

	t.Run("returns_a_fresh_copy", func(t *testing.T) {
		got := BlockTypes()
		want := slices.Clone(got)
		got[0] = "mutated"
		assert.Equal(t, want, BlockTypes())
	})

	for _, bt := range BlockTypes() {
		t.Run(string(bt), func(t *testing.T) {
			b, err := decodeBlock(blockEnvelope{Type: bt, Data: []byte(`{}`)})
			require.NoError(t, err)
			assert.Equal(t, bt, b.blockType())
		})
	}
}

// TestMessagePointerBlocks pins the tolerance contract: a pointer to a block
// satisfies Block yet must never vanish from the readers, and must read
// identically to its value form.
func TestMessagePointerBlocks(t *testing.T) {
	t.Parallel()

	value := Message{Role: RoleAssistant, Content: BlockList{
		TextBlock{Text: "answer"},
		ThinkingBlock{Text: "hmm"},
		ToolCallBlock{ID: "c1", Name: "read", Input: json.RawMessage(`{}`)},
		ToolResultBlock{CallID: "c1", ToolName: "read",
			Content: BlockList{TextBlock{Text: "nested"}}},
		ImageBlock{MediaType: "image/png", Data: []byte{2}},
	}}
	text, thinking := value.Content[0].(TextBlock), value.Content[1].(ThinkingBlock)
	call, result := value.Content[2].(ToolCallBlock), value.Content[3].(ToolResultBlock)
	image := value.Content[4].(ImageBlock)
	pointer := Message{Role: RoleAssistant, Content: BlockList{
		&text, &thinking, &call, &result, &image,
	}}

	t.Run("text_matches_the_value_form", func(t *testing.T) {
		assert.Equal(t, value.Text(), pointer.Text())
		assert.Equal(t, "answer", pointer.Text())
	})

	t.Run("tool_calls_match_the_value_form", func(t *testing.T) {
		assert.Equal(t, value.ToolCalls(), pointer.ToolCalls())
	})

	t.Run("has_tool_results_matches_the_value_form", func(t *testing.T) {
		assert.Equal(t, value.HasToolResults(), pointer.HasToolResults())
		assert.True(t, pointer.HasToolResults())
	})

	t.Run("json_matches_the_value_form", func(t *testing.T) {
		want, err := json.Marshal(value)
		require.NoError(t, err)
		got, err := json.Marshal(pointer)
		require.NoError(t, err)
		assert.JSONEq(t, string(want), string(got))
	})

	t.Run("blocks_text_matches_the_value_form", func(t *testing.T) {
		assert.Equal(t, BlocksText(value.Content), BlocksText(pointer.Content))
	})

	t.Run("image_blocks_match_the_value_form", func(t *testing.T) {
		assert.Equal(t, ImageBlocks(value.Content), ImageBlocks(pointer.Content))
	})

	t.Run("prepare_normalises_to_values", func(t *testing.T) {
		// past the pass every reader type-switches on values, so a pointer must
		// not survive into the request
		m := Model{Provider: "p", ID: "m", Caps: Capabilities{
			Dialect: DialectOpenAICompletions, Images: true}}
		out := Prepare(Request{Model: m, Messages: []Message{pointer}})
		require.Len(t, out.Messages, 1)
		for i, b := range out.Messages[0].Content {
			assert.NotContains(t, []string{"*llm.TextBlock", "*llm.ThinkingBlock",
				"*llm.ToolCallBlock", "*llm.ToolResultBlock", "*llm.ImageBlock"},
				fmt.Sprintf("%T", b), "block %d stayed a pointer", i)
		}
		// the content nested in a tool result normalises too
		var tr ToolResultBlock
		for _, b := range out.Messages[0].Content {
			if v, ok := b.(ToolResultBlock); ok {
				tr = v
				break
			}
		}
		require.IsType(t, ToolResultBlock{}, tr)
		assert.IsType(t, TextBlock{}, tr.Content[0])
		// and the prepared message reads like the value form
		assert.Equal(t, value.Text(), out.Messages[0].Text())
	})

	t.Run("system_normalises_to_values", func(t *testing.T) {
		m := Model{Provider: "p", ID: "m", Caps: Capabilities{Dialect: DialectAnthropic}}
		req := Request{Model: m, System: BlockList{&TextBlock{Text: "sys"}},
			Messages: []Message{Text(RoleUser, "q")}}
		out := Prepare(req)
		assert.IsType(t, TextBlock{}, out.System[0])
	})
}
