package httputil

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestBackoffDelay(t *testing.T) {
	t.Parallel()

	// jitter 1 with an explicit rnd keeps the arithmetic readable
	plain := RetryPolicy{Attempts: 5, Base: time.Second, Max: 8 * time.Second, Jitter: 1}
	// a batch policy that honours minute-scale rate-limit hints
	batch := RetryPolicy{Attempts: 5, Base: time.Second, Max: 8 * time.Second, Jitter: 1,
		MaxRetryAfter: 20 * time.Minute}

	tests := []struct {
		name       string
		policy     RetryPolicy
		attempt    int
		retryAfter time.Duration
		rnd        float64
		expected   time.Duration
		ok         bool
	}{
		{"first_retry_is_base", plain, 1, 0, 0, time.Second, true},
		{"doubles_each_attempt", plain, 2, 0, 0, 2 * time.Second, true},
		{"third_attempt", plain, 3, 0, 0, 4 * time.Second, true},
		{"capped_at_max", plain, 4, 0, 0, 8 * time.Second, true},
		{"jitter_reduces_delay", plain, 1, 0, 0.5, 500 * time.Millisecond, true},
		{"retry_after_wins", plain, 1, 3 * time.Second, 0, 3 * time.Second, true},
		{"retry_after_ignores_jitter", plain, 2, 3 * time.Second, 0.9, 3 * time.Second, true},
		{"absurd_retry_after_gives_up", plain, 1, 24 * time.Hour, 0, 0, false},
		{"raised_cap_honours_hint", batch, 1, 16 * time.Minute, 0, 16 * time.Minute, true},
		{"beyond_raised_cap_gives_up", batch, 1, 2 * time.Hour, 0, 0, false},
		{"attempts_exhausted", plain, 5, 0, 0, 0, false},
		{"defaults_applied", RetryPolicy{Jitter: 1}, 1, 0, 0, defaultBase, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := BackoffDelay(tc.policy, tc.attempt, tc.retryAfter, tc.rnd)
			assert.Equal(t, tc.ok, ok)
			assert.Equal(t, tc.expected, got)
		})
	}
}

func TestShouldRetryStatus(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name          string
		status        int
		hasRetryAfter bool
		expected      bool
	}{
		{"request_timeout", http.StatusRequestTimeout, false, true},
		{"too_many_requests", http.StatusTooManyRequests, false, true},
		{"too_early", http.StatusTooEarly, false, true},
		{"internal_error", http.StatusInternalServerError, false, true},
		{"bad_gateway", http.StatusBadGateway, false, true},
		{"unavailable", http.StatusServiceUnavailable, false, true},
		{"gateway_timeout", http.StatusGatewayTimeout, false, true},
		{"overloaded", 529, false, true},
		{"conflict_with_retry_after", http.StatusConflict, true, true},
		{"conflict_without_retry_after", http.StatusConflict, false, false},
		{"bad_request", http.StatusBadRequest, false, false},
		{"unauthorized", http.StatusUnauthorized, false, false},
		{"forbidden", http.StatusForbidden, false, false},
		{"not_found", http.StatusNotFound, false, false},
		{"unprocessable", http.StatusUnprocessableEntity, false, false},
		{"payment_required", http.StatusPaymentRequired, false, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.expected, ShouldRetryStatus(tc.status, tc.hasRetryAfter))
		})
	}
}

func TestParseRetryAfter(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 8, 9, 12, 0, 0, 0, time.UTC)

	tests := []struct {
		name     string
		header   string
		expected time.Duration
	}{
		{"empty", "", 0},
		{"delta_seconds", "5", 5 * time.Second},
		{"zero_seconds", "0", 0},
		{"negative_ignored", "-3", 0},
		{"overflow_saturates", "10000000000", retryAfterForever},
		{"beyond_int64_range", "99999999999999999999", retryAfterForever},
		{"largest_representable_delta", strconv.FormatInt(maxDeltaSeconds, 10),
			time.Duration(maxDeltaSeconds) * time.Second},
		{"negative_beyond_int64", "-99999999999999999999", 0},
		{"http_date_future", now.Add(90 * time.Second).Format(http.TimeFormat), 90 * time.Second},
		{"http_date_past", now.Add(-time.Minute).Format(http.TimeFormat), 0},
		{"garbage", "soon", 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.expected, parseRetryAfter(tc.header, now))
		})
	}
}

func TestShouldRetryTransport(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		err      error
		expected bool
	}{
		{"nil", nil, false},
		{"dns_timeout", &net.DNSError{IsTimeout: true}, true},
		{"dial_refused", refused(), true},
		{"closed", net.ErrClosed, true},
		{"plain", errors.New("boom"), false},
		// hc.Do wraps every failure in a *url.Error, which satisfies net.Error itself
		{"wrapped_dns_timeout", urlWrap(&net.DNSError{IsTimeout: true}), true},
		{"wrapped_dial_refused", urlWrap(refused()), true},
		{"wrapped_closed", urlWrap(net.ErrClosed), true},
		{"unsupported_scheme", urlWrap(errors.New(`unsupported protocol scheme "ftp"`)), false},
		{"tls_verification", urlWrap(&tls.CertificateVerificationError{
			Err: x509.CertificateInvalidError{Reason: x509.Expired}}), false},
		{"scheme_mismatch", urlWrap(http.ErrSchemeMismatch), false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.expected, ShouldRetryTransport(tc.err))
		})
	}
}

// refused builds the error shape a failed dial produces.
func refused() error {
	return &net.OpError{Op: "dial", Net: "tcp",
		Err: errors.New("connect: connection refused")}
}

// urlWrap mimics the single wrapping http.Client.Do applies to a transport failure.
func urlWrap(err error) error {
	return &url.Error{Op: "Post", URL: "https://api.test/v1/x", Err: err}
}
