package config

import (
	"encoding/json"
	"os"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	llmconfig "github.com/jentfoo/ajent/llm/config"
)

func TestSaveUserModelsFile(t *testing.T) {
	t.Setenv(EnvHome, t.TempDir())

	want := llmconfig.File{DefaultModel: "zai/glm-5", Providers: map[string]llmconfig.ProviderConfig{
		"zai":   {APIKeyEnv: "ZAI_API_KEY", Models: []llmconfig.ModelConfig{{ID: "glm-5"}}},
		"other": {APIKey: "literal"},
	}}
	_, err := SaveUserModelsFile(want)
	require.NoError(t, err)

	got, warnings, err := LoadUserModelsFile()
	require.NoError(t, err)
	assert.Empty(t, warnings)
	assert.Equal(t, want, got.File)

	path, err := UserPath(ModelsFileName)
	require.NoError(t, err)
	info, err := os.Stat(path)
	require.NoError(t, err)
	if runtime.GOOS != "windows" {
		assert.Zero(t, info.Mode().Perm()&0o077)
	}

	lockPath, err := UserPath("saves.lock")
	require.NoError(t, err)
	assert.FileExists(t, lockPath) // user-file saves take the cross-process save lock

	t.Run("unknown_keys_survive_a_rewrite", func(t *testing.T) {
		path, err := UserPath(ModelsFileName)
		require.NoError(t, err)
		existing := `{` +
			`"defaultModel": "zai/glm-5", ` +
			`"handwrittenNote": true,` +
			`"providers": {"zai": {` +
			`"apiKeyEnv": "ZAI_API_KEY", "futureField": 7,` +
			`"models": [{"id": "glm-5", "vendorHint": "beta", "compactThreshold": 0.6}]}}}`
		require.NoError(t, os.WriteFile(path, []byte(existing), SecretPerm))

		_, err = SaveUserModelsFile(want)
		require.NoError(t, err)

		data, err := os.ReadFile(path)
		require.NoError(t, err)
		var doc map[string]any
		require.NoError(t, json.Unmarshal(data, &doc))
		assert.Equal(t, true, doc["handwrittenNote"])
		zai := doc["providers"].(map[string]any)["zai"].(map[string]any)
		assert.InDelta(t, 7.0, zai["futureField"], 0)
		model := zai["models"].([]any)[0].(map[string]any)
		assert.Equal(t, "beta", model["vendorHint"]) // paired by id with the saved entry
		// compactThreshold is harness policy outside the llm module's schema; a wizard save must
		// not silently strip it from a hand-tuned file
		assert.InDelta(t, 0.6, model["compactThreshold"], 0)
	})

	t.Run("dropped_known_fields_stay_dropped", func(t *testing.T) {
		path, err := UserPath(ModelsFileName)
		require.NoError(t, err)
		existing := `{"providers": {"gone": {}, "zai": {"apiKeyEnv": "ZAI_API_KEY", "disabled": true}}}`
		require.NoError(t, os.WriteFile(path, []byte(existing), SecretPerm))

		_, err = SaveUserModelsFile(want)
		require.NoError(t, err)

		got, _, err := LoadUserModelsFile()
		require.NoError(t, err)
		assert.NotContains(t, got.File.Providers, "gone")
		assert.False(t, got.File.Providers["zai"].Disabled) // governed by the saved value
	})

	t.Run("comments_warn_when_save_lands", func(t *testing.T) {
		path, err := UserPath(ModelsFileName)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(path, []byte("{ // hand edited\n}\n"), SecretPerm))

		warns, err := SaveUserModelsFile(want)
		require.NoError(t, err)
		require.Len(t, warns, 1)
		assert.Contains(t, warns[0], "comments")

		got, warnings, err := LoadUserModelsFile()
		require.NoError(t, err)
		assert.Equal(t, want, got.File)
		assert.Empty(t, warnings)
	})

	t.Run("trailing_comma_only_saves_silently", func(t *testing.T) {
		path, err := UserPath(ModelsFileName)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(path, []byte("{\n  \"providers\": {},\n}\n"), SecretPerm))

		warns, err := SaveUserModelsFile(want)
		require.NoError(t, err)
		assert.Empty(t, warns) // a trailing comma is fixed, not content lost

		got, warnings, err := LoadUserModelsFile()
		require.NoError(t, err)
		assert.Equal(t, want, got.File)
		assert.Empty(t, warnings)
	})

	t.Run("malformed_existing_file_is_an_error", func(t *testing.T) {
		path, err := UserPath(ModelsFileName)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(path, []byte("{ nope"), SecretPerm))

		_, err = SaveUserModelsFile(want)
		require.Error(t, err)
		assert.Contains(t, err.Error(), path) // the refusal names its file
	})

	t.Run("trailing_bytes_refusal_names_the_file", func(t *testing.T) {
		path, err := UserPath(ModelsFileName)
		require.NoError(t, err)
		junked := "{\n  \"providers\": {}\n} junk\n"
		require.NoError(t, os.WriteFile(path, []byte(junked), SecretPerm))

		warns, err := SaveUserModelsFile(want)
		require.Error(t, err)
		assert.Empty(t, warns) // nothing was written, so no comment loss to report
		assert.Contains(t, err.Error(), path)
		assert.Contains(t, err.Error(), ":3:3") // and points at the trailing junk

		data, err := os.ReadFile(path)
		require.NoError(t, err)
		assert.Equal(t, junked, string(data)) // the hand edit is left untouched
	})
}
