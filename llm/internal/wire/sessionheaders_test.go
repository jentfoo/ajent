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
		t.Cleanup(func() { _ = s.Close() })
		for ev, ok := s.Next(); ok; _, ok = s.Next() {
			_ = ev
		}

		assert.Equal(t, "sess-1", got.Header.Get("session_id"))
		assert.Equal(t, "sess-1", got.Header.Get("x-client-request-id"))
	})

	t.Run("compat_openrouter_format", func(t *testing.T) {
		srv, got := sseServer(t, "compat/text.sse")
		p := newCompatTestProvider(t, srv.URL)
		m := compatModel(func(c *llm.Capabilities) { c.SessionAffinity = true; c.SessionAffinityFormat = llm.AffinityOpenRouter })

		s, err := p.Stream(t.Context(), llm.Request{Model: m, SessionID: "sess-1"})
		require.NoError(t, err)
		t.Cleanup(func() { _ = s.Close() })
		for ev, ok := s.Next(); ok; _, ok = s.Next() {
			_ = ev
		}

		assert.Equal(t, "sess-1", got.Header.Get("x-session-id"))
	})

	t.Run("model_headers_not_mutated", func(t *testing.T) {
		m := responsesModel(func(c *llm.Capabilities) { c.SessionAffinity = true })
		m.Headers = map[string]string{"X-Keep": "yes"}
		srv, got := sseServer(t, "openai/text.sse")
		p := newResponsesTestProvider(t, srv.URL)

		s, err := p.Stream(t.Context(), llm.Request{Model: m, SessionID: "sess-1"})
		require.NoError(t, err)
		t.Cleanup(func() { _ = s.Close() })
		for ev, ok := s.Next(); ok; _, ok = s.Next() {
			_ = ev
		}

		assert.Equal(t, "yes", got.Header.Get("X-Keep"))
		assert.NotContains(t, m.Headers, "session_id")
	})

	t.Run("request_headers_win_over_model_and_session", func(t *testing.T) {
		m := responsesModel(func(c *llm.Capabilities) { c.SessionAffinity = true })
		m.Headers = map[string]string{"X-Tenant": "model"}
		srv, got := sseServer(t, "openai/text.sse")
		p := newResponsesTestProvider(t, srv.URL)

		s, err := p.Stream(t.Context(), llm.Request{Model: m, SessionID: "sess-1",
			Headers: map[string]string{"X-Tenant": "request", "session_id": "mine"}})
		require.NoError(t, err)
		t.Cleanup(func() { _ = s.Close() })
		for ev, ok := s.Next(); ok; _, ok = s.Next() {
			_ = ev
		}

		assert.Equal(t, "request", got.Header.Get("X-Tenant"))
		assert.Equal(t, "mine", got.Header.Get("session_id")) // overrides the affinity value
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
		t.Cleanup(func() { _ = s.Close() })
		for ev, ok := s.Next(); ok; _, ok = s.Next() {
			_ = ev
		}

		assert.Equal(t, "model", got.Header.Get("X-Provider")) // model over provider
		assert.Equal(t, "request", got.Header.Get("X-Tenant"))
	})
}
