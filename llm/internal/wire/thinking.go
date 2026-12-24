package wire

import (
	"encoding/json"
	"strconv"

	"github.com/jentfoo/ajent/llm"
)

const (
	// minAnswerTokens is the floor an output budget keeps for the answer, so a
	// capped reasoning phase never consumes the whole response.
	minAnswerTokens = 1024
)

// applyThinking writes reasoning onto body in the wire shape caps.Thinking
// expects: an effort level or budget when on, explicit off markers where the
// format carries them. The level arrives already resolved, so off here means
// the model can honor it. A configured ChatTemplateKwargs rides wherever it is
// set, directive or not.
func applyThinking(body *compatRequest, req llm.Request) {
	caps := req.Model.Caps
	lvl := llm.EffectiveLevel(req.Model, req.Reasoning.Level)

	// configured template additions are honoured under every thinking format,
	// so a consumer on an unnamed server stops routing them through ExtraBody.
	// qwen-chat-template merges its own below with the core keys winning; under
	// an unset level that switch never runs, so the merge happens here instead
	if caps.Thinking != llm.ThinkingQwenChatTemplate || lvl == llm.LevelUnset {
		if kw := chatTemplateValues(caps.ChatTemplateKwargs, caps, lvl); len(kw) > 0 {
			body.ChatTemplateKwarg = kw
		}
	}
	// baseten's args ride the same rule: configured values survive an unset level
	if caps.Thinking == llm.ThinkingBaseten && lvl == llm.LevelUnset {
		if vals := chatTemplateValues(caps.ChatTemplateArgs, caps, lvl); len(vals) > 0 {
			body.ChatTemplateArgs = vals
		}
	}

	// unset chose no depth: no effort, no off marker, no budget. The provider's
	// own default applies.
	if !caps.Reasoning || lvl == llm.LevelUnset {
		return
	}
	on := lvl != llm.LevelOff

	switch caps.Thinking {
	case llm.ThinkingZAI:
		if on {
			body.Thinking = compatThinking{Type: "enabled", ClearThinking: ptrOf(false)}
			setReasoningEffort(body, caps, lvl)
		} else {
			body.Thinking = compatThinking{Type: "disabled"}
		}
	case llm.ThinkingQwen:
		if on {
			body.EnableThinking = ptrOf(true)
			setReasoningEffort(body, caps, lvl)
		} else {
			body.EnableThinking = ptrOf(false)
		}
	case llm.ThinkingQwenChatTemplate:
		// the two core keys carry the level. Configured kwargs add on top without
		// overriding them so a user cannot break the toggle.
		kw := map[string]any{"enable_thinking": on, "preserve_thinking": true}
		for k, v := range chatTemplateValues(caps.ChatTemplateKwargs, caps, lvl) {
			if _, core := kw[k]; !core {
				kw[k] = v
			}
		}
		body.ChatTemplateKwarg = kw
	case llm.ThinkingChatTemplate:
		// configured kwargs already merged above
	case llm.ThinkingBaseten:
		if vals := chatTemplateValues(caps.ChatTemplateArgs, caps, lvl); len(vals) > 0 {
			body.ChatTemplateArgs = vals
		}
		// baseten is the one format that sends effort while thinking is off
		if on {
			setReasoningEffort(body, caps, lvl)
		} else if e, ok := offValue(caps, ""); ok && caps.SupportsReasoningEffort {
			body.ReasoningEffort = &e
		}
	case llm.ThinkingDeepSeek:
		if on {
			body.Thinking = compatThinking{Type: "enabled"}
			setReasoningEffort(body, caps, lvl)
		} else {
			body.Thinking = compatThinking{Type: "disabled"}
		}
	case llm.ThinkingOpenRouter:
		if on {
			if req.Reasoning.Budget > 0 {
				body.Reasoning = &compatReasoning{MaxTokens: req.Reasoning.Budget}
			} else if e, ok := levelValue(caps, lvl); ok {
				body.Reasoning = &compatReasoning{Effort: &e}
			}
		} else if e, ok := offValue(caps, llm.ValueNone); ok {
			body.Reasoning = &compatReasoning{Effort: &e}
		}
	case llm.ThinkingAntLing:
		// ant-ling sends effort only when the map holds a non-null string
		if on {
			if v, ok := caps.LevelMap[lvl]; ok && v != nil {
				body.Reasoning = &compatReasoning{Effort: ptrOf(*v)}
			}
		}
	case llm.ThinkingTogether:
		if on {
			body.Reasoning = &compatReasoning{Enabled: ptrOf(true)}
			setReasoningEffort(body, caps, lvl)
		} else {
			body.Reasoning = &compatReasoning{Enabled: ptrOf(false)}
		}
	case llm.ThinkingStringThinking:
		if on {
			if e, ok := levelValue(caps, lvl); ok {
				body.Thinking = e
			}
		} else if e, ok := offValue(caps, llm.ValueNone); ok {
			body.Thinking = e
		}
	default: // none, openai, think-tags and anthropic all use top-level reasoning_effort
		if on {
			setReasoningEffort(body, caps, lvl)
		} else if e, ok := offValue(caps, ""); ok && caps.SupportsReasoningEffort {
			body.ReasoningEffort = &e
		}
	}

	applyThinkingTokenBudget(body, req, lvl, on)
}

