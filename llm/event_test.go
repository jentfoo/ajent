package llm

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestUsageAdd(t *testing.T) {
	t.Parallel()

	t.Run("sums_every_field", func(t *testing.T) {
		u := Usage{Input: 1, Output: 2, CacheRead: 3, CacheWrite: 4, Reasoning: 5}
		u.Add(Usage{Input: 10, Output: 20, CacheRead: 30, CacheWrite: 40, Reasoning: 50})
		assert.Equal(t, Usage{Input: 11, Output: 22, CacheRead: 33, CacheWrite: 44, Reasoning: 55}, u)
	})

	t.Run("zero_is_identity", func(t *testing.T) {
		u := Usage{Input: 7}
		u.Add(Usage{})
		assert.Equal(t, Usage{Input: 7}, u)
	})
}

func TestStopReasonString(t *testing.T) {
	t.Parallel()

	// every canonical name encodes and round-trips through its JSON text form
	for _, tc := range []struct {
		name   string
		reason StopReason
	}{
		{"end_turn", StopEndTurn},
		{"tool_use", StopToolUse},
		{"max_tokens", StopMaxTokens},
		{"incomplete", StopIncomplete},
		{"aborted", StopAborted},
		{"error", StopError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.name, tc.reason.String())

			b, err := json.Marshal(tc.reason)
			require.NoError(t, err)
			assert.Equal(t, `"`+tc.name+`"`, string(b))

			var back StopReason
			require.NoError(t, json.Unmarshal(b, &back))
			assert.Equal(t, tc.reason, back)
		})
	}

	// the unmapped value falls back to "unknown" for logging, since it has no wire form
	t.Run("unknown_falls_back", func(t *testing.T) {
		assert.Equal(t, "unknown", StopUnknown.String())
	})
}

func TestUsageJSONTags(t *testing.T) {
	t.Parallel()

	u := Usage{Input: 1, Output: 2, CacheRead: 3, CacheWrite: 4, Reasoning: 5}
	b, err := json.Marshal(u)
	require.NoError(t, err)
	assert.JSONEq(t, `{"input":1,"output":2,"cacheRead":3,"cacheWrite":4,"reasoning":5}`, string(b))
}

func TestUsagePrompt(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		u    Usage
		want int
	}{
		{"zero_stays_zero", Usage{}, 0},
		{"uncached_input_only", Usage{Input: 120}, 120},
		{"cache_sums_in", Usage{Input: 100, CacheRead: 8, CacheWrite: 4}, 112},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, tc.u.Prompt())
		})
	}

	// output never counts toward the prompt
	t.Run("output_excluded", func(t *testing.T) {
		u := Usage{Input: 1, Output: 50, CacheRead: 2, CacheWrite: 3}
		assert.Equal(t, 6, u.Prompt())
	})
}
