package loop

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jentfoo/ajent/llm"
)

// verdict is what the hook saw of the step's state at settle time.
type verdict struct {
	done bool
	end  EndBy
}

// TestStepOnStepEndVerdict pins the hook contract: Done and End read the final verdict.
func TestStepOnStepEndVerdict(t *testing.T) {
	t.Parallel()

	// run steps the kernel once and asserts the hook's sighting matches the
	// returned verdict; errOk accepts the terminal paths that return one
	run := func(t *testing.T, turns []llm.ScriptedTurn, wire func(*Options), errOk bool) (StepResult, verdict) {
		t.Helper()
		tp := newProvider(turns...)
		spy := newSpy(llm.Text(llm.RoleUser, "hi"))
		opts := baseOpts(tp)
		var seen verdict
		opts.OnStepEnd = func(_ context.Context, res StepResult) {
			seen = verdict{res.Done(), res.End()}
		}
		wire(&opts)
		res, err := Step(t.Context(), spy, opts)
		if errOk {
			require.Error(t, err)
		} else {
			require.NoError(t, err)
		}
		require.Equal(t, verdict{res.Done(), res.End()}, seen)
		return res, seen
	}

	t.Run("unfinished_step_reports_zero", func(t *testing.T) {
		_, seen := run(t, []llm.ScriptedTurn{{Events: callEvents(call("c1", "read", `{}`))}},
			func(o *Options) {
				o.Tools = FixedTools([]Tool{tool("read", true, answerHandler)})
			}, false)
		assert.Equal(t, verdict{false, EndModelStop}, seen)
	})

	t.Run("model_stop", func(t *testing.T) {
		_, seen := run(t, []llm.ScriptedTurn{{Events: textTurn("done")}}, func(*Options) {}, false)
		assert.Equal(t, verdict{true, EndModelStop}, seen)
	})

	t.Run("end_turn_tool", func(t *testing.T) {
		_, seen := run(t, []llm.ScriptedTurn{{Events: callEvents(call("c1", "read", `{}`))}},
			func(o *Options) {
				o.Tools = FixedTools([]Tool{tool("read", true, func(context.Context, Call) (Result, error) {
					return Result{EndTurn: true}, nil
				})})
			}, false)
		assert.Equal(t, verdict{true, EndTool}, seen)
	})

	t.Run("provider_error", func(t *testing.T) {
		// a pre-stream failure returns done/error without ever firing the hook
		// (see TestStepOnStepEnd/pre_stream_failure)
		res, err := Step(t.Context(), newSpy(llm.Text(llm.RoleUser, "hi")),
			baseOpts(newProvider(llm.ScriptedTurn{Err: errors.New("boom")})))
		require.Error(t, err)
		assert.True(t, res.Done())
		assert.Equal(t, EndError, res.End())
	})

	t.Run("step_limit", func(t *testing.T) {
		_, seen := run(t, []llm.ScriptedTurn{{Events: callEvents(call("c1", "read", `{}`))}},
			func(o *Options) {
				o.Tools = FixedTools([]Tool{tool("read", true, answerHandler)})
				o.lastStep = true
			}, false)
		assert.Equal(t, verdict{true, EndStepLimit}, seen)
	})

	t.Run("incomplete_stop", func(t *testing.T) {
		_, seen := run(t, []llm.ScriptedTurn{{Events: append(textEvents("partial"),
			llm.Event{Type: llm.EventDone, StopReason: llm.StopIncomplete})}}, func(*Options) {}, true)
		assert.Equal(t, verdict{true, EndError}, seen)
	})

	t.Run("plan_failure", func(t *testing.T) {
		_, seen := run(t, []llm.ScriptedTurn{{Events: callEvents(call("c1", "read", `{}`))}},
			func(o *Options) {
				o.Tools = FixedTools([]Tool{tool("read", true, answerHandler)})
				o.PlanBatch = func(context.Context, []Call) (map[string]Planned, error) {
					return nil, errors.New("boom")
				}
			}, true)
		assert.Equal(t, verdict{true, EndError}, seen)
	})

	t.Run("tool_end_turn", func(t *testing.T) {
		_, seen := run(t, []llm.ScriptedTurn{{Events: callEvents(call("c1", "read", `{}`))}},
			func(o *Options) {
				o.Tools = FixedTools([]Tool{tool("read", true, func(context.Context, Call) (Result, error) {
					return Result{EndTurn: true}, nil
				})})
			}, false)
		assert.Equal(t, verdict{true, EndTool}, seen)
	})

	t.Run("continuation_reports_not_done", func(t *testing.T) {
		// a step that keeps going fires the hook too, with the zero verdict the
		// End contract names for an unsettled step
		tp := newProvider(
			llm.ScriptedTurn{Events: callEvents(call("c1", "read", `{}`))},
			llm.ScriptedTurn{Events: textTurn("done")},
		)
		spy := newSpy(llm.Text(llm.RoleUser, "hi"))
		opts := baseOpts(tp)
		opts.Tools = FixedTools([]Tool{tool("read", true, answerHandler)})
		var seen []verdict
		opts.OnStepEnd = func(_ context.Context, res StepResult) {
			seen = append(seen, verdict{res.Done(), res.End()})
		}
		_, err := Run(t.Context(), spy, opts)
		require.NoError(t, err)
		assert.Equal(t, []verdict{{false, EndModelStop}, {true, EndModelStop}}, seen)
	})
}
