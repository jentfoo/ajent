package wire

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/jentfoo/ajent/llm"
	"github.com/jentfoo/ajent/llm/config"
)

// ProbeOptions carries a resolved provider endpoint for a discovery pass. The
// caller owns key resolution and auth headers, as with chat requests.
type ProbeOptions struct {
	Name      string
	BaseURL   string
	Headers   map[string]string
	Timeouts  llm.Timeouts
	Retry     llm.RetryPolicy
	Transport http.RoundTripper
	Log       func(llm.HTTPLogEvent)
	UserAgent string
}

// modelParser turns a provider's discovery response into model entries.
type modelParser func(body []byte) ([]config.ModelConfig, error)

// imageModality reports whether a modality list accepts images. Servers spell
// it as "image" or as specific media types ("image/png").
func imageModality(modalities []string) bool {
	return slices.ContainsFunc(modalities, func(m string) bool {
		return m == string(llm.ModalityImage) || strings.HasPrefix(m, string(llm.ModalityImage)+"/")
	})
}

// openAIModelsPath is the standard chat-completions list endpoint every server in
// that family speaks. It backs up flavors whose own endpoint cannot describe what
// is loaded.
const openAIModelsPath = "/v1/models"

// hasV1Suffix reports whether a URL path already ends in the /v1 API prefix.
func hasV1Suffix(p string) bool {
	p = strings.TrimRight(p, "/")
	return p == "v1" || strings.HasSuffix(p, "/v1")
}

// openAIList builds a spec over the standard chat-completions list endpoint
// with parse reading the response, for a flavor whose list is OpenAI-shaped
// but carries more than the common denominator.
func openAIList(parse modelParser) discoverySpec {
	return discoverySpec{candidates: []discoveryCandidate{{path: openAIModelsPath, parse: parse}}}
}

// rootedClient returns a client view whose base drops a trailing /v1, so a
// native root endpoint resolves at the server root. It shares c's transport,
// headers and identity, and returns c unchanged when the base carries no /v1.
func rootedClient(c *httpClient) *httpClient {
	if !hasV1Suffix(c.base.Path) {
		return c
	}
	root := *c
	u := *c.base
	u.Path = strings.TrimSuffix(u.Path, "/v1")
	u.RawPath = ""
	root.base = &u
	return &root
}

// discoveryCandidate is one endpoint a flavor can be asked for its model list.
type discoveryCandidate struct {
	path  string
	parse modelParser
	// root: a native endpoint at the server root, never under the base's /v1 prefix
	root bool
}

// discoverySpec lists a flavor's endpoints in order. The first that yields usable
// models wins, so an unhelpful native response falls back to /v1/models.
type discoverySpec struct {
	candidates []discoveryCandidate
}

var (
	// the standard list relative to a base already ending in the API prefix, so
	// /v1/models collapses onto /models. Each parser reads what its gateway lists
	openAIListSpec        = openAIList(parseOpenAIModels)
	vercelGatewayListSpec = openAIList(parseVercelGatewayModels)
	openCodeListSpec      = openAIList(parseOpenCodeModels)
	// openAIModelsSpec: /models on bases that serve the list at the root
	openAIModelsSpec = discoverySpec{candidates: []discoveryCandidate{{path: "/models", parse: parseOpenAIModels}}}
	// probeAllSpec: every known list endpoint, native local lists first for their
	// loaded-model context length
	probeAllSpec = discoverySpec{candidates: []discoveryCandidate{
		{path: "/api/v1/models", parse: parseLMStudioV1Models, root: true},
		{path: "/api/v0/models", parse: parseLMStudioModels, root: true},
		{path: "/props", parse: parseLlamaProps, root: true},
		{path: openAIModelsPath, parse: parseOpenAIModels},
		{path: "/models", parse: parseOpenAIModels},
	}}
)

