package llm

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBlockListMarshalJSON(t *testing.T) {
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

	t.Run("round_trips_blocks", func(t *testing.T) {
		m := Message{
			Role: RoleAssistant,
			Content: BlockList{
				ThinkingBlock{Text: "hmm", Signature: "sig"},
				TextBlock{Text: "hello"},
			},
		}
		data, err := json.Marshal(m)
		require.NoError(t, err)

		var got Message
		require.NoError(t, json.Unmarshal(data, &got))
		assert.Equal(t, m, got)
	})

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
		assert.Equal(t, want, BlockTypes(), "a caller cannot mutate the module's set")
	})

	for _, bt := range BlockTypes() {
		t.Run(string(bt), func(t *testing.T) {
			b, err := decodeBlock(blockEnvelope{Type: bt, Data: []byte(`{}`)})
			require.NoError(t, err)
			assert.Equal(t, bt, b.blockType())
		})
	}
}
