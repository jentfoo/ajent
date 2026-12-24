package wire

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jentfoo/ajent/llm"
	"github.com/jentfoo/ajent/llm/config"
)

// openRouterModel returns an openrouter model with optional capability tweaks.
func openRouterModel(fn func(*llm.Capabilities)) llm.Model {
	caps := openRouterCaps()
	if fn != nil {
		fn(&caps)
	}
	if caps.Reasoning && len(caps.Budgets) == 0 {
		caps.Budgets = llm.DefaultBudgets(64000)
	}
	return llm.Model{Provider: "openrouter", ID: "anthropic/claude-opus-4-5",
		ContextWindow: 200000, MaxOutput: 64000, Caps: caps}
}

func newOpenRouterTestProvider(t *testing.T, url string, routing *config.Routing) *compatProvider {
	t.Helper()

	c, err := newHTTPClient(clientOptions{provider: "openrouter", baseURL: url})
	require.NoError(t, err)
	return &compatProvider{client: c, profile: profileFor("openrouter", llm.FlavorOpenRouter,
		url, routing)}
}

func TestOpenRouterStream(t *testing.T) {
	t.Parallel()

	t.Run("reasoning_details_captured_verbatim", func(t *testing.T) {
		srv, _ := sseServer(t, "openrouter/reasoning_details.sse")
		p := newOpenRouterTestProvider(t, srv.URL, nil)

		s, err := p.Stream(t.Context(), llm.Request{Model: openRouterModel(nil)})
		require.NoError(t, err)
		t.Cleanup(func() { _ = s.Close() })

		msg, usage, err := Accumulate(s)
		require.NoError(t, err)
		require.Len(t, msg.Content, 2)

		think, ok := msg.Content[0].(llm.ThinkingBlock)
		require.True(t, ok)
		assert.Equal(t, "weighing options", think.Text)
		assert.JSONEq(t,
			`[{"type":"reasoning.text","text":"weighing options","signature":"sig-abc"}]`,
			string(think.ReasoningDetails))
		assert.Equal(t, llm.TextBlock{Text: "the answer"}, msg.Content[1])
		assert.Equal(t, llm.Usage{Input: 30, Output: 9}, usage)

		// this is what keeps signatures intact when openrouter routes to anthropic
		m := openRouterModel(nil)
		body, err := buildCompatBody(llm.Request{
			Model:     m,
			Messages:  sameOrigin(m, []llm.Message{llm.Text(llm.RoleUser, "q"), msg}),
			Reasoning: llm.ReasoningConfig{Retain: llm.RetainAll},
		}, profileFor("openrouter", llm.FlavorOpenRouter, "https://openrouter.ai/api/v1", nil))
		require.NoError(t, err)
		assert.Contains(t, string(body), `"sig-abc"`)
		assert.Contains(t, string(body), `"reasoning_details"`)
	})
}

func TestDecorateOpenRouter(t *testing.T) {
	t.Parallel()

	build := func(t *testing.T, req llm.Request, routing *config.Routing) map[string]any {
		t.Helper()

		body, err := buildCompatBody(req, compatProfile{decorate: decorateOpenRouter(routing)})
		require.NoError(t, err)

		var m map[string]any
		require.NoError(t, json.Unmarshal(body, &m))
		return m
	}
	baseReq := func() llm.Request {
		return llm.Request{Model: openRouterModel(nil), Messages: []llm.Message{llm.Text(llm.RoleUser, "hi")}}
	}

	t.Run("requests_usage_reporting", func(t *testing.T) {
		m := build(t, baseReq(), nil)
		assert.Equal(t, true, m["usage"].(map[string]any)["include"])
	})

	t.Run("effort_from_the_level", func(t *testing.T) {
		req := baseReq()
		req.Reasoning = llm.ReasoningConfig{Level: llm.LevelHigh}

		m := build(t, req, nil)
		assert.Equal(t, "high", m["reasoning"].(map[string]any)["effort"])
		assert.NotContains(t, m, "reasoning_effort") // carried in the object instead
	})

	t.Run("explicit_budget_becomes_max_tokens", func(t *testing.T) {
		req := baseReq()
		req.Reasoning = llm.ReasoningConfig{Level: llm.LevelHigh, Budget: 4096}

		m := build(t, req, nil)
		assert.InDelta(t, 4096, m["reasoning"].(map[string]any)["max_tokens"], 0.001)
	})

	t.Run("level_off_sends_none", func(t *testing.T) {
		req := baseReq()
		req.Reasoning = llm.ReasoningConfig{Level: llm.LevelOff}

		m := build(t, req, nil)
		assert.Equal(t, "none", m["reasoning"].(map[string]any)["effort"])
	})

	t.Run("off_suppressed_uses_lowest_effort", func(t *testing.T) {
		// a model that cannot stop thinking gets its lowest depth rather than a
		// disable marker the endpoint would refuse
		req := baseReq()
		req.Reasoning = llm.ReasoningConfig{Level: llm.LevelOff}
		req.Model.Caps.LevelMap = map[llm.Level]*string{llm.LevelOff: nil} // cannot stop thinking

		m := build(t, req, nil)
		assert.Equal(t, "minimal", m["reasoning"].(map[string]any)["effort"])
	})

	t.Run("routing_preference_passed_through", func(t *testing.T) {
		m := build(t, baseReq(), &config.Routing{
			Order: []string{"anthropic"}, AllowFallbacks: ptr(false), DataCollection: "deny",
		})
		provider := m["provider"].(map[string]any)
		assert.Equal(t, []any{"anthropic"}, provider["order"])
		assert.Equal(t, false, provider["allow_fallbacks"])
		assert.Equal(t, "deny", provider["data_collection"])
	})

	t.Run("no_provider_block_without_routing", func(t *testing.T) {
		assert.NotContains(t, build(t, baseReq(), nil), "provider")
	})
}

