package wire

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jentfoo/ajent/llm"
)

func TestMistralContentUnmarshal(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		raw  string
		want mistralContent
	}{
		{"string", `"hi"`, mistralContent{Text: "hi"}},
		{"empty_string", `""`, mistralContent{}},
		{"chunks", `[{"type":"text","text":"a"}]`,
			mistralContent{Chunks: []mistralContentChunk{{Type: "text", Text: "a"}}}},
		{"null", `null`, mistralContent{}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var c mistralContent
			require.NoError(t, json.Unmarshal([]byte(tc.raw), &c))
			assert.Equal(t, tc.want, c)
		})
	}
}

func TestMistralFunctionArguments(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		raw  json.RawMessage
		want string
	}{
		{"string_fragment", json.RawMessage(`"{\"pa"`), `{"pa`},
		{"whole_object", json.RawMessage(`{"path":"a.go"}`), `{"path":"a.go"}`},
		{"null", json.RawMessage(`null`), ""},
		{"absent", nil, ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, (mistralFunction{Arguments: tc.raw}).arguments())
		})
	}
}

func TestMistralUsageToUsage(t *testing.T) {
	t.Parallel()

	// each cache spelling is the first one present, one per API generation
	spellings := []struct {
		name string
		json string
	}{
		{"prompt_tokens_details", `"prompt_tokens_details":{"cached_tokens":8}`},
		{"prompt_token_details", `"prompt_token_details":{"cached_tokens":8}`},
		{"promptTokensDetails", `"promptTokensDetails":{"cachedTokens":8}`},
		{"promptTokenDetails", `"promptTokenDetails":{"cachedTokens":8}`},
		{"num_cached_tokens", `"num_cached_tokens":8`},
		{"numCachedTokens", `"numCachedTokens":8`},
	}
	for _, tc := range spellings {
		t.Run(tc.name, func(t *testing.T) {
			var u mistralUsage
			require.NoError(t, json.Unmarshal([]byte(`{"prompt_tokens":100,"completion_tokens":3,`+tc.json+`}`), &u))
			assert.Equal(t, llm.Usage{Input: 92, Output: 3, CacheRead: 8}, u.toUsage())
		})
	}

	t.Run("cache_clamped_to_prompt", func(t *testing.T) {
		var u mistralUsage
		require.NoError(t, json.Unmarshal([]byte(`{"prompt_tokens":100,"num_cached_tokens":500}`), &u))
		assert.Equal(t, llm.Usage{Input: 0, CacheRead: 100}, u.toUsage())
	})

	t.Run("present_zero_wins", func(t *testing.T) {
		// a spelled zero is a report, not a missing one: it beats a later spelling
		var u mistralUsage
		require.NoError(t, json.Unmarshal([]byte(
			`{"prompt_tokens":100,"prompt_tokens_details":{"cached_tokens":0},"num_cached_tokens":7}`), &u))
		assert.Equal(t, llm.Usage{Input: 100, CacheRead: 0}, u.toUsage())
	})

	t.Run("nil_reports_nothing", func(t *testing.T) {
		var u *mistralUsage
		assert.Equal(t, llm.Usage{}, u.toUsage())
	})

	t.Run("reasoning_tokens", func(t *testing.T) {
		var u mistralUsage
		require.NoError(t, json.Unmarshal([]byte(
			`{"prompt_tokens":100,"completion_tokens":20,"completion_tokens_details":{"reasoning_tokens":12}}`), &u))
		assert.Equal(t, llm.Usage{Input: 100, Output: 20, Reasoning: 12}, u.toUsage())
	})
}

func TestMistralErrFrame(t *testing.T) {
	t.Parallel()

	t.Run("code", func(t *testing.T) {
		tests := []struct {
			name  string
			frame mistralErrFrame
			want  string
		}{
			{"string_code", mistralErrFrame{Code: "1300"}, "1300"},
			{"numeric_code", mistralErrFrame{Code: float64(3059)}, "3059"},
			{"type_fallback", mistralErrFrame{Type: "rate_limited"}, "rate_limited"},
			{"nested_error_wins", mistralErrFrame{Type: "flat", Code: "1000",
				Error: &compatErrObj{Type: "server_error", Code: "2000"}}, "2000"},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				assert.Equal(t, tc.want, tc.frame.code())
			})
		}
	})

	t.Run("frame_code", func(t *testing.T) {
		tests := []struct {
			name  string
			frame mistralErrFrame
			want  string
		}{
			{"known_type", mistralErrFrame{Type: "server_error", Code: "1000"}, "server_error"},
			{"vendor_code_fallback", mistralErrFrame{Type: "rate_limited", Code: "1300"}, "1300"},
			{"nested_type", mistralErrFrame{Error: &compatErrObj{Type: "invalid_request_error"}},
				"invalid_request_error"},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				assert.Equal(t, tc.want, tc.frame.frameCode())
			})
		}
	})

	t.Run("is_error", func(t *testing.T) {
		tests := []struct {
			name  string
			frame mistralErrFrame
			want  bool
		}{
			{"string_message", mistralErrFrame{Message: json.RawMessage(`"boom"`)}, true},
			{"detail", mistralErrFrame{Detail: json.RawMessage(`"bad"`)}, true},
			{"nested_error", mistralErrFrame{Error: &compatErrObj{Message: "boom"}}, true},
			// a null spelling is an absent value, as a final choices-empty chunk carries
			{"null_fields", mistralErrFrame{Message: json.RawMessage(`null`), Detail: json.RawMessage(`null`)}, false},
			{"absent", mistralErrFrame{}, false},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				assert.Equal(t, tc.want, tc.frame.isError())
			})
		}
	})

	t.Run("error_text", func(t *testing.T) {
		tests := []struct {
			name  string
			frame mistralErrFrame
			want  string
		}{
			{"string_message", mistralErrFrame{Message: json.RawMessage(`"boom"`)}, "boom"},
			{"nested_error_message", mistralErrFrame{Message: json.RawMessage(`"flat"`),
				Error: &compatErrObj{Message: "nested"}}, "nested"},
			{"structured_detail_as_json", mistralErrFrame{
				Message: json.RawMessage(`{"detail":[{"msg":"field failed"}]}`)},
				`{"detail":[{"msg":"field failed"}]}`},
			{"null_message_falls_through", mistralErrFrame{
				Message: json.RawMessage(`null`), Detail: json.RawMessage(`"detail wins"`)}, "detail wins"},
			{"absent", mistralErrFrame{}, ""},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				assert.Equal(t, tc.want, tc.frame.errorText())
			})
		}
	})
}
