package httputil

import (
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// credential header names with provider-pinned canonical spellings
var pinnedCredentialHeaders = []string{
	"Authorization", "X-Api-Key", "Api-Key", "Proxy-Authorization",
	"Cookie", "Set-Cookie", "X-Goog-Api-Key", "Openai-Organization",
}

// parseTestURL parses a URL a redaction test feeds into a secret matcher.
func parseTestURL(t *testing.T, raw string) *url.URL {
	t.Helper()
	u, err := url.Parse(raw)
	require.NoError(t, err)
	return u
}

func TestRedactHeaders(t *testing.T) {
	t.Parallel()

	t.Run("masks_every_credential_header", func(t *testing.T) {
		h := http.Header{}
		for _, k := range pinnedCredentialHeaders {
			h.Set(k, testAPIKey)
		}
		h.Set("Content-Type", "application/json")

		got := redactHeaders(h)
		for _, k := range pinnedCredentialHeaders {
			assert.Equal(t, []string{redactedMask}, got[k], k)
		}
		assert.Equal(t, "application/json", got.Get("Content-Type"))
	})

	t.Run("masks_custom_credential_names", func(t *testing.T) {
		h := http.Header{}
		h.Set("X-Custom-Token", testAPIKey)
		h.Set("My-Service-Key", testAPIKey)
		h.Set("Client-Secret", testAPIKey)

		got := redactHeaders(h)
		assert.Equal(t, []string{redactedMask}, got["X-Custom-Token"])
		assert.Equal(t, []string{redactedMask}, got["My-Service-Key"])
		assert.Equal(t, []string{redactedMask}, got["Client-Secret"])
	})

	t.Run("keeps_benign_headers_visible", func(t *testing.T) {
		h := http.Header{}
		h.Set("Content-Type", "application/json")
		h.Set("Anthropic-Version", "2023-06-01")
		h.Set("X-Session-Affinity", "sess-1")
		h.Set("Openai-Beta", "true")

		got := redactHeaders(h)
		assert.Equal(t, h, got)
	})

	t.Run("masks_non_canonical_keys", func(t *testing.T) {
		h := http.Header{"x-api-key": {testAPIKey}}

		got := redactHeaders(h)
		//nolint:staticcheck // a non-canonical key is the case under test
		assert.Equal(t, []string{redactedMask}, got["x-api-key"])
	})

	t.Run("collapses_multi_value_headers", func(t *testing.T) {
		h := http.Header{}
		h.Add("Authorization", "one")
		h.Add("Authorization", testAPIKey)

		got := redactHeaders(h)
		assert.Equal(t, []string{redactedMask}, got["Authorization"])
	})

	t.Run("does_not_mutate_the_original", func(t *testing.T) {
		h := http.Header{}
		h.Set("Authorization", testAPIKey)
		redactHeaders(h)
		assert.Equal(t, testAPIKey, h.Get("Authorization"))
	})
}

func TestRedactURL(t *testing.T) {
	t.Parallel()

	t.Run("nil_input", func(t *testing.T) {
		assert.Empty(t, redactURL(nil))
	})

	tests := []struct {
		name     string
		raw      string
		contains string
	}{
		{"api_key_param", "https://x.test/v1?api_key=" + testAPIKey, redactedQuery},
		{"key_param", "https://x.test/v1?key=" + testAPIKey, redactedQuery},
		{"access_token_param", "https://x.test/v1?access_token=" + testAPIKey, redactedQuery},
		{"compound_secret_param", "https://x.test/v1?client_secret=" + testAPIKey, redactedQuery},
		{"compound_refresh_param", "https://x.test/v1?refresh_token=" + testAPIKey, redactedQuery},
		{"unrelated_param_kept", "https://x.test/v1?model=opus", "model=opus"},
		{"no_query", "https://x.test/v1", "https://x.test/v1"},
		{"upper_case_name", "https://x.test/v1?API_KEY=" + testAPIKey, "API_KEY=redacted"},
		{"mixed_case_name", "https://x.test/v1?ApiKey=" + testAPIKey, "ApiKey=redacted"},
		{"no_separator", "https://x.test/v1?apikey=" + testAPIKey, "apikey=redacted"},
		{"dash_separator", "https://x.test/v1?api-key=" + testAPIKey, "api-key=redacted"},
		{"token_param", "https://x.test/v1?token=" + testAPIKey, "token=redacted"},
		{"auth_param", "https://x.test/v1?auth=" + testAPIKey, "auth=redacted"},
		{"secret_param", "https://x.test/v1?secret=" + testAPIKey, "secret=redacted"},
		{"userinfo_masked", "https://user:pw@x.test/v1", "x.test/v1"},
		// the query parser drops pairs with invalid escapes or semicolons, so
		// redaction has to work from the raw form to catch these
		{"invalid_escape_in_value", "https://x.test/v1?api_key=" + testAPIKey + "%zz", "api_key=redacted"},
		{"invalid_escape_in_other_pair", "https://x.test/v1?api_key=" + testAPIKey + "&next=%zz", "api_key=redacted"},
		{"semicolon_after_value", "https://x.test/v1?api_key=" + testAPIKey + ";next=1", "api_key=redacted"},
		{"semicolon_before_value", "https://x.test/v1?next=1;api_key=" + testAPIKey, "api_key=redacted"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := redactURL(parseTestURL(t, tc.raw))
			assert.Contains(t, got, tc.contains)
			assert.NotContains(t, got, testAPIKey)
			assert.NotContains(t, got, "user:pw")
		})
	}

	t.Run("chained_tail_masked_with_the_name", func(t *testing.T) {
		got := redactURL(parseTestURL(t, "https://x.test/v1?key="+testPlainKey+";x=1"))
		assert.Equal(t, "https://x.test/v1?key=redacted", got)
	})

	t.Run("benign_semicolon_pair_kept", func(t *testing.T) {
		got := redactURL(parseTestURL(t, "https://x.test/v1?q=a;b"))
		assert.Equal(t, "https://x.test/v1?q=a;b", got)
	})
}

