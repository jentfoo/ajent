package wire

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jentfoo/ajent/llm"
)

func TestSessionAffinityHeaders(t *testing.T) {
	t.Parallel()

	t.Run("anthropic_adds_x_session_affinity", func(t *testing.T) {
		srv, got := sseServer(t, "anthropic/text.sse")
		p := newAnthropicTestProvider(t, srv.URL)
		m := anthropicModel(func(c *llm.Capabilities) { c.SessionAffinity = true })

		s, err := p.Stream(t.Context(), llm.Request{Model: m, SessionID: "sess-1"})
		require.NoError(t, err)
		collect(t, s)

		assert.Equal(t, "sess-1", got.Header.Get("x-session-affinity"))
	})

	t.Run("anthropic_no_beta_still_affixed", func(t *testing.T) {
		srv, got := sseServer(t, "anthropic/text.sse")
		p := newAnthropicTestProvider(t, srv.URL)
		// no reasoning: the shared-headers path must still apply it
		m := anthropicModel(func(c *llm.Capabilities) { c.SessionAffinity = true; c.Reasoning = false })

		s, err := p.Stream(t.Context(), llm.Request{Model: m, SessionID: "sess-1"})
		require.NoError(t, err)
		collect(t, s)

		assert.Equal(t, "sess-1", got.Header.Get("x-session-affinity"))
	})

	t.Run("anthropic_omits_when_not_gated", func(t *testing.T) {
		srv, got := sseServer(t, "anthropic/text.sse")
		p := newAnthropicTestProvider(t, srv.URL)

		s, err := p.Stream(t.Context(), llm.Request{Model: anthropicModel(nil), SessionID: "sess-1"})
		require.NoError(t, err)
		collect(t, s)

		assert.Empty(t, got.Header.Get("x-session-affinity"))
	})

	t.Run("responses_openai_format", func(t *testing.T) {
		srv, got := sseServer(t, "openai/text.sse")
		p := newResponsesTestProvider(t, srv.URL)
		m := responsesModel(func(c *llm.Capabilities) { c.SessionAffinity = true })

		s, err := p.Stream(t.Context(), llm.Request{Model: m, SessionID: "sess-1"})
		require.NoError(t, err)
		collect(t, s)

		assert.Equal(t, "sess-1", got.Header.Get("session-id"))
		assert.Equal(t, "sess-1", got.Header.Get("x-session-id"))
		assert.Equal(t, "sess-1", got.Header.Get("x-client-request-id"))
		assert.Empty(t, got.Header.Get("session_id")) // underscore spelling dropped
	})

	t.Run("completions_openai_format", func(t *testing.T) {
		srv, got := sseServer(t, "compat/text.sse")
		p := newCompatTestProvider(t, srv.URL)
		m := compatModel(func(c *llm.Capabilities) { c.SessionAffinity = true })

		s, err := p.Stream(t.Context(), llm.Request{Model: m, SessionID: "sess-1"})
		require.NoError(t, err)
		collect(t, s)

		assert.Equal(t, "sess-1", got.Header.Get("x-session-id"))
		assert.Equal(t, "sess-1", got.Header.Get("x-client-request-id"))
		assert.Equal(t, "sess-1", got.Header.Get("x-session-affinity"))
		assert.Empty(t, got.Header.Get("session_id"))
	})

	t.Run("compat_openrouter_format", func(t *testing.T) {
		srv, got := sseServer(t, "compat/text.sse")
		p := newCompatTestProvider(t, srv.URL)
		m := compatModel(func(c *llm.Capabilities) { c.SessionAffinity = true; c.SessionAffinityFormat = llm.AffinityOpenRouter })

		s, err := p.Stream(t.Context(), llm.Request{Model: m, SessionID: "sess-1"})
		require.NoError(t, err)
		collect(t, s)

		assert.Equal(t, "sess-1", got.Header.Get("x-session-id"))
	})

	t.Run("compat_opencode_header", func(t *testing.T) {
		srv, got := sseServer(t, "compat/text.sse")
		p := newCompatTestProvider(t, srv.URL)
		m := compatModel(func(c *llm.Capabilities) { c.SessionAffinity = true; c.SessionAffinityFormat = llm.AffinityOpenCode })

		s, err := p.Stream(t.Context(), llm.Request{Model: m, SessionID: "sess-1"})
		require.NoError(t, err)
		collect(t, s)

		assert.Equal(t, "sess-1", got.Header.Get("x-opencode-session"))
		assert.Empty(t, got.Header.Get("x-session-id")) // the openai spellings stay off
	})

	t.Run("opencode_header_needs_session", func(t *testing.T) {
		srv, got := sseServer(t, "compat/text.sse")
		p := newCompatTestProvider(t, srv.URL)
		m := compatModel(func(c *llm.Capabilities) { c.SessionAffinity = true; c.SessionAffinityFormat = llm.AffinityOpenCode })

		s, err := p.Stream(t.Context(), llm.Request{Model: m})
		require.NoError(t, err)
		collect(t, s)

		assert.Empty(t, got.Header.Get("x-opencode-session"))
	})

	t.Run("anthropic_opencode_header", func(t *testing.T) {
		// opencode serves Claude models on anthropic-messages and reads the same
		// name there, so the format outranks the dialect's own
		srv, got := sseServer(t, "anthropic/text.sse")
		p := newAnthropicTestProvider(t, srv.URL)
		m := anthropicModel(func(c *llm.Capabilities) { c.SessionAffinity = true; c.SessionAffinityFormat = llm.AffinityOpenCode })

		s, err := p.Stream(t.Context(), llm.Request{Model: m, SessionID: "sess-1"})
		require.NoError(t, err)
		collect(t, s)

		assert.Equal(t, "sess-1", got.Header.Get("x-opencode-session"))
		assert.Empty(t, got.Header.Get("x-session-affinity"))
	})

	t.Run("model_headers_not_mutated", func(t *testing.T) {
		m := responsesModel(func(c *llm.Capabilities) { c.SessionAffinity = true })
		m.Headers = map[string]string{"X-Keep": "yes"}
		srv, got := sseServer(t, "openai/text.sse")
		p := newResponsesTestProvider(t, srv.URL)

		s, err := p.Stream(t.Context(), llm.Request{Model: m, SessionID: "sess-1"})
		require.NoError(t, err)
		collect(t, s)

		assert.Equal(t, "yes", got.Header.Get("X-Keep"))
		assert.NotContains(t, m.Headers, "session-id")
	})

	t.Run("request_headers_win_over_model_and_session", func(t *testing.T) {
		m := responsesModel(func(c *llm.Capabilities) { c.SessionAffinity = true })
		m.Headers = map[string]string{"X-Tenant": "model"}
		srv, got := sseServer(t, "openai/text.sse")
		p := newResponsesTestProvider(t, srv.URL)

		s, err := p.Stream(t.Context(), llm.Request{Model: m, SessionID: "sess-1",
			Headers: map[string]string{"X-Tenant": "request", "session-id": "mine"}})
		require.NoError(t, err)
		collect(t, s)

		assert.Equal(t, "request", got.Header.Get("X-Tenant"))
		assert.Equal(t, "mine", got.Header.Get("session-id")) // overrides the affinity value
	})

	t.Run("provider_model_and_request_layers_stack", func(t *testing.T) {
		// one header per layer: provider sets X-Provider, model overrides it, and
		// the request adds its own key nobody below carries
		srv, got := sseServer(t, "openai/text.sse")
		c, err := newHTTPClient(clientOptions{provider: "openai", baseURL: srv.URL,
			headers: map[string]string{"X-Provider": "prov"}})
		require.NoError(t, err)
		p := newResponsesProvider("openai", c)

		m := responsesModel(nil)
		m.Headers = map[string]string{"X-Provider": "model"}
		s, err := p.Stream(t.Context(), llm.Request{Model: m,
			Headers: map[string]string{"X-Tenant": "request"}})
		require.NoError(t, err)
		collect(t, s)

		assert.Equal(t, "model", got.Header.Get("X-Provider")) // model over provider
		assert.Equal(t, "request", got.Header.Get("X-Tenant"))
	})
}

