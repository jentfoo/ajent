package llm

import (
	"testing"
	"time"

	"github.com/jentfoo/ajent/llm/httputil"
	"github.com/stretchr/testify/assert"
)

func TestRetryPolicyBounds(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		policy       RetryPolicy
		expectedBase time.Duration
		expectedMax  time.Duration
	}{
		{"prompt_defaults", RetryPolicy{}, promptRetryBase, promptRetryMax},
		{"explicit_bounds_kept", RetryPolicy{Base: Duration(700 * time.Millisecond), Max: Duration(time.Minute)}, 700 * time.Millisecond, time.Minute},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			b := tc.policy.Bounds()
			assert.Equal(t, tc.expectedBase, b.Base)
			assert.Equal(t, tc.expectedMax, b.Max)
		})
	}

	t.Run("retry_after_cap_carried", func(t *testing.T) {
		b := RetryPolicy{MaxRetryAfter: Duration(20 * time.Minute)}.Bounds()
		assert.Equal(t, 20*time.Minute, b.MaxRetryAfter)
	})
}

func TestDefaultPromptPolicyLadder(t *testing.T) {
	t.Parallel()

	// 2s -> 4s -> 8s -> 16s -> 32s, the four-times prompt ladder. The returned
	// policy carries only Attempts, so the defaults apply at Delay time.
	p := DefaultPromptPolicy(6)
	assert.Equal(t, 6, p.Attempts)
	p.Jitter = 1

	for attempt := 1; attempt <= 5; attempt++ {
		d, ok := p.Delay(attempt, 0, 0)
		assert.True(t, ok)
		assert.Equal(t, promptRetryBase<<(attempt-1), d)
	}

	_, ok := p.Delay(6, 0, 0)
	assert.False(t, ok) // attempts exhausted
}

func TestRetryPolicyWindow(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		policy RetryPolicy
		want   time.Duration
	}{
		// default policy: four attempts, waits capped by the 2m prompt max,
		// so three waits of at most 2 minutes each
		{"prompt_defaults", RetryPolicy{}, 3 * promptRetryMax},
		// attempts alone still bound by the default ladder cap
		{"attempts_only", RetryPolicy{Attempts: 2}, promptRetryMax},
		// a raised retry-after cap can be the longest single wait
		{"max_retry_after_raised", RetryPolicy{Attempts: 3, MaxRetryAfter: Duration(10 * time.Minute)},
			2 * 10 * time.Minute},
		// explicit bounds replace the defaults
		{"explicit_max", RetryPolicy{Attempts: 3, Max: Duration(time.Minute), MaxRetryAfter: Duration(30 * time.Second)},
			2 * time.Minute},
		// a single attempt never waits
		{"single_attempt", RetryPolicy{Attempts: 1}, 0},
		// an unclamped first rung above Max still bounds a wait
		{"base_above_max_bounds_a_wait", RetryPolicy{Attempts: 2, Base: Duration(5 * time.Minute),
			Max: Duration(time.Minute)}, 5 * time.Minute},
		// zero attempts means the transport default of four
		{"unset_attempts_take_default", RetryPolicy{}, 3 * promptRetryMax},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, tc.policy.Window())
		})
	}

	t.Run("default_cap_applies_when_retry_after_unset", func(t *testing.T) {
		// Max below httputil's one-minute retry-after default: the cap wins per wait
		p := RetryPolicy{Attempts: 2, Max: Duration(time.Second)}
		assert.Equal(t, httputil.DefaultMaxRetryAfter, p.Window())
	})
}

func TestRetryPolicyDelay(t *testing.T) {
	t.Parallel()

	policy := RetryPolicy{Attempts: 4, Base: Duration(700 * time.Millisecond), Max: Duration(time.Minute)}
	b := policy.Bounds()

	tests := []struct {
		name       string
		attempt    int
		retryAfter time.Duration
		rnd        float64
	}{
		{"backoff_attempt_one", 1, 0, 0},
		{"backoff_later_attempt", 3, 0, 0.5},
		{"honors_retry_after", 2, 5 * time.Second, 0},
		{"cap_refuses_retry_after", 2, time.Hour, 0},
		{"exhausted", 4, 0, 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			d, ok := policy.Delay(tc.attempt, tc.retryAfter, tc.rnd)
			wantD, wantOk := httputil.BackoffDelay(b, tc.attempt, tc.retryAfter, tc.rnd)
			assert.Equal(t, wantD, d)
			assert.Equal(t, wantOk, ok)
		})
	}

	t.Run("default_attempts_exhaust_after_four", func(t *testing.T) {
		// an outer loop with its own attempt count must set Attempts on the policy:
		// with the default four, the fourth attempt has no next wait
		var p RetryPolicy
		_, ok := p.Delay(3, 0, 0)
		assert.True(t, ok)
		_, ok = p.Delay(4, 0, 0)
		assert.False(t, ok)
	})
}
