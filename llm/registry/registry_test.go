package registry

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jentfoo/ajent/llm"
	"github.com/jentfoo/ajent/llm/config"
)

func ptr[T any](v T) *T { return &v }

// testFile is two providers with declared models, for resolution tests.
func testFile() config.File {
	return config.File{
		Providers: map[string]config.ProviderConfig{
			"anthropic": {
				APIKeyEnv: "ANTHROPIC_API_KEY",
				Models: []config.ModelConfig{
					{ID: "claude-opus-4-5", Name: "Claude Opus 4.5", Aliases: []string{"opus"},
						ContextWindow: ptr(200000), MaxTokens: ptr(64000)},
					{ID: "claude-sonnet-4-5", Name: "Claude Sonnet 4.5", Aliases: []string{"sonnet"},
						ContextWindow: ptr(200000), MaxTokens: ptr(64000)},
				},
			},
			"lmstudio": {
				Models: []config.ModelConfig{
					{ID: "qwen3.6-27b-mtp", Name: "Qwen 3.6 27B", ContextWindow: ptr(200000)},
				},
			},
		},
	}
}

func TestNewRegistry(t *testing.T) {
	t.Parallel()

	t.Run("unknown_flavor_names_the_one_that_won", func(t *testing.T) {
		// the provider key still names a known flavor, so "generic" would be a lie
		f := config.File{Providers: map[string]config.ProviderConfig{
			"lmstudio": {Flavor: llm.FlavorUnknown, Models: []config.ModelConfig{{ID: "m1"}}},
		}}
		r, warnings := NewRegistry(f, nil, RegistryOptions{})
		require.Len(t, warnings, 1)
		assert.Contains(t, warnings[0].Message, "unknown flavor ignored, using lmstudio")

		m, err := r.Resolve("lmstudio/m1")
		require.NoError(t, err)
		assert.Equal(t, flavorDefaults[llm.FlavorLMStudio].baseURL, m.BaseURL)
	})

	t.Run("unknown_flavor_falls_back_to_generic", func(t *testing.T) {
		f := config.File{Providers: map[string]config.ProviderConfig{
			"proxy": {Flavor: llm.FlavorUnknown, BaseURL: "http://x/v1", Models: []config.ModelConfig{{ID: "m1"}}},
		}}
		_, warnings := NewRegistry(f, nil, RegistryOptions{})
		require.Len(t, warnings, 1)
		assert.Contains(t, warnings[0].Message, "unknown flavor ignored, using generic")
	})

	t.Run("unknown_discover_add_admits_nothing", func(t *testing.T) {
		f := config.File{Providers: map[string]config.ProviderConfig{
			"p": {Flavor: llm.FlavorGeneric, BaseURL: "http://x/v1",
				DiscoverAdd: config.DiscoverAddAll, Models: []config.ModelConfig{{ID: "a"}}},
		}}
		cache := map[string]config.CacheEntry{"p": {Models: []config.ModelConfig{{ID: "a", Loaded: true}, {ID: "b"}}}}
		r, warnings := NewRegistry(f, cache, RegistryOptions{})
		assert.Empty(t, warnings)

		models := r.Models()
		require.Len(t, models, 2) // the declaration plus the addition
		assert.Equal(t, "p/b", models[1].Key())
	})

	t.Run("unknown_discover_add_warns_and_stays_off", func(t *testing.T) {
		f := config.File{Providers: map[string]config.ProviderConfig{
			"p": {Flavor: llm.FlavorGeneric, BaseURL: "http://x/v1",
				DiscoverAdd: config.DiscoverAdd("resident"), Models: []config.ModelConfig{{ID: "a"}}},
		}}
		cache := map[string]config.CacheEntry{"p": {Models: []config.ModelConfig{{ID: "a", Loaded: true}, {ID: "b"}}}}
		r, warnings := NewRegistry(f, cache, RegistryOptions{})
		require.Len(t, warnings, 1)
		assert.Contains(t, warnings[0].Message, `unknown discoverAdd "resident"`)

		require.Len(t, r.Models(), 1) // the declaration alone
	})

	// both fields ride documented seams and must not warn
	t.Run("fallback_and_prompt_cache_fields_do_not_warn", func(t *testing.T) {
		f := config.File{Providers: map[string]config.ProviderConfig{
			"openai": {Models: []config.ModelConfig{{ID: "gpt-5.2",
				Compat: &config.Compat{MaxTokensField: ptr(llm.FieldMaxCompletion), SupportsExplicitPromptCache: ptr(true)}}}},
			"proxy": {BaseURL: "http://x/v1", Models: []config.ModelConfig{{ID: "m1",
				Compat: &config.Compat{SupportsExplicitPromptCache: ptr(true)}}}},
		}}
		_, warnings := NewRegistry(f, nil, RegistryOptions{})
		assert.Empty(t, warnings)
	})

	t.Run("sorts_by_provider_then_id", func(t *testing.T) {
		r, warnings := NewRegistry(testFile(), nil, RegistryOptions{})
		assert.Empty(t, warnings)

		models := r.Models()
		keys := make([]string, len(models))
		for i, m := range models {
			keys[i] = m.Key()
		}
		assert.Equal(t, []string{
			"anthropic/claude-opus-4-5",
			"anthropic/claude-sonnet-4-5",
			"lmstudio/qwen3.6-27b-mtp",
		}, keys)
	})

	t.Run("first_model_is_active_without_a_default", func(t *testing.T) {
		r, _ := NewRegistry(testFile(), nil, RegistryOptions{})
		assert.Equal(t, "anthropic/claude-opus-4-5", r.Active().Key())
	})

	t.Run("default_model_is_honoured", func(t *testing.T) {
		f := testFile()
		f.DefaultModel = "sonnet"
		r, warnings := NewRegistry(f, nil, RegistryOptions{})
		assert.Empty(t, warnings)
		assert.Equal(t, "anthropic/claude-sonnet-4-5", r.Active().Key())
	})

	t.Run("unknown_default_model_warns", func(t *testing.T) {
		f := testFile()
		f.DefaultModel = "nonexistent"
		_, warnings := NewRegistry(f, nil, RegistryOptions{})
		require.NotEmpty(t, warnings)
		assert.Contains(t, warnings[0].Message, "nonexistent")
	})

	t.Run("disabled_provider_is_skipped", func(t *testing.T) {
		f := testFile()
		e := f.Providers["lmstudio"]
		e.Disabled = true
		f.Providers["lmstudio"] = e

		r, _ := NewRegistry(f, nil, RegistryOptions{})
		assert.Len(t, r.Models(), 2)
		assert.Equal(t, []string{"anthropic"}, r.ProviderNames())
	})

	t.Run("provider_with_no_models_warns", func(t *testing.T) {
		f := config.File{Providers: map[string]config.ProviderConfig{"openrouter": {}}}
		r, warnings := NewRegistry(f, nil, RegistryOptions{})
		assert.Empty(t, r.Models())
		require.Len(t, warnings, 1)
		assert.Contains(t, warnings[0].Message, "openrouter")
	})

	t.Run("blank_declared_id_is_skipped", func(t *testing.T) {
		f := config.File{Providers: map[string]config.ProviderConfig{
			"p": {Models: []config.ModelConfig{{ID: ""}, {ID: "real"}}},
		}}
		r, warnings := NewRegistry(f, nil, RegistryOptions{})
		require.Len(t, r.Models(), 1)
		assert.Equal(t, "p/real", r.Models()[0].Key())
		// the junk entry sorts first and must not block first-model activation
		assert.Equal(t, "p/real", r.Active().Key())
		require.Len(t, warnings, 1)
		assert.Contains(t, warnings[0].Message, "empty model id")
	})

	t.Run("flavor_defaults_from_the_provider_key", func(t *testing.T) {
		r, _ := NewRegistry(testFile(), nil, RegistryOptions{})
		m, err := r.Resolve("opus")
		require.NoError(t, err)

		_, flavor, ok := r.ProviderConfigFor(m)
		require.True(t, ok)
		assert.Equal(t, llm.FlavorAnthropic, flavor)
		assert.True(t, m.Caps.Reasoning)
		assert.Equal(t, llm.ThinkingAnthropic, m.Caps.Thinking)
		assert.True(t, m.Caps.ReasoningReplay)
	})

	t.Run("unknown_provider_key_is_generic", func(t *testing.T) {
		f := config.File{Providers: map[string]config.ProviderConfig{
			"myproxy": {Models: []config.ModelConfig{{ID: "m1"}}},
		}}
		r, _ := NewRegistry(f, nil, RegistryOptions{})
		m, err := r.Resolve("m1")
		require.NoError(t, err)

		_, flavor, _ := r.ProviderConfigFor(m)
		assert.Equal(t, llm.FlavorGeneric, flavor)
	})

	t.Run("explicit_flavor_overrides_the_key", func(t *testing.T) {
		f := config.File{Providers: map[string]config.ProviderConfig{
			"myproxy": {Flavor: llm.FlavorLMStudio, Models: []config.ModelConfig{{ID: "m1"}}},
		}}
		r, _ := NewRegistry(f, nil, RegistryOptions{})
		m, _ := r.Resolve("m1")

		_, flavor, _ := r.ProviderConfigFor(m)
		assert.Equal(t, llm.FlavorLMStudio, flavor)
		assert.Equal(t, llm.ThinkingThinkTags, m.Caps.Thinking)
	})
}

