package app

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jentfoo/ajent/pkg/config"
	"github.com/jentfoo/ajent/pkg/llm"
)

// loadFixture copies a config fixture into a private temp file and loads it,
// since a checked in file cannot carry the 0600 mode a real one would.
func loadFixture(t *testing.T, name string) (llm.File, []string, error) {
	t.Helper()

	data, err := os.ReadFile(filepath.Join("testdata", "config", name))
	require.NoError(t, err)

	path := filepath.Join(t.TempDir(), config.ModelsFileName)
	require.NoError(t, os.WriteFile(path, data, config.SecretPerm))
	return loadModelsFile(path)
}

func TestLoadModelsFile(t *testing.T) {
	t.Parallel()

	t.Run("compat_style_file_loads_unchanged", func(t *testing.T) {
		f, warnings, err := loadFixture(t, "models_compat_style.json")
		require.NoError(t, err)
		assert.Empty(t, warnings)

		require.Len(t, f.Providers, 2)
		lms := f.Providers["lmstudio"]
		assert.Equal(t, "http://192.168.1.100:1111/v1", lms.BaseURL)
		assert.Equal(t, llm.DialectOpenAICompletions, lms.API)
		assert.Equal(t, "lmstudio", lms.APIKey)
		require.Len(t, lms.Models, 3)

		qwen := lms.Models[0]
		assert.Equal(t, "qwen3.6-27b-mtp", qwen.ID)
		require.NotNil(t, qwen.ContextWindow)
		assert.Equal(t, 200000, *qwen.ContextWindow)
		require.NotNil(t, qwen.Reasoning)
		assert.True(t, *qwen.Reasoning) // "reasoning": true
		require.NotNil(t, qwen.Compat.ThinkingFormat)
		assert.Equal(t, "qwen-chat-template", *qwen.Compat.ThinkingFormat)
		assert.Equal(t, []llm.Modality{llm.ModalityText, llm.ModalityImage}, qwen.Input)
	})

	t.Run("thinking_level_map_maps_every_level", func(t *testing.T) {
		f, _, err := loadFixture(t, "models_compat_style.json")
		require.NoError(t, err)

		deepseek := f.Providers["lmstudio"].Models[1]
		require.Len(t, deepseek.LevelMap, 7)
		require.NotNil(t, deepseek.LevelMap[llm.LevelXHigh])
		assert.Equal(t, "high", *deepseek.LevelMap[llm.LevelXHigh])

		minimax := f.Providers["lmstudio"].Models[2]
		require.Contains(t, minimax.LevelMap, llm.LevelOff)
		assert.Nil(t, minimax.LevelMap[llm.LevelOff]) // null disables reasoning at that level
	})

	t.Run("unknown_keys_warn_without_failing", func(t *testing.T) {
		f, warnings, err := loadFixture(t, "models_unknown_keys.json")
		require.NoError(t, err)
		require.Len(t, f.Providers, 1)

		joined := strings.Join(warnings, "\n")
		assert.Contains(t, joined, "bogusProviderKey")
	})

	t.Run("minimal_file", func(t *testing.T) {
		f, warnings, err := loadFixture(t, "models_minimal.json")
		require.NoError(t, err)
		assert.Empty(t, warnings)
		assert.Equal(t, "http://localhost:8080", f.Providers["llamacpp"].BaseURL)
	})

	t.Run("missing_file_is_not_an_error", func(t *testing.T) {
		f, warnings, err := loadModelsFile(filepath.Join(t.TempDir(), "absent.json"))
		require.NoError(t, err)
		assert.Empty(t, f.Providers)
		assert.Empty(t, warnings)
	})

	t.Run("blank_file_loads_as_absent", func(t *testing.T) {
		for _, body := range []string{"", " \t\n ", "// providers come later\n"} {
			path := filepath.Join(t.TempDir(), config.ModelsFileName)
			require.NoError(t, os.WriteFile(path, []byte(body), 0o600))

			f, warnings, err := loadModelsFile(path)
			require.NoError(t, err)
			assert.Empty(t, f.Providers)
			assert.Empty(t, warnings)
		}
	})

	t.Run("stray_documents_name_the_file", func(t *testing.T) {
		for _, body := range []string{"null", `[1]`, `"x"`} {
			path := filepath.Join(t.TempDir(), config.ModelsFileName)
			require.NoError(t, os.WriteFile(path, []byte(body), 0o600))

			_, warnings, err := loadModelsFile(path)
			assert.Empty(t, warnings) // startup aborts instead of loading an empty registry
			require.Error(t, err)
			assert.Contains(t, err.Error(), path)
			assert.Contains(t, err.Error(), "expected a JSON object")
		}
	})

	t.Run("malformed_json_names_the_file", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), config.ModelsFileName)
		require.NoError(t, os.WriteFile(path, []byte(`{"providers":`), 0o600))

		_, _, err := loadModelsFile(path)
		require.Error(t, err)
		assert.Contains(t, err.Error(), path)
	})

	t.Run("compat_quirks_load_unchanged", func(t *testing.T) {
		// line comments, a trailing comma and a duplicated key, exactly as
		// a real-world models.json carries them
		f, warnings, err := loadFixture(t, "models_compat_quirks.json")
		require.NoError(t, err)

		models := f.Providers["lmstudio"].Models
		require.Len(t, models, 1)
		assert.Equal(t, "deepseek-v4-flash-0731", models[0].ID)

		// the duplicate is surfaced rather than silently resolved
		joined := strings.Join(warnings, "\n")
		assert.Contains(t, joined, "duplicate key")
		assert.Contains(t, joined, "thinkingFormat")
	})

	t.Run("syntax_error_names_the_line", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), config.ModelsFileName)
		require.NoError(t, os.WriteFile(path,
			[]byte("{\n  \"providers\": {\n    \"a\": 1\n    \"b\": 2\n  }\n}"), 0o600))

		_, _, err := loadModelsFile(path)
		require.Error(t, err)
		assert.Contains(t, err.Error(), path+":4:")
	})

	t.Run("literal_key_in_readable_file_warns", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), config.ModelsFileName)
		require.NoError(t, os.WriteFile(path,
			[]byte(`{"providers":{"a":{"apiKey":"sk-secret"}}}`), 0o644))

		_, warnings, err := loadModelsFile(path)
		require.NoError(t, err)
		assert.Contains(t, strings.Join(warnings, "\n"), "chmod 600")
	})

	t.Run("no_literal_key_no_permission_warning", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), config.ModelsFileName)
		require.NoError(t, os.WriteFile(path,
			[]byte(`{"providers":{"a":{"apiKeyEnv":"A_KEY"}}}`), 0o644))

		_, warnings, err := loadModelsFile(path)
		require.NoError(t, err)
		assert.Empty(t, warnings)
	})
}

