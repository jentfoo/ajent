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

func TestMistralDialectResolution(t *testing.T) {
	t.Parallel()

	f := config.File{Providers: map[string]config.ProviderConfig{
		"mistral": {APIKey: "k", Models: []config.ModelConfig{{ID: "mistral-large-latest"}}},
		// a proxy in front of Mistral keeps the plain OpenAI-compatible path
		"mistral-proxy": {Flavor: llm.FlavorMistral, APIKey: "k", API: llm.DialectOpenAICompletions,
			BaseURL: "https://proxy.example/v1", Models: []config.ModelConfig{{ID: "mistral-large-latest"}}},
	}}
	reg, warnings := NewRegistry(f, nil, RegistryOptions{})
	require.Empty(t, warnings)

	native, err := reg.ResolveExact("mistral/mistral-large-latest")
	require.NoError(t, err)
	assert.Equal(t, llm.DialectMistralConversations, native.Caps.Dialect)
	assert.Equal(t, "https://api.mistral.ai/v1", native.BaseURL)
	assert.False(t, native.Caps.SupportsStrict)
	assert.False(t, native.Caps.StreamUsage)

	proxied, err := reg.ResolveExact("mistral-proxy/mistral-large-latest")
	require.NoError(t, err)
	assert.Equal(t, llm.DialectOpenAICompletions, proxied.Caps.Dialect)

	// each adapter follows its model's dialect onto the wire: only the native
	// one spells Mistral's assistant prefix flag
	providers := NewProviders(reg)
	for _, tc := range []struct {
		name     string
		model    llm.Model
		fixture  string
		noPrefix bool
	}{
		{name: "native", model: native, fixture: "mistral/text.sse"},
		{name: "proxied_compat", model: proxied, fixture: "compat/text.sse", noPrefix: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, sent := recordServer(t, tc.fixture, "text/event-stream")
			m := tc.model
			m.BaseURL = srv.URL
			p, err := providers.ProviderFor(m)
			require.NoError(t, err)

			s, err := p.Stream(t.Context(), llm.Request{Model: m, Messages: []llm.Message{
				llm.Text(llm.RoleUser, "hi"),
				{Role: llm.RoleAssistant, Content: llm.BlockList{llm.TextBlock{Text: "hello"}}},
			}})
			require.NoError(t, err)
			t.Cleanup(func() { _ = s.Close() })
			for {
				if _, ok := s.Next(); !ok {
					break
				}
			}
			require.NoError(t, s.Err())

			requests := sent()
			require.Len(t, requests, 1)
			body := string(requests[0].Body)
			if tc.noPrefix {
				assert.NotContains(t, body, "prefix")
			} else {
				assert.Contains(t, body, `"prefix":false`)
			}
			assert.Equal(t, "Bearer k", requests[0].Header.Get("Authorization"))
		})
	}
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

