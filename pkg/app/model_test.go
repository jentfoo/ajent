package app

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/jentfoo/ajent/llm"
	"github.com/jentfoo/ajent/pkg/config"
)

func TestReasoningFor(t *testing.T) {
	t.Parallel()

	mLocal := llm.Model{Provider: "lmstudio", ID: "m",
		Caps: llm.Capabilities{Reasoning: true, RetainDefault: llm.RetainAll}}
	mPriced := llm.Model{Provider: "anthropic", ID: "m", Caps: llm.Capabilities{Reasoning: true}}

	// an absent retention policy takes the flavor's default when it declares one
	assert.Equal(t, llm.RetainAll, reasoningFor(config.Reasoning{}, mLocal).Retain)
	assert.Equal(t, llm.RetainWholeTurn, reasoningFor(config.Reasoning{}, mPriced).Retain)
	// an explicit choice always wins over the flavor default
	assert.Equal(t, llm.RetainWholeTurn,
		reasoningFor(config.Reasoning{Retain: "wholeTurn"}, mLocal).Retain)

	t.Run("default_level_falls_back", func(t *testing.T) {
		// "default" is the module's no-directive zero; ajent always sends a level,
		// so the config name reads like an unparsable one and keeps the default
		assert.Equal(t, llm.LevelMedium, reasoningFor(config.Reasoning{Level: "default"}, mPriced).Level)
		assert.Equal(t, llm.LevelMedium, reasoningFor(config.Reasoning{Level: "unset"}, mPriced).Level)
		assert.Equal(t, llm.LevelHigh, reasoningFor(config.Reasoning{Level: "high"}, mPriced).Level)
	})
}

func TestCompactFor(t *testing.T) {
	t.Parallel()

	m := llm.Model{Provider: "p", ID: "m1", ContextWindow: 100000}
	declared := config.ModelThresholds{"p/m1": 0.5}

	tests := []struct {
		name       string
		thresholds config.ModelThresholds
		rideAlong  bool // a second model with no declaration, resolved under the same table
		def        float64
		want       int
	}{
		{"undeclared_takes_the_setting", nil, false, 0.7, 70000},
		{"declared_threshold_survives", declared, false, 0.7, 50000},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, compactFor(tc.thresholds, tc.def, m))
		})
	}

	t.Run("keyed_by_provider_and_id", func(t *testing.T) {
		// another model under the same provider reads the default, never p/m1's value
		assert.Equal(t, 70000, compactFor(declared, 0.7, llm.Model{Provider: "p", ID: "other", ContextWindow: 100000}))
	})

	t.Run("unknown_window_never_triggers", func(t *testing.T) {
		assert.Zero(t, compactFor(declared, 0.7, llm.Model{Provider: "p", ID: "bare"}))
	})
}
