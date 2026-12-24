package wire

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"net/url"
	"runtime/debug"
	"strings"
	"time"

	"github.com/jentfoo/ajent/llm"
	"github.com/jentfoo/ajent/llm/httputil"
)

// defaultUserAgent is the User-Agent requests carry when the harness sets none:
// this module's version from the build info, "dev" when that names no version.
var defaultUserAgent = "ajent-llm/" + moduleVersion()

// modulePath is the module this package ships in. Main.Version names the
// consumer binary, so the module's own Deps entry is the one that counts; a
// replace directive carries no version and falls back to dev.
const modulePath = "github.com/jentfoo/ajent/llm"

// zeroPseudoVersion is what a local replace directive reports as the module
// version: a development build, not a tagged release.
const zeroPseudoVersion = "v0.0.0-00010101000000-000000000000"

// moduleVersion resolves this module's version once from the build info.
func moduleVersion() string {
	bi, ok := debug.ReadBuildInfo()
	if !ok {
		return "dev"
	}
	return moduleVersionFrom(bi)
}

// moduleVersionFrom resolves the module's version out of bi: the module's own
// tagged version, or dev when the build info is missing, the module is
// unlisted, or a local replace reports the zero pseudo-version.
func moduleVersionFrom(bi *debug.BuildInfo) string {
	if bi == nil {
		return "dev"
	}
	if bi.Main.Path == modulePath && bi.Main.Version != "" && bi.Main.Version != "(devel)" {
		return bi.Main.Version
	}
	for _, dep := range bi.Deps {
		if dep.Path != modulePath {
			continue
		}
		if dep.Version != "" && dep.Version != zeroPseudoVersion {
			return dep.Version
		}
		break // replaced, unversioned or a zero pseudo-version: dev below
	}
	return "dev"
}

// httpClient is the shared transport every provider adapter runs on.
type httpClient struct {
	provider  string
	userAgent string
	base      *url.URL
	headers   map[string]string
	timeouts  httputil.Timeouts
	retry     httputil.RetryPolicy
	hc        *http.Client
	log       func(llm.HTTPLogEvent)
}

// clientOptions configures an httpClient.
type clientOptions struct {
	provider  string
	baseURL   string
	headers   map[string]string
	timeouts  llm.Timeouts
	retry     llm.RetryPolicy
	transport http.RoundTripper
	log       func(llm.HTTPLogEvent)
	userAgent string // empty uses the package default
}

// newHTTPClient builds a client for one provider endpoint.
func newHTTPClient(opts clientOptions) (*httpClient, error) {
	base, err := url.Parse(strings.TrimSuffix(opts.baseURL, "/"))
	if err != nil {
		return nil, err
	}
	bounds := opts.timeouts.Bounds()
	userAgent := opts.userAgent
	if userAgent == "" {
		userAgent = defaultUserAgent
	}
	return &httpClient{
		provider:  opts.provider,
		userAgent: userAgent,
		base:      base,
		headers:   opts.headers,
		timeouts:  bounds,
		retry:     opts.retry.Bounds(),
		hc:        httputil.New(httputil.Options{Timeouts: bounds, Transport: opts.transport}),
		log:       opts.log,
	}, nil
}

// httpReq describes one call. Per call headers merge over the client's, so a
// conditional get never mutates shared state. An optional retry policy overrides
// the client's for this call alone.
type httpReq struct {
	method   string
	path     string
	body     []byte
	headers  map[string]string
	classify func(status int, body []byte) error
	retry    *httputil.RetryPolicy
}

// do performs one request with retries, returning a response whose headers have
// arrived and whose status is 2xx.
func (c *httpClient) do(ctx context.Context, r httpReq) (*http.Response, error) {
	headers := c.headers
	if len(r.headers) > 0 {
		headers = make(map[string]string, len(c.headers)+len(r.headers))
		maps.Copy(headers, c.headers)
		maps.Copy(headers, r.headers)
	}
	policy := c.retry
	if r.retry != nil {
		policy = *r.retry
	}
	return httputil.Do(ctx, c.hc, httputil.Request{
		Method:    r.method,
		URL:       c.base.String() + r.path,
		Body:      r.body,
		Headers:   headers,
		Name:      c.provider,
		UserAgent: c.userAgent,
		Error:     c.errorFunc(r.classify),
		Timeouts:  c.timeouts,
		Retry:     policy,
		Log:       c.log,
	})
}

// boundRetry converts a request-level override, nil when the client's stands.
func boundRetry(p *llm.RetryPolicy) *httputil.RetryPolicy {
	if p == nil {
		return nil
	}
	b := p.Bounds()
	return &b
}

// errorFunc adapts apiError to the seam the transport calls on a non 2xx status.
func (c *httpClient) errorFunc(classify func(int, []byte) error) httputil.ErrorFunc {
	return func(status int, body []byte, retryAfter time.Duration) (error, bool) {
		e := c.apiError(status, body, retryAfter, classify)
		return e, e.Retryable
	}
}

// apiError builds the error for a non 2xx response, letting the adapter's classifier refine it.
func (c *httpClient) apiError(status int, body []byte, retryAfter time.Duration, classify func(int, []byte) error) *llm.APIError {
	e := &llm.APIError{Provider: c.provider, Status: status,
		Message: strings.TrimSpace(string(body)), Body: body}
	if classify != nil {
		if err := classify(status, body); err != nil {
			var ae *llm.APIError
			if errors.As(err, &ae) {
				return finalizeClassified(ae, status, retryAfter)
			}
			e.Message = err.Error()
		}
	}
	return finalizeClassified(e, status, retryAfter)
}

// finalizeClassified applies the transport's status verdict and server-directed
// wait to a classified error. Overflow wins over the status table: llama.cpp
// reports it as a 500, which would otherwise look transient. Classification can
// upgrade a fatal status to retryable but never downgrades a transient one.
func finalizeClassified(e *llm.APIError, status int, retryAfter time.Duration) *llm.APIError {
	if llm.IsOverflow(e) {
		return e // overflow already cleared Retryable
	}
	e.Retryable = e.Retryable || httputil.ShouldRetryStatus(status, retryAfter > 0)
	e.RetryAfter = retryAfter
	return e
}
