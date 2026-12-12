package registry

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jentfoo/ajent/llm"
	"github.com/jentfoo/ajent/llm/config"
)

// recordedRequest is one request a recordServer received.
type recordedRequest struct {
	Path   string
	Header http.Header
	Body   []byte
}

// recordServer serves one fixture for every request and records each one, so a
// consumer test asserts what actually went over the wire.
func recordServer(t *testing.T, fixture, contentType string) (*httptest.Server, func() []recordedRequest) {
	t.Helper()

	data, err := os.ReadFile(filepath.Join("..", "testdata", fixture))
	require.NoError(t, err)

	var mu sync.Mutex
	var got []recordedRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		got = append(got, recordedRequest{Path: r.URL.Path, Header: r.Header.Clone(), Body: body})
		mu.Unlock()

		w.Header().Set("Content-Type", contentType)
		_, _ = w.Write(data)
	}))
	t.Cleanup(srv.Close)
	return srv, func() []recordedRequest {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(got)
	}
}

// consumerModel resolves one declared model through an in-memory config.File and
// returns its provider and model, the path a harness with no models.json takes.
func consumerModel(t *testing.T, name string, cfg config.ProviderConfig) (llm.Provider, llm.Model) {
	t.Helper()

	reg, warnings := NewRegistry(config.File{Providers: map[string]config.ProviderConfig{name: cfg}}, nil, RegistryOptions{})
	require.Empty(t, warnings)
	m, err := reg.Resolve(name + "/" + cfg.Models[0].ID)
	require.NoError(t, err)
	p, err := NewProviders(reg).ProviderFor(m)
	require.NoError(t, err)
	return p, m
}

func TestConsumerRequestEscapes(t *testing.T) {
	t.Parallel()

	// extraKeys returns the top-level keys got adds over base, so a test sees
	// exactly what an escape spliced in and nothing else.
	extraKeys := func(t *testing.T, base, got []byte) map[string]json.RawMessage {
		t.Helper()

		var baseKeys map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(base, &baseKeys))
		var out map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(got, &out))
		for k := range baseKeys {
			delete(out, k)
		}
		return out
	}

	t.Run("chat_template_kwargs", func(t *testing.T) {
		srv, sent := recordServer(t, "compat/text.sse", "text/event-stream")

		// the escape rides thinking emission, so the model must reason and name
		// the chat-template format for chat_template_kwargs to reach the body
		models := func(compat *config.Compat) []config.ModelConfig {
			return []config.ModelConfig{{ID: "m1", Reasoning: ptr(true), Compat: compat}}
		}
		plain, mPlain := consumerModel(t, "srv", config.ProviderConfig{
			API: llm.DialectOpenAICompletions, BaseURL: srv.URL, Models: models(nil)})
		escaped, mEscaped := consumerModel(t, "srv", config.ProviderConfig{
			API: llm.DialectOpenAICompletions, BaseURL: srv.URL,
			Models: models(&config.Compat{
				ThinkingFormat:     ptr("chat-template"),
				ChatTemplateKwargs: map[string]json.RawMessage{"enable_thinking": json.RawMessage("false")},
			})})

		_, err := llm.Complete(t.Context(), plain, llm.Request{Model: mPlain,
			Messages: []llm.Message{{Role: llm.RoleUser, Content: llm.BlockList{llm.TextBlock{Text: "hi"}}}}})
		require.NoError(t, err)
		_, err = llm.Complete(t.Context(), escaped, llm.Request{Model: mEscaped,
			Messages: []llm.Message{{Role: llm.RoleUser, Content: llm.BlockList{llm.TextBlock{Text: "hi"}}}}})
		require.NoError(t, err)

		requests := sent()
		require.Len(t, requests, 2)
		got := extraKeys(t, requests[0].Body, requests[1].Body)
		require.Len(t, got, 1) // the escape is the only addition
		assert.JSONEq(t, `{"enable_thinking":false}`, string(got["chat_template_kwargs"]))
	})

	t.Run("extra_body_responses", func(t *testing.T) {
		srv, sent := recordServer(t, "openai/text.sse", "text/event-stream")

		plain, mPlain := consumerModel(t, "srv", config.ProviderConfig{
			API: llm.DialectOpenAIResponses, BaseURL: srv.URL, Models: []config.ModelConfig{{ID: "m1"}}})
		escaped, mEscaped := consumerModel(t, "srv", config.ProviderConfig{
			API: llm.DialectOpenAIResponses, BaseURL: srv.URL,
			Models: []config.ModelConfig{{ID: "m1", Compat: &config.Compat{ExtraBody: map[string]json.RawMessage{
				"safety": json.RawMessage(`"strict"`),
			}}}}})

		_, err := llm.Complete(t.Context(), plain, llm.Request{Model: mPlain,
			Messages: []llm.Message{{Role: llm.RoleUser, Content: llm.BlockList{llm.TextBlock{Text: "hi"}}}}})
		require.NoError(t, err)
		_, err = llm.Complete(t.Context(), escaped, llm.Request{Model: mEscaped,
			Messages: []llm.Message{{Role: llm.RoleUser, Content: llm.BlockList{llm.TextBlock{Text: "hi"}}}}})
		require.NoError(t, err)

		requests := sent()
		require.Len(t, requests, 2)
		got := extraKeys(t, requests[0].Body, requests[1].Body)
		require.Len(t, got, 1) // the escape is the only addition
		assert.JSONEq(t, `"strict"`, string(got["safety"]))
	})
}

