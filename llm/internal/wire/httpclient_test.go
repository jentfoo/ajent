package wire

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime/debug"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jentfoo/ajent/llm"
)

const testAPIKey = "sk-secret-do-not-leak"

// testClient builds a client against url with a recording log hook.
func testClient(t *testing.T, url string) *httpClient {
	t.Helper()

	c, err := newHTTPClient(clientOptions{
		provider: "testprov",
		baseURL:  url,
		headers:  map[string]string{"Authorization": "Bearer " + testAPIKey},
		retry:    llm.RetryPolicy{Attempts: 1}, // no real retry sleeps in failure-path tests
	})
	require.NoError(t, err)
	return c
}

func TestHTTPClientAPIError(t *testing.T) {
	t.Parallel()

	c := &httpClient{provider: "testprov"}

	t.Run("status_drives_retryable", func(t *testing.T) {
		e := c.apiError(http.StatusServiceUnavailable, []byte("down"), 0, nil)
		assert.Equal(t, "testprov", e.Provider)
		assert.Equal(t, "down", e.Message)
		assert.True(t, e.Retryable)
	})

	t.Run("client_error_is_not_retryable", func(t *testing.T) {
		e := c.apiError(http.StatusBadRequest, []byte("nope"), 0, nil)
		assert.False(t, e.Retryable)
	})

	t.Run("retry_after_makes_conflict_retryable", func(t *testing.T) {
		e := c.apiError(http.StatusConflict, nil, 3*time.Second, nil)
		assert.True(t, e.Retryable)
		assert.Equal(t, 3*time.Second, e.RetryAfter)
	})

	t.Run("classifier_result_wins", func(t *testing.T) {
		classify := func(status int, _ []byte) error {
			return (&llm.APIError{Provider: "testprov", Status: status}).Overflow()
		}
		e := c.apiError(http.StatusBadRequest, []byte("prompt is too long"), 0, classify)
		assert.True(t, llm.IsOverflow(e))
	})

	t.Run("classifier_retry_upgrade_survives", func(t *testing.T) {
		// a classifier may upgrade a fatal status; only overflow clears the flag
		classify := func(status int, _ []byte) error {
			return &llm.APIError{Provider: "testprov", Status: status, Retryable: true}
		}
		e := c.apiError(http.StatusBadRequest, nil, 0, classify)
		assert.True(t, e.Retryable)
	})

	t.Run("plain_classifier_error_is_wrapped", func(t *testing.T) {
		classify := func(int, []byte) error { return errors.New("boom") }
		e := c.apiError(http.StatusBadRequest, []byte("body"), 0, classify)
		assert.Equal(t, "boom", e.Message)
		assert.False(t, e.Retryable)
	})

	t.Run("nil_classifier_result_falls_through", func(t *testing.T) {
		classify := func(int, []byte) error { return nil }
		e := c.apiError(http.StatusInternalServerError, []byte("oops"), 0, classify)
		assert.Equal(t, "oops", e.Message)
		assert.True(t, e.Retryable)
	})

	t.Run("classified_with_retry_after_is_retryable", func(t *testing.T) {
		// 409 only retries via the wait, 503 via the status table
		classify := func(status int, _ []byte) error {
			return &llm.APIError{Provider: "testprov", Status: status}
		}
		for _, status := range []int{http.StatusConflict, http.StatusServiceUnavailable} {
			e := c.apiError(status, nil, 3*time.Second, classify)
			assert.True(t, e.Retryable, status)
			assert.Equal(t, 3*time.Second, e.RetryAfter, status)
		}
	})

	t.Run("classified_transient_without_wait_is_retryable", func(t *testing.T) {
		classify := func(status int, _ []byte) error {
			return &llm.APIError{Provider: "testprov", Status: status}
		}
		e := c.apiError(http.StatusTooManyRequests, nil, 0, classify)
		assert.True(t, e.Retryable)
	})

	t.Run("overflow_beats_the_status_table", func(t *testing.T) {
		classify := func(status int, _ []byte) error {
			return (&llm.APIError{Provider: "testprov", Status: status}).Overflow()
		}
		e := c.apiError(http.StatusInternalServerError, nil, time.Second, classify)
		assert.True(t, llm.IsOverflow(e))
		assert.False(t, e.Retryable)
	})
}

func TestHTTPClientErrorFunc(t *testing.T) {
	t.Parallel()

	c := &httpClient{provider: "testprov"}

	t.Run("reports_retryable_to_the_transport", func(t *testing.T) {
		err, retryable := c.errorFunc(nil)(http.StatusBadGateway, []byte("up"), 0)
		require.Error(t, err)
		assert.True(t, retryable)
	})

	t.Run("classified_overflow_is_not_retried", func(t *testing.T) {
		classify := func(status int, _ []byte) error {
			return (&llm.APIError{Provider: "testprov", Status: status}).Overflow()
		}
		err, retryable := c.errorFunc(classify)(http.StatusBadRequest, nil, 0)
		assert.True(t, llm.IsOverflow(err))
		assert.False(t, retryable)
	})

	t.Run("classified_conflict_reports_wait_to_transport", func(t *testing.T) {
		classify := func(status int, _ []byte) error {
			return &llm.APIError{Provider: "testprov", Status: status}
		}
		err, retryable := c.errorFunc(classify)(http.StatusConflict, nil, 2*time.Second)
		assert.True(t, retryable)
		ok, after := llm.Recoverable(err)
		assert.True(t, ok)
		assert.Equal(t, 2*time.Second, after)
	})
}

