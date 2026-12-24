package registry

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jentfoo/ajent/llm"
	"github.com/jentfoo/ajent/llm/config"
)

func TestLlamaCppStreamUsageResolution(t *testing.T) {
	t.Parallel()

	base := flavorDefaults[llm.FlavorLlamaCpp].caps
	ctx := modelContext{provider: "llamacpp", dialect: llm.DialectOpenAICompletions,
		baseURL: flavorDefaults[llm.FlavorLlamaCpp].baseURL}

	t.Run("asked_by_default", func(t *testing.T) {
		m := resolveModel(ctx, base, nil, config.ModelConfig{ID: "m.gguf"})
		assert.True(t, m.Caps.StreamUsage)
	})

	t.Run("declared_compat_opts_out", func(t *testing.T) {
		m := resolveModel(ctx, base, &config.Compat{SupportsUsageInStreaming: ptr(false)},
			config.ModelConfig{ID: "m.gguf"})
		assert.False(t, m.Caps.StreamUsage)
	})

	t.Run("declared_alias_opts_out", func(t *testing.T) {
		// pre-canonical models.json files spell the opt-out historically; the
		// registry edge canonicalises before resolution sees a block
		declared := canonicalScope(&config.Compat{SupportsStreamUsage: ptr(false)},
			"llamacpp", "m.gguf", new([]Warning))
		m := resolveModel(ctx, base, declared, config.ModelConfig{ID: "m.gguf"})
		assert.False(t, m.Caps.StreamUsage)
	})
}

func TestResolveExact(t *testing.T) {
	t.Parallel()

	reg, warnings := NewRegistry(testFile(), nil, RegistryOptions{})
	require.Empty(t, warnings)

	tests := []struct {
		name string
		in   string
		want string
	}{
		{"provider_and_id", "anthropic/claude-opus-4-5", "anthropic/claude-opus-4-5"},
		{"bare_id", "claude-opus-4-5", "anthropic/claude-opus-4-5"},
		{"alias", "opus", "anthropic/claude-opus-4-5"},
		{"case_insensitive", " Opus ", "anthropic/claude-opus-4-5"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			m, err := reg.ResolveExact(tc.in)
			require.NoError(t, err)
			assert.Equal(t, tc.want, m.Key())
		})
	}

	t.Run("no_fallbacks", func(t *testing.T) {
		// a unique suffix and a substring both bind through Resolve
		_, err := reg.Resolve("opus-4-5")
		require.NoError(t, err)
		_, err = reg.Resolve("qwen")
		require.NoError(t, err)

		for _, in := range []string{"opus-4-5", "qwen", "claude-opus"} {
			_, err := reg.ResolveExact(in)
			assert.ErrorIs(t, err, llm.ErrUnknownModel, "%q must not bind a partial match", in)
		}
	})

	t.Run("unknown_is_unknown_model", func(t *testing.T) {
		_, err := reg.ResolveExact("nope")
		assert.ErrorIs(t, err, llm.ErrUnknownModel)
	})

	t.Run("duplicate_alias_is_ambiguous", func(t *testing.T) {
		f := config.File{Providers: map[string]config.ProviderConfig{
			"p": {Models: []config.ModelConfig{
				{ID: "one", Aliases: []string{"shared"}},
				{ID: "two", Aliases: []string{"shared"}},
			}},
		}}
		r, warnings := NewRegistry(f, nil, RegistryOptions{})
		require.Len(t, warnings, 1)

		_, err := r.ResolveExact("shared")
		var amb *llm.ErrAmbiguousModel
		require.ErrorAs(t, err, &amb)
		assert.Equal(t, []string{"p/one", "p/two"}, amb.Candidates)
	})

	t.Run("duplicate_bare_id_is_ambiguous", func(t *testing.T) {
		// two entries differing only in id case are the same bare id to ResolveExact
		f := config.File{Providers: map[string]config.ProviderConfig{
			"p": {Models: []config.ModelConfig{{ID: "twin"}, {ID: "Twin"}}},
		}}
		r, _ := NewRegistry(f, nil, RegistryOptions{})

		_, err := r.ResolveExact("twin")
		var amb *llm.ErrAmbiguousModel
		require.ErrorAs(t, err, &amb)
		assert.NotEmpty(t, amb.Candidates)
	})
}