func TestCredentialName(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		key  string
		want bool
	}{
		{"exact_key", "key", true},
		{"lowercase", "api_key", true},
		{"upper_case", "API_KEY", true},
		{"mixed_case", "ApiKey", true},
		{"dash_separator", "access-token", true},
		{"compound_secret", "client_secret", true},
		{"compound_refresh_token", "refresh_token", true},
		{"exact_authorization", "Authorization", true},
		{"exact_cookie", "Set-Cookie", true},
		{"prefix_match_not_enough", "keys", false},
		{"unrelated", "model", false},
		{"no_separator_boundary", "keyboard", false},
		{"empty", "", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, credentialName(tc.key))
		})
	}

	t.Run("suffix_collision_over_masks", func(t *testing.T) {
		// monkey ends with key; over-masking a benign name is the safe direction
		assert.True(t, credentialName("monkey"))
	})
}

func TestCredentialValueStart(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		seg  string
		want int
	}{
		{"credential_pair", "api_key=" + testPlainKey, 8},
		{"encoded_name", "api%5Fkey=" + testPlainKey, 10},
		{"valueless_pair", "key", -1},
		{"benign_pair", "model=opus", -1},
		{"chained_credential", "x=1;key=" + testPlainKey, 8},
		{"credential_claims_chained_tail", "key=abc;def", 4},
		{"chained_benign", "x=1;y=2", -1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, credentialValueStart(tc.seg))
		})
	}
}

func TestRedactRawURL(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		raw  string
		want string
	}{
		{"drops_userinfo", "https://user:pw@x.test/v1", "https://x.test/v1"},
		{"last_at_wins", "https://a:b@c@d/p", "https://d/p"},
		{"masks_credential_query", "https://h/p?model=opus&key=" + testPlainKey + "#f",
			"https://h/p?model=opus&key=redacted#f"},
		{"encoded_name_masked", "https://h/p?api%5Fkey=" + testPlainKey, "https://h/p?api%5Fkey=redacted"},
		{"valueless_pair_kept", "https://h/p?key", "https://h/p?key"},
		{"no_scheme_masks_query", "/p?token=" + testPlainKey, "/p?token=redacted"},
		{"nothing_to_redact", "ht tp://x", "ht tp://x"},
		{"semicolon_chained_pair_masked", "https://h/p?x=1;key=" + testPlainKey, "https://h/p?x=1;key=redacted"},
		{"chained_tail_claimed", "https://h/p?key=" + testPlainKey + ";x=1", "https://h/p?key=redacted"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, redactRawURL(tc.raw))
		})
	}
}

