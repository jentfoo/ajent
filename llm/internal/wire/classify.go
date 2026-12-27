package wire

import (
	"encoding/json"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/jentfoo/ajent/llm"
	"github.com/jentfoo/ajent/llm/httputil"
)

// overflowPhrases are the substrings any vendor uses to say the input did not
// fit. The set is merged rather than keyed on flavor, so a local server behind
// an unnamed proxy reports in its own vocabulary. Matching prose is fragile, so
// a harness that acts on the verdict pairs it with its own token estimate.
var overflowPhrases = []string{
	"prompt is too long", // anthropic
	"exceed context limit",
	"exceeds the maximum",
	"maximum context length", // openai
	"context_length_exceeded",
	"reduce the length",
	"context length", // openrouter, lmstudio, generic
	"n_ctx",          // llama.cpp
	"exceeds the available context size",
	"context shift is disabled",
	"token limit",
	"exceeds the context",
	"decoded body exceeds",     // a proxy's decoded-body size cap
	"request entity too large", // the 413 status text, nginx and friends
}

// llamacppOverflowPhrases are the substrings only llama.cpp pairs with a 500,
// the one server family that reports an overflow as a server error. Keeping
// other 5xx retryable stops a body echoing a prompt from becoming a stop.
var llamacppOverflowPhrases = []string{
	"n_ctx",
	"exceeds the available context size",
	"context shift is disabled",
}

// engineFailurePhrases are the substrings LM Studio reports for an upstream
// engine failure served as a 4xx body (lmstudio-bug-tracker #2257).
var engineFailurePhrases = []string{"engine protocol", "fetch failed"}

// messageShapePhrases are the substrings any template-rendering server uses to
// reject the request's message array rather than its content. The set is merged
// across vendors like the overflow table, matched on 4xx bodies only: a 5xx
// carrying the same prose stays retryable. Matching prose is fragile, so a false
// positive costs one dropped turn and the harness acting on it bounds that.
var messageShapePhrases = []string{
	"'content' field",
	`"content" field`,
	"content field must be", // lmstudio-class wording without quotes
	"tool_call_id",          // openai, llama.cpp, vllm: a result no call answers
	"tool_calls",            // an assistant turn whose calls never landed
	"messages must be",
	"each message",
}

// matchesEngineFailure reports whether text carries LM Studio's upstream engine
// failure signature rather than a genuine validation error.
func matchesEngineFailure(text string) bool {
	return containsAnyPhrase(text, engineFailurePhrases)
}

// matchesMessageShape reports whether text carries any vendor's shape wording.
func matchesMessageShape(text string) bool {
	return containsAnyPhrase(text, messageShapePhrases)
}

// is4xxStatus reports whether the status is a client error, the only class that
// can carry a shape verdict: a 5xx stays retryable whatever its prose says.
func is4xxStatus(status int) bool {
	return status >= http.StatusBadRequest && status < http.StatusInternalServerError
}

// compatClassifier returns the error classifier for a chat-completions flavor.
func compatClassifier(provider string, flavor llm.Flavor) func(int, []byte) error {
	return func(status int, body []byte) error {
		var wire compatErrBody
		_ = json.Unmarshal(body, &wire)

		msg := strings.TrimSpace(string(body))
		var code string
		if wire.Error != nil {
			if wire.Error.Message != "" {
				msg = wire.Error.Message
			}
			code = wire.Error.codeString()
			if len(wire.Error.Metadata) > 0 {
				msg += " " + string(wire.Error.Metadata) // openrouter hides the upstream text here
			}
		}

		err := &llm.APIError{
			Provider: provider, Status: status, Code: code, Message: msg, Body: body,
		}
		text := msg + " " + code
		if carriesOverflow(status, text) {
			return err.Overflow()
		}
		// an upstream engine failure answers as a 400 but rides the retry ladder, and
		// keeps that verdict over a shape word its prose happens to carry
		if status == http.StatusBadRequest && flavor == llm.FlavorLMStudio && matchesEngineFailure(msg) {
			err.Retryable = true
			return err
		}
		// a shape rejection names the array it rejects; overflow wins when both match
		if is4xxStatus(status) && matchesMessageShape(text) {
			return err.MessageShape()
		}
		return err
	}
}

// isOverflowStatus reports whether status can carry an overflow: a 400 from
// anyone, or a 500 only when the text names llama.cpp's wording, the one
// server that reports it as a server error. Other 5xx stay retryable even
// when a body echoes a prompt.
func isOverflowStatus(status int, text string) bool {
	if status == http.StatusBadRequest {
		return true
	}
	return status == http.StatusInternalServerError && matchesLlamaCppOverflow(text)
}

