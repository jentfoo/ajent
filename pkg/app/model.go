package app

import (
	"github.com/jentfoo/ajent/llm"
	"github.com/jentfoo/ajent/pkg/config"
	"github.com/jentfoo/ajent/pkg/tokens"
)

// reasoningFor resolves a config reasoning block against m. Unset or unparsable
// names fall back to the compiled-in defaults, and the module's "default" level
// (no directive) counts as unset because ajent always sends one. An absent
// retention policy takes the flavor's RetainDefault when one is declared.
func reasoningFor(r config.Reasoning, m llm.Model) llm.ReasoningConfig {
	lvl := llm.LevelMedium
	if l, ok := llm.ParseLevel(r.Level); ok && r.Level != "" && l != llm.LevelUnset {
		lvl = llm.ClampLevel(m, l)
	}
	retain := llm.RetainWholeTurn
	if p, ok := llm.ParseRetain(r.Retain); ok && r.Retain != "" {
		retain = p
	} else if m.Caps.RetainDefault != llm.RetainUnset {
		retain = m.Caps.RetainDefault
	}
	return llm.ReasoningConfig{Level: lvl, Retain: retain, Budget: r.Budget}
}

// compactFor resolves the token count where automatic compaction fires for m: the
// per-model value declared in models.json when present, else def (the
// configured default). Zero on an unknown window, which never triggers.
func compactFor(thresholds config.ModelThresholds, def float64, m llm.Model) int {
	if at, ok := thresholds[m.Key()]; ok {
		return tokens.CompactAt(m.ContextWindow, at)
	}
	return tokens.CompactAt(m.ContextWindow, def)
}

// compactionDefault reads the configured trigger default. A nil set reads as
// unset, so tests can build states without config.
func compactionDefault(set *config.Set) float64 {
	if set == nil {
		return 0
	}
	return set.Settings().Compaction.Threshold
}