func TestRegistryResolve(t *testing.T) {
	t.Parallel()

	r, _ := NewRegistry(testFile(), nil, RegistryOptions{})

	tests := []struct {
		name     string
		query    string
		expected string
	}{
		{"by_alias", "opus", "anthropic/claude-opus-4-5"},
		{"alias_case_insensitive", "OPUS", "anthropic/claude-opus-4-5"},
		{"by_provider_and_id", "anthropic/claude-sonnet-4-5", "anthropic/claude-sonnet-4-5"},
		{"by_bare_id", "claude-sonnet-4-5", "anthropic/claude-sonnet-4-5"},
		{"by_unique_suffix", "sonnet-4-5", "anthropic/claude-sonnet-4-5"},
		{"by_key_substring", "lmstudio/qwen", "lmstudio/qwen3.6-27b-mtp"},
		{"by_name_substring", "Qwen 3.6", "lmstudio/qwen3.6-27b-mtp"},
		{"trims_whitespace", "  opus  ", "anthropic/claude-opus-4-5"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := r.Resolve(tc.query)
			require.NoError(t, err)
			assert.Equal(t, tc.expected, got.Key())
		})
	}

	t.Run("unknown_name", func(t *testing.T) {
		_, err := r.Resolve("gpt-5")
		assert.ErrorIs(t, err, llm.ErrUnknownModel)
	})

	t.Run("empty_name", func(t *testing.T) {
		_, err := r.Resolve("")
		assert.ErrorIs(t, err, llm.ErrUnknownModel)
	})

	t.Run("ambiguous_names_the_candidates", func(t *testing.T) {
		_, err := r.Resolve("claude")

		var ae *llm.ErrAmbiguousModel
		require.ErrorAs(t, err, &ae)
		assert.ElementsMatch(t,
			[]string{"anthropic/claude-opus-4-5", "anthropic/claude-sonnet-4-5"}, ae.Candidates)
	})
}

func TestRegistryDuplicateAlias(t *testing.T) {
	t.Parallel()

	f := config.File{Providers: map[string]config.ProviderConfig{
		"anthropic": {Models: []config.ModelConfig{
			{ID: "claude-opus-4-5", Aliases: []string{"opus"}},
			{ID: "some/other-model", Name: "Other Opus", Aliases: []string{"OPUS", "other"}},
		}},
	}}
	r, warnings := NewRegistry(f, nil, RegistryOptions{})

	t.Run("build_warns_on_the_collision", func(t *testing.T) {
		require.Len(t, warnings, 1)
		assert.Contains(t, warnings[0].Message, "alias \"opus\" is claimed by both")
	})

	t.Run("resolve_reports_ambiguity_not_a_pick", func(t *testing.T) {
		_, err := r.Resolve("OPUS")

		var ae *llm.ErrAmbiguousModel
		require.ErrorAs(t, err, &ae)
		assert.ElementsMatch(t,
			[]string{"anthropic/claude-opus-4-5", "anthropic/some/other-model"}, ae.Candidates)
	})

	t.Run("a_non_colliding_alias_still_resolves", func(t *testing.T) {
		got, err := r.Resolve("other")
		require.NoError(t, err)
		assert.Equal(t, "anthropic/some/other-model", got.Key())
	})
}

