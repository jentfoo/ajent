package llm

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDialectUnmarshalText(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		input    string
		expected Dialect
	}{
		{"anthropic_messages", "anthropic-messages", DialectAnthropic},
		{"openai_responses", "openai-responses", DialectOpenAIResponses},
		{"openai_completions", "openai-completions", DialectOpenAICompletions},
		{"mistral_conversations", "mistral-conversations", DialectMistralConversations},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var got Dialect
			require.NoError(t, got.UnmarshalText([]byte(tc.input)))
			assert.Equal(t, tc.expected, got)
			assert.Equal(t, tc.input, got.String())
		})
	}

	t.Run("anthropic_alias_resolves", func(t *testing.T) {
		var got Dialect
		require.NoError(t, got.UnmarshalText([]byte("anthropic")))
		assert.Equal(t, DialectAnthropic, got)
	})

	t.Run("unsupported_is_not_an_error", func(t *testing.T) {
		// some configs name protocols ajent cannot speak. Failing on one would cost
		// the user every other provider in the file.
		var got Dialect
		require.NoError(t, got.UnmarshalText([]byte("google-generative-ai")))
		assert.Equal(t, DialectUnknown, got)
	})
}

func TestFlavorUnmarshalText(t *testing.T) {
	t.Parallel()

	t.Run("known_name", func(t *testing.T) {
		var got Flavor
		require.NoError(t, got.UnmarshalText([]byte("lmstudio")))
		assert.Equal(t, FlavorLMStudio, got)
		assert.Equal(t, "lmstudio", got.String())
	})

	t.Run("unknown_is_not_an_error", func(t *testing.T) {
		var got Flavor
		require.NoError(t, got.UnmarshalText([]byte("bogus")))
		assert.Equal(t, FlavorUnknown, got)
	})
}

func TestParseFlavor(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		in   string
		want Flavor
	}{
		{"canonical_name", "anthropic", FlavorAnthropic},
		{"case_insensitive", "Lmstudio", FlavorLMStudio},
		{"local_server_flavor", "llamacpp", FlavorLlamaCpp},
		{"vercel_gateway", "vercel-ai-gateway", FlavorVercelGateway},
		{"opencode", "opencode", FlavorOpenCode},
		{"opencode_go", "opencode-go", FlavorOpenCodeGo},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := ParseFlavor(tc.in)
			assert.True(t, ok)
			assert.Equal(t, tc.want, got)
		})
	}

	tests = []struct {
		name string
		in   string
		want Flavor
	}{
		{"unknown_name", "bogus", FlavorUnset},
		{"empty_is_unset", "", FlavorUnset},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := ParseFlavor(tc.in)
			assert.False(t, ok) // the caller warns rather than guessing
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestParseDialect(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		in   string
		want Dialect
	}{
		{"canonical_name", "openai-completions", DialectOpenAICompletions},
		{"case_insensitive", "Anthropic-Messages", DialectAnthropic},
		{"legacy_alias", "anthropic", DialectAnthropic},
		{"mistral_conversations", "mistral-conversations", DialectMistralConversations},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := ParseDialect(tc.in)
			assert.True(t, ok)
			assert.Equal(t, tc.want, got)
		})
	}

	for _, tc := range []struct {
		name string
		in   string
	}{{"unknown_name", "google-generative-ai"}, {"empty_is_unset", ""}} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := ParseDialect(tc.in)
			assert.False(t, ok)
			assert.Equal(t, DialectUnset, got)
		})
	}
}
