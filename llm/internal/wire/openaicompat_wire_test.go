package wire

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jentfoo/ajent/llm"
)

func TestStopReasonFrom(t *testing.T) {
	t.Parallel()

	// pins the rows the SSE fixtures cannot reach: alias spellings, the
	// max-tokens field name, case-insensitive matching, the unknown fallback.
	// stop, tool_calls and content_filter ride the stream tests.
	tests := []struct {
		name string
		in   string
		want llm.StopReason
	}{
		{"end_turn_alias", "end_turn", llm.StopEndTurn},
		{"function_call_is_tool_use", "function_call", llm.StopToolUse},
		{"length_is_max_tokens", "length", llm.StopMaxTokens},
		{"max_tokens_field", llm.FieldMaxTokens, llm.StopMaxTokens},
		{"case_insensitive", "Tool_Calls", llm.StopToolUse},
		{"unrecognized_is_unknown", "some_future_reason", llm.StopUnknown},
		{"empty_is_unknown", "", llm.StopUnknown},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, stopReasonFrom(tc.in))
		})
	}
}

func TestCompatUsageToUsage(t *testing.T) {
	t.Parallel()

	decode := func(raw string) llm.Usage {
		var u compatUsage
		require.NoError(t, json.Unmarshal([]byte(raw), &u))
		return u.toUsage()
	}

	t.Run("openai_cached_tokens", func(t *testing.T) {
		got := decode(`{"prompt_tokens":100,"completion_tokens":20,
			"prompt_tokens_details":{"cached_tokens":30}}`)
		assert.Equal(t, llm.Usage{Input: 70, Output: 20, CacheRead: 30}, got)
	})

	t.Run("deepseek_prompt_cache_hit", func(t *testing.T) {
		got := decode(`{"prompt_tokens":100,"completion_tokens":20,"prompt_cache_hit_tokens":30}`)
		assert.Equal(t, llm.Usage{Input: 70, Output: 20, CacheRead: 30}, got)
	})

	t.Run("present_zero_wins_over_fallback", func(t *testing.T) {
		got := decode(`{"prompt_tokens":100,"completion_tokens":20,
			"prompt_cache_hit_tokens":30,"prompt_tokens_details":{"cached_tokens":0}}`)
		assert.Equal(t, llm.Usage{Input: 100, Output: 20}, got)
	})

	t.Run("cache_write_subtracted", func(t *testing.T) {
		got := decode(`{"prompt_tokens":100,"completion_tokens":20,
			"prompt_tokens_details":{"cached_tokens":30,"cache_write_tokens":10}}`)
		assert.Equal(t, llm.Usage{Input: 60, Output: 20, CacheRead: 30, CacheWrite: 10}, got)
	})

	t.Run("reasoning_tokens", func(t *testing.T) {
		got := decode(`{"prompt_tokens":100,"completion_tokens":20,
			"completion_tokens_details":{"reasoning_tokens":12}}`)
		assert.Equal(t, llm.Usage{Input: 100, Output: 20, Reasoning: 12}, got)
	})
}

func TestCompatErrObjCodeString(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		raw  string
		want string
	}{
		{"string_code", `{"code":"context_length_exceeded"}`, "context_length_exceeded"},
		{"numeric_code", `{"code":502}`, "502"},
		{"float_code", `{"code":529.0}`, "529"},
		{"missing_code", `{}`, ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var e compatErrObj
			require.NoError(t, json.Unmarshal([]byte(tc.raw), &e))
			assert.Equal(t, tc.want, e.codeString())
		})
	}
}
