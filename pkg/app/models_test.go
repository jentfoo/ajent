package app

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	llmconfig "github.com/jentfoo/ajent/llm/config"
	"github.com/jentfoo/ajent/pkg/config"
)

func TestSaveModelsCache(t *testing.T) {
	t.Parallel()

	t.Run("round_trips", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), config.ModelsFileName)
		entries := map[string]llmconfig.CacheEntry{
			"openrouter": {Models: []llmconfig.ModelConfig{{ID: "m1", ContextWindow: ptrTo(1000)}},
				CheckedAt: 1700000000000, ETag: `W/"x"`},
		}
		require.NoError(t, saveModelsCache(path, entries))

		got := loadModelsCache(path)
		require.Contains(t, got, "openrouter")
		assert.Equal(t, entries["openrouter"].ETag, got["openrouter"].ETag)
		require.Len(t, got["openrouter"].Models, 1)
		assert.Equal(t, 1000, *got["openrouter"].Models[0].ContextWindow)
	})

	t.Run("written_privately", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), config.ModelsFileName)
		require.NoError(t, saveModelsCache(path, nil))
		assert.Empty(t, config.CheckSecretPerms(path))
	})
}

func TestLoadModelsCache(t *testing.T) {
	t.Parallel()

	t.Run("missing_file_is_nil", func(t *testing.T) {
		assert.Empty(t, loadModelsCache(filepath.Join(t.TempDir(), "absent.json")))
	})

	t.Run("corrupt_file_is_nil", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), config.ModelsFileName)
		require.NoError(t, os.WriteFile(path, []byte(`{`), 0o600))
		assert.Empty(t, loadModelsCache(path))
	})

	t.Run("wrong_version_is_discarded", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), config.ModelsFileName)
		require.NoError(t, os.WriteFile(path,
			[]byte(`{"version":99,"providers":{"a":{"models":[{"id":"m"}]}}}`), 0o600))
		assert.Empty(t, loadModelsCache(path))
	})
}