func TestRedactErrURL(t *testing.T) {
	t.Parallel()

	u, err := url.Parse("https://x.test/v1?api_key=" + testAPIKey)
	require.NoError(t, err)

	t.Run("rewrites_the_url_error", func(t *testing.T) {
		uerr := &url.Error{Op: "Post", URL: u.String(), Err: io.EOF}

		redactErrURL(uerr)
		assert.Equal(t, "Post \"https://x.test/v1?api_key=redacted\": "+io.EOF.Error(), uerr.Error())
	})

	t.Run("wrapped_url_error_reached", func(t *testing.T) {
		var redacted *url.Error
		wrapped := &retryableError{err: &url.Error{Op: "Post", URL: u.String(), Err: io.EOF}}

		redactErrURL(wrapped)
		require.ErrorAs(t, wrapped, &redacted)
		assert.NotContains(t, redacted.Error(), testAPIKey)
	})

	t.Run("nested_url_error_scrubbed", func(t *testing.T) {
		// a custom transport's inner url.Error rides along as a field, which
		// renders lazily, so the field rewrite reaches it
		inner := &url.Error{Op: "Get", URL: "https://inner.test/v1?api_key=" + testAPIKey, Err: io.EOF}
		outer := &url.Error{Op: "Post", URL: u.String(), Err: inner}

		redactErrURL(outer)
		assert.Equal(t, "https://inner.test/v1?api_key=redacted", inner.URL)
		assert.NotContains(t, outer.Error(), testAPIKey)
	})

	t.Run("baked_text_left_for_redactErrText", func(t *testing.T) {
		// fmt.Errorf formats eagerly, so the inner URL is baked into the message
		// and no field rewrite can reach it; do.go scrubs that at render time
		inner := &url.Error{Op: "Get", URL: "https://inner.test/v1?api_key=" + testAPIKey, Err: io.EOF}
		outer := &url.Error{Op: "Post", URL: u.String(), Err: fmt.Errorf("dial: %w", inner)}

		redactErrURL(outer)
		assert.Equal(t, "https://inner.test/v1?api_key=redacted", inner.URL)
	})

	t.Run("joined_url_errors_scrubbed", func(t *testing.T) {
		joined := errors.Join(io.EOF, &url.Error{Op: "Post", URL: u.String(), Err: io.EOF})

		redactErrURL(joined)
		assert.NotContains(t, joined.Error(), testAPIKey)
	})

	t.Run("parse_error_rewritten", func(t *testing.T) {
		raw := "https://user:" + testPlainKey + "%zz@x.test/v1"
		//nolint:staticcheck // an invalid escape is the case under test
		_, perr := url.Parse(raw)
		require.Error(t, perr)

		redactErrURL(perr)
		assert.NotContains(t, perr.Error(), testPlainKey)
	})
}

func TestRedactErrText(t *testing.T) {
	t.Parallel()

	t.Run("scrubs_a_baked_secret", func(t *testing.T) {
		// a redirect Location parse failure bakes the raw header into the text
		err := fmt.Errorf("failed to parse Location header %q: %w",
			"https://user:"+testPlainKey+"%zz@evil.test/", io.EOF)

		got := redactErrText(err, []string{testPlainKey})
		assert.NotContains(t, got.Error(), testPlainKey)
		assert.Contains(t, got.Error(), redactedMask)
	})

	t.Run("scrubs_a_key_shape_without_a_secret", func(t *testing.T) {
		err := errors.New("rejected key " + testAPIKey)

		assert.NotContains(t, redactErrText(err, nil).Error(), testAPIKey)
	})

	t.Run("returns_the_original_when_clean", func(t *testing.T) {
		err := errors.New("connection refused")

		assert.Same(t, err, redactErrText(err, []string{testPlainKey}))
	})

	t.Run("keeps_the_chain_reachable", func(t *testing.T) {
		inner := &url.Error{Op: "Get", URL: "https://x.test/v1?key=" + testPlainKey, Err: io.EOF}

		got := redactErrText(inner, []string{testPlainKey})
		var ue *url.Error
		require.ErrorAs(t, got, &ue)
		assert.ErrorIs(t, got, io.EOF)
	})
}

