package registry

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jentfoo/ajent/llm"
	"github.com/jentfoo/ajent/llm/config"
)

// boundClient resolves the one declared model of f and binds a client to it,
// the path a blocking harness takes.
func boundClient(t *testing.T, f config.File) *Client {
	t.Helper()

	reg, warnings := NewRegistry(f, nil, RegistryOptions{Env: func(string) string { return "" }})
	require.Empty(t, warnings)
	m, err := reg.Resolve("anthropic/m1")
	require.NoError(t, err)
	c, err := NewProviders(reg).Client(m)
	require.NoError(t, err)
	return c
}

// anthropicFile is one declared model served at baseURL with a literal key.
func anthropicFile(baseURL string) config.File {
	return config.File{Providers: map[string]config.ProviderConfig{"anthropic": {
		BaseURL: baseURL, APIKey: "k", Models: []config.ModelConfig{{ID: "m1"}},
	}}}
}

func TestNewClient(t *testing.T) {
	t.Parallel()

	// oneProvider is the config a one-endpoint harness binds, two models and an alias.
	oneProvider := func(baseURL string) config.ProviderConfig {
		return config.ProviderConfig{
			API:     llm.DialectOpenAICompletions,
			BaseURL: baseURL, APIKey: "k",
			Models: []config.ModelConfig{
				{ID: "qwen-7b", Aliases: []string{"writer"}},
				{ID: "qwen-7b-instruct"},
			},
		}
	}

	t.Run("binds_the_exact_id", func(t *testing.T) {
		srv, sent := recordServer(t, "compat/text.sse", "text/event-stream")
		c, warnings, err := NewClient("local", oneProvider(srv.URL), "qwen-7b-instruct", RegistryOptions{})
		require.NoError(t, err)
		assert.Empty(t, warnings)

		_, err = c.Complete(t.Context(), llm.Request{Messages: []llm.Message{llm.Text(llm.RoleUser, "hi")}})
		require.NoError(t, err)
		requests := sent()
		require.Len(t, requests, 1)
		assert.Contains(t, string(requests[0].Body), `"model":"qwen-7b-instruct"`)
	})

	t.Run("fuzzy_matches_do_not_bind", func(t *testing.T) {
		srv, _ := recordServer(t, "compat/text.sse", "text/event-stream")
		cfg := oneProvider(srv.URL)

		for _, id := range []string{"qwen-7b-inst", "7b-instruct", "writer"} {
			_, _, err := NewClient("local", cfg, id, RegistryOptions{})
			require.ErrorIs(t, err, llm.ErrUnknownModel, id)
		}
	})

	t.Run("case_insensitive_id_binds", func(t *testing.T) {
		srv, sent := recordServer(t, "compat/text.sse", "text/event-stream")
		c, _, err := NewClient("local", oneProvider(srv.URL), "Qwen-7B", RegistryOptions{})
		require.NoError(t, err)

		_, err = c.Complete(t.Context(), llm.Request{Messages: []llm.Message{llm.Text(llm.RoleUser, "hi")}})
		require.NoError(t, err)
		requests := sent()
		require.Len(t, requests, 1)
		assert.Contains(t, string(requests[0].Body), `"model":"qwen-7b"`)
	})

	t.Run("trimmed_id_binds", func(t *testing.T) {
		srv, _ := recordServer(t, "compat/text.sse", "text/event-stream")
		_, _, err := NewClient("local", oneProvider(srv.URL), " qwen-7b ", RegistryOptions{})
		require.NoError(t, err)
	})

	t.Run("duplicate_bare_id_is_ambiguous", func(t *testing.T) {
		cfg := oneProvider("http://registry.test/v1")
		cfg.Models = append(cfg.Models, config.ModelConfig{ID: "Qwen-7B"}) // differs only in case

		_, warnings, err := NewClient("local", cfg, "qwen-7b", RegistryOptions{})
		var amb *llm.ErrAmbiguousModel
		require.ErrorAs(t, err, &amb)
		assert.NotEmpty(t, amb.Candidates)
		assert.NotEmpty(t, warnings) // the duplicate also warns at rebuild
	})

	t.Run("unknown_id_names_the_provider", func(t *testing.T) {
		_, _, err := NewClient("local", oneProvider("http://registry.test/v1"), "nope", RegistryOptions{})
		require.ErrorIs(t, err, llm.ErrUnknownModel)
		assert.Contains(t, err.Error(), `provider local has no model "nope"`)
	})

	t.Run("unknown_id_fails_with_warnings", func(t *testing.T) {
		cfg := oneProvider("http://registry.test/v1") // no flavor default to fall back on
		cfg.Models = nil                              // the registry warns about the empty list
		_, warnings, err := NewClient("local", cfg, "qwen-7b", RegistryOptions{})
		require.ErrorIs(t, err, llm.ErrUnknownModel)
		assert.NotEmpty(t, warnings)
	})

	t.Run("disabled_provider_fails", func(t *testing.T) {
		cfg := oneProvider("http://registry.test/v1")
		cfg.Disabled = true
		_, warnings, err := NewClient("local", cfg, "qwen-7b", RegistryOptions{})
		require.ErrorIs(t, err, llm.ErrUnknownModel)
		assert.Empty(t, warnings) // a deliberate disable is not a warning
	})

	t.Run("missing_key_fails_at_construction", func(t *testing.T) {
		cfg := oneProvider("http://registry.test/v1")
		cfg.APIKey = ""
		cfg.APIKeyEnv = "LLM_NEWCLIENT_TEST_UNSET_KEY"
		_, _, err := NewClient("local", cfg, "qwen-7b", RegistryOptions{})

		var keyErr *llm.ErrNoAPIKey
		require.ErrorAs(t, err, &keyErr)
	})

	t.Run("missing_base_url_fails_at_construction", func(t *testing.T) {
		cfg := oneProvider("") // no flavor default: openai-completions needs an explicit base
		_, _, err := NewClient("local", cfg, "qwen-7b", RegistryOptions{})
		assert.ErrorIs(t, err, llm.ErrNoBaseURL)
	})
}

