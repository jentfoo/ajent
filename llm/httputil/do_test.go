package httputil

import (
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testAPIKey = "sk-secret-do-not-leak"

// no key shape so tests on the literal path cannot pass on pattern alone
const testPlainKey = "org-plain-credential-9f2"

// roundTripperFunc adapts a function into a transport, for errors no server can
// produce.
type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// testRequest builds a call with a deterministic clock, jitter and recorded
// sleeps. The returned slices are filled as Do runs.
func testRequest(t *testing.T, srvURL string) (Request, *http.Client, *[]time.Duration, *[]LogEvent) {
	t.Helper()

	var logs []LogEvent
	var mu sync.Mutex
	var slept []time.Duration

	r := Request{
		Method:  http.MethodPost,
		URL:     srvURL + "/v1/x",
		Body:    []byte(`{}`),
		Name:    "testprov",
		Headers: map[string]string{"Authorization": "Bearer " + testAPIKey},
		Retry:   RetryPolicy{Attempts: 4, Base: time.Second, Max: 30 * time.Second, Jitter: 1},
		Log: func(ev LogEvent) {
			mu.Lock()
			defer mu.Unlock()
			logs = append(logs, ev)
		},
	}
	r.hooks.rand = func() float64 { return 0 }
	r.hooks.now = func() time.Time { return time.Date(2026, 8, 9, 12, 0, 0, 0, time.UTC) }
	r.hooks.sleep = func(_ context.Context, d time.Duration) error {
		slept = append(slept, d)
		return nil
	}
	return r, New(Options{}), &slept, &logs
}

// countingServer answers with handler and counts the requests it received.
func countingServer(t *testing.T, handler http.HandlerFunc) (*httptest.Server, *atomic.Int64) {
	t.Helper()

	var hits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		hits.Add(1)
		handler(w, req)
	}))
	t.Cleanup(srv.Close)
	return srv, &hits
}

