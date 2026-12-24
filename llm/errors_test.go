package llm

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/jentfoo/ajent/llm/httputil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// hangWithoutHeaders builds a server whose handler never writes headers, so
// only a timeout bound can end a request to it. The handler parks on a test
// release too, since a header-timeout abort does not reliably close the
// connection the handler is parked on and srv.Close would hang. With h2 the
// server negotiates the HTTP/2 transport.
func hangWithoutHeaders(t *testing.T, h2 bool) *httptest.Server {
	t.Helper()
	release := make(chan struct{})
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	if h2 {
		srv.EnableHTTP2 = true
		srv.StartTLS()
	} else {
		srv.Start()
	}
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(release) }) // registered after Close, so it runs first
	return srv
}

func TestAPIErrorError(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		err      APIError
		expected string
	}{
		{"full", APIError{Provider: "anthropic", Status: 400, Code: "invalid_request_error", Message: "prompt is too long"},
			"llm: anthropic http 400 invalid_request_error: prompt is too long"},
		{"no_code", APIError{Provider: "openai", Status: 500, Message: "server error"},
			"llm: openai http 500: server error"},
		{"status_only", APIError{Provider: "lmstudio", Status: 404},
			"llm: lmstudio http 404"},
		{"provider_only", APIError{Provider: "llamacpp"}, "llm: llamacpp"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.expected, tc.err.Error())
		})
	}
}

func TestAPIErrorUnwrap(t *testing.T) {
	t.Parallel()

	t.Run("overflow_matches_sentinel", func(t *testing.T) {
		err := (&APIError{Provider: "anthropic", Status: 400}).Overflow()
		require.ErrorIs(t, err, ErrContextOverflow)
		assert.True(t, IsOverflow(err))
		assert.False(t, err.Retryable) // an overflow is never worth retrying
	})

	t.Run("overflow_through_wrapping", func(t *testing.T) {
		err := fmt.Errorf("building request: %w", (&APIError{Provider: "openai"}).Overflow())
		assert.True(t, IsOverflow(err))
	})

	t.Run("plain_error_is_not_overflow", func(t *testing.T) {
		assert.False(t, IsOverflow(&APIError{Provider: "openai", Status: 429}))
		assert.False(t, IsOverflow(errors.New("boom")))
	})

	t.Run("message_shape_is_matches", func(t *testing.T) {
		err := fmt.Errorf("building request: %w", (&APIError{Provider: "openai", Status: 400}).MessageShape())
		require.ErrorIs(t, err, ErrMessageShape)
		assert.True(t, IsMessageShape(err))
		assert.False(t, IsMessageShape(errors.New("boom")))
		assert.False(t, IsMessageShape((&APIError{Provider: "openai", Status: 400}).Overflow()))
	})

	t.Run("overflow_wins_over_shape", func(t *testing.T) {
		// one error carrying both markers unwraps to overflow alone, like the
		// classifiers order them
		err := (&APIError{Provider: "openai", Status: 400}).Overflow().MessageShape()
		require.ErrorIs(t, err, ErrContextOverflow)
		assert.NotErrorIs(t, err, ErrMessageShape)
	})

	t.Run("errors_as_recovers_detail", func(t *testing.T) {
		err := fmt.Errorf("wrapped: %w", &APIError{Provider: "openrouter", Status: 429, RetryAfter: 2 * time.Second})
		var ae *APIError
		require.ErrorAs(t, err, &ae)
		assert.Equal(t, 2*time.Second, ae.RetryAfter)
	})
}

func TestErrNoAPIKeyError(t *testing.T) {
	t.Parallel()

	t.Run("names_the_variable", func(t *testing.T) {
		err := &ErrNoAPIKey{Provider: "anthropic", EnvVar: "ANTHROPIC_API_KEY"}
		assert.Equal(t, "llm: no api key for anthropic, set ANTHROPIC_API_KEY", err.Error())
	})

	t.Run("without_variable", func(t *testing.T) {
		assert.Equal(t, "llm: no api key for custom", (&ErrNoAPIKey{Provider: "custom"}).Error())
	})
}

func TestErrAmbiguousModelError(t *testing.T) {
	t.Parallel()

	err := &ErrAmbiguousModel{Name: "sonnet", Candidates: []string{"anthropic/a", "openrouter/b"}}
	assert.Equal(t, `llm: "sonnet" matches anthropic/a, openrouter/b`, err.Error())
}

