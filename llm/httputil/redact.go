package httputil

import (
	"encoding/base64"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"

	"github.com/go-analyze/bulk"
)

const redactedMask = "[redacted]"

// redactedQuery avoids the brackets, which url encoding would mangle into
// something unreadable in a debug log
const redactedQuery = "redacted"

// credential names matched exactly once lowercased and stripped of separators,
// so ApiKey, api_key and API-KEY all hit. Seed values only: any name ending in
// a credentialSuffix is masked as well, so custom headers from provider config
// cannot slip through by being unknown here.
var redactedNames = bulk.SliceToSet([]string{
	"authorization", "proxyauthorization", "cookie", "setcookie",
	"openaiorganization", // org id, not secret, kept out of logs anyway
	"auth",
})

// credentialSuffixes are the name tails marking a credential. The exact
// list cannot know every provider or user configured header, and compounds
// like client_secret, refresh_token and session_key all reduce to these tails
var credentialSuffixes = []string{"key", "token", "secret", "signature"}

// credentialSchemes are value schemes whose bare token a provider may echo
// into an error body without the scheme prefix
var credentialSchemes = []string{"bearer", "basic", "token"}

// nameSeparators folds the separators header and query names use, so one
// matcher serves both surfaces
var nameSeparators = strings.NewReplacer("_", "", "-", "")

// secretPattern matches common API key shapes a provider may echo into an
// error body
var secretPattern = regexp.MustCompile(
	`sk-(?:ant-)?[A-Za-z0-9_-]{16,}` + // OpenAI and Anthropic
		`|AIza[0-9A-Za-z_-]{35}` + // Google
		`|Bearer [A-Za-z0-9._~+/=-]{16,}`)

// partialKeyPattern matches a key shape the full pattern pass cannot match but
// a longer key could continue: each shape needs a minimum length a truncated
// tail may not have reached
var partialKeyPattern = regexp.MustCompile(
	`^(?:sk-(?:ant-)?[A-Za-z0-9_-]{0,15}` +
		`|AIza[0-9A-Za-z_-]{0,34}` +
		`|Bearer [A-Za-z0-9._~+/=-]{0,15})$`)

// maxPartialKeyLen bounds the longest tail a partial key shape can occupy,
// the AIza prefix plus a run one short of its minimum
const maxPartialKeyLen = len("AIza") + 34

// redactHeaders returns a copy with credential headers masked, including names
// beyond the seed list and entries stored under non-canonical keys.
func redactHeaders(h http.Header) http.Header {
	out := h.Clone()
	if out == nil {
		return nil
	}
	for k := range out {
		if credentialName(k) {
			out[k] = []string{redactedMask}
		}
	}
	return out
}

// redactURL returns u with userinfo blanked and credential query parameters
// masked. The raw query is what gets redacted: the parsed form drops pairs
// with invalid escapes or semicolons, leaving their credentials untouched.
func redactURL(u *url.URL) string {
	if u == nil {
		return ""
	}
	c := *u
	c.User = nil
	c.RawQuery = redactRawQuery(c.RawQuery)
	return c.String()
}

// credentialName reports whether a header or query parameter name carries a
// credential. Names compare after lowercasing and stripping separators.
func credentialName(name string) bool {
	n := nameSeparators.Replace(strings.ToLower(name))
	if _, ok := redactedNames[n]; ok {
		return true
	}
	return slices.ContainsFunc(credentialSuffixes, func(s string) bool {
		return strings.HasSuffix(n, s)
	})
}

// redactErrURL rewrites the URL of every url.Error in err's unwrap tree in
// place, since a custom transport can nest one of its own and a parse failure
// carries the raw string verbatim.
func redactErrURL(err error) {
	switch x := err.(type) { //nolint:errorlint // walking the chain, not searching
	case *url.Error:
		x.URL = redactRawURL(x.URL)
		redactErrURL(x.Err)
	case interface{ Unwrap() []error }:
		for _, inner := range x.Unwrap() {
			redactErrURL(inner)
		}
	case interface{ Unwrap() error }:
		redactErrURL(x.Unwrap())
	}
}

// redactRawURL applies the redactURL treatment to a URL string that failed to
// parse: userinfo is dropped and credential query values masked in place, so
// nothing verbatim reaches an error or log event.
func redactRawURL(raw string) string {
	s := cutRawUserinfo(raw)
	i := strings.IndexByte(s, '?')
	if i < 0 {
		return s
	}
	head, rest := s[:i+1], s[i+1:]
	var frag string
	if j := strings.IndexByte(rest, '#'); j >= 0 {
		frag, rest = rest[j:], rest[:j]
	}
	return head + redactRawQuery(rest) + frag
}

