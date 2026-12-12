package config

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jentfoo/ajent/llm"
)

func ptr[T any](v T) *T { return &v }

// modelsJSON is a models.json exercising every moved type. Its exact bytes are
// the golden: the schema must decode them identically and write them back the
// same way, since files on disk outlive any refactor.
const modelsJSON = `{
  "version": 1,
  "defaultModel": "zai/glm-5",
  "providers": {
    "zai": {
      "api": "openai-completions",
      "baseUrl": "https://api.z.ai/api/paas/v4",
      "apiKeyEnv": "ZAI_API_KEY",
      "timeouts": {"connect": "5s", "idle": "0s"},
      "retry": {"attempts": 3, "base": "2s", "max": "1m0s", "jitter": 0.2},
      "discover": true,
      "discoverAdd": "loaded",
      "compat": {"thinkingFormat": "zai", "supportsImages": true},
      "models": [
        {"id": "glm-5", "name": "GLM 5", "aliases": ["glm"], "reasoning": true,
         "input": ["text", "image"], "contextWindow": 200000, "maxTokens": 65536,
         "thinkingLevelMap": {"high": "high"},
         "thinkingBudgets": {"high": 8192}, "samplingParams": {"top_p": 0.9}}
      ],
      "modelOverrides": {"glm-5.1": {"reasoning": true}}
    },
    "router": {
      "routing": {"order": ["Fireworks"], "only": ["fireworks"], "zdr": true}
    }
  }
}`

func TestFileDecodeGolden(t *testing.T) {
	t.Parallel()

	var f File
	require.NoError(t, json.Unmarshal([]byte(modelsJSON), &f))

	assert.Equal(t, 1, f.Version)
	assert.Equal(t, "zai/glm-5", f.DefaultModel)
	zai := f.Providers["zai"]
	assert.Equal(t, llm.DialectOpenAICompletions, zai.API)
	assert.Equal(t, DiscoverAddLoaded, zai.DiscoverAdd)
	require.NotNil(t, zai.Discover)
	assert.True(t, *zai.Discover)
	assert.Equal(t, 5*time.Second, time.Duration(*zai.Timeouts.Connect))
	assert.Equal(t, 3, zai.Retry.Attempts)
	assert.Equal(t, llm.Duration(time.Minute), zai.Retry.Max)
	require.NotNil(t, zai.Compat)
	assert.Equal(t, "zai", *zai.Compat.ThinkingFormat)
	require.NotNil(t, zai.Compat.SupportsImages)
	assert.True(t, *zai.Compat.SupportsImages)

	m := zai.Models[0]
	assert.Equal(t, "glm-5", m.ID)
	assert.Equal(t, []string{"glm"}, m.Aliases)
	assert.Equal(t, 200000, *m.ContextWindow)
	assert.Equal(t, map[string]any{"top_p": 0.9}, m.SamplingParams)
	assert.Equal(t, 8192, m.ThinkingBudgets[llm.LevelHigh])
	assert.Equal(t, "high", *m.LevelMap[llm.LevelHigh])

	router := f.Providers["router"]
	require.NotNil(t, router.Routing)
	assert.Equal(t, []string{"Fireworks"}, router.Routing.Order)
	assert.Equal(t, []string{"fireworks"}, router.Routing.Only)
	require.NotNil(t, router.Routing.Zdr)
	assert.True(t, *router.Routing.Zdr)

	// a models file round-trips through the schema without gaining or losing a key
	out, err := json.Marshal(f)
	require.NoError(t, err)
	assert.JSONEq(t, modelsJSON, string(out))
}

func TestCacheEntryRoundTrip(t *testing.T) {
	t.Parallel()

	in := CacheEntry{
		Source:       "https://api.z.ai/api/paas/v4/models",
		CheckedAt:    1767225600000,
		LastModified: "Mon, 01 Jan 2026 00:00:00 GMT",
		ETag:         `"v1"`,
		Models: []ModelConfig{
			{ID: "glm-5", Name: "GLM 5", Loaded: true, ContextWindow: ptr(200000)},
		},
	}
	data, err := json.Marshal(in)
	require.NoError(t, err)

	var out CacheEntry
	require.NoError(t, json.Unmarshal(data, &out))
	assert.Equal(t, in, out)

	again, err := json.Marshal(out)
	require.NoError(t, err)
	assert.JSONEq(t, string(data), string(again))
}

func TestCompatRetainDefaultZero(t *testing.T) {
	t.Parallel()

	// a nil pointer and RetainUnset both mean "follow the module default", and
	// only the first survives a marshal, so neither spelling changes a stored file
	var c Compat
	data, err := json.Marshal(c)
	require.NoError(t, err)
	assert.Equal(t, "{}", string(data))

	unset := llm.RetainUnset
	data, err = json.Marshal(Compat{RetainDefault: &unset})
	require.NoError(t, err)
	assert.JSONEq(t, `{"retainDefault":"default"}`, string(data))

	var back Compat
	require.NoError(t, json.Unmarshal([]byte(`{"retainDefault":"none"}`), &back))
	require.NotNil(t, back.RetainDefault)
	assert.Equal(t, llm.RetainNone, *back.RetainDefault)
}