func TestDo(t *testing.T) {
	t.Parallel()

	t.Run("succeeds_without_retry", func(t *testing.T) {
		srv, hits := countingServer(t, func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, "ok")
		})

		r, hc, slept, logs := testRequest(t, srv.URL)
		resp, err := Do(t.Context(), hc, r)
		require.NoError(t, err)
		t.Cleanup(func() { _ = resp.Body.Close() })

		assert.Equal(t, int64(1), hits.Load())
		assert.Empty(t, *slept)
		assert.Len(t, *logs, 1)
	})

	t.Run("honours_retry_after_header", func(t *testing.T) {
		var served atomic.Int64
		srv, hits := countingServer(t, func(w http.ResponseWriter, _ *http.Request) {
			if served.Add(1) == 1 {
				w.Header().Set("Retry-After", "2")
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			_, _ = io.WriteString(w, "ok")
		})

		r, hc, slept, _ := testRequest(t, srv.URL)
		resp, err := Do(t.Context(), hc, r)
		require.NoError(t, err)
		t.Cleanup(func() { _ = resp.Body.Close() })

		assert.Equal(t, int64(2), hits.Load())
		assert.Equal(t, []time.Duration{2 * time.Second}, *slept)
	})

	t.Run("exponential_backoff_until_attempts_exhausted", func(t *testing.T) {
		srv, hits := countingServer(t, func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
		})

		r, hc, slept, _ := testRequest(t, srv.URL)
		_, err := Do(t.Context(), hc, r)

		var he *Error
		require.ErrorAs(t, err, &he)
		assert.Equal(t, http.StatusInternalServerError, he.Status)
		assert.Equal(t, int64(4), hits.Load())
		assert.Equal(t, []time.Duration{time.Second, 2 * time.Second, 4 * time.Second}, *slept)
	})

	t.Run("client_error_is_not_retried", func(t *testing.T) {
		srv, hits := countingServer(t, func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":"bad"}`)
		})

		r, hc, slept, _ := testRequest(t, srv.URL)
		_, err := Do(t.Context(), hc, r)

		var he *Error
		require.ErrorAs(t, err, &he)
		assert.Equal(t, int64(1), hits.Load())
		assert.Empty(t, *slept)
	})

	t.Run("oversized_retry_after_fails_immediately", func(t *testing.T) {
		tests := []struct{ name, header string }{
			{"absurd_delta", "86400"},
			{"overflowing_delta", "10000000000"}, // wraps a duration if multiplied raw
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				srv, hits := countingServer(t, func(w http.ResponseWriter, _ *http.Request) {
					w.Header().Set("Retry-After", tc.header)
					w.WriteHeader(http.StatusTooManyRequests)
				})

				r, hc, slept, _ := testRequest(t, srv.URL)
				_, err := Do(t.Context(), hc, r)

				require.Error(t, err)
				assert.Equal(t, int64(1), hits.Load())
				assert.Empty(t, *slept)
			})
		}
	})

	t.Run("error_func_replaces_the_error", func(t *testing.T) {
		srv, _ := countingServer(t, func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, "prompt is too long")
		})

		sentinel := context.Canceled // any caller error stands in for a classified one
		r, hc, _, _ := testRequest(t, srv.URL)
		r.Error = func(status int, body []byte, _ time.Duration) (error, bool) {
			assert.Equal(t, http.StatusBadRequest, status)
			assert.Contains(t, string(body), "too long")
			return sentinel, false
		}
		_, err := Do(t.Context(), hc, r)
		assert.ErrorIs(t, err, sentinel)
	})

	t.Run("error_func_drives_retry", func(t *testing.T) {
		srv, hits := countingServer(t, func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusBadRequest) // not retryable by status alone
		})

		r, hc, slept, _ := testRequest(t, srv.URL)
		r.Error = func(int, []byte, time.Duration) (error, bool) { return context.Canceled, true }
		_, err := Do(t.Context(), hc, r)

		require.Error(t, err)
		assert.Equal(t, int64(4), hits.Load())
		assert.Len(t, *slept, 3)
	})

	t.Run("cancelled_context_stops_retrying", func(t *testing.T) {
		srv, _ := countingServer(t, func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusServiceUnavailable)
		})

		ctx, cancel := context.WithCancel(t.Context())
		r, hc, _, _ := testRequest(t, srv.URL)
		r.hooks.sleep = func(context.Context, time.Duration) error {
			cancel()
			return context.Canceled
		}
		_, err := Do(ctx, hc, r)
		assert.ErrorIs(t, err, context.Canceled)
	})

	t.Run("sets_json_content_type_with_body", func(t *testing.T) {
		var got string
		srv, _ := countingServer(t, func(w http.ResponseWriter, req *http.Request) {
			got = req.Header.Get("Content-Type")
			_, _ = io.WriteString(w, "ok")
		})

		r, hc, _, _ := testRequest(t, srv.URL)
		resp, err := Do(t.Context(), hc, r)
		require.NoError(t, err)
		t.Cleanup(func() { _ = resp.Body.Close() })
		assert.Equal(t, "application/json", got)
	})

	t.Run("not_modified_counts_as_success", func(t *testing.T) {
		srv, _ := countingServer(t, func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNotModified)
		})

		r, hc, _, _ := testRequest(t, srv.URL)
		r.Method, r.Body = http.MethodGet, nil
		resp, err := Do(t.Context(), hc, r)
		require.NoError(t, err)
		t.Cleanup(func() { _ = resp.Body.Close() })
		assert.Equal(t, http.StatusNotModified, resp.StatusCode)
	})

	t.Run("user_agent_sent_on_every_attempt", func(t *testing.T) {
		var mu sync.Mutex
		var got []string
		srv, _ := countingServer(t, func(w http.ResponseWriter, req *http.Request) {
			mu.Lock()
			got = append(got, req.Header.Get("User-Agent"))
			mu.Unlock()
			w.WriteHeader(http.StatusBadGateway)
		})

		r, hc, _, _ := testRequest(t, srv.URL)
		r.UserAgent = "ajent/v0.4.2"
		_, err := Do(t.Context(), hc, r)
		require.Error(t, err)

		require.Len(t, got, 4)
		for _, ua := range got {
			assert.Equal(t, "ajent/v0.4.2", ua)
		}
	})

	t.Run("request_header_overrides_user_agent", func(t *testing.T) {
		var got string
		srv, _ := countingServer(t, func(w http.ResponseWriter, req *http.Request) {
			got = req.Header.Get("User-Agent")
			_, _ = io.WriteString(w, "ok")
		})

		r, hc, _, _ := testRequest(t, srv.URL)
		r.UserAgent = "ajent/v0.4.2"
		r.Headers["User-Agent"] = "custom/1.0"
		resp, err := Do(t.Context(), hc, r)
		require.NoError(t, err)
		t.Cleanup(func() { _ = resp.Body.Close() })
		assert.Equal(t, "custom/1.0", got)
	})

	t.Run("redirect_is_not_followed", func(t *testing.T) {
		var target atomic.Int64
		mux := http.NewServeMux()
		srv := httptest.NewServer(mux)
		t.Cleanup(srv.Close)
		mux.HandleFunc("/target", func(w http.ResponseWriter, _ *http.Request) {
			target.Add(1)
			_, _ = io.WriteString(w, "ok")
		})
		mux.HandleFunc("/v1/x", func(w http.ResponseWriter, _ *http.Request) {
			http.Redirect(w, &http.Request{}, srv.URL+"/target", http.StatusFound)
		})

		r, hc, _, _ := testRequest(t, srv.URL)
		_, err := Do(t.Context(), hc, r)

		var he *Error
		require.ErrorAs(t, err, &he)
		assert.Equal(t, http.StatusFound, he.Status)
		assert.Zero(t, target.Load()) // a credential bearing request is never replayed
	})

	t.Run("credentials_never_reach_the_log_or_error", func(t *testing.T) {
		srv, _ := countingServer(t, func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":"bad request"}`)
		})

		r, hc, _, logs := testRequest(t, srv.URL)
		r.URL = srv.URL + "/v1/x?api_key=" + testAPIKey
		_, err := Do(t.Context(), hc, r)
		require.Error(t, err)

		assert.NotContains(t, err.Error(), testAPIKey)
		require.NotEmpty(t, *logs)
		for _, ev := range *logs {
			assert.NotContains(t, ev.URL, testAPIKey)
			assert.Equal(t, redactedMask, ev.Header.Get("Authorization"))
			for k, vs := range ev.Header {
				for _, v := range vs {
					assert.NotContains(t, v, testAPIKey, k)
				}
			}
		}
	})

	t.Run("transport_error_redacts_url_in_error", func(t *testing.T) {
		r, hc, _, logs := testRequest(t, "http://127.0.0.1:1") // nothing listens, dial fails
		r.Retry.Attempts = 1
		r.URL += "?api_key=" + testAPIKey
		_, err := Do(t.Context(), hc, r)
		require.Error(t, err)

		assert.NotContains(t, err.Error(), testAPIKey)
		assert.Contains(t, err.Error(), redactedQuery)
		for _, ev := range *logs {
			assert.NotContains(t, ev.URL, testAPIKey)
		}
	})

	t.Run("malformed_query_redacts_url_in_error", func(t *testing.T) {
		// the query parser drops the credential pair whole, so the raw form is
		// what redaction has to work from
		r, hc, _, logs := testRequest(t, "http://127.0.0.1:1") // nothing listens, dial fails
		r.Retry.Attempts = 1
		r.URL += "?api_key=" + testAPIKey + "%zz;next=1"
		_, err := Do(t.Context(), hc, r)
		require.Error(t, err)

		assert.NotContains(t, err.Error(), testAPIKey)
		require.NotEmpty(t, *logs)
		for _, ev := range *logs {
			assert.NotContains(t, ev.URL, testAPIKey)
		}
	})

	t.Run("error_body_scrubs_echoed_key", func(t *testing.T) {
		srv, _ := countingServer(t, func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"error":"invalid key `+testAPIKey+`"}`)
		})

		r, hc, _, _ := testRequest(t, srv.URL)
		var got string
		r.Error = func(_ int, body []byte, _ time.Duration) (error, bool) {
			got = string(body)
			return context.Canceled, false
		}
		_, err := Do(t.Context(), hc, r)
		require.ErrorIs(t, err, context.Canceled)

		assert.NotContains(t, got, testAPIKey)
		assert.Contains(t, got, redactedMask)
	})

	t.Run("error_body_scrubs_echoed_url_credentials", func(t *testing.T) {
		srv, _ := countingServer(t, func(w http.ResponseWriter, req *http.Request) {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `invalid key in `+req.URL.String())
		})

		r, hc, _, _ := testRequest(t, srv.URL)
		r.URL += "?api_key=" + testPlainKey
		var got string
		r.Error = func(_ int, body []byte, _ time.Duration) (error, bool) {
			got = string(body)
			return context.Canceled, false
		}
		_, err := Do(t.Context(), hc, r)
		require.ErrorIs(t, err, context.Canceled)

		assert.NotContains(t, got, testPlainKey)
		assert.Contains(t, got, redactedMask)
	})

	t.Run("construction_error_redacts", func(t *testing.T) {
		tests := []struct {
			name    string
			url     string
			method  string
			secret  string
			wantURL string // non-empty: the log URL must still contain this marker
		}{
			{"bad_escape", "https://user:" + testPlainKey + "%zz@host/v1", http.MethodPost, testPlainKey, ""},
			{"invalid_method", "https://x.test/v1/x?api_key=" + testAPIKey, "GE T", testAPIKey, redactedQuery},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				r, hc, _, logs := testRequest(t, "https://x.test")
				r.URL, r.Method = tc.url, tc.method
				_, err := Do(t.Context(), hc, r)
				require.Error(t, err)

				assert.NotContains(t, err.Error(), tc.secret)
				require.Len(t, *logs, 1)
				assert.NotContains(t, (*logs)[0].URL, tc.secret)
				assert.Equal(t, redactedMask, (*logs)[0].Header.Get("Authorization"))
				if tc.wantURL != "" { // the query param survives as the redaction marker
					assert.Contains(t, (*logs)[0].URL, tc.wantURL)
				}
			})
		}
	})

	t.Run("nested_url_error_from_round_tripper_scrubbed", func(t *testing.T) {
		hc := New(Options{Transport: roundTripperFunc(func(*http.Request) (*http.Response, error) {
			inner := &url.Error{Op: "Get", URL: "https://inner.test/v1?api_key=" + testAPIKey, Err: io.EOF}
			return nil, fmt.Errorf("dial: %w", inner)
		})})
		r, _, _, logs := testRequest(t, "https://x.test")
		_, err := Do(t.Context(), hc, r)
		require.Error(t, err)

		// the baked message text needs the render time scrub, the wrapped field
		// the structural rewrite
		assert.NotContains(t, err.Error(), testAPIKey)
		for _, ev := range *logs {
			assert.NotContains(t, ev.Err.Error(), testAPIKey)
		}
	})

	t.Run("redirect_location_error_scrubbed", func(t *testing.T) {
		// the client parses the Location before the redirect policy runs, and a
		// parse failure bakes the raw value into the error message
		srv, _ := countingServer(t, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Location", "https://user:"+testPlainKey+"%zz@evil.test/")
			w.WriteHeader(http.StatusFound)
		})

		r, hc, _, logs := testRequest(t, srv.URL)
		r.URL += "?api_key=" + testPlainKey
		_, err := Do(t.Context(), hc, r)
		require.Error(t, err)

		assert.NotContains(t, err.Error(), testPlainKey)
		assert.Contains(t, err.Error(), redactedMask)
		require.NotEmpty(t, *logs)
		for _, ev := range *logs {
			assert.NotContains(t, ev.URL, testPlainKey)
			if ev.Err != nil {
				assert.NotContains(t, ev.Err.Error(), testPlainKey)
			}
		}
	})

	t.Run("userinfo_basic_echo_scrubbed", func(t *testing.T) {
		srv, _ := countingServer(t, func(w http.ResponseWriter, req *http.Request) {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, req.Header.Get("Authorization"))
		})
		u, err := url.Parse(srv.URL)
		require.NoError(t, err)
		u.User = url.UserPassword("user", testPlainKey)

		r, hc, _, _ := testRequest(t, srv.URL)
		r.Headers = nil // the transport only generates Basic without one
		r.URL = u.String()
		var got string
		r.Error = func(_ int, body []byte, _ time.Duration) (error, bool) {
			got = string(body)
			return context.Canceled, false
		}
		_, err = Do(t.Context(), hc, r)
		require.ErrorIs(t, err, context.Canceled)

		basic := base64.StdEncoding.EncodeToString([]byte("user:" + testPlainKey))
		assert.NotContains(t, got, testPlainKey)
		assert.NotContains(t, got, basic)
		assert.Contains(t, got, redactedMask)
	})

	t.Run("proxy_basic_echo_scrubbed", func(t *testing.T) {
		authCh := make(chan string, 1)
		proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			authCh <- req.Header.Get("Proxy-Authorization")
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, req.Header.Get("Proxy-Authorization"))
		}))
		t.Cleanup(proxy.Close)
		proxyURL, err := url.Parse(proxy.URL)
		require.NoError(t, err)
		proxyURL.User = url.UserPassword("puser", testPlainKey)

		r, _, _, _ := testRequest(t, "http://target.test") // never dialed, the proxy answers
		hc := New(Options{Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL)}})
		var got string
		r.Error = func(_ int, body []byte, _ time.Duration) (error, bool) {
			got = string(body)
			return context.Canceled, false
		}
		_, err = Do(t.Context(), hc, r)
		require.ErrorIs(t, err, context.Canceled)

		sent := <-authCh
		require.NotEmpty(t, sent) // the proxy did see the generated credentials
		assert.NotContains(t, got, sent)
		assert.Contains(t, got, redactedMask)
	})

	t.Run("connection_cut_mid_secret_drops_fragment", func(t *testing.T) {
		srv, _ := countingServer(t, func(w http.ResponseWriter, _ *http.Request) {
			hj, ok := w.(http.Hijacker)
			if !ok {
				panic("response is not a hijacker")
			}
			conn, buf, err := hj.Hijack()
			if err != nil {
				panic(err)
			}
			defer func() { _ = conn.Close() }()
			// a Content-Length longer than what gets written cuts the body
			_, _ = buf.WriteString("HTTP/1.1 500 Internal Server Error\r\n" +
				"Content-Length: 64\r\n\r\n" + `{"error":"key ` + testAPIKey[:12])
			_ = buf.Flush()
		})

		r, hc, _, _ := testRequest(t, srv.URL)
		var got string
		r.Error = func(_ int, body []byte, _ time.Duration) (error, bool) {
			got = string(body)
			return context.Canceled, false
		}
		_, err := Do(t.Context(), hc, r)
		require.ErrorIs(t, err, context.Canceled)

		assert.NotContains(t, got, testAPIKey[:4])
	})

	t.Run("permanent_transport_error_fails_fast", func(t *testing.T) {
		r, hc, slept, logs := testRequest(t, "http://127.0.0.1:1")
		r.URL = "ftp://" + strings.TrimPrefix(r.URL, "http://") // rejected before any dial
		_, err := Do(t.Context(), hc, r)
		require.Error(t, err)

		assert.Contains(t, err.Error(), "unsupported protocol scheme")
		assert.Empty(t, *slept) // a typo'd scheme never climbs the ladder
		assert.Len(t, *logs, 1)
	})

	t.Run("transient_transport_error_retries", func(t *testing.T) {
		r, hc, slept, logs := testRequest(t, "http://127.0.0.1:1") // nothing listens, refused
		_, err := Do(t.Context(), hc, r)
		require.Error(t, err)

		assert.Len(t, *logs, 4) // connection shaped errors still retry in full
		assert.Len(t, *slept, 3)
	})

	t.Run("stalled_error_body_unblocks", func(t *testing.T) {
		srv, _ := countingServer(t, func(w http.ResponseWriter, req *http.Request) {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, "partial")
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			<-req.Context().Done() // hold the body open without finishing it
		})

		r, hc, _, _ := testRequest(t, srv.URL)
		r.Timeouts.Idle = dur(100 * time.Millisecond)
		var got string
		r.Error = func(_ int, body []byte, _ time.Duration) (error, bool) {
			got = string(body)
			return context.Canceled, false
		}

		// the watchdog bounds a regression only the caller context could end
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		t.Cleanup(cancel)
		start := time.Now()
		_, err := Do(ctx, hc, r)

		require.ErrorIs(t, err, context.Canceled)
		assert.Contains(t, got, "partial")
		require.Less(t, time.Since(start), 2*time.Second) // idle bound, not the watchdog, ended the read
	})

	t.Run("header_timeout_retries_and_marks", func(t *testing.T) {
		release := make(chan struct{})
		srv, hits := countingServer(t, func(w http.ResponseWriter, req *http.Request) {
			select {
			case <-req.Context().Done():
			case <-release:
			}
		})
		t.Cleanup(func() { close(release) }) // registered after Close, so it runs first

		r, _, slept, logs := testRequest(t, srv.URL)
		r.Retry = RetryPolicy{Attempts: 3, Base: time.Millisecond}
		hc := New(Options{Timeouts: Timeouts{Header: dur(60 * time.Millisecond)}})
		_, err := Do(t.Context(), hc, r)
		require.Error(t, err)

		assert.Equal(t, int64(3), hits.Load()) // the transport ladder still climbs
		assert.Len(t, *slept, 2)
		assert.Len(t, *logs, 3)
		require.ErrorContains(t, err, "timeout awaiting response headers")
		require.ErrorIs(t, err, ErrHeaderTimeout)            // the marker's classification
		require.NotErrorIs(t, err, context.DeadlineExceeded) // marked, not a caller deadline
	})

	t.Run("total_timeout_outlives_the_call", func(t *testing.T) {
		srv, _ := countingServer(t, func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, "streamed")
		})

		r, hc, _, _ := testRequest(t, srv.URL)
		r.Timeouts.Total = dur(time.Minute)
		resp, err := Do(t.Context(), hc, r)
		require.NoError(t, err)
		t.Cleanup(func() { _ = resp.Body.Close() })

		body, err := io.ReadAll(resp.Body) // the cancel hangs off the body, not Do
		require.NoError(t, err)
		assert.Equal(t, "streamed", string(body))
	})
}

func TestWrapIdle(t *testing.T) {
	t.Parallel()

	body := func() io.ReadCloser { return io.NopCloser(strings.NewReader("x")) }
	timer := func(time.Duration, func()) stopper { return &fakeTimer{} }

	t.Run("explicit_zero_disables", func(t *testing.T) {
		_, wrapped := wrapIdle(body(), dur(0), timer).(*idleReader)
		assert.False(t, wrapped)
	})

	t.Run("wraps_unless_disabled", func(t *testing.T) {
		assert.IsType(t, &idleReader{}, wrapIdle(body(), nil, timer))
		assert.IsType(t, &idleReader{}, wrapIdle(body(), dur(time.Second), timer))
	})
}