func TestModelConfigCompatParity(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), config.ModelsFileName)
	require.NoError(t, os.WriteFile(path, []byte(`{
  "providers": {
    "llamacpp": {
      "baseUrl": "http://localhost:8080",
      "name": "Local llama.cpp",
      "oauth": "radius",
      "authHeader": true,
      "models": [{
        "id": "qwen3.6-27b-mtp",
        "headers": { "X-Org": "acme" },
        "samplingParams": { "temperature": 0.2, "seed": 7 }
      }]
    }
  }
}`), config.SecretPerm))

	f, warnings, err := loadModelsFile(path)
	require.NoError(t, err)
	assert.Empty(t, warnings) // the accepted provider keys must not warn

	p := f.Providers["llamacpp"]
	assert.Equal(t, "Local llama.cpp", p.Name)
	assert.Equal(t, "radius", p.OAuth)
	require.NotNil(t, p.AuthHeader)
	assert.True(t, *p.AuthHeader)

	m := p.Models[0]
	assert.Equal(t, map[string]string{"X-Org": "acme"}, m.Headers)
	assert.InDelta(t, 0.2, m.SamplingParams["temperature"], 1e-9)
}

func TestModelsFilePiParity(t *testing.T) {
	t.Parallel()

	f, warnings, err := loadFixture(t, "models_pi_full.json")
	require.NoError(t, err)
	// every documented field must survive the load without a complaint
	assert.Empty(t, warnings)
	require.Len(t, f.Providers, 5)

	t.Run("per_model_api_and_base_url", func(t *testing.T) {
		m := f.Providers["custom-proxy"].Models[0]
		assert.Equal(t, llm.DialectAnthropic, m.API)
		assert.Equal(t, "https://proxy.example.com/anthropic", m.BaseURL)
	})

	t.Run("unsupported_api_keeps_other_providers", func(t *testing.T) {
		assert.Equal(t, llm.DialectUnknown, f.Providers["my-google"].API)
		assert.Equal(t, llm.DialectOpenAICompletions, f.Providers["ollama"].API)
	})

	t.Run("thinking_token_budget_field", func(t *testing.T) {
		c := f.Providers["local-llm"].Compat
		require.NotNil(t, c.ThinkingTokenBudgetField)
		assert.Equal(t, "thinking_budget", *c.ThinkingTokenBudgetField)
	})

	t.Run("model_overrides_carry_pis_field_set", func(t *testing.T) {
		ov := f.Providers["openrouter"].ModelOverrides["anthropic/claude-sonnet-4"]
		assert.Equal(t, "Claude Sonnet 4 (Bedrock Route)", ov.Name)
		require.NotNil(t, ov.Reasoning)
		assert.True(t, *ov.Reasoning)
		require.NotNil(t, ov.ContextWindow)
		assert.Equal(t, 1050000, *ov.ContextWindow)
		assert.Equal(t, map[string]string{"X-Route": "bedrock"}, ov.Headers)
		assert.InDelta(t, 0.7, ov.SamplingParams["temperature"], 1e-9)
		assert.Contains(t, ov.LevelMap, llm.LevelXHigh)
		require.NotNil(t, ov.Compat)
		assert.NotEmpty(t, ov.Compat.OpenRouterRouting)
	})

	t.Run("unsupported_api_disables_only_its_provider", func(t *testing.T) {
		reg, w := llm.NewRegistry(f, nil, llm.RegistryOptions{})
		joined := strings.Join(w, "\n")
		assert.Contains(t, joined, `provider my-google: unsupported api`)
		assert.NotContains(t, reg.ProviderNames(), "my-google")
		assert.Contains(t, reg.ProviderNames(), "ollama")
		assert.Contains(t, reg.ProviderNames(), "custom-proxy")
	})
}