// cutRawUserinfo removes the userinfo of a URL string: everything between the
// scheme separator and the last '@' before the first '/', '?' or '#'.
func cutRawUserinfo(raw string) string {
	i := strings.Index(raw, "//")
	if i < 0 {
		return raw
	}
	rest := raw[i+2:]
	end := strings.IndexAny(rest, "/?#")
	auth := rest
	if end >= 0 {
		auth = rest[:end]
	}
	at := strings.LastIndexByte(auth, '@')
	if at < 0 {
		return raw
	}
	return raw[:i+2] + auth[at+1:] + rest[len(auth):]
}

// redactRawQuery masks the value of every credential pair in a raw query
// string, including pairs a semicolon chains behind one the parser rejects.
func redactRawQuery(q string) string {
	segs := strings.Split(q, "&")
	var dirty bool
	for i, seg := range segs {
		if at := credentialValueStart(seg); at >= 0 {
			segs[i] = seg[:at] + redactedQuery
			dirty = true
		}
	}
	if !dirty {
		return q
	}
	return strings.Join(segs, "&")
}

// credentialValueStart returns the offset of the first credential pair's value
// in one &-free query segment, or -1. A semicolon inside a value chains
// further pairs the query parser rejects whole, so the search descends through
// one too. A credential name claims the whole remaining value, leaving no
// chained tail behind as a partial credential.
func credentialValueStart(seg string) int {
	name, val, hasVal := strings.Cut(seg, "=")
	if !hasVal {
		return -1 // nothing to mask in a valueless pair
	}
	if dec, err := url.QueryUnescape(name); err == nil {
		name = dec // an encoded name still matches after unescaping
	}
	if credentialName(name) {
		return len(seg) - len(val)
	}
	if i := strings.IndexByte(val, ';'); i >= 0 {
		if at := credentialValueStart(val[i+1:]); at >= 0 {
			return len(seg) - len(val) + i + 1 + at
		}
	}
	return -1
}

// errBodyLimit bounds how much of an error body is kept for the debug log.
const errBodyLimit = 2 << 10

// scrubMargin overreads past the limit, so a credential straddling the cut is
// masked before clipping instead of surviving as a partial prefix
const scrubMargin = 1 << 10

// readErrorBody reads a bounded, scrubbed copy of an error response body.
// secrets are the credential values the request carried, replaced literally
// after the shape pass. A read cut short by an error or the size cap may have
// stopped inside a value, so a tail a credential could continue into is
// dropped first.
func readErrorBody(resp *http.Response, secrets []string) []byte {
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, errBodyLimit+scrubMargin))
	if err != nil || len(raw) == errBodyLimit+scrubMargin {
		// scrubbing only matches whole values, so a truncated tail cannot wait
		// for it the way the limit cut can
		raw = raw[:len(raw)-partialSecretLen(raw, secrets)]
	}
	// clipping waits for scrubbing so a cut-straddling secret cannot survive
	out := scrubSecrets(raw, secrets)
	if len(out) > errBodyLimit {
		out = out[:errBodyLimit]
	}
	return out
}

// partialSecretLen returns the length of the longest tail of raw that a
// credential could continue past the read's end: a proper prefix of a secret
// value, or a key shape too short for the pattern pass to have matched.
func partialSecretLen(raw []byte, secrets []string) int {
	s := string(raw)
	longest := 0
	for _, v := range expandSecrets(secrets) {
		for k := min(len(v)-1, len(s)); k > longest; k-- {
			if strings.HasSuffix(s, v[:k]) {
				longest = k
				break
			}
		}
	}
	for k := min(maxPartialKeyLen, len(s)); k > longest; k-- {
		if partialKeyPattern.MatchString(s[len(s)-k:]) {
			longest = k
			break
		}
	}
	return longest
}

// scrubSecrets replaces the given credential values and anything matching a
// common key shape with the redaction mask. The pattern pass runs first, so no
// literal replacement can split a longer key past recognition.
func scrubSecrets(body []byte, secrets []string) []byte {
	s := secretPattern.ReplaceAllLiteralString(string(body), redactedMask)
	for _, v := range expandSecrets(secrets) {
		s = strings.ReplaceAll(s, v, redactedMask)
	}
	return []byte(s)
}

// minSecretLen bounds how short a literal replacement may be. Shorter
// values cannot be told apart from ordinary body text.
const minSecretLen = 6

