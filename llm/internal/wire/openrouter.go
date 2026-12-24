package wire

import (
	"encoding/json"
	"slices"

	"github.com/go-analyze/bulk"
	"github.com/jentfoo/ajent/llm"
	"github.com/jentfoo/ajent/llm/config"
)

// decorateOpenRouter adds the upstream routing preference and usage reporting that openrouter
// accepts beyond the shared dialect. The reasoning parameter is owned by applyThinking.
func decorateOpenRouter(routing *config.Routing) func(*compatRequest, llm.Request) {
	return func(body *compatRequest, req llm.Request) {
		body.Usage = &compatUsageOption{Include: true}
		if r := req.Model.Caps.OpenRouterRouting; len(r) > 0 {
			body.Provider = r // verbatim when configuration set it
		} else if routing != nil {
			body.Provider = compatRoutingFrom(routing)
		}
	}
}

// compatRoutingFrom converts a resolved routing onto its wire form, cloning the
// string-slice fields so later edits cannot alias the configuration. RawMessage
// fields are shared read-only. r must not be nil.
func compatRoutingFrom(r *config.Routing) *compatRouting {
	return &compatRouting{
		Order:               slices.Clone(r.Order),
		AllowFallbacks:      r.AllowFallbacks,
		DataCollection:      r.DataCollection,
		RequireParameters:   r.RequireParams,
		Only:                slices.Clone(r.Only),
		Ignore:              slices.Clone(r.Ignore),
		Zdr:                 r.Zdr,
		EnforceDistillable:  r.EnforceDistillable,
		Quantizations:       slices.Clone(r.Quantizations),
		Sort:                r.Sort,
		MaxPrice:            r.MaxPrice,
		PreferredThroughput: r.PreferredThroughput,
		PreferredLatency:    r.PreferredLatency,
	}
}

// openRouterExtra captures reasoning_details verbatim. Replaying it unchanged is
// the only way a model routed to anthropic keeps its thinking signatures.
func openRouterExtra(raw json.RawMessage, st *compatState) []llm.Event {
	var chunk struct {
		Choices []struct {
			Delta struct {
				ReasoningDetails json.RawMessage `json:"reasoning_details"`
			} `json:"delta"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(raw, &chunk); err != nil {
		return nil
	}
	for _, c := range chunk.Choices {
		if len(c.Delta.ReasoningDetails) > 0 {
			st.details = c.Delta.ReasoningDetails
		}
	}
	return nil
}

// openRouterModels is the GET /models response.
type openRouterModels struct {
	Data []struct {
		ID            string `json:"id"`
		Name          string `json:"name"`
		ContextLength int    `json:"context_length"`
		Architecture  struct {
			InputModalities []string `json:"input_modalities"`
		} `json:"architecture"`
		TopProvider struct {
			MaxCompletionTokens int `json:"max_completion_tokens"`
		} `json:"top_provider"`
		SupportedParameters []string `json:"supported_parameters"`
		// Reasoning rides only on models that take the parameter. Non-reasoning
		// models and the dynamic routers omit it, so absence says nothing.
		Reasoning *struct {
			SupportedEfforts []string `json:"supported_efforts"` // null accepts every gateway effort
			Mandatory        bool     `json:"mandatory"`         // effort none is rejected
		} `json:"reasoning"`
	} `json:"data"`
}

// parseOpenRouterModels turns the catalogue into model entries. Pricing fields
// in the response are deliberately dropped.
func parseOpenRouterModels(body []byte) ([]config.ModelConfig, error) {
	var wire openRouterModels
	if err := json.Unmarshal(body, &wire); err != nil {
		return nil, err
	}
	out := make([]config.ModelConfig, 0, len(wire.Data))
	for _, d := range wire.Data {
		m := config.ModelConfig{ID: d.ID, Name: d.Name}
		if d.ContextLength > 0 {
			m.ContextWindow = &d.ContextLength
		}
		if d.TopProvider.MaxCompletionTokens > 0 {
			m.MaxTokens = &d.TopProvider.MaxCompletionTokens
		}
		for _, mod := range d.Architecture.InputModalities {
			switch mod {
			case "text":
				m.Input = append(m.Input, llm.ModalityText)
			case "image":
				m.Input = append(m.Input, llm.ModalityImage)
			}
		}
		if slices.Contains(d.SupportedParameters, "reasoning") ||
			slices.Contains(d.SupportedParameters, "include_reasoning") {
			m.Reasoning = ptrOf(true)
		}
		if d.Reasoning != nil {
			// the catalogue names the efforts taken and a mandate: the same map a
			// models.json entry carries, so off resolves to the lowest depth without
			// a refused call
			m.LevelMap = levelMapForEfforts(d.Reasoning.SupportedEfforts)
			if d.Reasoning.Mandatory {
				if m.LevelMap == nil {
					m.LevelMap = make(map[llm.Level]*string, 1)
				}
				m.LevelMap[llm.LevelOff] = nil
			}
		}
		if slices.Contains(d.SupportedParameters, "tools") {
			m.Compat = &config.Compat{SupportsToolChoice: ptrOf(true)}
		}
		out = append(out, m)
	}
	return out, nil
}

// levelMapForEfforts declares which standard levels a list of gateway efforts
// covers: a listed level maps to its own name, an unlisted one to null, so the
// picker hides it and the clamp skips it. Off is left to the caller, since the
// catalogue carries it as a mandate flag rather than an effort. Empty is nil,
// because a null list accepts every effort and an omitted one says nothing.
func levelMapForEfforts(efforts []string) map[llm.Level]*string {
	if len(efforts) == 0 {
		return nil
	}
	supported := bulk.SliceToSet(efforts)
	out := make(map[llm.Level]*string, len(llm.AllLevels()))
	for _, l := range llm.AllLevels() {
		if l == llm.LevelOff {
			continue
		}
		if _, ok := supported[l.String()]; ok {
			out[l] = ptrOf(l.String())
		} else {
			out[l] = nil
		}
	}
	return out
}