func TestScrubSecrets(t *testing.T) {
	t.Parallel()

	t.Run("replaces_known_values", func(t *testing.T) {
		body := []byte(`{"error":"invalid key ` + testAPIKey + ` provided"}`)

		got := string(scrubSecrets(body, []string{testAPIKey}))
		assert.JSONEq(t, `{"error":"invalid key [redacted] provided"}`, got)
	})

	t.Run("replaces_bearer_token_without_prefix", func(t *testing.T) {
		body := []byte(`error: token ` + testAPIKey + ` rejected`)

		got := string(scrubSecrets(body, []string{"Bearer " + testAPIKey}))
		assert.NotContains(t, got, testAPIKey)
	})

	t.Run("longest_secret_applies_first", func(t *testing.T) {
		long := "sk-aaaaaaaaaaaaaaaa"
		body := []byte(`key: ` + long)

		got := string(scrubSecrets(body, []string{"sk-aaa", long}))
		assert.Equal(t, "key: "+redactedMask, got)
	})

	t.Run("short_literal_not_applied", func(t *testing.T) {
		body := []byte(`invalid id`)

		got := string(scrubSecrets(body, []string{"id"}))
		assert.Equal(t, "invalid id", got)
	})

	t.Run("alpha_only_literal_not_applied", func(t *testing.T) {
		body := []byte(`{"error":"password too short"}`)

		got := string(scrubSecrets(body, []string{"password"}))
		assert.Equal(t, string(body), got)
	})

	t.Run("literal_cannot_split_a_key", func(t *testing.T) {
		body := []byte(`key: sk-abcd1234efgh5678`)

		got := string(scrubSecrets(body, []string{"abcd1234"}))
		assert.Equal(t, "key: "+redactedMask, got)
	})

	t.Run("scrubs_multi_url_body", func(t *testing.T) {
		body := []byte(`failed for https://user:p%40ss@x.test/v1 and ` +
			`https://y.test/v2?key=` + testPlainKey)
		secrets := append(urlSecrets(parseTestURL(t, "https://user:p%40ss@x.test/v1")),
			urlSecrets(parseTestURL(t, "https://y.test/v2?key="+testPlainKey))...)

		got := string(scrubSecrets(body, secrets))
		assert.NotContains(t, got, "p%40ss")
		assert.NotContains(t, got, testPlainKey)
	})

	t.Run("masks_key_shaped_strings", func(t *testing.T) {
		tests := []struct {
			name string
			body string
		}{
			{"openai_shape", `{"message":"bad key sk-1234567890abcdefghijklmnop"}`},
			{"anthropic_shape", `{"message":"bad key sk-ant-1234567890abcdefghijklmnop"}`},
			{"google_shape", `{"message":"bad key AIza1234567890abcdefghijklmnopqrstuvwxy"}`},
			{"bearer_prefix", `{"message":"bad key Bearer 1234567890abcdefghijklmnop"}`},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				assert.NotContains(t, string(scrubSecrets([]byte(tc.body), nil)), "1234567890")
			})
		}
	})

	t.Run("leaves_normal_text_alone", func(t *testing.T) {
		body := []byte(`{"error":"prompt is too long: 128000 > 200000"}`)

		assert.Equal(t, string(body), string(scrubSecrets(body, nil)))
	})

	t.Run("empty_secrets_ignored", func(t *testing.T) {
		body := []byte("no credentials here")

		assert.Equal(t, string(body), string(scrubSecrets(body, []string{""})))
	})
}

func TestExpandSecrets(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		vals []string
		want []string
	}{
		{"drops_empty_values", []string{"", testAPIKey}, []string{testAPIKey}},
		{"sorts_longest_first", []string{testAPIKey, testPlainKey}, []string{testPlainKey, testAPIKey}},
		{"drops_short_values", []string{"abc", testAPIKey}, []string{testAPIKey}},
		{"drops_alpha_only_values", []string{"password"}, []string{}},
		{"splits_bearer_pair", []string{"Bearer " + testAPIKey},
			[]string{"Bearer " + testAPIKey, testAPIKey}},
		{"splits_lowercase_scheme", []string{"bearer " + testAPIKey},
			[]string{"bearer " + testAPIKey, testAPIKey}},
		{"splits_basic_pair", []string{"Basic dXNlcjpwYXNz"},
			[]string{"Basic dXNlcjpwYXNz", "dXNlcjpwYXNz"}},
		{"splits_token_scheme", []string{"Token ghp_1234567890"},
			[]string{"Token ghp_1234567890", "ghp_1234567890"}},
		{"unfit_token_keeps_whole", []string{"Token abc"}, []string{"Token abc"}},
		{"bare_scheme_prefix_dropped", []string{"Bearer "}, []string{}},
		{"unknown_scheme_kept_whole", []string{"Negotiate abcdef"}, []string{"Negotiate abcdef"}},
		{"cookie_pair_not_split", []string{"sessionid=x; Path=/"}, []string{"sessionid=x; Path=/"}},
		{"scheme_without_space", []string{"BearerNoSpace"}, []string{"BearerNoSpace"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, expandSecrets(tc.vals))
		})
	}
}