// discoverySpecs is the set of providers that can be asked what they serve.
// Anything absent is configuration only. The generic flavor discovers through the
// standard OpenAI list, opt-in via "discover": true like every other provider.
var discoverySpecs = map[llm.Flavor]discoverySpec{
	llm.FlavorAnthropic:   {candidates: []discoveryCandidate{{path: "/v1/models", parse: parseAnthropicModels}}},
	llm.FlavorOpenAI:      openAIListSpec,
	llm.FlavorZAI:         openAIModelsSpec,
	llm.FlavorZaiCodingCN: openAIModelsSpec,
	llm.FlavorOpenRouter:  {candidates: []discoveryCandidate{{path: "/models", parse: parseOpenRouterModels}}},
	llm.FlavorDeepSeek:    openAIModelsSpec,
	llm.FlavorTogether:    openAIListSpec,
	llm.FlavorXAI:         openAIListSpec,
	llm.FlavorGroq:        openAIListSpec,
	llm.FlavorMistral:     openAIListSpec,
	llm.FlavorMoonshotAI:  openAIListSpec,
	llm.FlavorMoonshotCN:  openAIListSpec,
	llm.FlavorGoogle:      openAIModelsSpec,
	llm.FlavorCerebras:    openAIListSpec,
	llm.FlavorNVIDIA:      openAIListSpec,
	llm.FlavorHuggingFace: openAIListSpec,
	llm.FlavorBaseten:     openAIListSpec,
	llm.FlavorAntLing:     openAIListSpec,
	llm.FlavorQwenPlan:    openAIListSpec,
	llm.FlavorQwenPlanCN:  openAIListSpec,
	llm.FlavorXiaomi:      openAIListSpec,
	llm.FlavorXiaomiCN:    openAIListSpec,
	llm.FlavorXiaomiSGP:   openAIListSpec,
	llm.FlavorXiaomiAMS:   openAIListSpec,
	// the Vercel AI Gateway lists over the standard endpoint with its own shape:
	// provider/model slug ids kept to tool-capable chat models
	llm.FlavorVercelGateway: vercelGatewayListSpec,
	// OpenCode serves each model on its own protocol endpoint, and its list
	// names them, so an opted-in probe fills a per-model api and baseUrl
	llm.FlavorOpenCode:   openCodeListSpec,
	llm.FlavorOpenCodeGo: openCodeListSpec,
	// LM Studio 0.4 moved its native list to /api/v1, older builds serve /api/v0
	llm.FlavorLMStudio: {candidates: []discoveryCandidate{
		{path: "/api/v1/models", parse: parseLMStudioV1Models, root: true},
		{path: "/api/v0/models", parse: parseLMStudioModels, root: true},
		{path: openAIModelsPath, parse: parseOpenAIModels},
	}},
	// llama.cpp reports one loaded model via /props. In router mode that is
	// useless, so fall back to the OpenAI-compatible list.
	llm.FlavorLlamaCpp: {candidates: []discoveryCandidate{
		{path: "/props", parse: parseLlamaProps, root: true},
		{path: openAIModelsPath, parse: parseOpenAIModels},
	}},
	llm.FlavorGeneric: openAIListSpec,
}

// Discoverable reports whether a flavor has any discovery endpoint.
func Discoverable(f llm.Flavor) bool {
	_, ok := discoverySpecs[f]
	return ok
}

// ProbeFlavor asks one provider's list endpoints what it serves, trying each in
// order until one yields usable models. An empty entry with a nil error means
// the flavor has no discovery endpoint.
func ProbeFlavor(ctx context.Context, flavor llm.Flavor, opts ProbeOptions, prev config.CacheEntry) (config.CacheEntry, error) {
	spec, ok := discoverySpecs[flavor]
	if !ok {
		return config.CacheEntry{}, nil
	}
	return probeWalk(ctx, opts, spec, prev)
}

// ProbeAny tries every known list endpoint in turn for a server URL of unknown
// family, returning the first usable result.
func ProbeAny(ctx context.Context, opts ProbeOptions, prev config.CacheEntry) (config.CacheEntry, error) {
	return probeWalk(ctx, opts, probeAllSpec, prev)
}