func TestRecoverable(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		err   error
		want  bool
		after time.Duration
	}{
		{"nil", nil, false, 0},
		{"canceled", context.Canceled, false, 0},
		{"deadline", context.DeadlineExceeded, false, 0},
		{"retryable_api_error", &APIError{Retryable: true}, true, 0},
		{"retryable_with_after", &APIError{Retryable: true, RetryAfter: 5 * time.Second}, true, 5 * time.Second},
		{"non_retryable_api_error", &APIError{}, false, 0},
		{"overflow", (&APIError{}).Overflow(), false, 0},
		{"message_shape", (&APIError{Status: 400}).MessageShape(), false, 0}, // the fix is the caller's
		{"wrapped_retryable", fmt.Errorf("x: %w", &APIError{Retryable: true}), true, 0},
		{"truncated_stream", ErrStreamTruncated, true, 0},
		{"stop_error_sentinel", ErrStopError, false, 0},
		{"idle_timeout", httputil.ErrIdleTimeout, true, 0},
		{"unexpected_eof", io.ErrUnexpectedEOF, true, 0},
		{"net_error", &net.OpError{Op: "read", Err: errors.New("reset")}, true, 0},
		{"wrapped_net_error", &url.Error{Op: "Post", URL: "https://api.test",
			Err: &net.OpError{Op: "dial", Err: errors.New("refused")}}, true, 0},
		{"url_error_permanent", &url.Error{Op: "Post", URL: "https://api.test",
			Err: x509.CertificateInvalidError{Reason: x509.Expired}}, false, 0},
		{"plain_error", errors.New("boom"), false, 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ok, after := Recoverable(tc.err)
			assert.Equal(t, tc.want, ok)
			assert.Equal(t, tc.after, after)
		})
	}
}

func TestAfterFirstByte(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"truncated_stream", ErrStreamTruncated, true},
		{"idle_timeout", httputil.ErrIdleTimeout, true},
		{"unexpected_eof", io.ErrUnexpectedEOF, true},
		{"wrapped_truncation", fmt.Errorf("stream: %w", ErrStreamTruncated), true},
		{"truncation_wrapped_with_cancel", fmt.Errorf("%w: %w", ErrStreamTruncated, context.Canceled), false},
		{"retryable_api_error", &APIError{Retryable: true}, false},
		{"canceled", context.Canceled, false},
		{"plain_error", errors.New("boom"), false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, AfterFirstByte(tc.err))
		})
	}
}

func TestRecoverableHeaderTimeout(t *testing.T) {
	t.Parallel()

	// the server hangs without headers, so only the transport's response-header
	// bound ends the request: the error must read as a recoverable transport
	// failure, not the caller's deadline
	for _, tc := range []struct {
		name string
		h2   bool
	}{
		{"plain_h1", false},
		{"h2", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := hangWithoutHeaders(t, tc.h2)
			header := 150 * time.Millisecond
			tr := srv.Client().Transport.(*http.Transport).Clone()
			tr.ResponseHeaderTimeout = header
			_, err := httputil.Do(t.Context(), httputil.New(httputil.Options{Transport: tr}),
				httputil.Request{Method: http.MethodPost, URL: srv.URL + "/v1/chat",
					Retry: httputil.RetryPolicy{Attempts: 1}})
			require.Error(t, err)

			var ue *url.Error
			require.ErrorAs(t, err, &ue) // the transport error stays reachable
			require.ErrorContains(t, err, "timeout awaiting response headers")
			require.NotErrorIs(t, err, context.DeadlineExceeded) // not the caller's deadline
			ok, _ := Recoverable(err)
			assert.True(t, ok)
		})
	}
}

func TestRecoverableDeadlineShapes(t *testing.T) {
	t.Parallel()

	// the shapes that must stay non-recoverable fire through the ctx, so a
	// deadline on a live ctx is the only one httputil marks as the header bound
	request := func(ctx context.Context, srvURL string, total *time.Duration) error {
		_, err := httputil.Do(ctx, httputil.New(httputil.Options{}),
			httputil.Request{Method: http.MethodPost, URL: srvURL + "/v1/chat",
				Retry:    httputil.RetryPolicy{Attempts: 1},
				Timeouts: httputil.Timeouts{Total: total}})
		return err
	}

	t.Run("caller_ctx_deadline", func(t *testing.T) {
		srv := hangWithoutHeaders(t, false)
		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		t.Cleanup(cancel)

		err := request(ctx, srv.URL, nil)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		ok, _ := Recoverable(err)
		assert.False(t, ok)
	})

	t.Run("total_timeout", func(t *testing.T) {
		srv := hangWithoutHeaders(t, false)
		total := 100 * time.Millisecond

		err := request(t.Context(), srv.URL, &total)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		ok, _ := Recoverable(err)
		assert.False(t, ok)
	})
}