func TestURLSecrets(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		raw  string
		want []string
	}{
		{"no_credentials", "https://x.test/v1?model=opus", nil},
		{"query_values", "https://x.test/v1?api_key=abc&key=def&model=opus", []string{"abc", "def"}},
		{"raw_and_decoded_forms", "https://x.test/v1?api_key=a%2Bb%3D", []string{"a%2Bb%3D", "a+b="}},
		{"encoded_name", "https://x.test/v1?api%5Fkey=abc", []string{"abc"}},
		{"repeated_values", "https://x.test/v1?token=one&token=two", []string{"one", "two"}},
		{"semicolon_chained_pair", "https://x.test/v1?x=1;api_key=abc", []string{"abc"}},
		{"chained_value_claimed_whole", "https://x.test/v1?x=1;key=abc;def", []string{"abc;def"}},
		{"userinfo", "https://user:pw@x.test/v1", []string{"user", "pw"}},
		{"encoded_userinfo", "https://user:p%40ss@x.test/v1", []string{"user", "p@ss", "p%40ss"}},
		{"password_only_userinfo", "https://:" + testPlainKey + "@x.test/v1", []string{testPlainKey}},
		{"username_without_password", "https://" + testPlainKey + "@x.test/v1", []string{testPlainKey}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, urlSecrets(parseTestURL(t, tc.raw)))
		})
	}
}

// failAfterReader returns its data then a read error, standing in for a
// connection cut mid-body.
type failAfterReader struct {
	data []byte
	pos  int
}

func (r *failAfterReader) Read(p []byte) (int, error) {
	if r.pos >= len(r.data) {
		return 0, io.ErrUnexpectedEOF
	}
	n := copy(p, r.data[r.pos:])
	r.pos += n
	return n, nil
}

func TestReadErrorBody(t *testing.T) {
	t.Parallel()

	t.Run("truncates_at_the_limit", func(t *testing.T) {
		resp := &http.Response{Body: io.NopCloser(strings.NewReader(strings.Repeat("a", errBodyLimit*2)))}
		assert.Len(t, readErrorBody(resp, nil), errBodyLimit)
	})

	t.Run("scrubs_before_the_limit_cut", func(t *testing.T) {
		pad := strings.Repeat("a", errBodyLimit-len(testAPIKey)/2)
		resp := &http.Response{Body: io.NopCloser(strings.NewReader(pad + testAPIKey))}

		got := string(readErrorBody(resp, []string{testAPIKey}))
		assert.NotContains(t, got, testAPIKey[:len(testAPIKey)/2])
	})

	t.Run("scrubs_echoed_key", func(t *testing.T) {
		body := `{"error":"key ` + testAPIKey + ` invalid"}`
		resp := &http.Response{Body: io.NopCloser(strings.NewReader(body))}

		got := readErrorBody(resp, []string{testAPIKey})
		assert.NotContains(t, string(got), testAPIKey)
		assert.Contains(t, string(got), redactedMask)
	})

	t.Run("complete_read_masks_secret_tail", func(t *testing.T) {
		prefix := "all ok "
		resp := &http.Response{Body: io.NopCloser(strings.NewReader(prefix + testAPIKey))}

		got := string(readErrorBody(resp, []string{testAPIKey}))
		assert.Equal(t, prefix+redactedMask, got)
	})

	t.Run("failed_read_drops_partial_secret", func(t *testing.T) {
		prefix := `{"error":"key `
		resp := &http.Response{Body: io.NopCloser(&failAfterReader{data: []byte(prefix + testAPIKey[:12])})}

		got := string(readErrorBody(resp, []string{testAPIKey}))
		assert.Equal(t, prefix, got)
	})

	t.Run("capped_read_drops_secret_beyond_the_window", func(t *testing.T) {
		pad := strings.Repeat("a", 1000)
		long := "k9" + strings.Repeat("x", 2498) // past the fixed overread
		resp := &http.Response{Body: io.NopCloser(strings.NewReader(pad + long))}

		got := string(readErrorBody(resp, []string{long}))
		assert.Equal(t, pad, got)
	})

	t.Run("capped_read_drops_partial_key_shape", func(t *testing.T) {
		pad := strings.Repeat("a", errBodyLimit+scrubMargin-9)
		resp := &http.Response{Body: io.NopCloser(strings.NewReader(pad + "sk-abc123"))}

		got := string(readErrorBody(resp, nil))
		assert.Equal(t, strings.Repeat("a", errBodyLimit), got)
	})
}