func TestRegistryDuplicateModelID(t *testing.T) {
	t.Parallel()

	f := config.File{Providers: map[string]config.ProviderConfig{
		"anthropic": {Models: []config.ModelConfig{
			{ID: "claude-opus-4-5", ContextWindow: ptr(200000)},
			{ID: "claude-opus-4-5", ContextWindow: ptr(1000)},
		}},
	}}
	r, warnings := NewRegistry(f, nil, RegistryOptions{})

	t.Run("build_warns_on_the_duplicate", func(t *testing.T) {
		require.Len(t, warnings, 1)
		assert.Contains(t, warnings[0].Message, "claude-opus-4-5 is listed more than once")
	})

	t.Run("provider_id_still_resolves", func(t *testing.T) {
		m, err := r.Resolve("anthropic/claude-opus-4-5")
		require.NoError(t, err)
		assert.Equal(t, "anthropic/claude-opus-4-5", m.Key())
	})

	t.Run("bare_id_names_both_candidates", func(t *testing.T) {
		_, err := r.Resolve("claude-opus-4-5")

		var ae *llm.ErrAmbiguousModel
		require.ErrorAs(t, err, &ae)
		assert.Len(t, ae.Candidates, 2)
	})

	t.Run("one_warning_for_three_entries", func(t *testing.T) {
		f := config.File{Providers: map[string]config.ProviderConfig{
			"p": {Models: []config.ModelConfig{{ID: "x"}, {ID: "x"}, {ID: "x"}}},
		}}
		_, warnings := NewRegistry(f, nil, RegistryOptions{})
		require.Len(t, warnings, 1)
	})

	t.Run("case_insensitive_ids_collide", func(t *testing.T) {
		f := config.File{Providers: map[string]config.ProviderConfig{
			"p": {Models: []config.ModelConfig{{ID: "M1"}, {ID: "m1"}}},
		}}
		reg, warnings := NewRegistry(f, nil, RegistryOptions{})
		require.Len(t, warnings, 1)

		// the byte-larger id sorts last and wins byKey
		m, err := reg.Resolve("p/M1")
		require.NoError(t, err)
		assert.Equal(t, "m1", m.ID)
	})
}

