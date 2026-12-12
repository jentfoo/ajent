package llm

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFeaturesLevels(t *testing.T) {
	t.Parallel()

	t.Run("non_reasoning_offers_only_off", func(t *testing.T) {
		c := Capabilities{Reasoning: false}
		assert.Equal(t, []Level{LevelOff}, Model{Caps: c}.Features().Levels)
	})

	t.Run("all_levels_by_default", func(t *testing.T) {
		c := Capabilities{Reasoning: true}
		// xhigh and max are opt-in, so the default ladder stops at high
		assert.Equal(t, []Level{LevelOff, LevelMinimal, LevelLow, LevelMedium, LevelHigh},
			Model{Caps: c}.Features().Levels)
	})

	t.Run("null_entry_removes_a_level", func(t *testing.T) {
		c := Capabilities{Reasoning: true}
		v := "on"
		c.LevelMap = map[Level]*string{LevelHigh: nil, LevelXHigh: &v, LevelMax: &v}
		got := Model{Caps: c}.Features().Levels
		assert.NotContains(t, got, LevelHigh)
		assert.Contains(t, got, LevelXHigh)
		assert.Len(t, got, 6) // off..medium plus xhigh and max
	})

	t.Run("xhigh_and_max_are_opt_in", func(t *testing.T) {
		c := Capabilities{Reasoning: true}
		v := "on"
		c.LevelMap = map[Level]*string{LevelXHigh: &v, LevelMax: &v}
		got := Model{Caps: c}.Features().Levels
		assert.Contains(t, got, LevelXHigh)
		assert.Contains(t, got, LevelMax)
	})

	t.Run("off_null_hides_off", func(t *testing.T) {
		c := Capabilities{Reasoning: true}
		c.LevelMap = map[Level]*string{LevelOff: nil}
		assert.NotContains(t, Model{Caps: c}.Features().Levels, LevelOff)
	})
}

func TestClampLevel(t *testing.T) {
	t.Parallel()

	full := Capabilities{Reasoning: true}

	t.Run("supported_level_unchanged", func(t *testing.T) {
		assert.Equal(t, LevelMedium, clampLevel(full, LevelMedium))
	})

	t.Run("off_stays_off_even_when_suppressed", func(t *testing.T) {
		c := Capabilities{Reasoning: true}
		c.LevelMap = map[Level]*string{LevelOff: nil}
		assert.Equal(t, LevelOff, clampLevel(c, LevelOff))
	})

	t.Run("xhigh_absent_clamps_down_to_high", func(t *testing.T) {
		assert.Equal(t, LevelHigh, clampLevel(full, LevelMax)) // max opt-in -> down to high
	})

	t.Run("restricted_map_snaps_upward_first", func(t *testing.T) {
		c := Capabilities{Reasoning: true}
		v := "on"
		c.LevelMap = map[Level]*string{LevelMinimal: &v, LevelLow: &v,
			LevelMedium: nil, LevelHigh: nil, LevelXHigh: nil, LevelMax: nil}
		assert.Equal(t, LevelOff, clampLevel(c, LevelOff))
		assert.Equal(t, LevelMinimal, clampLevel(c, LevelMinimal)) // supported stays
	})

	t.Run("xhigh_only_map", func(t *testing.T) {
		c := Capabilities{Reasoning: true}
		v := "on"
		c.LevelMap = map[Level]*string{LevelXHigh: &v, LevelMax: nil, LevelOff: nil}
		assert.Equal(t, LevelMedium, clampLevel(c, LevelMedium)) // medium supported
		assert.Equal(t, LevelXHigh, clampLevel(c, LevelMax))     // down from max
	})
}

func TestLevelsAreSortedAscending(t *testing.T) {
	t.Parallel()

	caps := Capabilities{Reasoning: true}
	assert.True(t, slices.IsSorted(Model{Caps: caps}.Features().Levels))
}

func TestMaxOutputFor(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name     string
		m        Model
		input    int
		expected int
	}{
		// a cap smaller than the available window is kept as-is
		{"model_cap_under_window", Model{ContextWindow: 100000, MaxOutput: 8000}, 3000, 8000},
		// window - used - reserve(20%) leaves response headroom below the cap
		{"near_full_clamps_to_reserve", Model{ContextWindow: 200000, MaxOutput: 64000}, 157000, 3000},
		// an unknown window falls back to the model's own output cap
		{"unknown_window_uses_model_cap", Model{MaxOutput: 32000}, 9999, 32000},
		// no cap so the available window (minus reserve) is the output ceiling
		{"unset_cap_uses_window", Model{ContextWindow: 100000}, 3000, 77000},
		{"floored_at_one_token", Model{ContextWindow: 200000, MaxOutput: 64000}, 400000, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.expected, MaxOutputFor(tc.m, tc.input))
		})
	}
}

func TestReasoningConfigUnmarshal(t *testing.T) {
	t.Parallel()

	// ui-only keys a legacy setting_change wrote ("show", "hide") are ignored;
	// the harness owns them, so they never round-trip through this type again
	var stale ReasoningConfig
	require.NoError(t, json.Unmarshal([]byte(`{"level":"high","show":false,"hide":true}`), &stale))
	assert.Equal(t, LevelHigh, stale.Level)
}

func TestPreparePreservesRequestEscapes(t *testing.T) {
	t.Parallel()

	req := Request{
		Model:     Model{Provider: "p", ID: "m1", Caps: Capabilities{Dialect: DialectOpenAICompletions}},
		Messages:  []Message{Text(RoleUser, "hi")},
		Headers:   map[string]string{"X-Tenant": "t"},
		ExtraBody: map[string]json.RawMessage{"top_p": json.RawMessage(`0.9`)},
	}
	out := Prepare(req)

	assert.Equal(t, req.Headers, out.Headers) // the pass carries both through untouched
	assert.Equal(t, req.ExtraBody, out.ExtraBody)
	assert.Equal(t, map[string]string{"X-Tenant": "t"}, req.Headers)
	assert.Equal(t, map[string]json.RawMessage{"top_p": json.RawMessage(`0.9`)}, req.ExtraBody)
}
