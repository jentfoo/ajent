package wire

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jentfoo/ajent/llm"
	"github.com/jentfoo/ajent/llm/config"
)

// idParser reads a bare {"data":[{"id":...}]} list, standing in for a real one.
func idParser(body []byte) ([]config.ModelConfig, error) {
	var parsed struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, err
	}
	out := make([]config.ModelConfig, len(parsed.Data))
	for i, d := range parsed.Data {
		out[i] = config.ModelConfig{ID: d.ID}
	}
	return out, nil
}

func TestServerDown(t *testing.T) {
	t.Parallel()

	serverErr := &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("refused")}
	tests := []struct {
		name     string
		err      error
		expected bool
	}{
		{"transport_error_is_down", serverErr, true},
		{"api_error_is_not_down", &llm.APIError{Status: 404}, false},
		{"context_cancel_is_not_net_error", context.Canceled, false},
		{"nil_is_not_down", nil, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.expected, serverDown(tc.err))
		})
	}
}

func TestDiscoverProvider(t *testing.T) {
	t.Parallel()

	t.Run("fetches_and_stores_validators", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("ETag", `W/"abc"`)
			w.Header().Set("Last-Modified", "Sat, 09 Aug 2026 11:00:00 GMT")
			_, _ = w.Write([]byte(`{"data":[{"id":"m1"},{"id":"m2"}]}`))
		}))
		t.Cleanup(srv.Close)

		c := testClient(t, srv.URL)
		got, err := probeProvider(t.Context(), c, "/models", idParser, config.CacheEntry{})
		require.NoError(t, err)

		assert.Len(t, got.Models, 2)
		assert.Equal(t, `W/"abc"`, got.ETag)
		assert.Equal(t, "Sat, 09 Aug 2026 11:00:00 GMT", got.LastModified)
		assert.Greater(t, got.CheckedAt, time.Now().Add(-time.Minute).UnixMilli())
		assert.Contains(t, got.Source, "/models")
	})

	t.Run("sends_conditional_headers", func(t *testing.T) {
		var gotETag, gotSince string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotETag, gotSince = r.Header.Get("If-None-Match"), r.Header.Get("If-Modified-Since")
			w.WriteHeader(http.StatusNotModified)
		}))
		t.Cleanup(srv.Close)

		prev := config.CacheEntry{
			Models:       []config.ModelConfig{{ID: "cached"}},
			ETag:         `W/"abc"`,
			LastModified: "Sat, 09 Aug 2026 11:00:00 GMT",
			CheckedAt:    time.Now().Add(-time.Hour).UnixMilli(),
		}
		c := testClient(t, srv.URL)
		got, err := probeProvider(t.Context(), c, "/models", idParser, prev)
		require.NoError(t, err)

		assert.Equal(t, `W/"abc"`, gotETag)
		assert.Equal(t, "Sat, 09 Aug 2026 11:00:00 GMT", gotSince)
		assert.Equal(t, prev.Models, got.Models) // kept
		assert.Greater(t, got.CheckedAt, time.Now().Add(-time.Minute).UnixMilli())
	})

	t.Run("network_failure_keeps_the_stale_entry", func(t *testing.T) {
		if testing.Short() {
			t.Skip("-short mode")
		}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
		}))
		t.Cleanup(srv.Close)

		prev := config.CacheEntry{Models: []config.ModelConfig{{ID: "cached"}}, CheckedAt: 42}
		c := testClient(t, srv.URL)
		got, err := probeProvider(t.Context(), c, "/models", idParser, prev)

		require.Error(t, err)
		assert.Equal(t, prev, got) // untouched, including CheckedAt
	})

	t.Run("unparseable_body_keeps_the_stale_entry", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`not json`))
		}))
		t.Cleanup(srv.Close)

		prev := config.CacheEntry{Models: []config.ModelConfig{{ID: "cached"}}, CheckedAt: 42}
		c := testClient(t, srv.URL)
		got, err := probeProvider(t.Context(), c, "/models", idParser, prev)

		require.Error(t, err)
		assert.Equal(t, prev, got)
	})

	t.Run("empty_result_is_an_error", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"data":[]}`))
		}))
		t.Cleanup(srv.Close)

		prev := config.CacheEntry{Models: []config.ModelConfig{{ID: "cached"}}}
		c := testClient(t, srv.URL)
		_, err := probeProvider(t.Context(), c, "/models", idParser, prev)
		assert.Error(t, err)
	})

	t.Run("parser_error_propagates", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{}`))
		}))
		t.Cleanup(srv.Close)

		want := errors.New("bad shape")
		c := testClient(t, srv.URL)
		_, err := probeProvider(t.Context(), c, "/models",
			func([]byte) ([]config.ModelConfig, error) { return nil, want }, config.CacheEntry{})
		assert.ErrorIs(t, err, want)
	})
}

func TestDiscoverable(t *testing.T) {
	t.Parallel()

	for _, f := range []llm.Flavor{llm.FlavorOpenCode, llm.FlavorOpenCodeGo, llm.FlavorVercelGateway} {
		assert.True(t, Discoverable(f), f.String())
	}
	assert.False(t, Discoverable(llm.FlavorKimi))
}

func TestProbeFlavor(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		flavor  llm.Flavor
		fixture string
		wantIDs []string
	}{
		{"vercel_gateway_slugs", llm.FlavorVercelGateway, "vercel/models.json",
			[]string{"openai/gpt-5", "anthropic/claude-sonnet-4.5", "amazon/nova-micro"}},
		{"opencode_per_model_endpoints", llm.FlavorOpenCode, "opencode/models.json",
			[]string{"gpt-5.5", "claude-haiku-4-5", "big-pickle"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			data, err := os.ReadFile(filepath.Join("..", "..", "testdata", tc.fixture))
			require.NoError(t, err)
			var paths []string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				paths = append(paths, r.URL.Path)
				if r.URL.Path != "/v1/models" {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				_, _ = w.Write(data)
			}))
			t.Cleanup(srv.Close)

			// a base carrying /v1 must be asked for /v1/models once, not /v1/v1/models
			entry, err := ProbeFlavor(t.Context(), tc.flavor, ProbeOptions{
				Name: tc.name, BaseURL: srv.URL + "/v1", Retry: llm.RetryPolicy{Attempts: 1},
			}, config.CacheEntry{})
			require.NoError(t, err)
			assert.Equal(t, []string{"/v1/models"}, paths)

			var ids []string
			for _, m := range entry.Models {
				ids = append(ids, m.ID)
			}
			assert.Equal(t, tc.wantIDs, ids)
		})
	}
}