func TestMergeModels(t *testing.T) {
	t.Parallel()

	declared := []config.ModelConfig{{ID: "a", ContextWindow: ptr(1000)}, {ID: "b"}}
	discovered := []config.ModelConfig{
		{ID: "a", Name: "Discovered A", ContextWindow: ptr(9999)},
		{ID: "b", Name: "Discovered B", ContextWindow: ptr(2000)},
		{ID: "c", Name: "Discovered C"},
	}

	t.Run("declared_list_is_the_whole_list", func(t *testing.T) {
		got, _ := mergeModels(declared, discovered, nil, config.DiscoverAddNone)
		require.Len(t, got, 2) // "c" is not added
		assert.Equal(t, "a", got[0].ID)
		assert.Equal(t, "b", got[1].ID)
	})

	t.Run("declared_fields_win", func(t *testing.T) {
		got, _ := mergeModels(declared, discovered, nil, config.DiscoverAddNone)
		require.NotNil(t, got[0].ContextWindow)
		assert.Equal(t, 1000, *got[0].ContextWindow)
	})

	t.Run("discovery_fills_unset_fields", func(t *testing.T) {
		got, _ := mergeModels(declared, discovered, nil, config.DiscoverAddNone)
		assert.Equal(t, "Discovered A", got[0].Name)
		require.NotNil(t, got[1].ContextWindow)
		assert.Equal(t, 2000, *got[1].ContextWindow) // the real loaded window
	})

	t.Run("thinking_budgets_fill_from_discovery", func(t *testing.T) {
		d := []config.ModelConfig{{ID: "b"}}
		disc := []config.ModelConfig{{ID: "b", ThinkingBudgets: map[llm.Level]int{llm.LevelHigh: 7777}}}
		got, _ := mergeModels(d, disc, nil, config.DiscoverAddNone)
		assert.Equal(t, 7777, got[0].ThinkingBudgets[llm.LevelHigh])
	})

	t.Run("discovery_fills_the_endpoint", func(t *testing.T) {
		// a gateway listing per-model endpoints supplies the ones a bare
		// declaration left unset, like any other field
		d := []config.ModelConfig{{ID: "a"}}
		disc := []config.ModelConfig{{ID: "a", API: llm.DialectAnthropic, BaseURL: "https://h/anthropic"}}
		got, _ := mergeModels(d, disc, nil, config.DiscoverAddNone)
		assert.Equal(t, llm.DialectAnthropic, got[0].API)
		assert.Equal(t, "https://h/anthropic", got[0].BaseURL)
	})

	t.Run("discovery_supplies_everything_when_nothing_declared", func(t *testing.T) {
		got, _ := mergeModels(nil, discovered, nil, config.DiscoverAddNone)
		assert.Len(t, got, 3)
	})

	t.Run("declared_only", func(t *testing.T) {
		got, _ := mergeModels(declared, nil, nil, config.DiscoverAddNone)
		assert.Len(t, got, 2)
	})

	t.Run("both_empty", func(t *testing.T) {
		got, _ := mergeModels(nil, nil, nil, config.DiscoverAddNone)
		assert.Empty(t, got)
	})

	t.Run("override_adjusts_a_discovered_entry", func(t *testing.T) {
		got, w := mergeModels(nil, discovered,
			map[string]config.ModelOverride{"c": {Name: "Renamed C", ContextWindow: ptr(4096)}}, config.DiscoverAddNone)
		require.Len(t, got, 3)
		assert.Empty(t, w)
		assert.Equal(t, "Renamed C", got[2].Name)
		require.NotNil(t, got[2].ContextWindow)
		assert.Equal(t, 4096, *got[2].ContextWindow)
	})

	t.Run("override_never_adds_a_model", func(t *testing.T) {
		got, w := mergeModels(nil, discovered, map[string]config.ModelOverride{"nope": {Name: "X"}}, config.DiscoverAddNone)
		assert.Len(t, got, 3)
		assert.Empty(t, w) // an id discovery has not returned yet is not a mistake
	})

	t.Run("override_on_an_excluded_id_warns", func(t *testing.T) {
		// "c" is discovered but the declared list is the whole list, so the
		// override is inert, and silence here would look like it applied
		_, w := mergeModels(declared, discovered, map[string]config.ModelOverride{"c": {Name: "X"}}, config.DiscoverAddNone)
		require.Len(t, w, 1)
		assert.Contains(t, w[0].Message, `modelOverrides "c" is not in models`)
	})

	t.Run("override_on_a_declared_id_warns", func(t *testing.T) {
		got, w := mergeModels(declared, discovered, map[string]config.ModelOverride{"a": {Name: "X"}}, config.DiscoverAddNone)
		require.Len(t, w, 1)
		assert.Contains(t, w[0].Message, `modelOverrides "a"`)
		assert.Equal(t, "Discovered A", got[0].Name) // the declaration still wins
	})

	t.Run("discover_add_all_appends_undeclared", func(t *testing.T) {
		got, w := mergeModels(declared, discovered, nil, config.DiscoverAddAll)
		assert.Empty(t, w)
		require.Len(t, got, 3)
		assert.Equal(t, "c", got[2].ID)
	})

	t.Run("discover_add_loaded_skips_unloaded", func(t *testing.T) {
		disc := []config.ModelConfig{{ID: "a"}, {ID: "c", Loaded: true}, {ID: "d"}}
		got, _ := mergeModels(declared, disc, nil, config.DiscoverAddLoaded)
		require.Len(t, got, 3) // declared a and b stay put, resident "c" joins, idle "d" does not
		assert.Equal(t, "a", got[0].ID)
		assert.Equal(t, "b", got[1].ID)
		assert.Equal(t, "c", got[2].ID)
	})

	t.Run("additions_dedup_declared_ids", func(t *testing.T) {
		got, _ := mergeModels(declared, discovered, nil, config.DiscoverAddAll)
		require.Len(t, got, 3)
		assert.Equal(t, 1000, *got[0].ContextWindow) // the declaration still wins
	})

	t.Run("override_reaches_an_added_entry", func(t *testing.T) {
		got, w := mergeModels(declared, discovered,
			map[string]config.ModelOverride{"c": {Name: "Renamed C"}}, config.DiscoverAddAll)
		assert.Empty(t, w) // reachable now that additions are on
		require.Len(t, got, 3)
		assert.Equal(t, "Renamed C", got[2].Name)
	})

	t.Run("override_pending_on_additions_stays_silent", func(t *testing.T) {
		// "nope" has not been returned yet and "c" is not resident under "loaded",
		// both arrive asynchronously rather than being mistakes
		disc := []config.ModelConfig{{ID: "a"}, {ID: "c"}}
		_, w := mergeModels(declared, disc,
			map[string]config.ModelOverride{"nope": {Name: "X"}, "c": {Name: "Y"}}, config.DiscoverAddLoaded)
		assert.Empty(t, w)
	})

	t.Run("override_does_not_mutate_the_cache", func(t *testing.T) {
		disc := []config.ModelConfig{{ID: "a", Name: "Discovered A"}}
		_, _ = mergeModels(nil, disc, map[string]config.ModelOverride{"a": {Name: "Renamed"}}, config.DiscoverAddNone)
		assert.Equal(t, "Discovered A", disc[0].Name)
	})

	// the historical alias must opt out against a discovered canonical value, the
	// seam where layer precedence met the within-block spelling rule
	t.Run("declared_alias_optout_beats_discovered_canonical", func(t *testing.T) {
		disc := []config.ModelConfig{{ID: "a", Compat: &config.Compat{SupportsUsageInStreaming: ptr(true)}}}
		declared := canonicalScope(&config.Compat{SupportsStreamUsage: ptr(false)}, "p", "a", new([]Warning))
		got, _ := mergeModels([]config.ModelConfig{{ID: "a", Compat: declared}}, disc, nil, config.DiscoverAddNone)
		require.NotNil(t, got[0].Compat)
		assert.False(t, *got[0].Compat.SupportsUsageInStreaming)
	})

	t.Run("override_alias_optout_beats_discovered_canonical", func(t *testing.T) {
		disc := []config.ModelConfig{{ID: "a", Compat: &config.Compat{SupportsUsageInStreaming: ptr(true)}}}
		over := canonicalScope(&config.Compat{SupportsStreamUsage: ptr(false)}, "p", "a", new([]Warning))
		got, w := mergeModels(nil, disc, map[string]config.ModelOverride{"a": {
			Compat: over}}, config.DiscoverAddNone)
		assert.Empty(t, w) // different spellings across layers are not a conflict
		require.NotNil(t, got[0].Compat)
		assert.False(t, *got[0].Compat.SupportsUsageInStreaming)
	})

	// a block setting both spellings is collapsed at the registry edge, where
	// the conflict is reported, before any merge can hide it
	t.Run("canonical_edge_warns_and_collapses", func(t *testing.T) {
		f := config.File{Providers: map[string]config.ProviderConfig{"p": {
			Models: []config.ModelConfig{{ID: "a", Compat: &config.Compat{
				SupportsStreamUsage: ptr(true), SupportsUsageInStreaming: ptr(false),
			}}},
		}}}
		cf, w := canonicalFile(f)
		require.Len(t, w, 1)
		assert.Contains(t, w[0].Message, "compat sets both")

		got := cf.Providers["p"].Models[0].Compat
		assert.Nil(t, got.SupportsStreamUsage)
		assert.False(t, *got.SupportsUsageInStreaming)
		assert.True(t, *f.Providers["p"].Models[0].Compat.SupportsStreamUsage) // the file is untouched
	})
}