func TestSaveUserModelsFile(t *testing.T) {
	t.Setenv(config.EnvHome, t.TempDir())

	want := llm.File{DefaultModel: "zai/glm-5", Providers: map[string]llm.ProviderConfig{
		"zai":   {APIKeyEnv: "ZAI_API_KEY", Models: []llm.ModelConfig{{ID: "glm-5"}}},
		"other": {APIKey: "literal"},
	}}
	_, err := saveUserModelsFile(want)
	require.NoError(t, err)

	got, warnings, err := loadUserModelsFile()
	require.NoError(t, err)
	assert.Empty(t, warnings)
	assert.Equal(t, want, got)

	path, err := config.UserPath(config.ModelsFileName)
	require.NoError(t, err)
	info, err := os.Stat(path)
	require.NoError(t, err)
	if runtime.GOOS != "windows" {
		assert.Zero(t, info.Mode().Perm()&0o077)
	}

	lockPath, err := config.UserPath("saves.lock")
	require.NoError(t, err)
	assert.FileExists(t, lockPath) // user-file saves take the cross-process save lock

	t.Run("unknown_keys_survive_a_rewrite", func(t *testing.T) {
		path, err := config.UserPath(config.ModelsFileName)
		require.NoError(t, err)
		existing := `{` +
			`"defaultModel": "zai/glm-5", ` +
			`"handwrittenNote": true,` +
			`"providers": {"zai": {` +
			`"apiKeyEnv": "ZAI_API_KEY", "futureField": 7,` +
			`"models": [{"id": "glm-5", "vendorHint": "beta"}]}}}`
		require.NoError(t, os.WriteFile(path, []byte(existing), config.SecretPerm))

		_, err = saveUserModelsFile(want)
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
	})

	t.Run("dropped_known_fields_stay_dropped", func(t *testing.T) {
		path, err := config.UserPath(config.ModelsFileName)
		require.NoError(t, err)
		existing := `{"providers": {"gone": {}, "zai": {"apiKeyEnv": "ZAI_API_KEY", "disabled": true}}}`
		require.NoError(t, os.WriteFile(path, []byte(existing), config.SecretPerm))

		_, err = saveUserModelsFile(want)
		require.NoError(t, err)

		got, _, err := loadUserModelsFile()
		require.NoError(t, err)
		assert.NotContains(t, got.Providers, "gone")
		assert.False(t, got.Providers["zai"].Disabled) // governed by the saved value
	})

	t.Run("comments_warn_when_save_lands", func(t *testing.T) {
		path, err := config.UserPath(config.ModelsFileName)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(path, []byte("{ // hand edited\n}\n"), config.SecretPerm))

		warns, err := saveUserModelsFile(want)
		require.NoError(t, err)
		require.Len(t, warns, 1)
		assert.Contains(t, warns[0], "comments")

		got, warnings, err := loadUserModelsFile()
		require.NoError(t, err)
		assert.Equal(t, want, got)
		assert.Empty(t, warnings)
	})

	t.Run("trailing_comma_only_saves_silently", func(t *testing.T) {
		path, err := config.UserPath(config.ModelsFileName)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(path, []byte("{\n  \"providers\": {},\n}\n"), config.SecretPerm))

		warns, err := saveUserModelsFile(want)
		require.NoError(t, err)
		assert.Empty(t, warns) // a trailing comma is fixed, not content lost

		got, warnings, err := loadUserModelsFile()
		require.NoError(t, err)
		assert.Equal(t, want, got)
		assert.Empty(t, warnings)
	})

	t.Run("malformed_existing_file_is_an_error", func(t *testing.T) {
		path, err := config.UserPath(config.ModelsFileName)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(path, []byte("{ nope"), config.SecretPerm))

		_, err = saveUserModelsFile(want)
		require.Error(t, err)
		assert.Contains(t, err.Error(), path) // the refusal names its file
	})

	t.Run("trailing_bytes_refusal_names_the_file", func(t *testing.T) {
		path, err := config.UserPath(config.ModelsFileName)
		require.NoError(t, err)
		junked := "{\n  \"providers\": {}\n} junk\n"
		require.NoError(t, os.WriteFile(path, []byte(junked), config.SecretPerm))

		warns, err := saveUserModelsFile(want)
		require.Error(t, err)
		assert.Empty(t, warns) // nothing was written, so no comment loss to report
		assert.Contains(t, err.Error(), path)
		assert.Contains(t, err.Error(), ":3:3") // and points at the trailing junk

		data, err := os.ReadFile(path)
		require.NoError(t, err)
		assert.Equal(t, junked, string(data)) // the hand edit is left untouched
	})
}

func TestSaveModelsCache(t *testing.T) {
	t.Parallel()

	t.Run("round_trips", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), config.ModelsFileName)
		entries := map[string]llm.CacheEntry{
			"openrouter": {Models: []llm.ModelConfig{{ID: "m1", ContextWindow: ptrTo(1000)}},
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
