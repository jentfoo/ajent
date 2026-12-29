package wire

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jentfoo/ajent/llm"
)

func TestProfileFor(t *testing.T) {
	t.Parallel()

	t.Run("openrouter_base_url_wins_over_key", func(t *testing.T) {
		p := profileFor("myrouter", llm.FlavorGeneric, "https://openrouter.ai/api/v1", nil)
		assert.NotNil(t, p.decorate)
		assert.NotNil(t, p.extra) // reasoning_details capture, what caps already detected
		assert.Empty(t, p.path)   // the base appends the default path verbatim
	})

	t.Run("openrouter_key_with_foreign_base_keeps_flavor", func(t *testing.T) {
		p := profileFor("myrouter", llm.FlavorOpenRouter, "https://proxy.internal", nil)
		assert.NotNil(t, p.decorate)
		assert.NotNil(t, p.extra)
	})

	t.Run("openrouter_detection_beats_a_local_flavor", func(t *testing.T) {
		// a pathological pairing still resolves to the detected endpoint
		p := profileFor("myserver", llm.FlavorLlamaCpp, "https://openrouter.ai/api/v1", nil)
		assert.Empty(t, p.path)
	})

	t.Run("local_flavors_pin_the_v1_path", func(t *testing.T) {
		for _, flavor := range []llm.Flavor{llm.FlavorLlamaCpp, llm.FlavorLMStudio} {
			for _, base := range []string{"http://localhost:8080", "http://localhost:8080/v1"} {
				p := profileFor("myserver", flavor, base, nil)
				assert.Equal(t, localChatPath, p.path, "%s %s", flavor, base)
			}
		}
	})

	t.Run("hosted_flavors_append_verbatim", func(t *testing.T) {
		// an external models.json resolves by appending /chat/completions verbatim,
		// so a configuration written elsewhere drops in unchanged
		for _, flavor := range []llm.Flavor{llm.FlavorGeneric, llm.FlavorDeepSeek, llm.FlavorZAI, llm.FlavorOpenAI} {
			p := profileFor("myserver", flavor, "http://localhost:8080", nil)
			assert.Empty(t, p.path, flavor.String())
		}
	})
}

func TestNewAdapter(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		dialect llm.Dialect
		flavor  llm.Flavor
		want    string
	}{
		{name: "anthropic", dialect: llm.DialectAnthropic, want: "*wire.anthropicProvider"},
		{name: "responses", dialect: llm.DialectOpenAIResponses, want: "*wire.responsesProvider"},
		{name: "completions", dialect: llm.DialectOpenAICompletions, want: "*wire.compatProvider"},
		{name: "mistral_conversations", dialect: llm.DialectMistralConversations, want: "*wire.mistralProvider"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p, err := NewAdapter(AdapterOptions{Name: "p", Flavor: tc.flavor, Dialect: tc.dialect,
				BaseURL: "https://host.example/v1"})
			require.NoError(t, err)
			assert.Equal(t, tc.want, fmt.Sprintf("%T", p))
			assert.Equal(t, "p", p.Name())
		})
	}

	t.Run("mistral_base_keeps_its_prefix", func(t *testing.T) {
		// only the local chat flavors pin /v1 themselves; mistral appends its
		// path to the configured base verbatim
		srv, got := sseServer(t, "mistral/text.sse")
		p, err := NewAdapter(AdapterOptions{Name: "mistral", Flavor: llm.FlavorMistral,
			Dialect: llm.DialectMistralConversations, BaseURL: srv.URL + "/v1"})
		require.NoError(t, err)

		s, err := p.Stream(t.Context(), llm.Request{Model: mistralModel(nil)})
		require.NoError(t, err)
		collect(t, s)
		assert.Equal(t, "/v1/chat/completions", got.Path)
	})

	t.Run("unknown_dialect_refuses", func(t *testing.T) {
		_, err := NewAdapter(AdapterOptions{Name: "p", Dialect: llm.DialectUnknown, BaseURL: "https://host.example"})
		assert.ErrorIs(t, err, llm.ErrNoDialect)
	})
}

func TestStripV1Suffix(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		url  string
		want string
	}{
		{"bare_host", "http://localhost:8080", "http://localhost:8080"},
		{"v1_base", "http://localhost:8080/v1", "http://localhost:8080"},
		{"v1_base_slash", "http://localhost:8080/v1/", "http://localhost:8080"},
		{"double_slash", "http://localhost:8080//v1", "http://localhost:8080/"},
		{"v1beta_kept", "https://host/v1beta", "https://host/v1beta"},
		{"deep_path_kept", "https://host/api/coding/v4", "https://host/api/coding/v4"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, stripV1Suffix(tc.url))
		})
	}
}