func TestEnrichModel(t *testing.T) {
	t.Parallel()

	// the merge rule at the field level: discovery fills what a declaration left
	// unset and never touches what it set
	discovered := config.ModelConfig{
		ID: "m", Name: "Discovered", API: llm.DialectOpenAIResponses, BaseURL: "https://h/openai/v1",
		ContextWindow: ptr(200000),
	}

	t.Run("fills_the_unset_endpoint", func(t *testing.T) {
		got := enrichModel(config.ModelConfig{ID: "m"}, discovered)
		assert.Equal(t, llm.DialectOpenAIResponses, got.API)
		assert.Equal(t, "https://h/openai/v1", got.BaseURL)
		assert.Equal(t, "Discovered", got.Name)
		assert.Equal(t, 200000, *got.ContextWindow)
	})

	t.Run("declared_endpoint_survives", func(t *testing.T) {
		declared := config.ModelConfig{ID: "m", Name: "Mine", API: llm.DialectAnthropic, BaseURL: "https://mine/anthropic"}
		got := enrichModel(declared, discovered)
		assert.Equal(t, llm.DialectAnthropic, got.API)
		assert.Equal(t, "https://mine/anthropic", got.BaseURL)
		assert.Equal(t, "Mine", got.Name)
		assert.Equal(t, 200000, *got.ContextWindow) // the window still fills in
	})

	t.Run("blank_discovery_leaves_the_declaration", func(t *testing.T) {
		declared := config.ModelConfig{ID: "m", API: llm.DialectAnthropic, BaseURL: "https://mine/anthropic"}
		got := enrichModel(declared, config.ModelConfig{ID: "m"})
		assert.Equal(t, declared, got)
	})
}

func TestApplyOverride(t *testing.T) {
	t.Parallel()

	base := config.ModelConfig{
		ID: "m1", Name: "Base", ContextWindow: ptr(1000), MaxTokens: ptr(100),
		Reasoning:      ptr(false),
		Input:          []llm.Modality{llm.ModalityText},
		Headers:        map[string]string{"X-Base": "1", "X-Both": "base"},
		SamplingParams: map[string]any{"temperature": 0.2, "top_p": 0.9},
		Compat:         &config.Compat{SupportsStore: ptr(true), SupportsImages: ptr(true)},
	}

	t.Run("scalars_replace", func(t *testing.T) {
		got := applyOverride(base, config.ModelOverride{
			Name: "Over", ContextWindow: ptr(2000), MaxTokens: ptr(200), Reasoning: ptr(true),
			Input: []llm.Modality{llm.ModalityText, llm.ModalityImage},
		})
		assert.Equal(t, "Over", got.Name)
		assert.Equal(t, 2000, *got.ContextWindow)
		assert.Equal(t, 200, *got.MaxTokens)
		assert.True(t, *got.Reasoning)
		assert.Equal(t, []llm.Modality{llm.ModalityText, llm.ModalityImage}, got.Input)
	})

	t.Run("unset_fields_leave_the_base", func(t *testing.T) {
		got := applyOverride(base, config.ModelOverride{Name: "Over"})
		assert.Equal(t, 1000, *got.ContextWindow)
		assert.False(t, *got.Reasoning)
	})

	t.Run("headers_merge_per_key", func(t *testing.T) {
		got := applyOverride(base, config.ModelOverride{
			Headers: map[string]string{"X-Both": "over", "X-New": "2"},
		})
		assert.Equal(t, map[string]string{"X-Base": "1", "X-Both": "over", "X-New": "2"}, got.Headers)
	})

	t.Run("sampling_params_merge_per_key", func(t *testing.T) {
		got := applyOverride(base, config.ModelOverride{SamplingParams: map[string]any{"temperature": 1.0}})
		assert.InDelta(t, 1.0, got.SamplingParams["temperature"], 1e-9)
		assert.InDelta(t, 0.9, got.SamplingParams["top_p"], 1e-9)
	})

	t.Run("compat_merges_per_field", func(t *testing.T) {
		got := applyOverride(base, config.ModelOverride{
			Compat: &config.Compat{SupportsImages: ptr(false), SupportsPromptCache: ptr(true)},
		})
		require.NotNil(t, got.Compat)
		assert.True(t, *got.Compat.SupportsStore)       // untouched
		assert.False(t, *got.Compat.SupportsImages)     // replaced
		assert.True(t, *got.Compat.SupportsPromptCache) // added
	})

	t.Run("level_map_replaces", func(t *testing.T) {
		got := applyOverride(base, config.ModelOverride{LevelMap: map[llm.Level]*string{llm.LevelOff: nil}})
		assert.Contains(t, got.LevelMap, llm.LevelOff)
	})

	t.Run("does_not_mutate_the_base_maps", func(t *testing.T) {
		_ = applyOverride(base, config.ModelOverride{
			Headers:        map[string]string{"X-Both": "over"},
			SamplingParams: map[string]any{"temperature": 1.0},
			Compat:         &config.Compat{SupportsStore: ptr(false)},
		})
		assert.Equal(t, "base", base.Headers["X-Both"])
		assert.InDelta(t, 0.2, base.SamplingParams["temperature"], 1e-9)
		assert.True(t, *base.Compat.SupportsStore)
	})
}

func TestRegistrySetActive(t *testing.T) {
	t.Parallel()

	r, _ := NewRegistry(testFile(), nil, RegistryOptions{})
	m, err := r.Resolve("sonnet")
	require.NoError(t, err)

	r.SetActive(m)
	assert.Equal(t, "anthropic/claude-sonnet-4-5", r.Active().Key())
}

