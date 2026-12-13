package llm

import (
	"time"

	"github.com/jentfoo/ajent/llm/httputil"
)

// Prompt retry defaults. A model call is not an ordinary API request: provider
// endpoints recover slower, so the ladder starts four times later than httputil's
// generic failure timing (500ms) and doubles from there. The max sits above the
// ladder so the doubling is never cut short (2s, 4s, 8s, 16s, 32s, ...).
const (
	promptRetryBase = 2000 * time.Millisecond
	promptRetryMax  = 2 * time.Minute
)

// RetryPolicy bounds automatic retries. Zero fields take the defaults.
type RetryPolicy struct {
	Attempts int      `json:"attempts,omitempty"` // total attempts including the first
	Base     Duration `json:"base,omitzero"`
	Max      Duration `json:"max,omitzero"`
	Jitter   float64  `json:"jitter,omitempty"` // fraction of the delay, 0 to 1
	// MaxRetryAfter caps an honoured server Retry-After. Zero keeps httputil's
	// one-minute default, so a batch harness that prefers waiting out long
	// rate-limit hints raises this.
	MaxRetryAfter Duration `json:"maxRetryAfter,omitzero"`
}

// Bounds returns the transport form of the configured policy. Unset fields take
// the prompt defaults rather than httputil's generic ones, so model calls get
// four times the room an ordinary API failure gets. Adapter plumbing: a harness
// sizes retries through Delay and Window instead.
func (p RetryPolicy) Bounds() httputil.RetryPolicy {
	base := time.Duration(p.Base)
	if base <= 0 {
		base = promptRetryBase
	}
	max := time.Duration(p.Max)
	if max <= 0 {
		max = promptRetryMax
	}
	return httputil.RetryPolicy{
		Attempts:      p.Attempts,
		Base:          base,
		Max:           max,
		Jitter:        p.Jitter,
		MaxRetryAfter: time.Duration(p.MaxRetryAfter),
	}
}

// DefaultPromptPolicy returns the retry policy for a model call with attempts
// total tries. The ladder starts at promptRetryBase and doubles per attempt;
// unset fields take the prompt defaults at Delay and Window time.
func DefaultPromptPolicy(attempts int) RetryPolicy {
	return RetryPolicy{Attempts: attempts}
}

// Window returns the longest the waits between attempts can run under this
// policy: every retry-after cap the ladder may honour, backoff included.
// Request time is excluded, so a context bounding a call adds its own
// per-attempt budget on top.
func (p RetryPolicy) Window() time.Duration {
	b := p.Bounds()
	attempts := b.Attempts
	if attempts <= 0 {
		attempts = httputil.DefaultAttempts
	}
	if attempts <= 1 {
		return 0 // nothing waits between a single attempt
	}
	capAt := max(b.Base, b.Max, b.MaxRetryAfter)
	if p.MaxRetryAfter <= 0 { // zero keeps httputil's default cap in play
		capAt = max(capAt, httputil.DefaultMaxRetryAfter)
	}
	return time.Duration(attempts-1) * capAt
}

// Delay returns the wait before the next retry after attempt (1 based) and
// whether another attempt is worthwhile, honouring retryAfter up to the cap.
// rnd is a jitter sample in [0,1). The bool follows the policy's Attempts: an
// outer loop running its own attempt count must set Attempts on the policy, or
// it stops receiving waits once the default four attempts are spent.
func (p RetryPolicy) Delay(attempt int, retryAfter time.Duration, rnd float64) (time.Duration, bool) {
	return httputil.BackoffDelay(p.Bounds(), attempt, retryAfter, rnd)
}
