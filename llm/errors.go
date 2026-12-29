package llm

import (
	"context"
	"errors"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/jentfoo/ajent/llm/httputil"
)

var (
	// ErrContextOverflow is the normalized "too many input tokens" signal every
	// adapter maps its vendor specific form to.
	ErrContextOverflow = errors.New("llm: context overflow")
	// ErrMessageShape reports a 4xx whose body rejected the request's message
	// array: a shape Prepare does not model, not the content. A harness that
	// replays a store answers by dropping the offending turn and retrying once.
	ErrMessageShape = errors.New("llm: provider rejected the message shape")
	// ErrMalformedToolArgs is reported on a tool call whose accumulated
	// arguments are not valid JSON. It fails the call, not the turn.
	ErrMalformedToolArgs = errors.New("llm: malformed tool arguments")
	// ErrReusedToolIndex is reported on a tool call whose wire index was reused
	// after an earlier call on it closed, with no id or name to attribute the
	// new fragments by. It fails the call, not the turn.
	ErrReusedToolIndex = errors.New("llm: tool call index reused")
	// ErrStreamTruncated is returned when a stream ended without a finish
	// reason, so a caller can classify it as retryable.
	ErrStreamTruncated = errors.New("llm: stream ended without finish_reason")
	// ErrStopError is returned when a provider ends a stream with stop reason
	// error but no error frame. A conforming provider sets both on EventDone. It
	// is a contract violation, not a retryable condition: Recoverable reports false.
	ErrStopError = errors.New("llm: stream ended with stop reason error")
	// ErrUnknownModel is returned when no model matches a name.
	ErrUnknownModel = errors.New("llm: unknown model")
	// ErrNoProvider is returned when no configured provider serves a model.
	ErrNoProvider = errors.New("llm: no provider configured")
	// ErrNoBaseURL is returned by NewProvider when no endpoint resolves from the
	// options, configuration or flavor default.
	ErrNoBaseURL = errors.New("llm: no baseUrl")
	// ErrNoDialect is returned by NewProvider when no wire dialect resolves for
	// the provider.
	ErrNoDialect = errors.New("llm: no api dialect")
	// ErrNoTokenizer is returned by CountTokens when the provider has no exact
	// counting endpoint for the model.
	ErrNoTokenizer = errors.New("llm: no tokenizer endpoint")
)

// ErrNoAPIKey names the environment variable that would supply a missing key.
type ErrNoAPIKey struct {
	Provider string
	EnvVar   string
}

func (e *ErrNoAPIKey) Error() string {
	if e.EnvVar == "" {
		return "llm: no api key for " + e.Provider
	}
	return "llm: no api key for " + e.Provider + ", set " + e.EnvVar
}

// ErrAmbiguousModel lists the models a name matched.
type ErrAmbiguousModel struct {
	Name       string
	Candidates []string
}

func (e *ErrAmbiguousModel) Error() string {
	return "llm: " + strconv.Quote(e.Name) + " matches " + strings.Join(e.Candidates, ", ")
}

// APIError is a provider error response, with the vendor detail preserved.
type APIError struct {
	Provider   string
	Status     int
	Code       string
	Message    string
	Retryable  bool
	RetryAfter time.Duration
	Body       []byte // truncated and scrubbed, for the debug log
	// Hint names the models.json setting that would fix the request, for the
	// rejections a user cannot diagnose from the provider's own message.
	Hint string

	overflow bool // classified once, by the adapter that knows the dialect
	shape    bool // a 4xx whose prose named the message array rather than its content
}

func (e *APIError) Error() string {
	var b strings.Builder
	b.WriteString("llm: ")
	b.WriteString(e.Provider)
	if e.Status != 0 {
		b.WriteString(" http ")
		b.WriteString(strconv.Itoa(e.Status))
	}
	if e.Code != "" {
		b.WriteString(" ")
		b.WriteString(e.Code)
	}
	if e.Message != "" {
		b.WriteString(": ")
		b.WriteString(e.Message)
	}
	if e.Hint != "" {
		b.WriteString(" (")
		b.WriteString(e.Hint)
		b.WriteString(")")
	}
	return b.String()
}

// Unwrap reports the adapter's classification so callers match with errors.Is.
// Overflow wins when a body carries both wordings.
func (e *APIError) Unwrap() error {
	if e.overflow {
		return ErrContextOverflow
	}
	if e.shape {
		return ErrMessageShape
	}
	return nil
}

// Overflow marks the error as a context overflow, so errors.Is against
// ErrContextOverflow matches, and clears Retryable since an oversized prompt
// cannot succeed. Adapters call it during classification.
func (e *APIError) Overflow() *APIError {
	e.overflow = true
	e.Retryable = false
	return e
}

// IsOverflow reports whether err is or wraps a context overflow.
func IsOverflow(err error) bool { return errors.Is(err, ErrContextOverflow) }

// MessageShape marks the error as a shape rejection, so IsMessageShape matches
// it. Adapters call it during classification. Retryable stays whatever the
// status made it, since a shape fix is on the caller's side.
func (e *APIError) MessageShape() *APIError {
	e.shape = true
	return e
}

// IsMessageShape reports whether err is or wraps a message shape rejection,
// a 4xx whose body named the request's message array rather than its content.
func IsMessageShape(err error) bool { return errors.Is(err, ErrMessageShape) }

// AfterFirstByte reports whether err is a failure after the first body byte,
// which the transport's retry never covers: a truncated stream, an idle
// timeout or a broken body. Such a call is safe to re-request whole. A
// transport error that exhausted its ladder reports false, since its retry
// already ran.
func AfterFirstByte(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	return errors.Is(err, ErrStreamTruncated) ||
		errors.Is(err, httputil.ErrIdleTimeout) ||
		errors.Is(err, io.ErrUnexpectedEOF)
}

// Recoverable reports whether a failed model call is worth re-requesting, and
// any server-directed wait to honor first.
func Recoverable(err error) (bool, time.Duration) {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false, 0
	}
	if AfterFirstByte(err) {
		return true, 0
	}
	var ae *APIError
	if errors.As(err, &ae) {
		return ae.Retryable, ae.RetryAfter
	}
	return httputil.ShouldRetryTransport(err), 0
}
