package app

import (
	"github.com/jentfoo/ajent/pkg/config"
	"github.com/jentfoo/ajent/pkg/llm"
)

// reasoningFor resolves a config reasoning block against m, falling back to
// the compiled-in defaults when a name is absent or unparsable. An absent
// retention policy takes the flavor's RetainDefault when one is declared.
func reasoningFor(r config.Reasoning, m llm.Model) llm.ReasoningConfig {
	lvl := llm.LevelMedium
	if l, ok := llm.ParseLevel(r.Level); ok && r.Level != "" {
		lvl = llm.ClampLevel(m, l)
	}
	retain := llm.RetainWholeTurn
	if p, ok := llm.ParseRetain(r.Retain); ok && r.Retain != "" {
		retain = p
	} else if m.Caps.RetainDefault != llm.RetainNone {
		retain = m.Caps.RetainDefault
	}
	return llm.ReasoningConfig{Level: lvl, Retain: retain, Hide: r.Hide, Budget: r.Budget}
}

// withCompactThreshold returns m carrying the compaction threshold when the
// model declares none of its own. Every registry-resolved model entering
// agent state passes through here, since the compactor and the context bar
// read the threshold from there and the registry carries only declared ones.
func withCompactThreshold(m llm.Model, threshold float64) llm.Model {
	if m.CompactThreshold == 0 {
		m.CompactThreshold = threshold
	}
	return m
}