// carriesOverflow reports whether a response is a request-size failure: a
// 413 always is, a 400 or llama.cpp's 500 only when the prose says so.
func carriesOverflow(status int, text string) bool {
	if status == http.StatusRequestEntityTooLarge {
		return true
	}
	return isOverflowStatus(status, text) && matchesOverflow(text)
}

// matchesOverflow reports whether text carries any vendor's overflow wording.
func matchesOverflow(text string) bool {
	return containsAnyPhrase(text, overflowPhrases)
}

// matchesLlamaCppOverflow reports whether text carries llama.cpp's overflow
// wording specifically.
func matchesLlamaCppOverflow(text string) bool {
	return containsAnyPhrase(text, llamacppOverflowPhrases)
}

// containsAnyPhrase reports whether text carries any phrase, case-insensitively.
func containsAnyPhrase(text string, phrases []string) bool {
	lower := strings.ToLower(text)
	return slices.ContainsFunc(phrases, func(phrase string) bool {
		return strings.Contains(lower, phrase)
	})
}

// frameStatuses maps in-band error codes onto the status the same condition
// carries pre-stream, so a mid-stream frame retries like the response it
// mirrors. Anthropic type names plus the two openai responses codes.
var frameStatuses = map[string]int{
	"invalid_request_error": http.StatusBadRequest,
	"authentication_error":  http.StatusUnauthorized,
	"billing_error":         http.StatusBadRequest,
	"permission_error":      http.StatusForbidden,
	"not_found_error":       http.StatusNotFound,
	"request_too_large":     http.StatusRequestEntityTooLarge,
	"rate_limit_error":      http.StatusTooManyRequests,
	"timeout_error":         http.StatusRequestTimeout,
	"api_error":             http.StatusInternalServerError,
	"overloaded_error":      httputil.StatusOverloaded,
	"server_error":          http.StatusInternalServerError,
	"rate_limit_exceeded":   http.StatusTooManyRequests,
}

// frameStatus parses a mid-stream frame's code into an HTTP status. Vendor app
// codes outside 4xx/5xx do not parse, leaving the frame to the prose fallback.
func frameStatus(code string) (int, bool) {
	if status, ok := frameStatuses[code]; ok {
		return status, true
	}
	n, err := strconv.Atoi(strings.TrimSpace(code))
	if err != nil || n < 400 || n > 599 {
		return 0, false
	}
	return n, true
}

// transientFramePhrases are the word-bounded substrings a dropped or briefly
// unavailable connection leaves in an error frame's prose, consulted only when
// the code named no status. Errno tokens match as whole words, so EXECONNRESET never does.
var transientFramePhrases = []string{
	"connection reset by peer",
	"connection closed",
	"provider is temporarily unavailable",
	"ended the response before it was complete",
	"ECONNRESET", "ECONNABORTED", "ECONNREFUSED", "ETIMEDOUT", "EPIPE",
}

// unrepeatableFramePhrases name conditions a repeat cannot fix, so a message
// carrying one stays unrecoverable even beside transient wording.
var unrepeatableFramePhrases = []string{
	"did not include complete usage data",
}

// transientFrameRe matches the transient table case-insensitively at word
// boundaries, every entry quoted so punctuation survives additions.
var transientFrameRe = func() *regexp.Regexp {
	quoted := make([]string, len(transientFramePhrases))
	for i, w := range transientFramePhrases {
		quoted[i] = regexp.QuoteMeta(w)
	}
	return regexp.MustCompile(`(?i)\b(?:` + strings.Join(quoted, "|") + `)\b`)
}()

// matchesTransientFrame reports whether text carries a transient connection
// condition the code table missed.
func matchesTransientFrame(text string) bool {
	return transientFrameRe.MatchString(text)
}

// matchesUnrepeatable reports whether text implies the request must not be
// repeated, the one prose a transient match may not override.
func matchesUnrepeatable(text string) bool {
	return containsAnyPhrase(text, unrepeatableFramePhrases)
}

// frameAPIError builds a mid-stream error frame's error, verdicted like a
// pre-stream response, or from transient wording in the prose when the code
// names no status.
func frameAPIError(provider, code, message string) *llm.APIError {
	e := &llm.APIError{Provider: provider, Code: code, Message: message}
	text := message + " " + code
	status, ok := frameStatus(code)
	if !ok {
		e.Retryable = !matchesUnrepeatable(text) && matchesTransientFrame(text)
		return e
	}
	e.Status = status
	if carriesOverflow(status, text) {
		return e.Overflow()
	}
	// a mid-stream shape frame classifies like the pre-stream response would
	if is4xxStatus(status) && matchesMessageShape(text) {
		return e.MessageShape()
	}
	e.Retryable = httputil.ShouldRetryStatus(status, false)
	return e
}
