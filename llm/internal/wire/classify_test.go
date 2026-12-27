package wire

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jentfoo/ajent/llm"
	"github.com/jentfoo/ajent/llm/httputil"
	"github.com/jentfoo/ajent/llm/loop"
)

func TestCompatClassifier(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		flavor   llm.Flavor
		status   int
		body     string
		overflow bool
	}{
		{"lmstudio_context_length", llm.FlavorLMStudio, 400,
			`{"error":{"message":"the context length is exceeded"}}`, true},
		// the merged set: a generic entry matches every vendor's wording, whatever
		// server actually answers behind an unnamed proxy
		{"generic_400_anthropic_phrasing", llm.FlavorGeneric, 400,
			`{"error":{"message":"prompt is too long: 90000 tokens > 8192 maximum"}}`, true},
		{"generic_400_llamacpp_phrasing", llm.FlavorGeneric, 400,
			`{"error":{"message":"the request exceeds the available context size (n_ctx)"}}`, true},
		{"llamacpp_500_n_ctx", llm.FlavorLlamaCpp, 500,
			`{"error":{"message":"the request exceeds n_ctx"}}`, true},
		// a 5xx only carries an overflow under the llama.cpp wording, so a body
		// echoing a prompt cannot turn a transient server error into a stop
		{"generic_500_llamacpp_wording_is_overflow", llm.FlavorGeneric, 500,
			`the request exceeds n_ctx`, true},
		// only a 500 carries llama.cpp's overflow; a gateway 5xx echoing the same
		// words stays retryable
		{"generic_502_llamacpp_wording_stays_retryable", llm.FlavorGeneric, http.StatusBadGateway,
			`the request exceeds n_ctx`, false},
		{"openai_code", llm.FlavorOpenAI, 400,
			`{"error":{"message":"too big","code":"context_length_exceeded"}}`, true},
		{"openrouter_metadata", llm.FlavorOpenRouter, 400,
			`{"error":{"message":"upstream","metadata":{"raw":"maximum context length"}}}`, true},
		// a genuine non-size 400 keeps its non-overflow classification
		{"unrelated_400_is_not_overflow", llm.FlavorLMStudio, 400,
			`{"error":{"message":"unknown model"}}`, false},
		{"llamacpp_500_without_ctx_is_not_overflow", llm.FlavorLlamaCpp, 500,
			`{"error":{"message":"slot unavailable"}}`, false},
		{"429_is_not_overflow", llm.FlavorOpenRouter, 429, `{"error":{"message":"slow down"}}`, false},
		// a proxy's decoded-body cap reports as a plain 400, so the size wording
		// must carry the overflow
		{"decoded_body_400", llm.FlavorGeneric, 400,
			`{"error":{"message":"decoded body exceeds 50331648 bytes"}}`, true},
		// nginx and friends answer with the 413 status text alone, envelope or not
		{"status_413_entity_too_large", llm.FlavorGeneric, http.StatusRequestEntityTooLarge,
			`<html><title>413 Request Entity Too Large</title></html>`, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := compatClassifier("p", tc.flavor)(tc.status, []byte(tc.body))
			assert.Equal(t, tc.overflow, llm.IsOverflow(err))
		})
	}

	t.Run("size_failures_never_retry", func(t *testing.T) {
		// an oversized request cannot succeed on a repeat: the verdict must reach
		// Overflow, which clears Retryable, so the loop goes straight to
		// compact-and-rebuild instead of the retry ladder
		for _, tc := range []struct {
			name   string
			status int
			body   string
		}{
			{"status_413", http.StatusRequestEntityTooLarge, `{"error":{"message":"request entity too large"}}`},
			// RFC 7231 renamed 413 and gateways send that text or an empty HTML body:
			// the status alone carries the overflow, no prose needed
			{"status_413_payload_too_large", http.StatusRequestEntityTooLarge, `<html><body>Payload Too Large</body></html>`},
			{"status_413_empty_body", http.StatusRequestEntityTooLarge, ``},
			{"decoded_body_400", http.StatusBadRequest, `{"error":{"message":"decoded body exceeds 50331648 bytes"}}`},
		} {
			t.Run(tc.name, func(t *testing.T) {
				err := compatClassifier("p", llm.FlavorGeneric)(tc.status, []byte(tc.body))
				assert.True(t, llm.IsOverflow(err))
				var ae *llm.APIError
				require.ErrorAs(t, err, &ae)
				assert.False(t, ae.Retryable)
			})
		}
	})

	t.Run("message_extracted_from_the_envelope", func(t *testing.T) {
		err := compatClassifier("p", llm.FlavorOpenAI)(400, []byte(`{"error":{"message":"bad thing"}}`))
		assert.Contains(t, err.Error(), "bad thing")
	})

	t.Run("plain_body_is_kept", func(t *testing.T) {
		err := compatClassifier("p", llm.FlavorOpenAI)(500, []byte(`internal failure`))
		assert.Contains(t, err.Error(), "internal failure")
	})

	t.Run("engine_failure", func(t *testing.T) {
		const body = `{"error":"Engine protocol predict request failed: fetch failed"}`

		t.Run("lmstudio_400_is_retryable", func(t *testing.T) {
			err := compatClassifier("p", llm.FlavorLMStudio)(http.StatusBadRequest, []byte(body))
			var ae *llm.APIError
			require.ErrorAs(t, err, &ae)
			assert.True(t, ae.Retryable)
		})

		t.Run("phrases_match_case_insensitive", func(t *testing.T) {
			err := compatClassifier("p", llm.FlavorLMStudio)(http.StatusBadRequest,
				[]byte(`{"error":"engine protocol predict request failed: FETCH FAILED"}`))
			var ae *llm.APIError
			require.ErrorAs(t, err, &ae)
			assert.True(t, ae.Retryable)
		})

		t.Run("other_flavors_stay_fatal", func(t *testing.T) {
			for _, flavor := range []llm.Flavor{llm.FlavorOpenAI, llm.FlavorLlamaCpp, llm.FlavorGeneric} {
				err := compatClassifier("p", flavor)(http.StatusBadRequest, []byte(body))
				var ae *llm.APIError
				require.ErrorAs(t, err, &ae)
				assert.False(t, ae.Retryable, flavor.String())
			}
		})

		t.Run("non_400_stays_fatal", func(t *testing.T) {
			err := compatClassifier("p", llm.FlavorLMStudio)(http.StatusForbidden, []byte(body))
			var ae *llm.APIError
			require.ErrorAs(t, err, &ae)
			assert.False(t, ae.Retryable)
		})

		t.Run("validation_400_stays_fatal", func(t *testing.T) {
			err := compatClassifier("p", llm.FlavorLMStudio)(http.StatusBadRequest,
				[]byte(`{"error":"No user query found in messages."}`))
			var ae *llm.APIError
			require.ErrorAs(t, err, &ae)
			assert.False(t, ae.Retryable)
		})

		t.Run("overflow_still_wins", func(t *testing.T) {
			// a body matching both is an overflow: Overflow clears Retryable on purpose
			err := compatClassifier("p", llm.FlavorLMStudio)(http.StatusBadRequest,
				[]byte(`{"error":"Engine protocol predict request failed: context length exceeded"}`))
			assert.True(t, llm.IsOverflow(err))
			var ae *llm.APIError
			require.ErrorAs(t, err, &ae)
			assert.False(t, ae.Retryable)
		})
	})

	t.Run("message_shape_400", func(t *testing.T) {
		// one merged set on every dialect: compat serves both openai dialects, and
		// the anthropic classifier carries the same branch for the Messages API
		bodies := map[string]string{
			"tool_call_id":          `{"error":{"message":"messages[2]: tool_call_id c9 does not match any tool call"}}`,
			"quoted_content":        `{"error":{"message":"messages[1] is missing the 'content' field"}}`,
			"double_quoted_content": `{"error":{"message":"messages[1] is missing the \"content\" field"}}`,
			"each_message":          `{"error":{"message":"messages: each message must alternate user and assistant"}}`,
		}
		for name, body := range bodies {
			t.Run(name, func(t *testing.T) {
				err := compatClassifier("p", llm.FlavorOpenAI)(http.StatusBadRequest, []byte(body))
				assert.True(t, llm.IsMessageShape(err))
				assert.False(t, llm.IsOverflow(err))
				var ae *llm.APIError
				require.ErrorAs(t, err, &ae)
				assert.False(t, ae.Retryable) // the fix is on the caller's side
			})
		}

		t.Run("anthropic", func(t *testing.T) {
			err := anthropicClassifier("anthropic")(http.StatusBadRequest,
				[]byte(`{"type":"error","error":{"type":"invalid_request_error","message":"messages: each message must have non-empty content"}}`))
			assert.True(t, llm.IsMessageShape(err))
			var ae *llm.APIError
			require.ErrorAs(t, err, &ae)
			assert.Empty(t, ae.Hint) // a shape verdict needs no compat hint
		})
	})

	t.Run("message_shape_500_stays_retryable", func(t *testing.T) {
		// only a 4xx carries a shape verdict: the same prose on a 5xx is transient
		const body = `{"error":{"message":"tool_calls: upstream rejected the shape"}}`
		for name, classify := range map[string]func(int, []byte) error{
			"compat":    compatClassifier("p", llm.FlavorGeneric),
			"anthropic": anthropicClassifier("anthropic"),
		} {
			assert.False(t, llm.IsMessageShape(classify(http.StatusInternalServerError, []byte(body))), name)
		}
	})

	t.Run("engine_failure_keeps_retry_over_shape", func(t *testing.T) {
		// a transient engine failure must not turn fatal because its prose happens
		// to carry a shape word
		err := compatClassifier("p", llm.FlavorLMStudio)(http.StatusBadRequest,
			[]byte(`{"error":"Engine protocol predict request failed: fetch failed for tool_calls"}`))
		var ae *llm.APIError
		require.ErrorAs(t, err, &ae)
		assert.True(t, ae.Retryable)
		assert.False(t, llm.IsMessageShape(err))
	})
}

