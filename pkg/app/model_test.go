package app

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/jentfoo/ajent/pkg/config"
	"github.com/jentfoo/ajent/sdk/llm"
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
}

func TestWithCompactThreshold(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		model     llm.Model
		threshold float64
		want      float64
	}{
		{"undeclared_takes_the_setting", llm.Model{ID: "bare"}, 0.7, 0.7},
		{"declared_threshold_survives", llm.Model{ID: "declared", CompactThreshold: 0.5}, 0.7, 0.5},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.InDelta(t, tc.want, withCompactThreshold(tc.model, tc.threshold).CompactThreshold, 1e-09)
		})
	}
}
