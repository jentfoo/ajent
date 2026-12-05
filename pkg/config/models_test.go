package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jentfoo/ajent/sdk/llm"
)

// loadFixture copies a config fixture into a private temp file and loads it,
// since a checked in file cannot carry the 0600 mode a real one would.
func loadFixture(t *testing.T, name string) (llm.File, []string, error) {
	t.Helper()

	data, err := os.ReadFile(filepath.Join("testdata", "config", name))
	require.NoError(t, err)

	path := filepath.Join(t.TempDir(), ModelsFileName)
	require.NoError(t, os.WriteFile(path, data, SecretPerm))
	return LoadModelsFile(path)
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
		f, warnings, err := LoadModelsFile(filepath.Join(t.TempDir(), "absent.json"))
		require.NoError(t, err)
		assert.Empty(t, f.Providers)
		assert.Empty(t, warnings)
	})

	t.Run("blank_file_loads_as_absent", func(t *testing.T) {
		for _, body := range []string{"", " \t\n ", "// providers come later\n"} {
			path := filepath.Join(t.TempDir(), ModelsFileName)
			require.NoError(t, os.WriteFile(path, []byte(body), 0o600))

			f, warnings, err := LoadModelsFile(path)
			require.NoError(t, err)
			assert.Empty(t, f.Providers)
			assert.Empty(t, warnings)
		}
	})

	t.Run("stray_documents_name_the_file", func(t *testing.T) {
		for _, body := range []string{"null", `[1]`, `"x"`} {
			path := filepath.Join(t.TempDir(), ModelsFileName)
			require.NoError(t, os.WriteFile(path, []byte(body), 0o600))

			_, warnings, err := LoadModelsFile(path)
			assert.Empty(t, warnings) // startup aborts instead of loading an empty registry
			require.Error(t, err)
			assert.Contains(t, err.Error(), path)
			assert.Contains(t, err.Error(), "expected a JSON object")
		}
	})

	t.Run("malformed_json_names_the_file", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), ModelsFileName)
		require.NoError(t, os.WriteFile(path, []byte(`{"providers":`), 0o600))

		_, _, err := LoadModelsFile(path)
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
		path := filepath.Join(t.TempDir(), ModelsFileName)
		require.NoError(t, os.WriteFile(path,
			[]byte("{\n  \"providers\": {\n    \"a\": 1\n    \"b\": 2\n  }\n}"), 0o600))

		_, _, err := LoadModelsFile(path)
		require.Error(t, err)
		assert.Contains(t, err.Error(), path+":4:")
	})

	t.Run("literal_key_in_readable_file_warns", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), ModelsFileName)
		require.NoError(t, os.WriteFile(path,
			[]byte(`{"providers":{"a":{"apiKey":"sk-secret"}}}`), 0o644))

		_, warnings, err := LoadModelsFile(path)
		require.NoError(t, err)
		assert.Contains(t, strings.Join(warnings, "\n"), "chmod 600")
	})

	t.Run("no_literal_key_no_permission_warning", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), ModelsFileName)
		require.NoError(t, os.WriteFile(path,
			[]byte(`{"providers":{"a":{"apiKeyEnv":"A_KEY"}}}`), 0o644))

		_, warnings, err := LoadModelsFile(path)
		require.NoError(t, err)
		assert.Empty(t, warnings)
	})
}

func TestModelConfigCompatParity(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), ModelsFileName)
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
}`), SecretPerm))

	f, warnings, err := LoadModelsFile(path)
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