func TestProvidersClient(t *testing.T) {
	t.Parallel()

	t.Run("construction_missing_key", func(t *testing.T) {
		f := config.File{Providers: map[string]config.ProviderConfig{"anthropic": {
			BaseURL: "http://registry.test", APIKeyEnv: "LLM_CLIENT_TEST_UNSET_KEY",
			Models: []config.ModelConfig{{ID: "m1"}},
		}}}
		reg, _ := NewRegistry(f, nil, RegistryOptions{Env: func(string) string { return "" }})
		m, err := reg.Resolve("anthropic/m1")
		require.NoError(t, err)

		_, err = NewProviders(reg).Client(m)
		var keyErr *llm.ErrNoAPIKey
		require.ErrorAs(t, err, &keyErr)
		assert.Equal(t, "LLM_CLIENT_TEST_UNSET_KEY", keyErr.EnvVar)
	})

	t.Run("construction_missing_base_url", func(t *testing.T) {
		f := config.File{Providers: map[string]config.ProviderConfig{"custom": { // no flavor default to fall back on
			APIKey: "k", Models: []config.ModelConfig{{ID: "m1"}},
		}}}
		reg, _ := NewRegistry(f, nil, RegistryOptions{})
		m, err := reg.Resolve("custom/m1")
		require.NoError(t, err)

		_, err = NewProviders(reg).Client(m)
		assert.ErrorIs(t, err, llm.ErrNoBaseURL)
	})

	t.Run("construction_unknown_provider", func(t *testing.T) {
		reg, _ := NewRegistry(config.File{}, nil, RegistryOptions{})
		_, err := NewProviders(reg).Client(llm.Model{Provider: "nowhere", ID: "m1"})
		assert.ErrorIs(t, err, llm.ErrNoProvider)
	})

	t.Run("sends_the_bound_model", func(t *testing.T) {
		srv, sent := recordServer(t, "anthropic/text.sse", "text/event-stream")
		c := boundClient(t, anthropicFile(srv.URL))
		assert.Equal(t, "anthropic/m1", c.Model().Key())

		// the caller's llm.Model is overwritten: the client is the model that answers
		other := llm.Model{Provider: "openai", ID: "gpt-5"}
		st, err := c.Stream(t.Context(), llm.Request{Model: other,
			Messages: []llm.Message{llm.Text(llm.RoleUser, "hi")}})
		require.NoError(t, err)
		assert.Equal(t, "Hello there", textOf(collect(t, st)))
		out, err := c.Complete(t.Context(), llm.Request{Model: other,
			Messages: []llm.Message{llm.Text(llm.RoleUser, "hi")}})
		require.NoError(t, err)

		assert.Equal(t, llm.BlockList{llm.TextBlock{Text: "Hello there"}}, out.Message.Content)
		requests := sent()
		require.Len(t, requests, 2)
		for _, r := range requests {
			assert.Equal(t, "/v1/messages", r.Path)
			assert.Contains(t, string(r.Body), `"model":"m1"`)
		}
	})

	t.Run("edited_base_url_reaches_client", func(t *testing.T) {
		// an edited models file rebuilds the adapter under a client held across
		// the edit, so the next call hits the endpoint the file names now
		first, sentFirst := recordServer(t, "anthropic/text.sse", "text/event-stream")
		second, sentSecond := recordServer(t, "anthropic/text.sse", "text/event-stream")
		c := boundClient(t, anthropicFile(first.URL))

		st, err := c.Stream(t.Context(), llm.Request{Messages: []llm.Message{llm.Text(llm.RoleUser, "hi")}})
		require.NoError(t, err)
		collect(t, st)
		require.Len(t, sentFirst(), 1)

		reg := c.providers.reg
		// the base URL edit alone makes a new era, so the adapter must rebuild
		require.Empty(t, reg.SetFile(anthropicFile(second.URL)))

		st, err = c.Stream(t.Context(), llm.Request{Messages: []llm.Message{llm.Text(llm.RoleUser, "hi")}})
		require.NoError(t, err)
		collect(t, st)
		assert.Len(t, sentFirst(), 1) // the old endpoint saw nothing new
		assert.Len(t, sentSecond(), 1)
	})

	t.Run("vanished_model_keeps_serving", func(t *testing.T) {
		// a model that left the catalogue keeps its bound definition, as the
		// registry's active pointer does: the provider still serves it
		srv, sent := recordServer(t, "anthropic/text.sse", "text/event-stream")
		c := boundClient(t, anthropicFile(srv.URL))
		warnings := c.providers.reg.SetFile(config.File{Providers: map[string]config.ProviderConfig{
			"anthropic": {BaseURL: srv.URL, APIKey: "k"},
		}})
		require.Len(t, warnings, 1) // the removal is reported, never silently applied

		assert.Equal(t, "anthropic/m1", c.Model().Key())
		_, err := c.Complete(t.Context(), llm.Request{Messages: []llm.Message{llm.Text(llm.RoleUser, "hi")}})
		require.NoError(t, err)
		assert.Len(t, sent(), 1)
	})
}

