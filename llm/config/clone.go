package config

import (
	"encoding/json"
	"maps"
	"reflect"
	"slices"

	"github.com/jentfoo/ajent/llm"
)

// Clone returns a deep copy of f, so a caller may edit the copy without
// touching the registry's view or the file it was decoded from. Nil maps,
// slices and pointers stay nil.
func (f File) Clone() File {
	out := f
	if f.Providers == nil {
		return out
	}
	out.Providers = make(map[string]ProviderConfig, len(f.Providers))
	for name, cfg := range f.Providers {
		out.Providers[name] = cfg.Clone()
	}
	return out
}

// Clone returns a deep copy of c. The copy is safe to hand back to a harness
// that marshals it to disk, which is why the registry never hands out its own
// maps.
func (c ProviderConfig) Clone() ProviderConfig {
	out := c
	out.Headers = maps.Clone(c.Headers)
	out.Discover = clonePtr(c.Discover)
	clonePtrFields(&out.Timeouts)
	if c.Routing != nil {
		out.Routing = c.Routing.clone()
	}
	out.Compat = c.Compat.clone()
	if c.Models != nil {
		out.Models = make([]ModelConfig, len(c.Models))
		for i, m := range c.Models {
			out.Models[i] = m.Clone()
		}
	}
	if c.ModelOverrides != nil {
		out.ModelOverrides = make(map[string]ModelOverride, len(c.ModelOverrides))
		for id, ov := range c.ModelOverrides {
			ov.Reasoning = clonePtr(ov.Reasoning)
			ov.Compat = ov.Compat.clone()
			ov.Headers = maps.Clone(ov.Headers)
			ov.Input = slices.Clone(ov.Input)
			ov.ContextWindow = clonePtr(ov.ContextWindow)
			ov.MaxTokens = clonePtr(ov.MaxTokens)
			ov.LevelMap = cloneLevelMap(ov.LevelMap)
			ov.SamplingParams = maps.Clone(ov.SamplingParams)
			out.ModelOverrides[id] = ov
		}
	}
	return out
}

// Clone returns a deep copy of m. Pointer scalar fields copy their targets, so
// an in-place edit of the copy never reaches the source.
func (m ModelConfig) Clone() ModelConfig {
	out := m
	out.Aliases = slices.Clone(m.Aliases)
	out.Input = slices.Clone(m.Input)
	out.Reasoning = clonePtr(m.Reasoning)
	out.ContextWindow = clonePtr(m.ContextWindow)
	out.MaxTokens = clonePtr(m.MaxTokens)
	out.ContextReserve = clonePtr(m.ContextReserve)
	out.Compat = m.Compat.clone()
	out.LevelMap = cloneLevelMap(m.LevelMap)
	out.ThinkingBudgets = maps.Clone(m.ThinkingBudgets)
	out.Headers = maps.Clone(m.Headers)
	out.SamplingParams = maps.Clone(m.SamplingParams)
	return out
}

// clone returns a deep copy of c: pointer scalars, slices and the raw-JSON maps
// all copy their contents, so an edit through the copy cannot reach the source.
// Nil stays nil. Pointer scalars go through reflection, so a scalar field added
// to Compat later rides along without this being edited.
func (c *Compat) clone() *Compat {
	if c == nil {
		return nil
	}
	out := *c
	out.ThinkTags = slices.Clone(c.ThinkTags)
	out.AllowedFallbackModels = slices.Clone(c.AllowedFallbackModels)
	for i, f := range out.AllowedFallbackModels {
		out.AllowedFallbackModels[i].Cost = slices.Clone(f.Cost)
	}
	out.ChatTemplateKwargs = cloneRawMap(c.ChatTemplateKwargs)
	out.ChatTemplateArgs = cloneRawMap(c.ChatTemplateArgs)
	out.OpenRouterRouting = slices.Clone(c.OpenRouterRouting)
	out.VercelGatewayRouting = slices.Clone(c.VercelGatewayRouting)
	out.ExtraBody = cloneRawMap(c.ExtraBody)
	clonePtrFields(&out)
	return &out
}

func (r *Routing) clone() *Routing {
	if r == nil {
		return nil
	}
	out := *r
	out.Order = slices.Clone(r.Order)
	out.AllowFallbacks = clonePtr(r.AllowFallbacks)
	out.RequireParams = clonePtr(r.RequireParams)
	out.Only = slices.Clone(r.Only)
	out.Ignore = slices.Clone(r.Ignore)
	out.Zdr = clonePtr(r.Zdr)
	out.EnforceDistillable = clonePtr(r.EnforceDistillable)
	out.Quantizations = slices.Clone(r.Quantizations)
	out.Sort = slices.Clone(r.Sort)
	out.MaxPrice = slices.Clone(r.MaxPrice)
	out.PreferredThroughput = slices.Clone(r.PreferredThroughput)
	out.PreferredLatency = slices.Clone(r.PreferredLatency)
	return &out
}

// cloneRawMap deep copies a map whose values are raw JSON bytes, so an edit of
// one value's bytes cannot reach the other side.
func cloneRawMap(m map[string]json.RawMessage) map[string]json.RawMessage {
	if m == nil {
		return nil
	}
	out := make(map[string]json.RawMessage, len(m))
	for k, v := range m {
		out[k] = slices.Clone(v)
	}
	return out
}

// cloneLevelMap copies the effort pointers' targets, so an in-place edit stays
// local rather than just a map insertion.
func cloneLevelMap(m map[llm.Level]*string) map[llm.Level]*string {
	if m == nil {
		return nil
	}
	out := make(map[llm.Level]*string, len(m))
	for k, v := range m {
		out[k] = clonePtr(v)
	}
	return out
}

// clonePtrFields copies the target of every non-nil pointer field on the struct
// v points to, leaving every other field alone.
func clonePtrFields(v any) {
	rv := reflect.ValueOf(v).Elem()
	for i := range rv.NumField() {
		f := rv.Field(i)
		if f.Kind() != reflect.Pointer || f.IsNil() {
			continue
		}
		n := reflect.New(f.Type().Elem())
		n.Elem().Set(f.Elem())
		f.Set(n)
	}
}

func clonePtr[T any](p *T) *T {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}