// expandSecrets normalizes a credential value list for literal replacement:
// empty, short and prose-shaped values dropped, bare tokens split off scheme
// pairs, longest first so a value that prefixes another cannot truncate it
// into a still-visible tail.
func expandSecrets(vals []string) []string {
	out := make([]string, 0, len(vals))
	for _, v := range vals {
		if !literalSafe(v) { // unfit values drop with the empties
			continue
		}
		scheme, tok, ok := strings.Cut(v, " ")
		if ok && slices.Contains(credentialSchemes, strings.ToLower(scheme)) {
			// a pair scrubs by its whole value plus bare token; an unfit token
			// drops while the whole stays, since matching it needs the exact
			// string. An empty token leaves just the scheme word and drops.
			if tok != "" {
				out = append(out, v)
			}
			if literalSafe(tok) {
				out = append(out, tok)
			}
			continue
		}
		out = append(out, v)
	}
	slices.SortFunc(out, func(a, b string) int { return len(b) - len(a) })
	return out
}

// literalSafe reports whether v is fit for global replacement: long enough to
// tell apart from body noise and not a plain lowercase word, so ordinary text
// survives scrubbing instead of being rewritten.
func literalSafe(v string) bool {
	if len(v) < minSecretLen {
		return false
	}
	// a digit, symbol or upper case marks credential shape; all lower case
	// reads as prose
	return strings.ContainsFunc(v, func(r rune) bool { return r < 'a' || r > 'z' })
}

// requestSecrets returns every credential value one request can expose to an
// echoing response. That covers the caller's headers and URL, plus the
// authentication the transport generates on the wire, which never appears in
// the header map. Values are raw, and expandSecrets normalizes them for
// replacement.
func requestSecrets(hc *http.Client, req *http.Request) []string {
	var vals []string
	for k, vs := range req.Header {
		if credentialName(k) {
			vals = append(vals, vs...)
		}
	}
	vals = append(vals, urlSecrets(req.URL)...)
	// the transport builds Basic credentials from URL userinfo when the
	// request carries no Authorization of its own
	if req.URL.User != nil && req.Header.Get("Authorization") == "" {
		vals = append(vals, basicAuthValue(req.URL.User))
	}
	// an authenticated proxy adds Proxy-Authorization the header map never held
	if proxy := proxyFor(hc, req); proxy != nil && proxy.User != nil {
		vals = append(vals, basicAuthValue(proxy.User))
	}
	return vals
}

// proxyFor resolves the proxy one request's client dials through, so generated
// proxy credentials match what the wire saw: the transport's own Proxy func,
// or the environment default a nil or custom Transport leaves to guess by.
func proxyFor(hc *http.Client, req *http.Request) *url.URL {
	proxyFrom := http.ProxyFromEnvironment
	if tr, ok := hc.Transport.(*http.Transport); ok {
		if tr.Proxy == nil {
			return nil // no proxy, so no proxy credentials
		}
		proxyFrom = tr.Proxy
	}
	proxy, err := proxyFrom(req)
	if err != nil {
		return nil
	}
	return proxy
}

// basicAuthValue renders the Basic credentials the transport builds from a
// URL's userinfo.
func basicAuthValue(u *url.Userinfo) string {
	pw, _ := u.Password()
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(u.Username()+":"+pw))
}

// urlSecrets returns the credential values a URL carried: name-matched query
// values and the userinfo username and password. Each appears in every
// spelling an echoed URL can render, raw plus decoded for queries and decoded
// plus re-escaped for userinfo.
func urlSecrets(u *url.URL) []string {
	var vals []string
	for _, seg := range strings.Split(u.RawQuery, "&") {
		if at := credentialValueStart(seg); at >= 0 {
			val := seg[at:]
			vals = append(vals, val)
			if dec, err := url.QueryUnescape(val); err == nil && dec != val {
				vals = append(vals, dec)
			}
		}
	}
	if u.User != nil {
		vals = append(vals, userinfoSpellings(u.User.Username())...)
		if pw, ok := u.User.Password(); ok {
			vals = append(vals, userinfoSpellings(pw)...)
		}
	}
	return vals
}

// userinfoSpellings lists a userinfo component's decoded value plus its
// percent-encoded form when the two differ, matching both renderings of an
// echoed URL.
func userinfoSpellings(s string) []string {
	if s == "" {
		return nil
	}
	if esc := url.User(s).String(); esc != s {
		return []string{s, esc}
	}
	return []string{s}
}

// redactedError carries a transport failure whose rendered text scrubbed a
// credential, for a secret an in-place field rewrite cannot reach because a
// failure baked it into a static message, as a redirect Location parse
// failure does.
type redactedError struct {
	err  error
	text string
}

func (e *redactedError) Error() string { return e.text }
func (e *redactedError) Unwrap() error { return e.err }

// redactErrText wraps err when scrubbing its rendered text changes it, so
// anything a caller prints or logs carries the scrubbed text while the
// original chain stays reachable for classification.
func redactErrText(err error, secrets []string) error {
	text := err.Error()
	if scrubbed := string(scrubSecrets([]byte(text), secrets)); scrubbed != text {
		return &redactedError{err: err, text: scrubbed}
	}
	return err
}