// candidateEndpoint resolves one candidate onto a client. Root candidates drop
// a base /v1 first, so a native endpoint anchors at the server root, and the
// path then collapses onto whatever prefix remains.
func candidateEndpoint(c *httpClient, cand discoveryCandidate) (*httpClient, string) {
	if cand.root {
		c = rootedClient(c)
	}
	// collapse a /v1 prefix the base already carries. The model list lives at
	// "/v1/models" on a bare host and at "/models" relative to a base ending in
	// "/v1", and asking for both produces a 404
	p := cand.path
	if strings.HasPrefix(p, "/v1/") && hasV1Suffix(c.base.Path) {
		p = strings.TrimPrefix(p, "/v1")
	}
	return c, p
}

// probeWalk builds a client and refreshes the entry, trying each candidate
// endpoint until one yields usable models. An unreachable server fails fast
// rather than walking the rest of the list.
func probeWalk(ctx context.Context, opts ProbeOptions, spec discoverySpec, prev config.CacheEntry) (config.CacheEntry, error) {
	client, err := newHTTPClient(clientOptions{
		provider: opts.Name, baseURL: opts.BaseURL, headers: opts.Headers,
		timeouts: opts.Timeouts, retry: opts.Retry,
		transport: opts.Transport, log: opts.Log, userAgent: opts.UserAgent,
	})
	if err != nil {
		return prev, err
	}
	var lastErr error
	for _, cand := range spec.candidates {
		c, path := candidateEndpoint(client, cand)
		e, err := probeProvider(ctx, c, path, cand.parse, prev)
		if err == nil && len(e.Models) > 0 {
			return e, nil
		}
		// an unreachable server fails every endpoint, do not double the retry ladder
		if ctx.Err() != nil || (err != nil && serverDown(err)) {
			return prev, err
		}
		if lastErr == nil {
			lastErr = err // remember the first failure to report if none succeed
		}
	}
	if lastErr != nil {
		return prev, lastErr
	}
	return prev, errors.New("llm: discovery returned no models")
}

// serverDown reports whether a discovery failure means the endpoint is unreachable,
// as opposed to merely unhelpful. Only a transport-level error qualifies, so an HTTP
// or parse failure still falls through to the next candidate.
func serverDown(err error) bool {
	var apiErr *llm.APIError
	if errors.As(err, &apiErr) {
		return false // the server answered, a sibling endpoint may behave differently
	}
	var netErr net.Error
	return errors.As(err, &netErr)
}

// doConditional issues a GET carrying whatever validators the cache holds.
func (c *httpClient) doConditional(ctx context.Context, path, etag, lastModified string) (*http.Response, error) {
	h := make(map[string]string, 2)
	if etag != "" {
		h["If-None-Match"] = etag
	}
	if lastModified != "" {
		h["If-Modified-Since"] = lastModified
	}
	return c.do(ctx, httpReq{method: http.MethodGet, path: path, headers: h})
}

// probeProvider performs a conditional GET and returns the refreshed entry.
// A 304 keeps the cached models and only bumps the check time. CheckedAt is
// stamped with the current time, and the caller owns freshness decisions.
func probeProvider(ctx context.Context, c *httpClient, path string, parse modelParser, prev config.CacheEntry) (config.CacheEntry, error) {
	resp, err := c.doConditional(ctx, path, prev.ETag, prev.LastModified)
	if err != nil {
		return prev, err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode == http.StatusNotModified {
		prev.CheckedAt = time.Now().UnixMilli()
		return prev, nil
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return prev, err
	}
	models, err := parse(body)
	if err != nil {
		return prev, err
	} else if len(models) == 0 {
		return prev, errors.New("llm: discovery returned no models")
	}
	return config.CacheEntry{
		Source:       c.base.String() + path,
		Models:       models,
		CheckedAt:    time.Now().UnixMilli(),
		ETag:         resp.Header.Get("ETag"),
		LastModified: resp.Header.Get("Last-Modified"),
	}, nil
}