func TestOpenCodeDialectResolution(t *testing.T) {
	t.Parallel()

	f := config.File{Providers: map[string]config.ProviderConfig{
		"opencode": {APIKey: "k", Models: []config.ModelConfig{
			// declared endpoints: Claude on messages, GPT on responses
			{ID: "claude-opus-4-7", API: llm.DialectAnthropic, BaseURL: "https://opencode.ai/inference/anthropic"},
			{ID: "gpt-5.5", API: llm.DialectOpenAIResponses, BaseURL: "https://opencode.ai/inference/openai/v1"},
			// a bare id takes the endpoint discovery lists for it
			{ID: "big-pickle"},
		}},
	}}
	// discovery lists Claude on another endpoint than the declaration names
	cache := map[string]config.CacheEntry{"opencode": {Models: []config.ModelConfig{
		{ID: "claude-opus-4-7", Name: "Claude Opus 4.7", API: llm.DialectOpenAICompletions,
			BaseURL: "https://opencode.ai/inference/openai/v1"},
		{ID: "big-pickle", Name: "Big Pickle", API: llm.DialectOpenAICompletions,
			BaseURL: "https://opencode.ai/inference/openai/v1", ContextWindow: ptr(200000)},
	}}}
	reg, warnings := NewRegistry(f, cache, RegistryOptions{})
	require.Empty(t, warnings) // the bare id took its endpoint from discovery

	claude, err := reg.ResolveExact("opencode/claude-opus-4-7")
	require.NoError(t, err)
	assert.Equal(t, llm.DialectAnthropic, claude.Caps.Dialect) // the declaration wins
	assert.Equal(t, "https://opencode.ai/inference/anthropic", claude.BaseURL)
	assert.Equal(t, "Claude Opus 4.7", claude.Name) // discovery still fills the name
	assert.True(t, claude.Caps.PromptCache)         // the anthropic baseline, not the completions one
	assert.Equal(t, llm.AffinityOpenCode, claude.Caps.SessionAffinityFormat)

	gpt, err := reg.ResolveExact("opencode/gpt-5.5")
	require.NoError(t, err)
	assert.Equal(t, llm.DialectOpenAIResponses, gpt.Caps.Dialect)
	assert.Equal(t, llm.FieldMaxOutputTokens, gpt.Caps.MaxTokensField)

	pickle, err := reg.ResolveExact("opencode/big-pickle")
	require.NoError(t, err)
	assert.Equal(t, llm.DialectOpenAICompletions, pickle.Caps.Dialect)
	assert.Equal(t, "https://opencode.ai/inference/openai/v1", pickle.BaseURL)
	assert.Equal(t, 200000, pickle.ContextWindow)

	t.Run("declared_endpoints_survive_a_rebuild", func(t *testing.T) {
		reg.Load(f, cache)
		loaded, err := reg.ResolveExact("opencode/claude-opus-4-7")
		require.NoError(t, err)
		assert.Equal(t, claude, loaded)

		// the discovered entry stays visible through a file-only rebuild too
		reg.SetFile(f)
		kept, err := reg.ResolveExact("opencode/big-pickle")
		require.NoError(t, err)
		assert.Equal(t, "https://opencode.ai/inference/openai/v1", kept.BaseURL)
	})

	// each dialect reaches its own endpoint, with the conversation header and
	// the bearer key every protocol takes
	providers := NewProviders(reg)
	for _, tc := range []struct {
		name    string
		model   llm.Model
		fixture string
		path    string
	}{
		{"anthropic_messages", claude, "anthropic/text.sse", "/v1/messages"},
		{"openai_responses", gpt, "openai/text.sse", "/responses"},
		{"chat_completions", pickle, "compat/text.sse", "/chat/completions"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, sent := recordServer(t, tc.fixture, "text/event-stream")
			m := tc.model
			m.BaseURL = srv.URL
			p, err := providers.ProviderFor(m)
			require.NoError(t, err)

			s, err := p.Stream(t.Context(), llm.Request{Model: m, SessionID: "sess-1", Messages: []llm.Message{
				llm.Text(llm.RoleUser, "hi"),
			}})
			require.NoError(t, err)
			t.Cleanup(func() { _ = s.Close() })
			for {
				if _, ok := s.Next(); !ok {
					break
				}
			}
			require.NoError(t, s.Err())

			requests := sent()
			require.Len(t, requests, 1)
			assert.Equal(t, tc.path, requests[0].Path)
			assert.Equal(t, "sess-1", requests[0].Header.Get("x-opencode-session"))
			assert.Equal(t, "Bearer k", requests[0].Header.Get("Authorization"))
		})
	}
}

func TestGuessesEndpoint(t *testing.T) {
	t.Parallel()

	opencode := flavorDefaults[llm.FlavorOpenCode]
	generic := flavorDefaults[llm.FlavorGeneric]
	bare := config.ModelConfig{ID: "m"}
	named := config.ModelConfig{ID: "m", API: llm.DialectAnthropic, BaseURL: "https://h/anthropic"}

	tests := []struct {
		name string
		def  flavorDefault
		cfg  config.ProviderConfig
		mc   config.ModelConfig
		want bool
	}{
		{"bare_under_per_model_flavor", opencode, config.ProviderConfig{}, bare, true},
		{"declared_endpoint", opencode, config.ProviderConfig{}, named, false},
		{"provider_pins_the_api", opencode, config.ProviderConfig{API: llm.DialectOpenAIResponses}, bare, false},
		{"provider_pins_the_base", opencode, config.ProviderConfig{BaseURL: "https://proxy/v1"}, bare, false},
		{"other_flavor_never_guesses", generic, config.ProviderConfig{}, bare, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, guessesEndpoint(tc.def, tc.cfg, tc.mc))
		})
	}
}
