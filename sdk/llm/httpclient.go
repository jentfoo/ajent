package llm

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"net/url"
	"runtime/debug"
	"strings"
	"time"

	"github.com/jentfoo/ajent/sdk/httputil"
)

// defaultUserAgent is the User-Agent requests carry when the harness sets none:
// this module's version from the build info, "dev" when that names no version.
var defaultUserAgent = "ajent-sdk/" + moduleVersion()

// modulePath is the module this package ships in. Main.Version names the
// consumer binary, so the module's own Deps entry is the one that counts; a
// replace directive carries no version and falls back to dev.
const modulePath = "github.com/jentfoo/ajent/sdk"

// moduleVersion resolves this module's version once from the build info.
func moduleVersion() string {
	bi, ok := debug.ReadBuildInfo()
	if !ok {
		return "dev"
	}
	if bi.Main.Path == modulePath && bi.Main.Version != "" && bi.Main.Version != "(devel)" {
		return bi.Main.Version
	}
	for _, dep := range bi.Deps {
		if dep.Path != modulePath {
			continue
		}
		if dep.Version != "" {
			return dep.Version
		}
		break // replaced or otherwise unversioned: dev below
	}
	return "dev"
}

// Timeouts bound one request. An unset field takes the dialect default, and an
// explicit "0s" disables that bound, which is what a lm-studio endpoint needs
// while it loads a model just in time.
type Timeouts struct {
	Connect *Duration `json:"connect,omitempty"`
	TLS     *Duration `json:"tls,omitempty"`
	Header  *Duration `json:"header,omitempty"` // connect to the first response header
	Idle    *Duration `json:"idle,omitempty"`   // gap between response body reads
	Total   *Duration `json:"total,omitempty"`  // whole call including the stream
}

// bounds returns the transport form of the configured timeouts.
func (t Timeouts) bounds() httputil.Timeouts {
	return httputil.Timeouts{
		Connect: stdDur(t.Connect),
		TLS:     stdDur(t.TLS),
		Header:  stdDur(t.Header),
		Idle:    stdDur(t.Idle),
		Total:   stdDur(t.Total),
	}
}

// HTTPLogEvent is one request attempt, with credentials already removed.
type HTTPLogEvent = httputil.LogEvent

// httpClient is the shared transport every provider adapter runs on.
type httpClient struct {
	provider  string
	userAgent string
	base      *url.URL
	headers   map[string]string
	timeouts  httputil.Timeouts
	retry     httputil.RetryPolicy
	hc        *http.Client
	log       func(HTTPLogEvent)
}

// clientOptions configures an httpClient.
type clientOptions struct {
	provider  string
	baseURL   string
	headers   map[string]string
	timeouts  Timeouts
	retry     RetryPolicy
	transport http.RoundTripper
	log       func(HTTPLogEvent)
	userAgent string // empty uses the package default
}

// newHTTPClient builds a client for one provider endpoint.
func newHTTPClient(opts clientOptions) (*httpClient, error) {
	base, err := url.Parse(strings.TrimSuffix(opts.baseURL, "/"))
	if err != nil {
		return nil, err
	}
	bounds := opts.timeouts.bounds()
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
		retry:     opts.retry.bounds(),
		hc:        httputil.New(httputil.Options{Timeouts: bounds, Transport: opts.transport}),
		log:       opts.log,
	}, nil
}

// httpReq describes one call. Per call headers merge over the client's, so a
// conditional get never mutates shared state.
type httpReq struct {
	method   string
	path     string
	body     []byte
	headers  map[string]string
	classify func(status int, body []byte) error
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
	return httputil.Do(ctx, c.hc, httputil.Request{
		Method:    r.method,
		URL:       c.base.String() + r.path,
		Body:      r.body,
		Headers:   headers,
		Name:      c.provider,
		UserAgent: c.userAgent,
		Error:     c.errorFunc(r.classify),
		Timeouts:  c.timeouts,
		Retry:     c.retry,
		Log:       c.log,
	})
}

// errorFunc adapts apiError to the seam the transport calls on a non 2xx status.
func (c *httpClient) errorFunc(classify func(int, []byte) error) httputil.ErrorFunc {
	return func(status int, body []byte, retryAfter time.Duration) (error, bool) {
		e := c.apiError(status, body, retryAfter, classify)
		return e, e.Retryable
	}
}

// apiError builds the error for a non 2xx response, letting the adapter's classifier refine it.
func (c *httpClient) apiError(status int, body []byte, retryAfter time.Duration, classify func(int, []byte) error) *APIError {
	e := &APIError{Provider: c.provider, Status: status,
		Message: strings.TrimSpace(string(body)), Body: body}
	if classify != nil {
		if err := classify(status, body); err != nil {
			var ae *APIError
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
func finalizeClassified(e *APIError, status int, retryAfter time.Duration) *APIError {
	if IsOverflow(e) {
		return e // overflow already cleared Retryable
	}
	e.Retryable = e.Retryable || httputil.ShouldRetryStatus(status, retryAfter > 0)
	e.RetryAfter = retryAfter
	return e
}

// resolveKey returns the API key for a provider. The configured environment
// variable wins, then a literal key, then the dialect's conventional variable.
// With none set it returns an ErrNoAPIKey naming the variable to set.
func resolveKey(provider, literal, envVar, defaultEnv string, env func(string) string) (string, error) {
	if envVar != "" {
		if v := env(envVar); v != "" {
			return v, nil
		}
	}
	if literal != "" {
		return literal, nil
	}
	if defaultEnv != "" {
		if v := env(defaultEnv); v != "" {
			return v, nil
		}
	}
	name := envVar
	if name == "" {
		name = defaultEnv
	}
	return "", &ErrNoAPIKey{Provider: provider, EnvVar: name}
}