func TestHTTPClientDo(t *testing.T) {
	t.Parallel()

	t.Run("sends_the_configured_user_agent", func(t *testing.T) {
		var ua, auth string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ua, auth = r.Header.Get("User-Agent"), r.Header.Get("Authorization")
			_, _ = io.WriteString(w, "ok")
		}))
		t.Cleanup(srv.Close)

		c, err := newHTTPClient(clientOptions{
			provider:  "testprov",
			baseURL:   srv.URL,
			headers:   map[string]string{"Authorization": "Bearer " + testAPIKey},
			retry:     llm.RetryPolicy{Attempts: 1}, // no real retry sleeps in failure-path tests
			userAgent: "testagent/1.2",
		})
		require.NoError(t, err)
		resp, err := c.do(t.Context(), httpReq{method: http.MethodGet, path: "/v1/x"})
		require.NoError(t, err)
		t.Cleanup(func() { _ = resp.Body.Close() })

		assert.Equal(t, "testagent/1.2", ua)
		assert.Equal(t, "Bearer "+testAPIKey, auth) // client headers still apply
	})

	t.Run("empty_user_agent_sends_the_default", func(t *testing.T) {
		var ua string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ua = r.Header.Get("User-Agent")
			_, _ = io.WriteString(w, "ok")
		}))
		t.Cleanup(srv.Close)

		c := testClient(t, srv.URL)
		resp, err := c.do(t.Context(), httpReq{method: http.MethodGet, path: "/v1/x"})
		require.NoError(t, err)
		t.Cleanup(func() { _ = resp.Body.Close() })

		assert.Contains(t, ua, "ajent-llm/")
	})

	t.Run("request_headers_override_the_client", func(t *testing.T) {
		var auth string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			auth = r.Header.Get("Authorization")
			_, _ = io.WriteString(w, "ok")
		}))
		t.Cleanup(srv.Close)

		c := testClient(t, srv.URL)
		resp, err := c.do(t.Context(), httpReq{method: http.MethodGet, path: "/v1/x",
			headers: map[string]string{"Authorization": "Bearer other"}})
		require.NoError(t, err)
		t.Cleanup(func() { _ = resp.Body.Close() })

		assert.Equal(t, "Bearer other", auth)
		assert.Equal(t, "Bearer "+testAPIKey, c.headers["Authorization"]) // shared map untouched
	})

	t.Run("classifier_maps_overflow", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, "prompt is too long")
		}))
		t.Cleanup(srv.Close)

		classify := func(status int, body []byte) error {
			if status == http.StatusBadRequest && strings.Contains(string(body), "too long") {
				return (&llm.APIError{Provider: "testprov", Status: status}).Overflow()
			}
			return nil
		}
		c := testClient(t, srv.URL)
		_, err := c.do(t.Context(), httpReq{method: http.MethodPost, path: "/v1/x", classify: classify})
		assert.True(t, llm.IsOverflow(err))
	})
}

func TestModuleVersion(t *testing.T) {
	t.Parallel()

	t.Run("resolves_from_build_info", func(t *testing.T) {
		// whatever this build reports, it is never the zero pseudo-version a
		// local replace would surface
		v := moduleVersion()
		assert.NotEmpty(t, v)
		assert.NotEqual(t, zeroPseudoVersion, v)
	})

	t.Run("replace_zero_pseudo_version_reads_as_dev", func(t *testing.T) {
		// a harness building against a local replace must not send the zero
		// pseudo-version as its product string
		bi := &debug.BuildInfo{Deps: []*debug.Module{
			{Path: modulePath, Version: zeroPseudoVersion, Replace: &debug.Module{Path: "../llm"}},
		}}
		assert.Equal(t, "dev", moduleVersionFrom(bi))
	})

	t.Run("tagged_dependency_version_wins", func(t *testing.T) {
		bi := &debug.BuildInfo{Deps: []*debug.Module{
			{Path: modulePath, Version: "v1.2.3"},
		}}
		assert.Equal(t, "v1.2.3", moduleVersionFrom(bi))
	})

	t.Run("replaced_tagged_version_is_kept", func(t *testing.T) {
		// a replace onto a real version is a version, not a development build
		bi := &debug.BuildInfo{Deps: []*debug.Module{
			{Path: modulePath, Version: "v2.0.0", Replace: &debug.Module{Path: "fork/llm"}},
		}}
		assert.Equal(t, "v2.0.0", moduleVersionFrom(bi))
	})

	t.Run("missing_build_info_reads_as_dev", func(t *testing.T) {
		assert.Equal(t, "dev", moduleVersionFrom(nil))
	})

	t.Run("unlisted_module_reads_as_dev", func(t *testing.T) {
		bi := &debug.BuildInfo{Deps: []*debug.Module{{Path: "other/module", Version: "v1.0.0"}}}
		assert.Equal(t, "dev", moduleVersionFrom(bi))
	})
}