func TestFrameStatus(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		code string
		want int
		ok   bool
	}{
		{"overloaded_error", "overloaded_error", httputil.StatusOverloaded, true},
		{"rate_limit_error", "rate_limit_error", http.StatusTooManyRequests, true},
		{"responses_server_error", "server_error", http.StatusInternalServerError, true},
		{"numeric_gateway", " 502 ", http.StatusBadGateway, true},
		{"unknown_app_code", "internal", 0, false},
		{"below_client_range", "302", 0, false},
		{"above_server_range", "600", 0, false},
		{"empty", "", 0, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			status, ok := frameStatus(tc.code)
			assert.Equal(t, tc.ok, ok)
			assert.Equal(t, tc.want, status)
		})
	}
}

func TestFrameAPIError(t *testing.T) {
	t.Parallel()

	t.Run("overloaded_frame_is_recoverable", func(t *testing.T) {
		err := frameAPIError("anthropic", "overloaded_error", "Overloaded")
		var ae *llm.APIError
		require.ErrorAs(t, err, &ae)
		assert.True(t, ae.Retryable)
		assert.Equal(t, httputil.StatusOverloaded, ae.Status)
	})

	t.Run("numeric_frame_is_recoverable", func(t *testing.T) {
		err := frameAPIError("gateway", "502", "bad gateway upstream")
		var ae *llm.APIError
		require.ErrorAs(t, err, &ae)
		assert.True(t, ae.Retryable)
		assert.Equal(t, http.StatusBadGateway, ae.Status)
	})

	t.Run("opaque_frame_stays_unrecoverable", func(t *testing.T) {
		err := frameAPIError("gateway", "internal", "upstream exploded")
		var ae *llm.APIError
		require.ErrorAs(t, err, &ae)
		assert.False(t, ae.Retryable)
		assert.Zero(t, ae.Status)
	})

	t.Run("overflow_frame_wins_over_the_table", func(t *testing.T) {
		err := frameAPIError("llamacpp", "server_error", "prompt exceeds n_ctx")
		assert.True(t, llm.IsOverflow(err))
		assert.False(t, err.Retryable)
	})

	t.Run("overflow_frame_matches_the_response_path", func(t *testing.T) {
		// the merged set and the status gate are shared, so a mid-stream frame
		// classifies like the pre-stream response would
		frame := frameAPIError("gateway", "invalid_request_error",
			"This model's maximum context length is 8192 tokens")
		assert.True(t, llm.IsOverflow(frame))

		retryable := frameAPIError("gateway", "server_error", `echoed prompt: reduce the length`)
		assert.False(t, llm.IsOverflow(retryable)) // a 500 without llama.cpp wording retries on
	})

	t.Run("request_too_large_overflow", func(t *testing.T) {
		// the frame maps to 413, which carries an overflow on the status alone,
		// and the verdict keeps Retryable cleared
		err := frameAPIError("anthropic", "request_too_large", "decoded body exceeds 50331648 bytes")
		assert.True(t, llm.IsOverflow(err))
		var ae *llm.APIError
		require.ErrorAs(t, err, &ae)
		assert.False(t, ae.Retryable)
		assert.Equal(t, http.StatusRequestEntityTooLarge, ae.Status)
	})

	t.Run("numeric_413_frame_is_overflow", func(t *testing.T) {
		err := frameAPIError("gateway", "413", "request entity too large")
		assert.True(t, llm.IsOverflow(err))
		var ae *llm.APIError
		require.ErrorAs(t, err, &ae)
		assert.False(t, ae.Retryable)
	})

	t.Run("numeric_413_empty_message", func(t *testing.T) {
		err := frameAPIError("gateway", "413", "")
		assert.True(t, llm.IsOverflow(err))
		var ae *llm.APIError
		require.ErrorAs(t, err, &ae)
		assert.False(t, ae.Retryable)
	})

	t.Run("shape_frame_matches_the_response_path", func(t *testing.T) {
		assert.True(t, llm.IsMessageShape(frameAPIError("gateway", "invalid_request_error",
			"messages[1] is missing the 'content' field")))
		// the status gate holds mid-stream too: a 5xx frame stays retryable
		err := frameAPIError("gateway", "server_error", "tool_calls: upstream rejected the shape")
		assert.False(t, llm.IsMessageShape(err))
		var ae *llm.APIError
		require.ErrorAs(t, err, &ae)
		assert.True(t, ae.Retryable)
	})

	t.Run("transient_prose", func(t *testing.T) {
		// every case names a code no table entry and no 400-599 parse resolves,
		// the only place the prose decides
		tests := []struct {
			name    string
			code    string
			message string
			want    bool
		}{
			{"connection_reset_by_peer", "internal", "read: connection reset by peer", true},
			{"connection_closed", "internal", "Connection closed.", true},
			{"connection_closed_upper", "internal", "CONNECTION CLOSED", true},
			{"econnreset", "internal", "write: ECONNRESET", true},
			{"econnaborted", "internal", "ECONNABORTED mid-read", true},
			{"econnrefused", "internal", "dial tcp: ECONNREFUSED", true},
			{"etimedout", "internal", "ETIMEDOUT after 30s", true},
			{"epipe", "internal", "write EPIPE", true},
			{"errno_as_code", "ECONNRESET", "", true},
			{"temporarily_unavailable", "internal", "the provider is temporarily unavailable, try again", true},
			{"response_ended_early", "internal", "the gateway ended the response before it was complete", true},
			{"identifier_does_not_match", "internal", "EXECONNRESET while decoding", false},
			{"usage_data_alone", "internal", "the stream did not include complete usage data", false},
			{"usage_data_beats_transient", "internal", "connection closed, stream did not include complete usage data", false},
			{"opaque_stays_fatal", "internal", "upstream exploded", false},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				err := frameAPIError("gateway", tc.code, tc.message)
				var ae *llm.APIError
				require.ErrorAs(t, err, &ae)
				assert.Equal(t, tc.want, ae.Retryable)
				assert.Zero(t, ae.Status) // the prose fallback carries no status
			})
		}
	})
}