func TestRegistryWithCache(t *testing.T) {
	t.Parallel()

	t.Run("discovery_fills_an_undeclared_provider", func(t *testing.T) {
		f := config.File{Providers: map[string]config.ProviderConfig{"openrouter": {}}}
		cache := map[string]config.CacheEntry{"openrouter": {Models: []config.ModelConfig{
			{ID: "z-ai/glm-5.2", Name: "GLM 5.2", ContextWindow: ptr(800000)},
		}}}

		r, warnings := NewRegistry(f, cache, RegistryOptions{})
		assert.Empty(t, warnings)
		require.Len(t, r.Models(), 1)
		assert.Equal(t, "openrouter/z-ai/glm-5.2", r.Models()[0].Key())
	})

	t.Run("blank_discovered_id_is_skipped", func(t *testing.T) {
		// the discovery cache is trusted unconditionally, so rebuild owns the filter
		f := config.File{Providers: map[string]config.ProviderConfig{"openrouter": {}}}
		cache := map[string]config.CacheEntry{"openrouter": {Models: []config.ModelConfig{
			{ID: ""},
			{ID: "z-ai/glm-5.2", Name: "GLM 5.2"},
		}}}

		r, warnings := NewRegistry(f, cache, RegistryOptions{})
		require.Len(t, r.Models(), 1)
		assert.Equal(t, "openrouter/z-ai/glm-5.2", r.Models()[0].Key())
		require.Len(t, warnings, 1)
		assert.Contains(t, warnings[0].Message, "empty model id")
	})

	t.Run("declared_provider_ignores_extra_discovered_models", func(t *testing.T) {
		f := config.File{Providers: map[string]config.ProviderConfig{
			"openrouter": {Models: []config.ModelConfig{{ID: "z-ai/glm-5.2"}}},
		}}
		cache := map[string]config.CacheEntry{"openrouter": {Models: []config.ModelConfig{
			{ID: "z-ai/glm-5.2", ContextWindow: ptr(800000)},
			{ID: "some/other-model"},
		}}}

		r, _ := NewRegistry(f, cache, RegistryOptions{})
		require.Len(t, r.Models(), 1)
		assert.Equal(t, 800000, r.Models()[0].ContextWindow) // still enriched
	})

	t.Run("llamacpp_discovered_compat_reaches_the_caps", func(t *testing.T) {
		// a cache written before usage became the baseline may carry the compat
		f := config.File{Providers: map[string]config.ProviderConfig{"llamacpp": {}}}
		cache := map[string]config.CacheEntry{"llamacpp": {Models: []config.ModelConfig{
			{ID: "m.gguf", Name: "m.gguf",
				Compat: &config.Compat{SupportsUsageInStreaming: ptr(true)}},
		}}}

		r, warnings := NewRegistry(f, cache, RegistryOptions{})
		assert.Empty(t, warnings)
		m, err := r.Resolve("llamacpp/m.gguf")
		require.NoError(t, err)
		assert.True(t, m.Caps.StreamUsage)
	})

	t.Run("llamacpp_alias_optout_reaches_the_caps", func(t *testing.T) {
		// a pre-canonical models.json disables through the historical spelling
		f := config.File{Providers: map[string]config.ProviderConfig{"llamacpp": {Models: []config.ModelConfig{
			{ID: "m.gguf", Compat: &config.Compat{SupportsStreamUsage: ptr(false)}},
		}}}}
		cache := map[string]config.CacheEntry{"llamacpp": {Models: []config.ModelConfig{
			{ID: "m.gguf", Name: "m.gguf",
				Compat: &config.Compat{SupportsUsageInStreaming: ptr(true)}},
		}}}

		r, warnings := NewRegistry(f, cache, RegistryOptions{})
		assert.Empty(t, warnings)
		m, err := r.Resolve("llamacpp/m.gguf")
		require.NoError(t, err)
		assert.False(t, m.Caps.StreamUsage)
	})
}

func TestRegistrySetFile(t *testing.T) {
	t.Parallel()

	t.Run("adds_provider", func(t *testing.T) {
		r, _ := NewRegistry(config.File{}, nil, RegistryOptions{})
		assert.Empty(t, r.Models())

		warnings := r.SetFile(testFile())
		assert.Empty(t, warnings)
		assert.Len(t, r.Models(), 3)
	})
	t.Run("keeps_active_model", func(t *testing.T) {
		r, _ := NewRegistry(testFile(), nil, RegistryOptions{})
		m, err := r.Resolve("opus")
		require.NoError(t, err)
		r.SetActive(m)

		r.SetFile(testFile())
		assert.Equal(t, m.Key(), r.Active().Key())
	})
	t.Run("adopts_widened_window", func(t *testing.T) {
		r, _ := NewRegistry(testFile(), nil, RegistryOptions{})
		m, err := r.Resolve("opus")
		require.NoError(t, err)
		r.SetActive(m)

		wider := testFile()
		wider.Providers["anthropic"].Models[0].ContextWindow = ptr(500000)
		r.SetFile(wider)
		assert.Equal(t, 500000, r.Active().ContextWindow)
	})
	t.Run("keeps_stale_active", func(t *testing.T) {
		r, _ := NewRegistry(testFile(), nil, RegistryOptions{})
		m, err := r.Resolve("opus")
		require.NoError(t, err)
		r.SetActive(m)

		r.SetFile(config.File{}) // the model is gone; requests still name it rather than nothing
		assert.Equal(t, m.Key(), r.Active().Key())
		assert.Empty(t, r.Models())
	})
}

