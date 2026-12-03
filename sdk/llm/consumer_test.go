package llm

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

	data, err := os.ReadFile(filepath.Join("testdata", fixture))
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

// consumerModel resolves one declared model through an in-memory File and
// returns its provider and model, the path a harness with no models.json takes.
func consumerModel(t *testing.T, name string, cfg ProviderConfig) (Provider, Model) {
	t.Helper()

	reg, warnings := NewRegistry(File{Providers: map[string]ProviderConfig{name: cfg}}, nil, RegistryOptions{})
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
		models := func(compat *Compat) []ModelConfig {
			return []ModelConfig{{ID: "m1", Reasoning: ptr(true), Compat: compat}}
		}
		plain, mPlain := consumerModel(t, "srv", ProviderConfig{
			API: DialectOpenAICompletions, BaseURL: srv.URL, Models: models(nil)})
		escaped, mEscaped := consumerModel(t, "srv", ProviderConfig{
			API: DialectOpenAICompletions, BaseURL: srv.URL,
			Models: models(&Compat{
				ThinkingFormat:     ptr("chat-template"),
				ChatTemplateKwargs: map[string]json.RawMessage{"enable_thinking": json.RawMessage("false")},
			})})

		_, err := Complete(t.Context(), plain, Request{Model: mPlain,
			Messages: []Message{{Role: RoleUser, Content: BlockList{TextBlock{Text: "hi"}}}}})
		require.NoError(t, err)
		_, err = Complete(t.Context(), escaped, Request{Model: mEscaped,
			Messages: []Message{{Role: RoleUser, Content: BlockList{TextBlock{Text: "hi"}}}}})
		require.NoError(t, err)

		requests := sent()
		require.Len(t, requests, 2)
		got := extraKeys(t, requests[0].Body, requests[1].Body)
		require.Len(t, got, 1) // the escape is the only addition
		assert.JSONEq(t, `{"enable_thinking":false}`, string(got["chat_template_kwargs"]))
	})

	t.Run("extra_body_responses", func(t *testing.T) {
		srv, sent := recordServer(t, "openai/text.sse", "text/event-stream")

		plain, mPlain := consumerModel(t, "srv", ProviderConfig{
			API: DialectOpenAIResponses, BaseURL: srv.URL, Models: []ModelConfig{{ID: "m1"}}})
		escaped, mEscaped := consumerModel(t, "srv", ProviderConfig{
			API: DialectOpenAIResponses, BaseURL: srv.URL,
			Models: []ModelConfig{{ID: "m1", Compat: &Compat{ExtraBody: map[string]json.RawMessage{
				"safety": json.RawMessage(`"strict"`),
			}}}}})

		_, err := Complete(t.Context(), plain, Request{Model: mPlain,
			Messages: []Message{{Role: RoleUser, Content: BlockList{TextBlock{Text: "hi"}}}}})
		require.NoError(t, err)
		_, err = Complete(t.Context(), escaped, Request{Model: mEscaped,
			Messages: []Message{{Role: RoleUser, Content: BlockList{TextBlock{Text: "hi"}}}}})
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
	f := File{Providers: map[string]ProviderConfig{
		"local": {API: DialectOpenAICompletions, BaseURL: srv.URL, Discover: &optIn},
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
	var round map[string]CacheEntry
	require.NoError(t, json.Unmarshal(data, &round))
	assert.Equal(t, cache, round)
}

func TestConsumerRegistriesIndependent(t *testing.T) {
	t.Parallel()

	srvA, sentA := recordServer(t, "openaimodels/models.json", "application/json")
	srvB, sentB := recordServer(t, "openaimodels/models.json", "application/json")

	file := func(baseURL string, discover *bool) File {
		return File{Providers: map[string]ProviderConfig{
			"local": {API: DialectOpenAICompletions, BaseURL: baseURL,
				APIKeyEnv: "TEST_KEY", Discover: discover, Models: []ModelConfig{{ID: "m1"}}},
		}}
	}
	regA, warnings := NewRegistry(file(srvA.URL, nil), nil,
		RegistryOptions{Env: func(string) string { return "key-a" }})
	require.Empty(t, warnings)
	regB, warnings := NewRegistry(file(srvB.URL, ptr(true)), nil,
		RegistryOptions{Env: func(string) string { return "key-b" }})
	require.Empty(t, warnings)

	// the same provider key resolves to each registry's own endpoint
	mA, err := regA.Resolve("local/m1")
	require.NoError(t, err)
	mB, err := regB.Resolve("local/m1")
	require.NoError(t, err)
	assert.Equal(t, srvA.URL, mA.BaseURL)
	assert.Equal(t, srvB.URL, mB.BaseURL)

	// a discovery pass on one stays in it: its env resolved its credential and
	// the other registry never hears about the discovered models
	cache, warnings := regB.Refresh(t.Context(), DiscoverOptions{})
	require.Empty(t, warnings)
	require.Len(t, sentB(), 1)
	assert.Equal(t, "Bearer key-b", sentB()[0].Header.Get("Authorization"))
	assert.NotEmpty(t, cache["local"].Models)

	assert.Empty(t, sentA()) // regA opted out, regB's pass asked nothing of it
	_, err = regA.Resolve("local/unsloth/GLM-5.2-GGUF:IQ3_XXS")
	assert.Error(t, err)
}

func TestConsumerConcurrentCredentials(t *testing.T) {
	t.Parallel()

	srvA, sentA := recordServer(t, "compat/text.sse", "text/event-stream")
	srvB, sentB := recordServer(t, "compat/text.sse", "text/event-stream")

	f := File{Providers: map[string]ProviderConfig{
		"a": {API: DialectOpenAICompletions, BaseURL: srvA.URL, APIKey: "key-a",
			Models: []ModelConfig{{ID: "m1"}}},
		"b": {API: DialectOpenAICompletions, BaseURL: srvB.URL, APIKey: "key-b",
			Models: []ModelConfig{{ID: "m1"}}},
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

	messages := []Message{{Role: RoleUser, Content: BlockList{TextBlock{Text: "hi"}}}}
	errs := make(chan error, 2)
	go func() {
		_, err := Complete(t.Context(), pA, Request{Model: mA, Messages: messages})
		errs <- err
	}()
	go func() {
		_, err := Complete(t.Context(), pB, Request{Model: mB, Messages: messages})
		errs <- err
	}()
	require.NoError(t, <-errs)
	require.NoError(t, <-errs)

	// each request carried its own key, no shared header mutation
	assert.Equal(t, "Bearer key-a", sentA()[0].Header.Get("Authorization"))
	assert.Equal(t, "Bearer key-b", sentB()[0].Header.Get("Authorization"))
}
