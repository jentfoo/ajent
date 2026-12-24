package llm

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jentfoo/ajent/pkg/config"
)

func TestLevelValue(t *testing.T) {
	t.Parallel()

	var caps Capabilities

	t.Run("absent_key_uses_level_name", func(t *testing.T) {
		e, ok := levelValue(caps, LevelHigh)
		assert.True(t, ok)
		assert.Equal(t, "high", e)
	})

	t.Run("mapped_value_is_sent", func(t *testing.T) {
		c := caps
		v := "x-high"
		c.LevelMap = map[Level]*string{LevelXHigh: &v}
		e, ok := levelValue(c, LevelXHigh)
		assert.True(t, ok)
		assert.Equal(t, "x-high", e)
	})

	t.Run("null_entry_reports_unsupported", func(t *testing.T) {
		c := caps
		c.LevelMap = map[Level]*string{LevelMax: nil}
		e, ok := levelValue(c, LevelMax)
		assert.False(t, ok)
		assert.Empty(t, e)
	})

	t.Run("never_substitutes_high", func(t *testing.T) {
		// an unmapped xhigh/max must not silently become "high"
		c := caps
		e, _ := levelValue(c, LevelXHigh)
		assert.Equal(t, "xhigh", e)
	})
}

func TestOffValueAndSuppressed(t *testing.T) {
	t.Parallel()

	var caps Capabilities

	t.Run("absent_off_uses_default", func(t *testing.T) {
		e, ok := offValue(caps, "none")
		assert.True(t, ok)
		assert.Equal(t, "none", e)
	})

	t.Run("empty_default_reports_false", func(t *testing.T) {
		_, ok := offValue(caps, "")
		assert.False(t, ok)
	})

	t.Run("null_off_is_suppressed", func(t *testing.T) {
		c := caps
		c.LevelMap = map[Level]*string{LevelOff: nil}
		e, ok := offValue(c, "none")
		assert.False(t, ok)
		assert.Empty(t, e)
		assert.True(t, offSuppressed(c))
	})

	t.Run("mapped_off_value_sent", func(t *testing.T) {
		c := caps
		v := "disabled"
		c.LevelMap = map[Level]*string{LevelOff: &v}
		e, ok := offValue(c, "none")
		assert.True(t, ok)
		assert.Equal(t, "disabled", e)
		assert.False(t, offSuppressed(c))
	})
}