func TestRegistryRefresh(t *testing.T) {
	t.Parallel()

	t.Run("adds_discovered_models", func(t *testing.T) {
		var hits int
		srv := discoveryServer(t, "/models", "openrouter/models.json", &hits)
		f := config.File{Providers: map[string]config.ProviderConfig{"openrouter": {BaseURL: srv.URL}}}

		r, _ := NewRegistry(f, nil, RegistryOptions{Env: func(string) string { return "" }})
		assert.Empty(t, r.Models())

		cache, warnings := r.Refresh(t.Context(), DiscoverOptions{
			Env: func(string) string { return "" },
			Now: func() time.Time { return testNow },
		})
		assert.Empty(t, warnings)
		assert.Len(t, r.Models(), 2)
		assert.Len(t, cache["openrouter"].Models, 2)
	})

	t.Run("repoints_active_onto_refreshed_data", func(t *testing.T) {
		var hits int
		srv := discoveryServer(t, "/models", "openrouter/models.json", &hits)
		f := config.File{Providers: map[string]config.ProviderConfig{
			"openrouter": {BaseURL: srv.URL, Models: []config.ModelConfig{{ID: "z-ai/glm-5.2"}}},
		}}

		r, _ := NewRegistry(f, nil, RegistryOptions{Env: func(string) string { return "" }})
		before := r.Active().Key()
		require.Equal(t, defaultContextWindow, r.Active().ContextWindow)

		_, warnings := r.Refresh(t.Context(), DiscoverOptions{
			Env: func(string) string { return "" },
			Now: func() time.Time { return testNow },
		})
		assert.Empty(t, warnings)
		assert.Equal(t, before, r.Active().Key())         // the active model survives the refresh
		assert.Equal(t, 800000, r.Active().ContextWindow) // discovery's real window
	})

	t.Run("setfile_during_refresh_governs", func(t *testing.T) {
		data, err := os.ReadFile(filepath.Join("..", "testdata", "openrouter/models.json"))
		require.NoError(t, err)
		entered := make(chan struct{})
		release := make(chan struct{})
		var once sync.Once
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			once.Do(func() { close(entered) })
			<-release // hold discovery open while SetFile lands
			_, _ = w.Write(data)
		}))
		t.Cleanup(srv.Close)

		f := config.File{Providers: map[string]config.ProviderConfig{"openrouter": {BaseURL: srv.URL}}}
		r, _ := NewRegistry(f, nil, RegistryOptions{Env: func(string) string { return "" }})
		done := make(chan struct{})
		go func() {
			_, _ = r.Refresh(t.Context(), DiscoverOptions{
				Env: func(string) string { return "" },
				Now: func() time.Time { return testNow },
			})
			close(done)
		}()
		<-entered

		next := config.File{Providers: map[string]config.ProviderConfig{
			"openrouter": {BaseURL: srv.URL},
			"other":      {Models: []config.ModelConfig{{ID: "only-in-next"}}}, // marks the newer file
		}}
		r.SetFile(next)
		close(release)
		<-done

		_, err = r.Resolve("other/only-in-next")
		assert.NoError(t, err)
	})

	t.Run("vanished_active_keeps_serving", func(t *testing.T) {
		var hits int
		srv := discoveryServer(t, "/models", "openrouter/models.json", &hits)
		f := config.File{Providers: map[string]config.ProviderConfig{"openrouter": {BaseURL: srv.URL}}}
		cache := map[string]config.CacheEntry{
			"openrouter": {Models: []config.ModelConfig{{ID: "retired-model"}}},
		}

		r, _ := NewRegistry(f, cache, RegistryOptions{Env: func(string) string { return "" }})
		require.Equal(t, "openrouter/retired-model", r.Active().Key())

		_, warnings := r.Refresh(t.Context(), DiscoverOptions{
			Env: func(string) string { return "" },
			Now: func() time.Time { return testNow },
		})
		// keep-and-notify: the running model stays, the removal is explained
		assert.Equal(t, "openrouter/retired-model", r.Active().Key())
		require.Len(t, warnings, 1)
		assert.Contains(t, warnings[0].Message, "left the catalogue")
	})

	t.Run("a_switch_mid_refresh_governs", func(t *testing.T) {
		data, err := os.ReadFile(filepath.Join("..", "testdata", "openrouter", "models.json"))
		require.NoError(t, err)
		entered := make(chan struct{}, 1)
		release := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			select {
			case entered <- struct{}{}:
			default:
			}
			<-release // hold discovery open so the switch lands mid-refresh
			_, _ = w.Write(data)
		}))
		t.Cleanup(srv.Close)

		f := config.File{Providers: map[string]config.ProviderConfig{
			"openrouter": {BaseURL: srv.URL, Models: []config.ModelConfig{
				{ID: "anthropic/claude-opus-4-5"},
				{ID: "z-ai/glm-5.2"},
			}},
		}}
		r, _ := NewRegistry(f, nil, RegistryOptions{Env: func(string) string { return "" }})
		before := r.Active().Key()

		done := make(chan struct{})
		go func() {
			defer close(done)
			_, _ = r.Refresh(t.Context(), DiscoverOptions{
				Env: func(string) string { return "" },
				Now: func() time.Time { return testNow },
			})
		}()

		select {
		case <-entered: // discovery is running, past every capture point
		case <-done:
			t.Fatal("refresh finished without discovering")
		}
		switched, rerr := r.Resolve("z-ai/glm-5.2")
		require.NoError(t, rerr)
		r.SetActive(switched)
		close(release)
		<-done

		assert.Equal(t, "openrouter/z-ai/glm-5.2", r.Active().Key())
		assert.NotEqual(t, before, r.Active().Key())
	})

	t.Run("declared_models_survive_a_refresh", func(t *testing.T) {
		var hits int
		srv := discoveryServer(t, "/models", "openrouter/models.json", &hits)
		f := config.File{Providers: map[string]config.ProviderConfig{
			"openrouter": {BaseURL: srv.URL, Models: []config.ModelConfig{{ID: "z-ai/glm-5.2"}}},
		}}

		r, _ := NewRegistry(f, nil, RegistryOptions{Env: func(string) string { return "" }})
		_, _ = r.Refresh(t.Context(), DiscoverOptions{
			Env: func(string) string { return "" },
			Now: func() time.Time { return testNow },
		})

		// the declared list stays the whole list, but gains what discovery knows
		require.Len(t, r.Models(), 1)
		assert.Equal(t, 800000, r.Models()[0].ContextWindow)
	})
}

