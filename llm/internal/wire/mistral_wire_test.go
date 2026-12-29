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
		set  func(u *mistralUsage, v int)
	}{
		{"prompt_tokens_details", func(u *mistralUsage, v int) { u.PromptTokensDetails.CachedTokens = &v }},
		{"prompt_token_details", func(u *mistralUsage, v int) { u.PromptTokenDetails.CachedTokens = &v }},
		{"promptTokensDetails", func(u *mistralUsage, v int) { u.PromptTokensDetailsCamel.CachedTokens = &v }},
		{"promptTokenDetails", func(u *mistralUsage, v int) { u.PromptTokenDetailsCamel.CachedTokens = &v }},
		{"num_cached_tokens", func(u *mistralUsage, v int) { u.NumCachedTokens = &v }},
		{"numCachedTokens", func(u *mistralUsage, v int) { u.NumCachedTokensCamel = &v }},
	}
	for _, tc := range spellings {
		t.Run(tc.name, func(t *testing.T) {
			u := mistralUsage{PromptTokens: 100, CompletionTokens: 3}
			tc.set(&u, 8)
			assert.Equal(t, llm.Usage{Input: 92, Output: 3, CacheRead: 8}, u.toUsage())
		})
	}

	t.Run("cache_clamped_to_prompt", func(t *testing.T) {
		huge := 500
		u := mistralUsage{PromptTokens: 100, NumCachedTokens: &huge}
		assert.Equal(t, llm.Usage{Input: 0, CacheRead: 100}, u.toUsage())
	})

	t.Run("present_zero_wins", func(t *testing.T) {
		// a spelled zero is a report, not a missing one: it beats a later spelling
		var zero int
		u := mistralUsage{PromptTokens: 100}
		u.PromptTokensDetails.CachedTokens = &zero
		u.NumCachedTokens = &zero
		assert.Equal(t, llm.Usage{Input: 100}, u.toUsage())
	})

	t.Run("nil_reports_nothing", func(t *testing.T) {
		var u *mistralUsage
		assert.Equal(t, llm.Usage{}, u.toUsage())
	})

	t.Run("reasoning_tokens", func(t *testing.T) {
		u := mistralUsage{PromptTokens: 100, CompletionTokens: 20}
		u.CompletionTokensDetails.ReasoningTokens = 12
		assert.Equal(t, llm.Usage{Input: 100, Output: 20, Reasoning: 12}, u.toUsage())
	})
}

func TestMistralErrFrameIsError(t *testing.T) {
	t.Parallel()

	assert.True(t, mistralErrFrame{Message: json.RawMessage(`"boom"`)}.isError())
	assert.True(t, mistralErrFrame{Detail: json.RawMessage(`"bad"`)}.isError())
	assert.True(t, mistralErrFrame{Error: &compatErrObj{Message: "boom"}}.isError())
	assert.False(t, mistralErrFrame{}.isError())
}

func TestMistralErrFrameCode(t *testing.T) {
	t.Parallel()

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
}

func TestMistralFrameCode(t *testing.T) {
	t.Parallel()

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
}

func TestMistralErrFrameErrorText(t *testing.T) {
	t.Parallel()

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
}
