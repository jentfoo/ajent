package loop

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jentfoo/ajent/llm"
)

func TestStepResultSpend(t *testing.T) {
	t.Parallel()

	t.Run("spend_is_usage_plus_retry", func(t *testing.T) {
		// two retried-away attempts, then the one that landed: the bill is all three
		tp := newProvider(retryableTurn(llm.Usage{Input: 1, Output: 2}), retryableTurn(llm.Usage{Input: 3, Output: 4}),
			landingTurn(llm.Usage{Input: 5, Output: 6}))
		spy := newSpy(llm.Text(llm.RoleUser, "hi"))
		opts := baseOpts(tp)
		opts.Retries = 2
		opts.RetryPolicy = llm.RetryPolicy{Base: llm.Duration(time.Millisecond)}

		res, err := Step(t.Context(), spy, opts)
		require.NoError(t, err)
		assert.Equal(t, llm.Usage{Input: 5, Output: 6}, res.Usage, "Usage stays the final attempt's")
		assert.Equal(t, llm.Usage{Input: 4, Output: 6}, res.RetryUsage)
		assert.Equal(t, llm.Usage{Input: 9, Output: 12}, res.Spend())
	})

	t.Run("spend_folds_a_copy", func(t *testing.T) {
		// a ledger that wants the parts keeps reading them after a Spend
		res := StepResult{Usage: llm.Usage{Input: 5, Output: 6}, RetryUsage: llm.Usage{Input: 4, Output: 6}}
		assert.Equal(t, llm.Usage{Input: 9, Output: 12}, res.Spend())
		assert.Equal(t, llm.Usage{Input: 5, Output: 6}, res.Usage)
		assert.Equal(t, llm.Usage{Input: 4, Output: 6}, res.RetryUsage)
	})
}

func TestTurnSummarySpend(t *testing.T) {
	t.Parallel()

	t.Run("spend_is_usage_plus_retry", func(t *testing.T) {
		// one landed step with a retried-away attempt behind it: Usage sums every
		// step that sent a request, RetryUsage the attempts they threw away
		tp := newProvider(retryableTurn(llm.Usage{Input: 1, Output: 2}), landingTurn(llm.Usage{Input: 5, Output: 6}))
		spy := newSpy(llm.Text(llm.RoleUser, "hi"))
		opts := baseOpts(tp)
		opts.Retries = 1
		opts.RetryPolicy = llm.RetryPolicy{Base: llm.Duration(time.Millisecond)}

		sum, err := Run(t.Context(), spy, opts)
		require.NoError(t, err)
		assert.Equal(t, llm.Usage{Input: 5, Output: 6}, sum.Usage)
		assert.Equal(t, llm.Usage{Input: 1, Output: 2}, sum.RetryUsage)
		assert.Equal(t, llm.Usage{Input: 6, Output: 8}, sum.Spend())
	})

	t.Run("unlanded_step_is_in_the_bill", func(t *testing.T) {
		// a failed step reports through the summary alone; Unlanded is the subset
		// of Usage, so Spend needs nothing added for it
		sum := TurnSummary{Usage: llm.Usage{Input: 10}, Unlanded: llm.Usage{Input: 10},
			RetryUsage: llm.Usage{Input: 3}}
		assert.Equal(t, llm.Usage{Input: 13}, sum.Spend())
	})
}

// retryableTurn is a recoverable attempt that billed u before failing.
func retryableTurn(u llm.Usage) llm.ScriptedTurn {
	return llm.ScriptedTurn{Events: []llm.Event{
		{Type: llm.EventUsage, Usage: u},
		{Type: llm.EventDone, Err: &llm.APIError{Provider: "test", Retryable: true}},
	}}
}

// landingTurn is a clean text reply that billed u.
func landingTurn(u llm.Usage) llm.ScriptedTurn {
	return llm.ScriptedTurn{Events: append(textEvents("recovered"),
		llm.Event{Type: llm.EventUsage, Usage: u},
		llm.Event{Type: llm.EventDone, StopReason: llm.StopEndTurn})}
}

func TestEndByString(t *testing.T) {
	t.Parallel()

	assertEnumNames(t, EndBy.String, map[EndBy]string{
		EndModelStop: "model_stop", EndTool: "tool", EndStepLimit: "step_limit",
		EndCanceled: "canceled", EndError: "error",
	})
}

func TestOccasionString(t *testing.T) {
	t.Parallel()

	assertEnumNames(t, Occasion.String, map[Occasion]string{
		OccasionTurn: "turn", OccasionStep: "step", OccasionOverflow: "overflow", OccasionManual: "manual",
	})
}

func TestDispatchModeString(t *testing.T) {
	t.Parallel()

	assertEnumNames(t, DispatchMode.String, map[DispatchMode]string{
		DispatchInOrderBackground: "in_order_background",
		DispatchAllOrNothing:      "all_or_nothing",
		DispatchParallelAtEnd:     "parallel_at_end",
	})
}

// assertEnumNames checks every mapped name plus the unknown fallback.
func assertEnumNames[T ~uint8](t *testing.T, name func(T) string, want map[T]string) {
	t.Helper()

	for v, s := range want {
		assert.Equal(t, s, name(v))
	}
	assert.Equal(t, "unknown", name(255))
}