func TestRegistryLoad(t *testing.T) {
	t.Parallel()

	t.Run("empty_registry_gains_models_and_default", func(t *testing.T) {
		reg, _ := NewRegistry(config.File{}, nil, RegistryOptions{})
		assert.Empty(t, reg.Models())

		file := config.File{DefaultModel: "p/beta", Providers: map[string]config.ProviderConfig{
			"p": {Models: []config.ModelConfig{{ID: "alpha"}, {ID: "beta"}}},
		}}
		warnings := reg.Load(file, nil)
		assert.Empty(t, warnings)
		assert.Len(t, reg.Models(), 2)
		assert.Equal(t, "beta", reg.Active().ID)
	})

	t.Run("first_model_activates_without_a_default", func(t *testing.T) {
		reg, _ := NewRegistry(config.File{}, nil, RegistryOptions{})
		file := config.File{Providers: map[string]config.ProviderConfig{
			"p": {Models: []config.ModelConfig{{ID: "alpha"}, {ID: "beta"}}},
		}}
		reg.Load(file, nil)
		assert.Equal(t, "alpha", reg.Active().ID)
	})

	t.Run("load_carries_the_cache_into_rebuild", func(t *testing.T) {
		reg, _ := NewRegistry(config.File{}, nil, RegistryOptions{})
		cache := map[string]config.CacheEntry{
			"p": {Models: []config.ModelConfig{{ID: "discovered"}}},
		}
		reg.Load(config.File{Providers: map[string]config.ProviderConfig{"p": {}}}, cache)
		assert.Equal(t, "discovered", reg.Active().ID)
	})
}

// fullReadPathFile builds a catalogue whose single model carries values in
// every map and slice a read-path copy must cover.
func fullReadPathFile() config.File {
	reasoning := true
	return config.File{Providers: map[string]config.ProviderConfig{
		"local": {
			API:     llm.DialectOpenAICompletions,
			BaseURL: "http://x/v1",
			Models: []config.ModelConfig{{
				ID: "m1", Aliases: []string{"writer"},
				Input:          []llm.Modality{llm.ModalityText, llm.ModalityImage},
				Headers:        map[string]string{"X-Model": "m1"},
				Reasoning:      &reasoning,
				LevelMap:       map[llm.Level]*string{llm.LevelHigh: ptr("high")},
				MaxTokens:      ptr(64000),
				SamplingParams: map[string]any{"top_k": 40},
				Compat: &config.Compat{
					ExtraBody:            map[string]json.RawMessage{"eb": json.RawMessage(`1`)},
					ChatTemplateKwargs:   map[string]json.RawMessage{"enable_thinking": json.RawMessage(`true`)},
					OpenRouterRouting:    json.RawMessage(`{"only":["a"]}`),
					VercelGatewayRouting: json.RawMessage(`{"order":["b"]}`),
				},
			}},
		},
	}}
}

// requireFullModel asserts the model actually carries every map and slice, so a
// config change that stops populating one fails loudly instead of skipping it.
func requireFullModel(t *testing.T, m llm.Model) {
	t.Helper()

	assert.NotEmpty(t, m.Aliases)
	assert.NotEmpty(t, m.Input)
	assert.NotEmpty(t, m.Headers)
	assert.NotEmpty(t, m.Caps.Budgets)
	assert.NotEmpty(t, m.Caps.LevelMap)
	assert.NotEmpty(t, m.Caps.ExtraBody)
	assert.NotEmpty(t, m.Caps.ChatTemplateKwargs)
	assert.NotEmpty(t, m.Caps.OpenRouterRouting)
	assert.NotEmpty(t, m.Caps.VercelGatewayRouting)
}

// mutateModel writes into every map and slice of m, including through the
// LevelMap pointer targets. Insertions are guarded so a sparse model mutates
// without panicking on its nil maps.
func mutateModel(m llm.Model) {
	for i := range m.Aliases {
		m.Aliases[i] = "edited"
	}
	for i := range m.Input {
		m.Input[i] = llm.Modality("edited")
	}
	for k := range m.Headers {
		m.Headers[k] = "edited"
	}
	if m.Caps.Budgets != nil {
		m.Caps.Budgets[llm.LevelHigh] = 1
	}
	if p, ok := m.Caps.LevelMap[llm.LevelHigh]; ok && p != nil {
		*p = "edited" // an in-place effort edit must stay local too
	}
	for k := range m.Caps.ExtraBody {
		m.Caps.ExtraBody[k] = json.RawMessage(`2`)
	}
	for k := range m.Caps.ChatTemplateKwargs {
		m.Caps.ChatTemplateKwargs[k] = json.RawMessage(`false`)
	}
	if len(m.Caps.OpenRouterRouting) > 0 {
		m.Caps.OpenRouterRouting[0] = '['
	}
	if len(m.Caps.VercelGatewayRouting) > 0 {
		m.Caps.VercelGatewayRouting[0] = '['
	}
}

func TestRegistryReadPathsReturnCopies(t *testing.T) {
	t.Parallel()

	r, warnings := NewRegistry(fullReadPathFile(), nil, RegistryOptions{})
	require.Empty(t, warnings)
	baseline := r.Models()
	require.Len(t, baseline, 1)
	requireFullModel(t, baseline[0])

	read := func(name string) llm.Model {
		m, err := r.Resolve(name)
		require.NoError(t, err)
		return m
	}

	for _, tc := range []struct {
		name string
		get  func() llm.Model
	}{
		{"models", func() llm.Model { return r.Models()[0] }},
		{"active", r.Active},
		{"resolve_by_key", func() llm.Model { return read("local/m1") }},
		{"resolve_by_alias", func() llm.Model { return read("writer") }},
		{"resolve_by_bare_id", func() llm.Model { return read("m1") }},
		{"resolve_exact_by_key", func() llm.Model { m, _ := r.ResolveExact("local/m1"); return m }},
		{"resolve_exact_by_alias", func() llm.Model { m, _ := r.ResolveExact("writer"); return m }},
		{"resolve_exact_bare_id", func() llm.Model { m, _ := r.ResolveExact("m1"); return m }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mutateModel(tc.get())
			assert.Equal(t, baseline, r.Models()) // the catalogue is unchanged
			assert.Equal(t, baseline[0], r.Active())
		})
	}

	t.Run("nil_maps_stay_nil", func(t *testing.T) {
		f := config.File{Providers: map[string]config.ProviderConfig{
			"local": {API: llm.DialectOpenAICompletions, BaseURL: "http://x/v1",
				Models: []config.ModelConfig{{ID: "bare"}}},
		}}
		r2, warnings := NewRegistry(f, nil, RegistryOptions{})
		require.Empty(t, warnings)
		m, err := r2.Resolve("local/bare")
		require.NoError(t, err)
		assert.Nil(t, m.Aliases)
		assert.Nil(t, m.Headers)

		mutateModel(m) // no panic on the nil maps
	})
}