func TestSessionAffinityKeys(t *testing.T) {
	t.Parallel()

	// exact names per dialect and format pair, hyphenated for nginx and Envoy
	tests := []struct {
		name    string
		dialect llm.Dialect
		format  string
		want    []string
	}{
		{"responses_openai", llm.DialectOpenAIResponses, "", []string{"session-id", "x-session-id", "x-client-request-id"}},
		{"responses_openrouter", llm.DialectOpenAIResponses, llm.AffinityOpenRouter, []string{"x-session-id"}},
		{"responses_nosession", llm.DialectOpenAIResponses, affinityNoSession, []string{"x-client-request-id"}},
		{"completions_openai", llm.DialectOpenAICompletions, "", []string{"x-session-id", "x-client-request-id", "x-session-affinity"}},
		{"completions_openrouter", llm.DialectOpenAICompletions, llm.AffinityOpenRouter, []string{"x-session-id"}},
		{"completions_nosession", llm.DialectOpenAICompletions, affinityNoSession, []string{"x-client-request-id"}},
		{"anthropic_openai", llm.DialectAnthropic, "", []string{"x-session-affinity"}},
		{"anthropic_openrouter", llm.DialectAnthropic, llm.AffinityOpenRouter, []string{"x-session-affinity"}},
		{"anthropic_nosession", llm.DialectAnthropic, affinityNoSession, []string{"x-session-affinity"}},
		{"responses_opencode", llm.DialectOpenAIResponses, llm.AffinityOpenCode, []string{"x-opencode-session"}},
		{"completions_opencode", llm.DialectOpenAICompletions, llm.AffinityOpenCode, []string{"x-opencode-session"}},
		{"anthropic_opencode", llm.DialectAnthropic, llm.AffinityOpenCode, []string{"x-opencode-session"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			keys := sessionAffinityKeys(llm.Capabilities{
				Dialect: tc.dialect, SessionAffinity: true, SessionAffinityFormat: tc.format,
			})
			assert.Equal(t, tc.want, keys)
			for _, k := range keys {
				assert.NotContains(t, k, "_")
			}
		})
	}

	t.Run("gated_off", func(t *testing.T) {
		assert.Nil(t, sessionAffinityKeys(llm.Capabilities{Dialect: llm.DialectOpenAIResponses}))
	})
}
