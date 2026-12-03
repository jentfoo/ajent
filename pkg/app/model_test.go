package app

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/jentfoo/ajent/pkg/config"
	"github.com/jentfoo/ajent/sdk/llm"
)

func TestReasoningFor(t *testing.T) {
	t.Parallel()

	m := llm.Model{Provider: "p", ID: "m"}
	m.Caps.Reasoning = true

	t.Run("config_mapping", func(t *testing.T) {
		rc := reasoningFor(config.Reasoning{Level: "high", Retain: "none", Hide: true, Budget: 5000}, m)
		assert.Equal(t, llm.LevelHigh, rc.Level)
		assert.Equal(t, llm.RetainNone, rc.Retain)
		assert.True(t, rc.Hide)
		assert.Equal(t, 5000, rc.Budget)
	})

	t.Run("empty_block_falls_back_to_defaults", func(t *testing.T) {
		d := reasoningFor(config.Reasoning{}, m)
		assert.Equal(t, llm.LevelMedium, d.Level)
		assert.Equal(t, llm.RetainWholeTurn, d.Retain)
	})

	t.Run("flavor_retain_default", func(t *testing.T) {
		mLocal := llm.Model{Provider: "lmstudio", ID: "m",
			Caps: llm.Capabilities{Reasoning: true, RetainDefault: llm.RetainAll}}
		mPriced := llm.Model{Provider: "anthropic", ID: "m", Caps: llm.Capabilities{Reasoning: true}}

		assert.Equal(t, llm.RetainAll, reasoningFor(config.Reasoning{}, mLocal).Retain)
		assert.Equal(t, llm.RetainWholeTurn, reasoningFor(config.Reasoning{}, mPriced).Retain)
		// an explicit choice always wins over the flavor default
		assert.Equal(t, llm.RetainWholeTurn,
			reasoningFor(config.Reasoning{Retain: "wholeTurn"}, mLocal).Retain)
	})
}

func TestWithCompactThreshold(t *testing.T) {
	t.Parallel()

	t.Run("undeclared_takes_the_setting", func(t *testing.T) {
		m := withCompactThreshold(llm.Model{ID: "bare"}, 0.7)
		assert.InDelta(t, 0.7, m.CompactThreshold, 1e-09)
	})

	t.Run("declared_threshold_survives", func(t *testing.T) {
		m := withCompactThreshold(llm.Model{ID: "declared", CompactThreshold: 0.5}, 0.7)
		assert.InDelta(t, 0.5, m.CompactThreshold, 1e-09)
	})

	t.Run("zero_setting_keeps_zero", func(t *testing.T) {
		m := withCompactThreshold(llm.Model{ID: "bare"}, 0)
		assert.Zero(t, m.CompactThreshold)
	})
}