func TestParseOpenRouterModels(t *testing.T) {
	t.Parallel()

	data, err := os.ReadFile(filepath.Join("..", "..", "testdata", "openrouter", "models.json"))
	require.NoError(t, err)

	got, err := parseOpenRouterModels(data)
	require.NoError(t, err)
	require.Len(t, got, 2)

	t.Run("context_and_output_limits", func(t *testing.T) {
		require.NotNil(t, got[0].ContextWindow)
		assert.Equal(t, 200000, *got[0].ContextWindow)
		require.NotNil(t, got[0].MaxTokens)
		assert.Equal(t, 64000, *got[0].MaxTokens)
	})

	t.Run("input_modalities", func(t *testing.T) {
		assert.Equal(t, []llm.Modality{llm.ModalityText, llm.ModalityImage}, got[0].Input)
		assert.Equal(t, []llm.Modality{llm.ModalityText}, got[1].Input)
	})

	t.Run("reasoning_support_detected", func(t *testing.T) {
		require.NotNil(t, got[0].Reasoning)
		assert.True(t, *got[0].Reasoning)
		assert.Nil(t, got[1].Reasoning)
	})

	t.Run("reasoning_mandate_declared", func(t *testing.T) {
		// the catalogue's mandatory flag lands as the off:null declaration, so off
		// resolves to the lowest depth without a refused call
		require.NotNil(t, got[0].LevelMap)
		assert.Nil(t, got[0].LevelMap[llm.LevelOff])
		assert.Nil(t, got[1].LevelMap) // no reasoning object leaves the map alone
	})

	t.Run("supported_efforts_map_levels", func(t *testing.T) {
		high := "high"
		assert.Equal(t, &high, got[0].LevelMap[llm.LevelHigh])
		assert.Nil(t, got[0].LevelMap[llm.LevelMinimal]) // unlisted hides the rung
		assert.Nil(t, got[0].LevelMap[llm.LevelMax])     // opt-in stays off without a listing
	})

	t.Run("tool_support_detected", func(t *testing.T) {
		require.NotNil(t, got[0].Compat)
		assert.True(t, *got[0].Compat.SupportsToolChoice)
		assert.Nil(t, got[1].Compat)
	})

	t.Run("no_pricing_is_carried", func(t *testing.T) {
		// pricing is out of scope, so the response fields are dropped
		encoded, err := json.Marshal(got)
		require.NoError(t, err)
		assert.NotContains(t, string(encoded), "pricing")
		assert.NotContains(t, string(encoded), "cost")
	})

	t.Run("malformed_body_errors", func(t *testing.T) {
		_, err := parseOpenRouterModels([]byte("nope"))
		assert.Error(t, err)
	})
}

func TestLevelMapForEfforts(t *testing.T) {
	t.Parallel()

	t.Run("empty_is_nil", func(t *testing.T) {
		// a null list accepts every effort and an omitted one says nothing
		assert.Nil(t, levelMapForEfforts(nil))
		assert.Nil(t, levelMapForEfforts([]string{}))
	})

	t.Run("lists_each_effort", func(t *testing.T) {
		got := levelMapForEfforts([]string{"max", "low"})
		max, low := "max", "low"
		assert.Equal(t, &max, got[llm.LevelMax]) // an explicit listing opts the rung in
		assert.Equal(t, &low, got[llm.LevelLow])
	})

	t.Run("hides_unlisted_levels", func(t *testing.T) {
		got := levelMapForEfforts([]string{"low"})
		for _, l := range []llm.Level{llm.LevelMinimal, llm.LevelMedium, llm.LevelHigh, llm.LevelXHigh} {
			v, ok := got[l]
			require.True(t, ok, l)
			assert.Nil(t, v, l)
		}
	})

	t.Run("off_left_to_caller", func(t *testing.T) {
		// the catalogue carries off as a mandate flag, not an effort
		assert.NotContains(t, levelMapForEfforts([]string{"none", "low"}), llm.LevelOff)
	})
}

func TestOpenRouterDiscovery(t *testing.T) {
	t.Parallel()

	srv, req := jsonServer(t, "openrouter/models.json")
	c := testClient(t, srv.URL)

	got, err := probeProvider(t.Context(), c, "/models", parseOpenRouterModels, config.CacheEntry{})
	require.NoError(t, err)

	assert.Equal(t, "/models", req.Path)
	assert.Len(t, got.Models, 2)
}