// setReasoningEffort writes the top-level reasoning_effort for l, resolved
// through caps.LevelMap with the level name as fallback. No-op unless the model
// declares SupportsReasoningEffort.
func setReasoningEffort(body *compatRequest, caps llm.Capabilities, l llm.Level) {
	if !caps.SupportsReasoningEffort {
		return
	}
	e, ok := levelValue(caps, l)
	if !ok || e == "" {
		return
	}
	body.ReasoningEffort = &e
}

// applyThinkingTokenBudget caps the reasoning phase under
// caps.ThinkingBudgetField, keeping minAnswerTokens for the reply. The ceiling
// is model-fixed rather than the live request cap, so the budget cannot drift
// and bust the engine's prefix cache. Independent of thinking format: any
// chat-completions model may be served by vLLM.
func applyThinkingTokenBudget(body *compatRequest, req llm.Request, lvl llm.Level, on bool) {
	field := req.Model.Caps.ThinkingBudgetField
	if !on || field == "" {
		return
	}
	budget := min(req.Model.Caps.Budgets[lvl],
		max(0, llm.MaxOutputFor(req.Model, 0)-minAnswerTokens))
	if budget > 0 {
		if body.extra == nil { // records one configuration named body key
			body.extra = make(map[string]json.RawMessage, 1)
		}
		body.extra[field] = json.RawMessage(strconv.Itoa(budget))
	}
}

// chatTemplateValues resolves configured template additions onto the kwargs a
// provider expects. Literal scalars pass through, and every object that is not
// $var:"thinking.enabled" routes through the reasoning effort map.
// omitWhenOff drops an object while reasoning is off. It returns nil when nothing survives.
func chatTemplateValues(vals map[string]json.RawMessage, caps llm.Capabilities, l llm.Level) map[string]any {
	if len(vals) == 0 {
		return nil
	}
	on := l != llm.LevelOff // unset counts as not off, so a configured object stays
	out := make(map[string]any, len(vals))
	for k, raw := range vals {
		var obj struct {
			Var         string `json:"$var"`
			OmitWhenOff *bool  `json:"omitWhenOff"`
		}
		if err := json.Unmarshal(raw, &obj); err != nil {
			out[k] = raw // not an object: pass through verbatim
			continue
		}
		if obj.OmitWhenOff != nil && *obj.OmitWhenOff && !on {
			continue
		}
		var value any = on
		if obj.Var != "thinking.enabled" {
			// on resolves through the level map with the bare level as fallback,
			// off only when an explicit off entry exists; unset names no effort,
			// so its object drops rather than sending the word "default"
			var e string
			var ok bool
			switch l {
			case llm.LevelOff:
				e, ok = offValue(caps, "")
			case llm.LevelUnset:
			default:
				e, ok = levelValue(caps, l)
			}
			if !ok {
				continue // unresolved effort is dropped
			}
			value = e
		}
		out[k] = value
	}
	return out
}

// levelValue maps a non-off level onto the provider's effort value. An absent map
// key sends the level name itself, and an explicit null reports unsupported.
func levelValue(caps llm.Capabilities, l llm.Level) (string, bool) {
	if v, ok := caps.LevelMap[l]; ok {
		if v == nil {
			return "", false
		}
		return *v, true
	}
	return l.String(), true
}

// offValue maps the off level onto a provider value. An absent key uses def,
// while an explicit null reports that thinking cannot be turned off.
func offValue(caps llm.Capabilities, def string) (string, bool) {
	if v, ok := caps.LevelMap[llm.LevelOff]; ok {
		if v == nil {
			return "", false
		}
		return *v, true
	}
	return def, def != ""
}

// reasoningOn reports whether a requested level resolves to reasoning enabled,
// clamped and gated on the capability. Unset reads as on, and off counts as on
// for a model that cannot disable it (EffectiveLevel raised it).
func reasoningOn(m llm.Model, l llm.Level) bool {
	return m.Caps.Reasoning && llm.EffectiveLevel(m, l) != llm.LevelOff
}
