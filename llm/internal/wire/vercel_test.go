package wire

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jentfoo/ajent/llm"
)

func TestParseVercelGatewayModels(t *testing.T) {
	t.Parallel()

	data, err := os.ReadFile(filepath.Join("..", "..", "testdata", "vercel", "models.json"))
	require.NoError(t, err)

	got, err := parseVercelGatewayModels(data)
	require.NoError(t, err)
	// the fixture lists six models, three of them tool-capable language models
	require.Len(t, got, 3)

	t.Run("slug_ids_and_names", func(t *testing.T) {
		assert.Equal(t, "openai/gpt-5", got[0].ID)
		assert.Equal(t, "GPT-5", got[0].Name)
		assert.Equal(t, "anthropic/claude-sonnet-4.5", got[1].ID)
		assert.Equal(t, "Claude Sonnet 4.5", got[1].Name)
	})

	t.Run("limits_and_modalities", func(t *testing.T) {
		require.NotNil(t, got[0].ContextWindow)
		assert.Equal(t, 400000, *got[0].ContextWindow)
		require.NotNil(t, got[0].MaxTokens)
		assert.Equal(t, 128000, *got[0].MaxTokens)
		assert.Equal(t, []llm.Modality{llm.ModalityText, llm.ModalityImage}, got[0].Input)
	})

	t.Run("reasoning_follows_the_tag", func(t *testing.T) {
		require.NotNil(t, got[0].Reasoning)
		assert.True(t, *got[0].Reasoning)
		// a tool-capable model without the tag reasons off, so no effort is sent
		require.NotNil(t, got[2].Reasoning)
		assert.False(t, *got[2].Reasoning)
		assert.Nil(t, got[2].Input) // text only, left to the resolution default
	})

	t.Run("blank_id_dropped_untyped_kept", func(t *testing.T) {
		// a tool-capable entry naming no type still reads as a chat model
		got, err := parseVercelGatewayModels([]byte(`{"data":[` +
			`{"id":"","type":"language","tags":["tool-use"]},` +
			`{"id":"x/y","tags":["tool-use"]}]}`))
		require.NoError(t, err)
		require.Len(t, got, 1)
		assert.Equal(t, "x/y", got[0].ID)
		assert.Equal(t, "x/y", got[0].Name) // the name falls back to the id
	})

	t.Run("malformed_body_errors", func(t *testing.T) {
		_, err := parseVercelGatewayModels([]byte(`not json`))
		assert.Error(t, err)
	})
}
