package config

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jentfoo/ajent/llm"
)

// fullFile carries values in every map, slice and pointer a clone must cover.
func fullFile() File {
	reasoning := true
	return File{
		DefaultModel: "local/m1",
		Providers: map[string]ProviderConfig{
			"local": {
				API:      llm.DialectOpenAICompletions,
				BaseURL:  "http://x/v1",
				APIKey:   "key",
				Headers:  map[string]string{"X-Base": "1"},
				Discover: boolPtr(true),
				Routing: &Routing{
					Order: []string{"a"}, AllowFallbacks: boolPtr(true),
					Sort: json.RawMessage(`"throughput"`),
				},
				Compat: &Compat{
					ThinkTags:         []string{"<think>", "</think>"},
					ExtraBody:         map[string]json.RawMessage{"eb": json.RawMessage(`[1]`)},
					OpenRouterRouting: json.RawMessage(`{"only":["a"]}`),
					RetainDefault:     retainPtr(llm.RetainAll),
					AllowedFallbackModels: []FallbackModel{
						{Provider: "anthropic", Model: "m2", Cost: json.RawMessage(`{"input":1}`)},
					},
				},
				Models: []ModelConfig{{
					ID: "m1", Aliases: []string{"writer"},
					Input:           []llm.Modality{llm.ModalityText},
					Reasoning:       &reasoning,
					ContextWindow:   intPtr(8000),
					LevelMap:        map[llm.Level]*string{llm.LevelHigh: strPtr("high")},
					ThinkingBudgets: map[llm.Level]int{llm.LevelHigh: 1000},
					Headers:         map[string]string{"X-Model": "1"},
					SamplingParams:  map[string]any{"top_k": 40},
					Compat: &Compat{
						ChatTemplateKwargs:   map[string]json.RawMessage{"k": json.RawMessage(`{"a":1}`)},
						VercelGatewayRouting: json.RawMessage(`{"order":["b"]}`),
					},
				}},
				ModelOverrides: map[string]ModelOverride{
					"m1": {Name: "Over", Headers: map[string]string{"X-Ov": "1"},
						Compat: &Compat{ExtraBody: map[string]json.RawMessage{"ov": json.RawMessage(`2`)}}},
				},
			},
		},
	}
}