func TestConsumerDiscoveryFromMemory(t *testing.T) {
	t.Parallel()

	srv, sent := recordServer(t, "openaimodels/models.json", "application/json")

	optIn := true
	f := config.File{Providers: map[string]config.ProviderConfig{
		"local": {API: llm.DialectOpenAICompletions, BaseURL: srv.URL, Discover: &optIn},
	}}
	reg, _ := NewRegistry(f, nil, RegistryOptions{}) // warns the catalogue is empty, expected before discovery
	assert.Empty(t, sent())                          // building the registry asks nothing

	cache, warnings := reg.Refresh(t.Context(), DiscoverOptions{})
	require.Empty(t, warnings)
	requests := sent()
	require.Len(t, requests, 1) // the list endpoint answered once
	assert.Equal(t, "/v1/models", requests[0].Path)

	m, err := reg.Resolve("local/unsloth/GLM-5.2-GGUF:IQ3_XXS")
	require.NoError(t, err)
	assert.Equal(t, "unsloth/GLM-5.2-GGUF:IQ3_XXS", m.ID)

	// the cache persists as plain JSON for the harness to store and hand back
	data, err := json.Marshal(cache)
	require.NoError(t, err)
	var round map[string]config.CacheEntry
	require.NoError(t, json.Unmarshal(data, &round))
	assert.Equal(t, cache, round)
}

func TestConsumerConcurrentCredentials(t *testing.T) {
	t.Parallel()

	srvA, sentA := recordServer(t, "compat/text.sse", "text/event-stream")
	srvB, sentB := recordServer(t, "compat/text.sse", "text/event-stream")

	f := config.File{Providers: map[string]config.ProviderConfig{
		"a": {API: llm.DialectOpenAICompletions, BaseURL: srvA.URL, APIKey: "key-a",
			Models: []config.ModelConfig{{ID: "m1"}}},
		"b": {API: llm.DialectOpenAICompletions, BaseURL: srvB.URL, APIKey: "key-b",
			Models: []config.ModelConfig{{ID: "m1"}}},
	}}
	reg, warnings := NewRegistry(f, nil, RegistryOptions{})
	require.Empty(t, warnings)
	providers := NewProviders(reg)
	mA, err := reg.Resolve("a/m1")
	require.NoError(t, err)
	mB, err := reg.Resolve("b/m1")
	require.NoError(t, err)
	pA, err := providers.ProviderFor(mA)
	require.NoError(t, err)
	pB, err := providers.ProviderFor(mB)
	require.NoError(t, err)

	messages := []llm.Message{{Role: llm.RoleUser, Content: llm.BlockList{llm.TextBlock{Text: "hi"}}}}
	errs := make(chan error, 2)
	go func() {
		_, err := llm.Complete(t.Context(), pA, llm.Request{Model: mA, Messages: messages})
		errs <- err
	}()
	go func() {
		_, err := llm.Complete(t.Context(), pB, llm.Request{Model: mB, Messages: messages})
		errs <- err
	}()
	require.NoError(t, <-errs)
	require.NoError(t, <-errs)

	// each request carried its own key, no shared header mutation
	assert.Equal(t, "Bearer key-a", sentA()[0].Header.Get("Authorization"))
	assert.Equal(t, "Bearer key-b", sentB()[0].Header.Get("Authorization"))
}
