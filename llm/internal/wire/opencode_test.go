package wire

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jentfoo/ajent/llm"
)

func TestParseOpenCodeModels(t *testing.T) {
	t.Parallel()

	read := func(name string) []byte {
		t.Helper()
		data, err := os.ReadFile(filepath.Join("..", "..", "testdata", "opencode", name))
		require.NoError(t, err)
		return data
	}

	t.Run("zen_list_native_protocols", func(t *testing.T) {
		got, err := parseOpenCodeModels(read("models.json"))
		require.NoError(t, err)
		// three chat models on a protocol ajent speaks; Gemini, embedding and
		// decision models sit on others
		require.Len(t, got, 3)

		responses, messages, completions := got[0], got[1], got[2]
		assert.Equal(t, "gpt-5.5", responses.ID)
		assert.Equal(t, llm.DialectOpenAIResponses, responses.API)
		assert.Equal(t, "https://opencode.ai/inference/openai/v1", responses.BaseURL)

		assert.Equal(t, "claude-haiku-4-5", messages.ID)
		assert.Equal(t, llm.DialectAnthropic, messages.API)
		// the messages adapter spells /v1/messages out itself
		assert.Equal(t, "https://opencode.ai/inference/anthropic", messages.BaseURL)

		assert.Equal(t, "big-pickle", completions.ID)
		assert.Equal(t, llm.DialectOpenAICompletions, completions.API)
		assert.Equal(t, "https://opencode.ai/inference/openai/v1", completions.BaseURL)
	})

	t.Run("limits_reasoning_and_media_types", func(t *testing.T) {
		got, err := parseOpenCodeModels(read("models.json"))
		require.NoError(t, err)
		responses := got[0]
		require.NotNil(t, responses.ContextWindow)
		assert.Equal(t, 1050000, *responses.ContextWindow)
		require.NotNil(t, responses.MaxTokens)
		assert.Equal(t, 128000, *responses.MaxTokens)
		require.NotNil(t, responses.Reasoning)
		assert.True(t, *responses.Reasoning)
		// media types name images as specifically as "image/jpeg"
		assert.Equal(t, []llm.Modality{llm.ModalityText, llm.ModalityImage}, responses.Input)
	})

	t.Run("go_list_prefers_recommended", func(t *testing.T) {
		got, err := parseOpenCodeModels(read("models-go.json"))
		require.NoError(t, err)
		// minimax-m4 is listed on chat-completions and messages, and OpenCode
		// recommends chat-completions; Gemini sits on Google's protocols alone
		require.Len(t, got, 4)
		byID := map[string]int{}
		for i, m := range got {
			byID[m.ID] = i
		}
		m4 := got[byID["minimax-m4"]]
		assert.Equal(t, llm.DialectOpenAICompletions, m4.API)
		assert.Equal(t, "https://opencode.ai/inference/go/openai/v1", m4.BaseURL)
		claude := got[byID["claude-haiku-5-5"]]
		assert.Equal(t, llm.DialectAnthropic, claude.API)
		assert.Equal(t, "https://opencode.ai/inference/go/anthropic", claude.BaseURL)
		assert.NotContains(t, byID, "gemini-4-argon")
	})

	t.Run("toolless_and_blank_dropped", func(t *testing.T) {
		got, err := parseOpenCodeModels([]byte(`{"data":[` +
			`{"id":"a","api":{"chat-completions":{"base_url":"https://h/v1"}},` +
			`"capabilities":{"tools":{"supported":false}}},` +
			`{"id":"","api":{"chat-completions":{"base_url":"https://h/v1"}}},` +
			`{"id":"b","api":{"chat-completions":{"base_url":"https://h/v1"}}}]}`))
		require.NoError(t, err)
		require.Len(t, got, 1)
		assert.Equal(t, "b", got[0].ID)
		assert.Equal(t, "b", got[0].Name)
		assert.Nil(t, got[0].Reasoning) // the list said nothing, so the flavor decides
	})

	t.Run("malformed_body_errors", func(t *testing.T) {
		_, err := parseOpenCodeModels([]byte(`not json`))
		assert.Error(t, err)
	})
}

func TestOpenCodeEndpoint(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		apis        map[string]openCodeAPI
		recommended string
		wantDialect llm.Dialect
		wantBase    string
	}{
		{"recommended_wins",
			map[string]openCodeAPI{"messages": {BaseURL: "https://h/anthropic/v1"}, "chat-completions": {BaseURL: "https://h/openai/v1"}},
			"chat-completions", llm.DialectOpenAICompletions, "https://h/openai/v1"},
		{"native_before_generic",
			map[string]openCodeAPI{"chat-completions": {BaseURL: "https://h/openai/v1"}, "responses": {BaseURL: "https://h/openai/v1"}},
			"", llm.DialectOpenAIResponses, "https://h/openai/v1"},
		{"unspeakable_recommendation_falls_through",
			map[string]openCodeAPI{"interactions": {BaseURL: "https://h/google/v1beta"}, "chat-completions": {BaseURL: "https://h/openai/v1"}},
			"interactions", llm.DialectOpenAICompletions, "https://h/openai/v1"},
		{"messages_base_drops_the_v1",
			map[string]openCodeAPI{"messages": {BaseURL: "https://h/anthropic/v1/"}},
			"messages", llm.DialectAnthropic, "https://h/anthropic"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dialect, baseURL, ok := openCodeEndpoint(tc.apis, tc.recommended)
			require.True(t, ok)
			assert.Equal(t, tc.wantDialect, dialect)
			assert.Equal(t, tc.wantBase, baseURL)
		})
	}

	t.Run("unspeakable_or_endpointless_is_skipped", func(t *testing.T) {
		for _, apis := range []map[string]openCodeAPI{
			{"generate-content": {BaseURL: "https://h/google/v1beta"}},
			{"chat-completions": {}},
			{},
		} {
			_, _, ok := openCodeEndpoint(apis, "chat-completions")
			assert.False(t, ok, apis)
		}
	})
}