func TestClassifiedOverflowCompactsOnce(t *testing.T) {
	t.Parallel()

	// a 413 the classifier reports as overflow must reach the loop's compaction
	// hook exactly once, then succeed on the rebuilt request
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls++
		if calls == 1 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusRequestEntityTooLarge)
			_, _ = w.Write([]byte(`{"error":{"message":"request entity too large"}}`))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(usageSSE))
	}))
	t.Cleanup(srv.Close)

	p := newCompatTestProvider(t, srv.URL)
	var occasions []loop.Occasion
	opts := loop.Options{
		Provider: func(context.Context) (llm.Provider, llm.Model, error) {
			return p, compatModel(nil), nil
		},
		ShouldCompact: func(context.Context, loop.Transcript, loop.Occasion) bool { return false },
		Compact: func(_ context.Context, _ loop.Transcript, o loop.Occasion) (bool, error) {
			occasions = append(occasions, o)
			return true, nil
		},
	}
	tr := loop.NewMemory(llm.Text(llm.RoleUser, "hi"))

	res, err := loop.Step(t.Context(), tr, opts)
	require.NoError(t, err)
	assert.Equal(t, loop.EndModelStop, res.End())
	assert.Equal(t, []loop.Occasion{loop.OccasionOverflow}, occasions)
	assert.Equal(t, 2, calls)
}