func TestClone(t *testing.T) {
	t.Parallel()

	t.Run("provider_fields", func(t *testing.T) {
		f := fullFile()
		clone := f.Clone()

		// the clone is equal in value and independent in memory
		assert.Equal(t, f, clone)

		prov := clone.Providers["local"]
		prov.Headers["X-Base"] = "edited"
		prov.Discover = boolPtr(false)
		clone.Providers["local"] = prov
		clone.Providers["local"].Routing.Order[0] = "edited"
		clone.Providers["local"].Routing.Sort[0] = 'x'
		clone.Providers["local"].Compat.ThinkTags[0] = "edited"
		clone.Providers["local"].Compat.ExtraBody["eb"][0] = 'x'
		clone.Providers["local"].Compat.OpenRouterRouting[0] = 'x'
		clone.Providers["local"].Compat.AllowedFallbackModels[0].Model = "edited"
		clone.Providers["local"].Compat.AllowedFallbackModels[0].Cost[0] = 'x'
		clone.Providers["local"].ModelOverrides["m1"].Headers["X-Ov"] = "edited"

		src := f.Providers["local"]
		assert.Equal(t, "1", src.Headers["X-Base"])
		assert.True(t, *src.Discover)
		assert.Equal(t, []string{"a"}, src.Routing.Order)
		assert.JSONEq(t, `"throughput"`, string(src.Routing.Sort))
		assert.Equal(t, []string{"<think>", "</think>"}, src.Compat.ThinkTags)
		assert.JSONEq(t, `[1]`, string(src.Compat.ExtraBody["eb"]))
		assert.JSONEq(t, `{"only":["a"]}`, string(src.Compat.OpenRouterRouting))
		assert.Equal(t, FallbackModel{Provider: "anthropic", Model: "m2", Cost: json.RawMessage(`{"input":1}`)},
			src.Compat.AllowedFallbackModels[0])
		assert.Equal(t, "1", src.ModelOverrides["m1"].Headers["X-Ov"])
	})

	t.Run("model_fields", func(t *testing.T) {
		f := fullFile()
		clone := f.Clone()
		m := clone.Providers["local"].Models[0]
		m.Aliases[0] = "edited"
		m.Input[0] = "edited"
		*m.Reasoning = false
		*m.ContextWindow = 1
		*m.LevelMap[llm.LevelHigh] = "edited"
		m.ThinkingBudgets[llm.LevelHigh] = 0
		m.Headers["X-Model"] = "edited"
		m.SamplingParams["top_k"] = 1
		m.Compat.ChatTemplateKwargs["k"][0] = 'x'
		m.Compat.VercelGatewayRouting[0] = 'x'

		src := f.Providers["local"].Models[0]
		assert.Equal(t, []string{"writer"}, src.Aliases)
		assert.Equal(t, []llm.Modality{llm.ModalityText}, src.Input)
		assert.True(t, *src.Reasoning)
		assert.Equal(t, 8000, *src.ContextWindow)
		assert.Equal(t, "high", *src.LevelMap[llm.LevelHigh])
		assert.Equal(t, 1000, src.ThinkingBudgets[llm.LevelHigh])
		assert.Equal(t, "1", src.Headers["X-Model"])
		assert.Equal(t, 40, src.SamplingParams["top_k"])
		assert.JSONEq(t, `{"a":1}`, string(src.Compat.ChatTemplateKwargs["k"]))
		assert.JSONEq(t, `{"order":["b"]}`, string(src.Compat.VercelGatewayRouting))
	})

	t.Run("nil_stays_nil", func(t *testing.T) {
		f := File{Providers: map[string]ProviderConfig{
			"p": {Models: []ModelConfig{{ID: "m"}}},
		}}
		clone := f.Clone()
		assert.Nil(t, clone.Providers["p"].Headers)
		assert.Nil(t, clone.Providers["p"].Routing)
		assert.Nil(t, clone.Providers["p"].Compat)
		assert.Nil(t, clone.Providers["p"].Discover)
		m := clone.Providers["p"].Models[0]
		assert.Nil(t, m.Aliases)
		assert.Nil(t, m.Input)
		assert.Nil(t, m.Reasoning)
		assert.Nil(t, m.ContextWindow)
		assert.Nil(t, m.LevelMap)
		assert.Nil(t, m.ThinkingBudgets)
		assert.Nil(t, m.Headers)
		assert.Nil(t, m.SamplingParams)
		assert.Nil(t, m.Compat)

		// a nil models slice stays nil, not an empty one
		require.Len(t, clone.Providers["p"].Models, 1)
		empty := File{Providers: map[string]ProviderConfig{"p": {}}}.Clone()
		assert.Nil(t, empty.Providers["p"].Models)
		assert.Nil(t, File{}.Clone().Providers)
	})

	t.Run("compat_pointers", func(t *testing.T) {
		// writes through every pointer copy, timeout bounds included, must
		// never reach the source
		f := File{Providers: map[string]ProviderConfig{"p": {
			Timeouts: llm.Timeouts{Connect: durPtr(0), Total: durPtr(0)},
			Compat: &Compat{
				ThinkingFormat:           strPtr("baseten"),
				RetainDefault:            retainPtr(llm.RetainAll),
				SupportsUsageInStreaming: boolPtr(false),
				ThinkingTokenBudgetField: strPtr("budget"),
				RequiresReasoningReplay:  boolPtr(true),
				SessionAffinityFormat:    strPtr("openrouter"),
			},
		}}}
		clone := f.Clone()
		src := f.Providers["p"]
		got := clone.Providers["p"]
		*got.Timeouts.Connect = llm.Duration(5)
		*got.Timeouts.Total = llm.Duration(5)
		c := got.Compat
		*c.ThinkingFormat = "edited"
		*c.RetainDefault = llm.RetainNone
		*c.SupportsUsageInStreaming = true
		*c.ThinkingTokenBudgetField = "edited"
		*c.RequiresReasoningReplay = false
		*c.SessionAffinityFormat = "edited"

		assert.Zero(t, *src.Timeouts.Connect)
		assert.Zero(t, *src.Timeouts.Total)
		assert.Equal(t, "baseten", *src.Compat.ThinkingFormat)
		assert.Equal(t, llm.RetainAll, *src.Compat.RetainDefault)
		assert.False(t, *src.Compat.SupportsUsageInStreaming)
		assert.Equal(t, "budget", *src.Compat.ThinkingTokenBudgetField)
		assert.True(t, *src.Compat.RequiresReasoningReplay)
		assert.Equal(t, "openrouter", *src.Compat.SessionAffinityFormat)
	})
}

func boolPtr(b bool) *bool                           { return &b }
func durPtr(d time.Duration) *llm.Duration           { v := llm.Duration(d); return &v }
func intPtr(i int) *int                              { return &i }
func strPtr(s string) *string                        { return &s }
func retainPtr(r llm.RetainPolicy) *llm.RetainPolicy { return &r }