func TestClientCountTokens(t *testing.T) {
	t.Parallel()

	t.Run("exact_count", func(t *testing.T) {
		srv, sent := recordServer(t, "anthropic/count_tokens.json", "application/json")
		c := boundClient(t, anthropicFile(srv.URL))

		// the caller's llm.Model is overwritten like Complete does
		other := llm.Model{Provider: "openai", ID: "gpt-5"}
		n, err := c.CountTokens(t.Context(), llm.Request{Model: other,
			Messages: []llm.Message{llm.Text(llm.RoleUser, "hi")}})
		require.NoError(t, err)
		assert.Equal(t, 1234, n)

		requests := sent()
		require.Len(t, requests, 1)
		assert.Equal(t, "/v1/messages/count_tokens", requests[0].Path)
		assert.Contains(t, string(requests[0].Body), `"model":"m1"`)
	})

	t.Run("no_tokenizer_endpoint", func(t *testing.T) {
		f := config.File{Providers: map[string]config.ProviderConfig{"responses": {
			API:     llm.DialectOpenAIResponses,
			BaseURL: "http://registry.test/v1", APIKey: "k",
			Models: []config.ModelConfig{{ID: "m1"}},
		}}}
		reg, warnings := NewRegistry(f, nil, RegistryOptions{Env: func(string) string { return "" }})
		require.Empty(t, warnings)
		m, err := reg.Resolve("responses/m1")
		require.NoError(t, err)
		c, err := NewProviders(reg).Client(m)
		require.NoError(t, err)

		_, err = c.CountTokens(t.Context(), llm.Request{Messages: []llm.Message{llm.Text(llm.RoleUser, "hi")}})
		assert.ErrorIs(t, err, llm.ErrNoTokenizer)
	})
}

// collect drains s and returns every event. Test helper.
func collect(t *testing.T, s llm.Stream) []llm.Event {
	t.Helper()

	var out []llm.Event
	for ev, ok := s.Next(); ok; ev, ok = s.Next() {
		out = append(out, ev)
	}
	return out
}

// textOf joins the stream's text deltas.
func textOf(events []llm.Event) string {
	var b strings.Builder
	for _, ev := range events {
		if ev.Type == llm.EventTextDelta {
			b.WriteString(ev.Text)
		}
	}
	return b.String()
}

func TestClientName(t *testing.T) {
	t.Parallel()

	c := boundClient(t, anthropicFile("http://registry.test"))
	assert.Equal(t, "anthropic", c.Name())

	// the compile-time assertions in client.go pin the interfaces; this pins the
	// value Name carries
	var provider llm.Provider = c
	assert.Equal(t, "anthropic", provider.Name())
}

func TestClientModelCopy(t *testing.T) {
	t.Parallel()

	srv, sent := recordServer(t, "anthropic/text.sse", "text/event-stream")
	c := boundClient(t, anthropicFile(srv.URL))

	t.Run("mutating_the_returned_model_is_local", func(t *testing.T) {
		mutateModel(c.Model())
		assert.Equal(t, "m1", c.Model().ID)
	})

	t.Run("stream_still_works_after_mutation", func(t *testing.T) {
		m := c.Model()
		m.Headers = map[string]string{"X-Tenant": "t1"}
		if m.Caps.LevelMap == nil {
			m.Caps.LevelMap = map[llm.Level]*string{}
		}
		m.Caps.LevelMap[llm.LevelHigh] = ptr("edited")

		s, err := c.Stream(t.Context(), llm.Request{Messages: []llm.Message{llm.Text(llm.RoleUser, "hi")}})
		require.NoError(t, err)
		for {
			if _, ok := s.Next(); !ok {
				break
			}
		}
		require.NoError(t, s.Err())
		assert.Len(t, sent(), 1) // the mutated copy never reached the request path
	})
}