func TestLevelsFor(t *testing.T) {
	t.Parallel()

	t.Run("non_reasoning_offers_only_off", func(t *testing.T) {
		c := Capabilities{Reasoning: false}
		assert.Equal(t, []Level{LevelOff}, levelsFor(c))
	})

	t.Run("all_levels_by_default", func(t *testing.T) {
		c := Capabilities{Reasoning: true}
		// xhigh and max are opt-in, so the default ladder stops at high
		assert.Equal(t, []Level{LevelOff, LevelMinimal, LevelLow, LevelMedium, LevelHigh},
			levelsFor(c))
	})

	t.Run("null_entry_removes_a_level", func(t *testing.T) {
		c := Capabilities{Reasoning: true}
		v := "on"
		c.LevelMap = map[Level]*string{LevelHigh: nil, LevelXHigh: &v, LevelMax: &v}
		got := levelsFor(c)
		assert.NotContains(t, got, LevelHigh)
		assert.Contains(t, got, LevelXHigh)
		assert.Len(t, got, 6) // off..medium plus xhigh and max
	})

	t.Run("xhigh_and_max_are_opt_in", func(t *testing.T) {
		c := Capabilities{Reasoning: true}
		v := "on"
		c.LevelMap = map[Level]*string{LevelXHigh: &v, LevelMax: &v}
		got := levelsFor(c)
		assert.Contains(t, got, LevelXHigh)
		assert.Contains(t, got, LevelMax)
	})

	t.Run("off_null_hides_off", func(t *testing.T) {
		c := Capabilities{Reasoning: true}
		c.LevelMap = map[Level]*string{LevelOff: nil}
		assert.NotContains(t, levelsFor(c), LevelOff)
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

func TestReasoningOn(t *testing.T) {
	t.Parallel()

	t.Run("on_above_off", func(t *testing.T) {
		caps := Capabilities{Reasoning: true}
		assert.True(t, reasoningOn(caps, LevelMedium))
		assert.False(t, reasoningOn(caps, LevelOff))
	})

	t.Run("off_without_capability", func(t *testing.T) {
		assert.False(t, reasoningOn(Capabilities{}, LevelHigh))
	})

	t.Run("clamps_before_deciding", func(t *testing.T) {
		// max is opt-in, so it clamps down to high on a bare model
		caps := Capabilities{Reasoning: true}
		assert.True(t, reasoningOn(caps, LevelMax))
	})

	t.Run("off_counts_on_when_suppressed", func(t *testing.T) {
		caps := Capabilities{Reasoning: true}
		caps.LevelMap = map[Level]*string{LevelOff: nil}
		assert.True(t, reasoningOn(caps, LevelOff)) // the wire carries the lowest depth
	})
}

func TestLowestLevel(t *testing.T) {
	t.Parallel()

	t.Run("bare_model_minimal", func(t *testing.T) {
		assert.Equal(t, LevelMinimal, lowestLevel(Capabilities{Reasoning: true}))
	})

	t.Run("skips_nulled_rungs", func(t *testing.T) {
		caps := Capabilities{Reasoning: true, LevelMap: map[Level]*string{
			LevelOff: nil, LevelMinimal: nil, LevelLow: nil, LevelMedium: nil}}
		assert.Equal(t, LevelHigh, lowestLevel(caps))
	})

	t.Run("non_reasoning_model_off", func(t *testing.T) {
		assert.Equal(t, LevelOff, lowestLevel(Capabilities{}))
	})
}

func TestEffectiveLevel(t *testing.T) {
	t.Parallel()

	mandatory := Capabilities{Reasoning: true, LevelMap: map[Level]*string{LevelOff: nil}}

	t.Run("off_unmodified_when_honored", func(t *testing.T) {
		assert.Equal(t, LevelOff, effectiveLevel(Capabilities{Reasoning: true}, LevelOff))
	})

	t.Run("off_raised_when_mandatory", func(t *testing.T) {
		assert.Equal(t, LevelMinimal, effectiveLevel(mandatory, LevelOff))
	})

	t.Run("on_levels_clamp_unchanged", func(t *testing.T) {
		// max is opt-in, so both a plain and a mandatory model clamp it down to high
		assert.Equal(t, LevelHigh, effectiveLevel(Capabilities{Reasoning: true}, LevelMax))
		assert.Equal(t, LevelHigh, effectiveLevel(mandatory, LevelMax))
	})

	t.Run("non_reasoning_model_stays_off", func(t *testing.T) {
		assert.Equal(t, LevelOff, effectiveLevel(Capabilities{}, LevelHigh))
	})
}

func TestLevelsAreSortedAscending(t *testing.T) {
	t.Parallel()

	caps := Capabilities{Reasoning: true}
	assert.True(t, slices.IsSorted(levelsFor(caps)))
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

func TestReasoningFrom(t *testing.T) {
	t.Parallel()

	m := Model{Provider: "p", ID: "m"}
	m.Caps.Reasoning = true

	t.Run("config_mapping", func(t *testing.T) {
		rc := ReasoningFrom(config.Reasoning{Level: "high", Retain: "none", Hide: true, Budget: 5000}, m)
		assert.Equal(t, LevelHigh, rc.Level)
		assert.Equal(t, RetainNone, rc.Retain)
		assert.True(t, rc.Hide)
		assert.Equal(t, 5000, rc.Budget)
	})

	t.Run("empty_block_falls_back_to_defaults", func(t *testing.T) {
		d := ReasoningFrom(config.Reasoning{}, m)
		assert.Equal(t, LevelMedium, d.Level)
		assert.Equal(t, RetainWholeTurn, d.Retain)
	})

	t.Run("flavor_retain_default", func(t *testing.T) {
		local := flavorDefaults[FlavorLMStudio].caps
		mLocal := Model{Provider: "lmstudio", ID: "m", Caps: local}
		mPriced := Model{Provider: "anthropic", ID: "m", Caps: Capabilities{Reasoning: true}}

		assert.Equal(t, RetainAll, ReasoningFrom(config.Reasoning{}, mLocal).Retain)
		assert.Equal(t, RetainWholeTurn, ReasoningFrom(config.Reasoning{}, mPriced).Retain)
		// an explicit choice always wins over the flavor default
		assert.Equal(t, RetainWholeTurn,
			ReasoningFrom(config.Reasoning{Retain: "wholeTurn"}, mLocal).Retain)
	})
}

func TestReasoningConfigUnmarshal(t *testing.T) {
	t.Parallel()

	var hidden ReasoningConfig
	require.NoError(t, json.Unmarshal([]byte(`{"hide":true}`), &hidden))
	assert.True(t, hidden.Hide)

	// a legacy setting_change wrote "show", and it is now ignored
	var stale ReasoningConfig
	require.NoError(t, json.Unmarshal([]byte(`{"level":"high","show":false}`), &stale))
	assert.Equal(t, LevelHigh, stale.Level)
	assert.False(t, stale.Hide)
}