func TestPartialSecretLen(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		raw     string
		secrets []string
		want    int
	}{
		{"no_secrets", "plain error text", []string{testAPIKey}, 0},
		{"complete_suffix_kept", "key " + testAPIKey, []string{testAPIKey}, 0},
		{"proper_prefix_dropped", "key " + testAPIKey[:9], []string{testAPIKey}, 9},
		{"whole_read_is_prefix", testAPIKey[:5], []string{testAPIKey}, 5},
		{"short_tail", "x" + testAPIKey[:2], []string{testAPIKey}, 2},
		{"key_shape_partial", "aask-abc123", nil, 9},
		{"key_shape_complete_not_partial", "aask-abcdefghijklmnop", nil, 0},
		{"unrelated_secret", testPlainKey, []string{testAPIKey}, 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, partialSecretLen([]byte(tc.raw), tc.secrets))
		})
	}
}

func TestRequestSecrets(t *testing.T) {
	t.Parallel()

	// a transport without a proxy keeps the environment out of the results
	hc := &http.Client{Transport: &http.Transport{}}
	basic := func(user, pw string) string {
		return "Basic " + base64.StdEncoding.EncodeToString([]byte(user+":"+pw))
	}

	t.Run("credential_headers", func(t *testing.T) {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "https://x.test/v1", nil)
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer "+testAPIKey)
		req.Header.Set("X-Api-Key", testAPIKey)
		req.Header.Set("Content-Type", "application/json")

		assert.ElementsMatch(t, []string{"Bearer " + testAPIKey, testAPIKey}, requestSecrets(hc, req))
	})

	t.Run("custom_credential_names", func(t *testing.T) {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "https://x.test/v1", nil)
		require.NoError(t, err)
		req.Header.Set("X-Custom-Token", testAPIKey)

		assert.Equal(t, []string{testAPIKey}, requestSecrets(hc, req))
	})

	t.Run("query_and_header_values", func(t *testing.T) {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "https://x.test/v1?access_token="+testPlainKey, nil)
		require.NoError(t, err)
		req.Header.Set("X-Api-Key", testAPIKey)

		assert.ElementsMatch(t, []string{testAPIKey, testPlainKey}, requestSecrets(hc, req))
	})

	t.Run("userinfo_and_generated_basic", func(t *testing.T) {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "https://user:"+testPlainKey+"@x.test/v1", nil)
		require.NoError(t, err)

		assert.ElementsMatch(t, []string{"user", testPlainKey, basic("user", testPlainKey)}, requestSecrets(hc, req))
	})

	t.Run("authorization_header_suppresses_basic", func(t *testing.T) {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "https://user:"+testPlainKey+"@x.test/v1", nil)
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer "+testAPIKey)

		got := requestSecrets(hc, req)
		assert.NotContains(t, got, basic("user", testPlainKey))
		assert.Contains(t, got, "Bearer "+testAPIKey)
	})

	t.Run("proxy_credentials", func(t *testing.T) {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "https://x.test/v1", nil)
		require.NoError(t, err)
		proxy := &url.URL{Scheme: "http", Host: "proxy.test:8080", User: url.UserPassword("puser", testPlainKey)}
		viaProxy := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxy)}}

		assert.Equal(t, []string{basic("puser", testPlainKey)}, requestSecrets(viaProxy, req))
	})

	t.Run("no_credentials", func(t *testing.T) {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "https://x.test/v1", nil)
		require.NoError(t, err)

		assert.Empty(t, requestSecrets(hc, req))
	})
}
