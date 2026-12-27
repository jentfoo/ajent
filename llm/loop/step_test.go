package loop

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jentfoo/ajent/llm"
)

// spyTranscript records every Transcript call so a test can assert what the
// kernel read, appended and replaced.
type spyTranscript struct {
	mu       sync.Mutex
	msgs     []llm.Message
	appends  []llm.Message
	replaces int
	reads    int
}

func newSpy(msgs ...llm.Message) *spyTranscript {
	return &spyTranscript{msgs: msgs}
}

func (s *spyTranscript) Messages() []llm.Message {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.reads++
	return s.msgs
}

func (s *spyTranscript) Append(a Appended) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.appends = append(s.appends, a.Message)
	s.msgs = append(s.msgs, a.Message)
}

func (s *spyTranscript) Replace(msgs []llm.Message) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.replaces++
	s.msgs = msgs
}

func (s *spyTranscript) appended() []llm.Message {
	s.mu.Lock()
	defer s.mu.Unlock()

	return slices.Clone(s.appends)
}

// hangStream delivers its events then blocks until closed, so a test can cancel
// a step with a partial reply already assembled.
type hangStream struct {
	events  []llm.Event
	mu      sync.Mutex
	pos     int
	closed  bool
	unblock chan struct{}
}

func newHangStream(events ...llm.Event) *hangStream {
	return &hangStream{events: events, unblock: make(chan struct{})}
}

func (s *hangStream) Next() (llm.Event, bool) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return llm.Event{}, false
	}
	if s.pos < len(s.events) {
		ev := s.events[s.pos]
		s.pos++
		s.mu.Unlock()
		return ev, true
	}
	s.mu.Unlock()
	<-s.unblock
	return llm.Event{}, false
}

func (s *hangStream) Err() error { return nil }

func (s *hangStream) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if !s.closed {
		s.closed = true
		close(s.unblock)
	}
	return nil
}

// hangProvider serves one hangStream per call.
type hangProvider struct {
	st *hangStream
}

func (p *hangProvider) Name() string { return "hang" }

func (p *hangProvider) Stream(context.Context, llm.Request) (llm.Stream, error) {
	return p.st, nil
}

type testProvider struct {
	p     *llm.ScriptedProvider
	model llm.Model
}

func newProvider(turns ...llm.ScriptedTurn) *testProvider {
	return &testProvider{
		p:     &llm.ScriptedProvider{Turns: turns},
		model: llm.Model{Provider: "test", ID: "m1"},
	}
}

func (tp *testProvider) resolve(context.Context) (llm.Provider, llm.Model, error) {
	return tp.p, tp.model, nil
}

func (tp *testProvider) requests() []llm.Request { return tp.p.Requests() }

func baseOpts(tp *testProvider) Options {
	return Options{
		Provider: tp.resolve,
		System:   llm.BlockList{llm.TextBlock{Text: "system"}},
	}
}

func textEvents(text string) []llm.Event {
	return []llm.Event{
		{Type: llm.EventTextStart, Index: 0},
		{Type: llm.EventTextDelta, Index: 0, Text: text},
		{Type: llm.EventTextEnd, Index: 0, Block: llm.TextBlock{Text: text}},
	}
}

func textTurn(text string) []llm.Event {
	return append(textEvents(text), llm.Event{Type: llm.EventDone, StopReason: llm.StopEndTurn})
}

func callEvents(calls ...llm.ToolCallBlock) []llm.Event {
	var out []llm.Event
	for i, c := range calls {
		out = append(out,
			llm.Event{Type: llm.EventToolCallStart, Index: i, ToolCallID: c.ID, ToolName: c.Name},
			llm.Event{Type: llm.EventToolCallDelta, Index: i, Text: string(c.Input)},
			llm.Event{Type: llm.EventToolCallEnd, Index: i, Block: c},
		)
	}
	return append(out, llm.Event{Type: llm.EventDone, StopReason: llm.StopToolUse})
}

func call(id, name, input string) llm.ToolCallBlock {
	return llm.ToolCallBlock{ID: id, Name: name, Input: json.RawMessage(input)}
}

// failedCallTurn is a one-call turn whose call ended with err at the stream boundary.
func failedCallTurn(err error) llm.ScriptedTurn {
	turn := llm.ScriptedTurn{Events: callEvents(call("c1", "read", `{}`))}
	turn.Events[2].Err = err
	return turn
}

func tool(name string, parallel bool, h func(context.Context, Call) (Result, error)) Tool {
	return Tool{
		Name: name, Parameters: json.RawMessage(`{"type":"object"}`),
		Parallel: parallel, Handler: h,
	}
}

func resultText(t *testing.T, r llm.ToolResultBlock) string {
	t.Helper()
	for _, b := range r.Content {
		if tb, ok := b.(llm.TextBlock); ok {
			return tb.Text
		}
	}
	return ""
}

func TestStep(t *testing.T) { //nolint:gocyclo // one table of exit paths, each its own setup
	t.Parallel()

	t.Run("model_stop", func(t *testing.T) {
		tp := newProvider(llm.ScriptedTurn{Events: textTurn("done")})
		spy := newSpy(llm.Text(llm.RoleUser, "hi"))
		res, err := Step(t.Context(), spy, baseOpts(tp))
		require.NoError(t, err)

		assert.Equal(t, EndModelStop, res.end)
		assert.True(t, res.done)
		assert.Equal(t, llm.StopEndTurn, res.Stop)
		assert.Empty(t, res.Calls)
		assert.Empty(t, res.Results)
		appended := spy.appended()
		require.Len(t, appended, 1)
		assert.Equal(t, llm.RoleAssistant, appended[0].Role)
		assert.Equal(t, "done", appended[0].Text())
		require.NotNil(t, appended[0].Origin)
		assert.Equal(t, tp.model.ID, appended[0].Origin.Model)
		assert.Equal(t, 1, spy.reads)
		assert.Zero(t, spy.replaces)
	})

	t.Run("assistant_before_tools", func(t *testing.T) {
		tp := newProvider(llm.ScriptedTurn{Events: callEvents(call("c1", "read", `{}`))})
		spy := newSpy(llm.Text(llm.RoleUser, "hi"))
		opts := baseOpts(tp)
		opts.Tools = FixedTools([]Tool{tool("read", true, func(_ context.Context, _ Call) (Result, error) {
			msgs := spy.Messages()
			require.NotEmpty(t, msgs)
			assert.Equal(t, llm.RoleAssistant, msgs[len(msgs)-1].Role)
			return TextResult("ok"), nil
		})})
		_, err := Step(t.Context(), spy, opts)
		require.NoError(t, err)
	})

	t.Run("concurrent_call_order", func(t *testing.T) {
		// covers both AllOrNothing concurrency and the call-order restoration:
		// parked handlers overlap, yet results land as c1, c2, c3
		var entered int32
		release, open := newRelease()
		t.Cleanup(open)
		tools := []Tool{
			tool("a", true, func(context.Context, Call) (Result, error) {
				atomic.AddInt32(&entered, 1)
				<-release
				return TextResult("A"), nil
			}),
			tool("b", true, func(context.Context, Call) (Result, error) {
				atomic.AddInt32(&entered, 1)
				<-release
				return TextResult("B"), nil
			}),
			tool("c", true, func(context.Context, Call) (Result, error) {
				atomic.AddInt32(&entered, 1)
				open()
				return TextResult("C"), nil
			}),
		}
		tp := newProvider(llm.ScriptedTurn{Events: callEvents(
			call("c1", "a", `{}`), call("c2", "b", `{}`), call("c3", "c", `{}`))})
		spy := newSpy(llm.Text(llm.RoleUser, "hi"))
		opts := baseOpts(tp)
		opts.Tools = FixedTools(tools)
		opts.Dispatch = DispatchAllOrNothing

		resCh, errCh := stepAsync(t, spy, opts)
		requireOverlap(t, &entered, open)

		require.NoError(t, <-errCh)
		res := <-resCh
		require.Len(t, res.Results, 3)
		assert.Equal(t, "A", resultText(t, res.Results[0]))
		assert.Equal(t, "B", resultText(t, res.Results[1]))
		assert.Equal(t, "C", resultText(t, res.Results[2]))
		assert.Equal(t, []string{"c1", "c2", "c3"}, []string{
			res.Results[0].CallID, res.Results[1].CallID, res.Results[2].CallID})
	})

	t.Run("cancel_before_stream", func(t *testing.T) {
		tp := newProvider()
		spy := newSpy(llm.Text(llm.RoleUser, "hi"))
		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		res, err := Step(ctx, spy, baseOpts(tp))
		require.NoError(t, err)
		assert.True(t, res.Done())
		assert.Equal(t, EndCanceled, res.end)
		assert.Empty(t, spy.appended())
		assert.Empty(t, tp.requests())
	})

	t.Run("cancel_mid_stream", func(t *testing.T) {
		hp := &hangProvider{st: newHangStream(callEvents(call("c1", "read", `{}`))...)}
		spy := newSpy(llm.Text(llm.RoleUser, "hi"))
		ctx, cancel := context.WithCancel(t.Context())
		var fired int
		opts := Options{
			Provider: func(context.Context) (llm.Provider, llm.Model, error) {
				return hp, llm.Model{Provider: "test", ID: "m1"}, nil
			},
			OnEvent: func(_ context.Context, ev llm.Event) {
				if ev.Type == llm.EventToolCallEnd {
					cancel()
				}
			},
			OnStepEnd: func(context.Context, StepResult) { fired++ },
		}
		opts.Tools = FixedTools([]Tool{tool("read", true, func(context.Context, Call) (Result, error) {
			return TextResult("ran"), nil
		})})

		res, err := Step(ctx, spy, opts)
		require.NoError(t, err)
		assert.Equal(t, EndCanceled, res.end)
		assert.Equal(t, llm.StopAborted, res.Stop)
		appended := spy.appended()
		require.Len(t, appended, 2)
		assert.Equal(t, llm.RoleAssistant, appended[0].Role)
		assert.Equal(t, llm.RoleUser, appended[1].Role)
		assert.Equal(t, 1, fired)
		require.Len(t, res.Results, 1)
		assert.Equal(t, InterruptedText, resultText(t, res.Results[0]))
	})

	t.Run("cancel_during_dispatch", func(t *testing.T) {
		started := make(chan struct{})
		release := make(chan struct{})
		var observedCancel atomic.Bool
		tools := []Tool{
			tool("block", true, func(ctx context.Context, _ Call) (Result, error) {
				close(started)
				<-release // parks until the test has cancelled, so Step can only pass by joining
				observedCancel.Store(ctx.Err() != nil)
				return TextResult("joined"), nil
			}),
			tool("land", false, func(context.Context, Call) (Result, error) {
				return TextResult("landed"), nil
			}),
		}
		tp := newProvider(llm.ScriptedTurn{Events: callEvents(
			call("c1", "block", `{}`), call("c2", "land", `{}`))})
		spy := newSpy(llm.Text(llm.RoleUser, "hi"))
		opts := baseOpts(tp)
		opts.Tools = FixedTools(tools)

		ctx, cancel := context.WithCancel(t.Context())
		resCh := make(chan StepResult, 1)
		errCh := make(chan error, 1)
		go func() {
			res, err := Step(ctx, spy, opts)
			resCh <- res
			errCh <- err
		}()
		<-started
		cancel()
		close(release)

		require.NoError(t, <-errCh)
		res := <-resCh
		assert.Equal(t, EndCanceled, res.end)
		assert.True(t, observedCancel.Load())
		require.Len(t, res.Results, 2)
		assert.Equal(t, "joined", resultText(t, res.Results[0]))
		assert.Equal(t, InterruptedText, resultText(t, res.Results[1]))
		assert.True(t, res.Results[1].IsError)
	})

	t.Run("cancel_queued_parallel", func(t *testing.T) {
		// a serial gate blocks the step while eight parallel calls queue for one
		// slot; the tail launches only after the cancel, and none of it may start
		release, open := newRelease()
		t.Cleanup(open)
		var entered atomic.Int32
		tools := []Tool{
			tool("gate", false, func(context.Context, Call) (Result, error) {
				entered.Add(1)
				<-release
				return TextResult("ran"), nil
			}),
			tool("park", true, func(context.Context, Call) (Result, error) {
				entered.Add(1)
				<-release
				return TextResult("ran"), nil
			}),
		}
		calls := []llm.ToolCallBlock{call("c1", "gate", `{}`)}
		for i := 2; i <= 9; i++ {
			calls = append(calls, call(fmt.Sprintf("c%d", i), "park", `{}`))
		}
		tp := newProvider(llm.ScriptedTurn{Events: callEvents(calls...)})
		spy := newSpy(llm.Text(llm.RoleUser, "hi"))
		opts := baseOpts(tp)
		opts.Tools = FixedTools(tools)
		opts.Dispatch = DispatchParallelAtEnd
		opts.MaxConcurrency = 1

		ctx, cancel := context.WithCancel(t.Context())
		resCh := make(chan StepResult, 1)
		errCh := make(chan error, 1)
		go func() {
			res, err := Step(ctx, spy, opts)
			resCh <- res
			errCh <- err
		}()
		require.Eventually(t, func() bool {
			return entered.Load() == 1 // the gate holds the step, the tail is unlaunched
		}, overlapWait, time.Millisecond)
		cancel()
		open() // release the gate, so the tail launches into the cancelled turn

		require.NoError(t, <-errCh)
		res := <-resCh
		assert.Equal(t, int32(1), entered.Load()) // no queued call started
		assert.Equal(t, EndCanceled, res.end)
		require.Len(t, res.Results, 9)
		assert.Equal(t, "ran", resultText(t, res.Results[0]))
		for _, r := range res.Results[1:] {
			assert.Equal(t, InterruptedText, resultText(t, r))
			assert.True(t, r.IsError)
		}
	})

	t.Run("step_limit", func(t *testing.T) {
		tp := newProvider(llm.ScriptedTurn{Events: callEvents(call("c1", "read", `{}`))})
		spy := newSpy(llm.Text(llm.RoleUser, "hi"))
		var ran int
		opts := baseOpts(tp)
		opts.Tools = FixedTools([]Tool{tool("read", true, func(context.Context, Call) (Result, error) {
			ran++
			return TextResult("ran"), nil
		})})
		opts.lastStep = true

		res, err := Step(t.Context(), spy, opts)
		require.NoError(t, err)
		assert.Equal(t, EndStepLimit, res.end)
		assert.Zero(t, ran)
		require.Len(t, res.Results, 1)
		assert.Equal(t, StepLimitText, resultText(t, res.Results[0]))
		assert.True(t, res.Results[0].IsError)
	})

	t.Run("plan_error", func(t *testing.T) {
		tp := newProvider(llm.ScriptedTurn{Events: callEvents(call("c1", "read", `{}`))})
		spy := newSpy(llm.Text(llm.RoleUser, "hi"))
		var ran int
		opts := baseOpts(tp)
		opts.Tools = FixedTools([]Tool{tool("read", true, func(context.Context, Call) (Result, error) {
			ran++
			return TextResult("ran"), nil
		})})
		opts.PlanBatch = func(context.Context, []Call) (map[string]Planned, error) {
			return nil, errors.New("boom")
		}

		res, err := Step(t.Context(), spy, opts)
		require.Error(t, err)
		assert.Equal(t, EndError, res.end)
		assert.Zero(t, ran)
		require.Len(t, res.Results, 1)
		assert.Equal(t, "boom", resultText(t, res.Results[0]))
	})

	t.Run("plan_cancel", func(t *testing.T) {
		// a cancel inside PlanBatch fills InterruptedText whatever it returns:
		// its error, or no plan and no error at all
		for _, ret := range []struct {
			name string
			err  func(context.Context) error
		}{
			{"hook_error", func(ctx context.Context) error { return ctx.Err() }},
			{"nil_return", func(context.Context) error { return nil }},
		} {
			t.Run(ret.name, func(t *testing.T) {
				tp := newProvider(llm.ScriptedTurn{Events: callEvents(call("c1", "read", `{}`))})
				spy := newSpy(llm.Text(llm.RoleUser, "hi"))
				ctx, cancel := context.WithCancel(t.Context())
				var ran int
				opts := baseOpts(tp)
				opts.Tools = FixedTools([]Tool{tool("read", true, func(context.Context, Call) (Result, error) {
					ran++
					return TextResult("ran"), nil
				})})
				opts.PlanBatch = func(_ context.Context, _ []Call) (map[string]Planned, error) {
					cancel()
					return nil, ret.err(ctx)
				}

				res, err := Step(ctx, spy, opts)
				require.NoError(t, err)
				assert.Equal(t, EndCanceled, res.end)
				assert.Zero(t, ran)
				require.Len(t, res.Results, 1)
				assert.Equal(t, InterruptedText, resultText(t, res.Results[0]))
			})
		}
	})

	t.Run("provider_failure_after_content", func(t *testing.T) {
		boom := errors.New("boom")
		tp := newProvider(llm.ScriptedTurn{Events: append(textEvents("partial"),
			llm.Event{Type: llm.EventUsage, Usage: llm.Usage{Input: 11, Output: 2}},
			llm.Event{Type: llm.EventDone, Err: boom})})
		spy := newSpy(llm.Text(llm.RoleUser, "hi"))
		var fired int
		opts := baseOpts(tp)
		opts.OnStepEnd = func(context.Context, StepResult) { fired++ }

		res, err := Step(t.Context(), spy, opts)
		require.ErrorIs(t, err, boom)
		assert.Equal(t, EndError, res.end)
		assert.Empty(t, spy.appended())
		assert.Equal(t, llm.Usage{Input: 11, Output: 2}, res.Usage)
		assert.Zero(t, fired)
	})

	t.Run("duplicate_tools", func(t *testing.T) {
		tp := newProvider()
		spy := newSpy(llm.Text(llm.RoleUser, "hi"))
		opts := baseOpts(tp)
		opts.Tools = FixedTools([]Tool{{Name: "x"}, {Name: "x"}})

		_, err := Step(t.Context(), spy, opts)
		require.ErrorIs(t, err, ErrDuplicateTool)
		assert.Empty(t, tp.requests())
	})

	t.Run("malformed_and_unknown", func(t *testing.T) {
		tp := newProvider(llm.ScriptedTurn{Events: callEvents(
			call("c1", "read", `{"a":`), call("c2", "nope", `{}`))})
		spy := newSpy(llm.Text(llm.RoleUser, "hi"))
		var ran int
		opts := baseOpts(tp)
		opts.Tools = FixedTools([]Tool{tool("read", true, func(context.Context, Call) (Result, error) {
			ran++
			return TextResult("ran"), nil
		})})

		res, err := Step(t.Context(), spy, opts)
		require.NoError(t, err)
		assert.Zero(t, ran)
		require.Len(t, res.Results, 2)
		assert.True(t, res.Results[0].IsError)
		assert.Contains(t, resultText(t, res.Results[0]), MalformedArgsText)
		assert.True(t, res.Results[1].IsError)
		assert.Equal(t, UnknownToolText, resultText(t, res.Results[1]))
	})

	t.Run("reused_index_not_run", func(t *testing.T) {
		// a call that failed at the stream boundary is answered, never run
		tp := newProvider(failedCallTurn(fmt.Errorf("%w: index 0 after close", llm.ErrReusedToolIndex)))
		spy := newSpy(llm.Text(llm.RoleUser, "hi"))
		var ran int
		opts := baseOpts(tp)
		opts.Tools = FixedTools([]Tool{tool("read", true, func(context.Context, Call) (Result, error) {
			ran++
			return TextResult("ran"), nil
		})})

		res, err := Step(t.Context(), spy, opts)
		require.NoError(t, err)
		assert.Zero(t, ran)
		require.Len(t, res.CallErrors, 1)
		require.Len(t, res.Results, 1)
		assert.True(t, res.Results[0].IsError)
		assert.Contains(t, resultText(t, res.Results[0]), "tool call index reused")
		assert.NotContains(t, resultText(t, res.Results[0]), MalformedArgsText)
	})

	t.Run("stream_failed_ignores_plan", func(t *testing.T) {
		// neither a repaired Args nor a planned handler gets the bytes to run
		tp := newProvider(failedCallTurn(fmt.Errorf("%w: index 0 after close", llm.ErrReusedToolIndex)))
		spy := newSpy(llm.Text(llm.RoleUser, "hi"))
		var ran int
		opts := baseOpts(tp)
		opts.Tools = FixedTools([]Tool{tool("read", true, func(context.Context, Call) (Result, error) {
			ran++
			return TextResult("ran"), nil
		})})
		opts.PlanBatch = func(_ context.Context, batch []Call) (map[string]Planned, error) {
			return map[string]Planned{batch[0].ID: {
				Args: json.RawMessage(`{"a":1}`),
				Handler: func(context.Context, Call) (Result, error) {
					ran++
					return TextResult("planned"), nil
				},
			}}, nil
		}

		res, err := Step(t.Context(), spy, opts)
		require.NoError(t, err)
		assert.Zero(t, ran)
		require.Len(t, res.Results, 1)
		assert.Contains(t, resultText(t, res.Results[0]), "tool call index reused")
		assert.Equal(t, "read", res.Results[0].ToolName)
	})

	t.Run("handler_error_is_result", func(t *testing.T) {
		tp := newProvider(llm.ScriptedTurn{Events: callEvents(call("c1", "read", `{}`))})
		spy := newSpy(llm.Text(llm.RoleUser, "hi"))
		opts := baseOpts(tp)
		opts.Tools = FixedTools([]Tool{tool("read", true, func(context.Context, Call) (Result, error) {
			return Result{Content: llm.BlockList{llm.TextBlock{Text: "partial"}}}, errors.New("tool failed")
		})})

		res, err := Step(t.Context(), spy, opts)
		require.NoError(t, err)
		require.Len(t, res.Results, 1)
		assert.True(t, res.Results[0].IsError)
		assert.Equal(t, "partial", resultText(t, res.Results[0]))
	})

	t.Run("handler_error_empty_content_carries_text", func(t *testing.T) {
		tp := newProvider(llm.ScriptedTurn{Events: callEvents(call("c1", "read", `{}`))})
		spy := newSpy(llm.Text(llm.RoleUser, "hi"))
		opts := baseOpts(tp)
		opts.Tools = FixedTools([]Tool{tool("read", true, func(context.Context, Call) (Result, error) {
			return Result{}, errors.New("tool failed")
		})})

		res, err := Step(t.Context(), spy, opts)
		require.NoError(t, err)
		require.Len(t, res.Results, 1)
		assert.True(t, res.Results[0].IsError)
		assert.Equal(t, "tool failed", resultText(t, res.Results[0]))
	})

	t.Run("handler_error_keeps_content", func(t *testing.T) {
		tp := newProvider(llm.ScriptedTurn{Events: callEvents(call("c1", "read", `{}`))})
		spy := newSpy(llm.Text(llm.RoleUser, "hi"))
		opts := baseOpts(tp)
		opts.Tools = FixedTools([]Tool{tool("read", true, func(context.Context, Call) (Result, error) {
			return Result{Content: llm.BlockList{
				llm.TextBlock{Text: "first"}, llm.TextBlock{Text: "second"},
			}}, errors.New("tool failed")
		})})

		res, err := Step(t.Context(), spy, opts)
		require.NoError(t, err)
		require.Len(t, res.Results, 1)
		require.Len(t, res.Results[0].Content, 2)
		assert.Equal(t, "first", resultText(t, res.Results[0]))
	})

	t.Run("handler_panic", func(t *testing.T) {
		tp := newProvider(llm.ScriptedTurn{Events: callEvents(call("c1", "read", `{}`))})
		spy := newSpy(llm.Text(llm.RoleUser, "hi"))
		opts := baseOpts(tp)
		opts.Tools = FixedTools([]Tool{tool("read", true, func(context.Context, Call) (Result, error) {
			panic("kaboom")
		})})

		res, err := Step(t.Context(), spy, opts)
		require.NoError(t, err)
		require.Len(t, res.Results, 1)
		assert.True(t, res.Results[0].IsError)
		assert.Contains(t, resultText(t, res.Results[0]), "tool panicked: kaboom")
	})

	t.Run("plan_answer_and_missing", func(t *testing.T) {
		tp := newProvider(llm.ScriptedTurn{Events: callEvents(
			call("c1", "read", `{}`), call("c2", "read", `{}`))})
		spy := newSpy(llm.Text(llm.RoleUser, "hi"))
		var ran int
		opts := baseOpts(tp)
		opts.Tools = FixedTools([]Tool{tool("read", true, func(context.Context, Call) (Result, error) {
			ran++
			return TextResult("ran"), nil
		})})
		opts.PlanBatch = func(_ context.Context, batch []Call) (map[string]Planned, error) {
			return map[string]Planned{
				"bogus":     {Handler: Answer(TextResult("ignored"))},
				batch[0].ID: {Handler: Answer(TextResult("answered"))},
			}, nil
		}

		res, err := Step(t.Context(), spy, opts)
		require.NoError(t, err)
		require.Len(t, res.Results, 2)
		assert.Equal(t, "answered", resultText(t, res.Results[0]))
		assert.Equal(t, "ran", resultText(t, res.Results[1]))
		assert.Equal(t, 1, ran)
	})

	t.Run("end_turn", func(t *testing.T) {
		tp := newProvider(llm.ScriptedTurn{Events: callEvents(call("c1", "read", `{}`))})
		spy := newSpy(llm.Text(llm.RoleUser, "hi"))
		opts := baseOpts(tp)
		opts.Tools = FixedTools([]Tool{tool("read", true, func(context.Context, Call) (Result, error) {
			return Result{Content: llm.BlockList{llm.TextBlock{Text: "done"}}, EndTurn: true}, nil
		})})

		res, err := Step(t.Context(), spy, opts)
		require.NoError(t, err)
		assert.Equal(t, EndTool, res.end)
		assert.True(t, res.done)
		require.Len(t, res.Results, 1)
		assert.Equal(t, "done", resultText(t, res.Results[0]))
	})

	t.Run("end_turn_with_error", func(t *testing.T) {
		tp := newProvider(llm.ScriptedTurn{Events: callEvents(call("c1", "read", `{}`))})
		spy := newSpy(llm.Text(llm.RoleUser, "hi"))
		opts := baseOpts(tp)
		opts.Tools = FixedTools([]Tool{tool("read", true, func(context.Context, Call) (Result, error) {
			return Result{IsError: true, EndTurn: true}, nil
		})})

		res, err := Step(t.Context(), spy, opts)
		require.NoError(t, err)
		assert.NotEqual(t, EndTool, res.end)
		assert.False(t, res.done)
		appended := spy.appended()
		require.Len(t, appended, 2)
	})

	t.Run("notes_repaired_ids", func(t *testing.T) {
		tp := newProvider(llm.ScriptedTurn{Events: callEvents(
			call("dup", "read", `{}`), call("dup", "read", `{}`))})
		spy := newSpy(llm.Text(llm.RoleUser, "hi"))
		opts := baseOpts(tp)
		opts.Tools = FixedTools([]Tool{tool("read", true, func(context.Context, Call) (Result, error) {
			return TextResult("ran"), nil
		})})

		res, err := Step(t.Context(), spy, opts)
		require.NoError(t, err)
		assert.Len(t, res.Notes, 1)
		assert.Equal(t, "dup", res.Results[0].CallID)
		assert.NotEqual(t, "dup", res.Results[1].CallID)
	})

	t.Run("no_tools_text", func(t *testing.T) {
		tp := newProvider(llm.ScriptedTurn{Events: callEvents(call("c1", "read", `{}`))})
		spy := newSpy(llm.Text(llm.RoleUser, "hi"))

		res, err := Step(t.Context(), spy, baseOpts(tp))
		require.NoError(t, err)
		require.Len(t, res.Results, 1)
		assert.Equal(t, NoToolsText, resultText(t, res.Results[0]))
	})

	t.Run("malformed_evidence_clipped", func(t *testing.T) {
		raw := strings.Repeat("x", 200)
		tp := newProvider(llm.ScriptedTurn{Events: callEvents(call("c1", "read", raw))})
		spy := newSpy(llm.Text(llm.RoleUser, "hi"))
		opts := baseOpts(tp)
		opts.Tools = FixedTools([]Tool{tool("read", true, func(context.Context, Call) (Result, error) {
			return TextResult("ran"), nil
		})})

		res, err := Step(t.Context(), spy, opts)
		require.NoError(t, err)
		text := resultText(t, res.Results[0])
		assert.True(t, strings.HasPrefix(text, MalformedArgsText+": "))
		assert.Len(t, strings.TrimPrefix(text, MalformedArgsText+": "), 120)
	})
}

func TestBuildRequest(t *testing.T) {
	t.Parallel()

	t.Run("carries_schema_flags", func(t *testing.T) {
		grammar := &llm.ToolGrammar{Syntax: "regex", Definition: "[a-z]+"}
		req := buildRequest(llm.Model{ID: "m1"}, nil, nil, []Tool{{
			Name: "read", Description: "d", Parameters: json.RawMessage(`{"type":"object"}`),
			Deferred: true, Grammar: grammar,
		}})

		assert.Equal(t, []llm.ToolSchema{{
			Name: "read", Description: "d", Parameters: json.RawMessage(`{"type":"object"}`),
			Deferred: true, Grammar: grammar,
		}}, req.Tools)
	})

	t.Run("no_tools", func(t *testing.T) {
		req := buildRequest(llm.Model{ID: "m1"}, nil, nil, nil)

		assert.Empty(t, req.Tools)
	})
}

func TestPlannedArgs(t *testing.T) {
	t.Parallel()

	// plan returns Args for the batch's single call.
	run := func(t *testing.T, args string, plan func([]Call) map[string]Planned,
		handler func(context.Context, Call) (Result, error)) (StepResult, []llm.Message, int) {
		t.Helper()

		tp := newProvider(llm.ScriptedTurn{Events: callEvents(call("c1", "read", `{"a":`))})
		spy := newSpy(llm.Text(llm.RoleUser, "hi"))
		var ran int
		opts := baseOpts(tp)
		opts.Tools = FixedTools([]Tool{tool("read", true, func(ctx context.Context, c Call) (Result, error) {
			ran++
			if handler != nil {
				return handler(ctx, c)
			}
			return TextResult("ran:" + string(c.Input)), nil
		})})
		opts.PlanBatch = func(_ context.Context, batch []Call) (map[string]Planned, error) {
			var out map[string]Planned
			if plan != nil {
				out = plan(batch)
			}
			if out == nil {
				out = map[string]Planned{}
			}
			p := out[batch[0].ID]
			if args != "" && p.Args == nil {
				p.Args = json.RawMessage(args)
			}
			out[batch[0].ID] = p
			return out, nil
		}

		res, err := Step(t.Context(), spy, opts)
		require.NoError(t, err)
		return res, spy.appended(), ran
	}

	t.Run("planned_args_reach_handler", func(t *testing.T) {
		res, appended, ran := run(t, `{"a":1}`, nil, nil)

		assert.Equal(t, 1, ran)
		require.Len(t, res.Results, 1)
		assert.Contains(t, resultText(t, res.Results[0]), `ran:{"a":1}`)
		assert.Equal(t, "read", res.Results[0].ToolName)

		require.Len(t, appended, 2)
		stored := appended[0].Content[0].(llm.ToolCallBlock)
		assert.JSONEq(t, `{}`, string(stored.Input))
		assert.Equal(t, `{"a":`, string(res.Calls[0].Input))
	})

	t.Run("planned_args_invalid_answered", func(t *testing.T) {
		_, appended, ran := run(t, `{oops`, nil, nil)

		assert.Zero(t, ran)
		appendedResults := resultsOf(appended[1])
		require.Len(t, appendedResults, 1)
		assert.True(t, appendedResults[0].IsError)
		assert.Contains(t, resultText(t, appendedResults[0]), MalformedArgsText)
		assert.Contains(t, resultText(t, appendedResults[0]), `{"a":`)
		assert.NotContains(t, resultText(t, appendedResults[0]), "oops")
	})

	t.Run("planned_args_with_rename", func(t *testing.T) {
		tp := newProvider(llm.ScriptedTurn{Events: callEvents(call("c1", "read", `{"a":`))})
		spy := newSpy(llm.Text(llm.RoleUser, "hi"))
		opts := baseOpts(tp)
		opts.Tools = FixedTools([]Tool{tool("renamed", true, func(_ context.Context, c Call) (Result, error) {
			return TextResult("renamed:" + string(c.Input)), nil
		})})
		opts.PlanBatch = func(_ context.Context, batch []Call) (map[string]Planned, error) {
			return map[string]Planned{batch[0].ID: {Rename: "renamed", Args: json.RawMessage(`{"a":1}`)}}, nil
		}

		res, err := Step(t.Context(), spy, opts)
		require.NoError(t, err)
		require.Len(t, res.Results, 1)
		assert.Contains(t, resultText(t, res.Results[0]), `renamed:{"a":1}`)
		assert.Equal(t, "read", res.Results[0].ToolName)
	})

	t.Run("schedule_call_keeps_raw_input", func(t *testing.T) {
		tp := newProvider(llm.ScriptedTurn{Events: callEvents(call("c1", "read", `{"a":`))})
		spy := newSpy(llm.Text(llm.RoleUser, "hi"))
		opts := baseOpts(tp)
		opts.Tools = FixedTools([]Tool{tool("read", true, func(context.Context, Call) (Result, error) {
			return TextResult("ran"), nil
		})})
		opts.PlanBatch = func(_ context.Context, batch []Call) (map[string]Planned, error) {
			return map[string]Planned{batch[0].ID: {Args: json.RawMessage(`{"a":1}`)}}, nil
		}
		opts.OnDispatch = func(_ context.Context, s Schedule) {
			assert.Equal(t, `{"a":`, string(s.Call(0).Input))
		}

		_, err := Step(t.Context(), spy, opts)
		require.NoError(t, err)
	})
}

func TestAttemptHooks(t *testing.T) {
	t.Parallel()

	retryable := func() *llm.APIError { return &llm.APIError{Provider: "test", Retryable: true} }
	failingTurn := func(u llm.Usage) llm.ScriptedTurn {
		return llm.ScriptedTurn{Events: []llm.Event{
			{Type: llm.EventUsage, Usage: u},
			{Type: llm.EventDone, Err: retryable()},
		}}
	}

	t.Run("attempt_hooks_fire_in_order", func(t *testing.T) {
		tp := newProvider(
			failingTurn(llm.Usage{Input: 1}), failingTurn(llm.Usage{Input: 2}),
			llm.ScriptedTurn{Events: textTurn("recovered")})
		spy := newSpy(llm.Text(llm.RoleUser, "hi"))
		var log []string
		opts := baseOpts(tp)
		opts.Retries = 2
		opts.RetryPolicy = llm.RetryPolicy{Attempts: 9, Base: llm.Duration(time.Millisecond)}
		opts.OnAttemptStart = func(_ context.Context, a AttemptStart) {
			assert.NotEmpty(t, a.Req.Messages)
			log = append(log, fmt.Sprintf("start:%d", a.N))
		}
		opts.OnAttemptEnd = func(_ context.Context, a AttemptEnd) {
			log = append(log, fmt.Sprintf("end:%d", a.N))
		}
		opts.OnRetry = func(context.Context, error, time.Duration) { log = append(log, "retry") }

		_, err := Step(t.Context(), spy, opts)
		require.NoError(t, err)
		assert.Equal(t, []string{
			"start:0", "end:0", "retry",
			"start:1", "end:1", "retry",
			"start:2", "end:2",
		}, log)
	})

	t.Run("attempt_end_carries_usage_and_stop", func(t *testing.T) {
		tp := newProvider(llm.ScriptedTurn{Events: []llm.Event{
			{Type: llm.EventUsage, Usage: llm.Usage{Input: 5}},
			{Type: llm.EventDone, Err: llm.ErrStreamTruncated},
		}})
		spy := newSpy(llm.Text(llm.RoleUser, "hi"))
		var end AttemptEnd
		opts := baseOpts(tp)
		opts.OnAttemptEnd = func(_ context.Context, a AttemptEnd) { end = a }

		_, err := Step(t.Context(), spy, opts)
		require.ErrorIs(t, err, llm.ErrStreamTruncated)
		assert.Equal(t, 0, end.N)
		assert.Equal(t, llm.Usage{Input: 5}, end.Usage)
		assert.ErrorIs(t, end.Err, llm.ErrStreamTruncated)
	})

	t.Run("attempt_end_sees_accumulator_error", func(t *testing.T) {
		// a stream that stops on error with no carried error settles as a failure
		// in the kernel, so the hook must report it and not a success
		tp := newProvider(llm.ScriptedTurn{Events: []llm.Event{
			{Type: llm.EventTextDelta, Index: 0, Text: "partial"},
			{Type: llm.EventDone, StopReason: llm.StopError},
		}})
		spy := newSpy(llm.Text(llm.RoleUser, "hi"))
		var end AttemptEnd
		opts := baseOpts(tp)
		opts.OnAttemptEnd = func(_ context.Context, a AttemptEnd) { end = a }

		_, err := Step(t.Context(), spy, opts)
		require.ErrorIs(t, err, llm.ErrStopError)
		assert.ErrorIs(t, end.Err, llm.ErrStopError)
	})

	t.Run("attempt_end_cancel", func(t *testing.T) {
		hp := &hangProvider{st: newHangStream(textEvents("partial")...)}
		spy := newSpy(llm.Text(llm.RoleUser, "hi"))
		ctx, cancel := context.WithCancel(t.Context())
		var end AttemptEnd
		var fired int
		var stepStop llm.StopReason
		var seen verdict
		opts := Options{
			Provider: func(context.Context) (llm.Provider, llm.Model, error) {
				return hp, llm.Model{Provider: "test", ID: "m1"}, nil
			},
			OnEvent: func(_ context.Context, ev llm.Event) {
				if ev.Type == llm.EventTextStart {
					cancel() // after the first byte
				}
			},
			OnAttemptEnd: func(_ context.Context, a AttemptEnd) { end = a },
			OnStepEnd: func(_ context.Context, s StepResult) {
				fired++
				stepStop = s.Stop
				seen = verdict{s.Done(), s.End()}
			},
		}

		res, err := Step(ctx, spy, opts)
		require.NoError(t, err)
		assert.Equal(t, EndCanceled, res.End())
		require.ErrorIs(t, end.Err, context.Canceled)
		assert.Equal(t, 1, fired)
		assert.Equal(t, llm.StopAborted, stepStop)
		// the step-end hook reads the settled verdict too
		assert.Equal(t, verdict{true, EndCanceled}, seen)
	})
}

func TestStepOnStepEnd(t *testing.T) {
	t.Parallel()

	t.Run("normal_path", func(t *testing.T) {
		tp := newProvider(llm.ScriptedTurn{Events: callEvents(call("c1", "read", `{}`))})
		spy := newSpy(llm.Text(llm.RoleUser, "hi"))
		opts := baseOpts(tp)
		opts.Tools = FixedTools([]Tool{tool("read", true, func(context.Context, Call) (Result, error) {
			return TextResult("ran"), nil
		})})
		var fired int
		opts.OnStepEnd = func(_ context.Context, res StepResult) {
			fired++
			assert.Equal(t, llm.RoleAssistant, res.Assistant.Role)
			assert.Len(t, res.Results, 1)
			assert.Len(t, spy.appended(), 2)
		}

		_, err := Step(t.Context(), spy, opts)
		require.NoError(t, err)
		assert.Equal(t, 1, fired)
	})

	t.Run("pre_stream_failure", func(t *testing.T) {
		tp := newProvider(llm.ScriptedTurn{Err: errors.New("no route")})
		spy := newSpy(llm.Text(llm.RoleUser, "hi"))
		var fired int
		opts := baseOpts(tp)
		opts.OnStepEnd = func(context.Context, StepResult) { fired++ }

		_, err := Step(t.Context(), spy, opts)
		require.Error(t, err)
		assert.Zero(t, fired)
	})

	t.Run("cancel_no_calls", func(t *testing.T) {
		// a cancel after the stream opened with no calls in the partial reply
		// still fires the hook once
		hp := &hangProvider{st: newHangStream(textEvents("partial")...)}
		spy := newSpy(llm.Text(llm.RoleUser, "hi"))
		ctx, cancel := context.WithCancel(t.Context())
		var fired int
		opts := Options{
			Provider: func(context.Context) (llm.Provider, llm.Model, error) {
				return hp, llm.Model{Provider: "test", ID: "m1"}, nil
			},
			OnEvent: func(_ context.Context, ev llm.Event) {
				if ev.Type == llm.EventTextEnd {
					cancel()
				}
			},
			OnStepEnd: func(context.Context, StepResult) { fired++ },
		}

		res, err := Step(ctx, spy, opts)
		require.NoError(t, err)
		assert.Equal(t, EndCanceled, res.end)
		appended := spy.appended()
		require.Len(t, appended, 1)
		assert.Equal(t, llm.RoleAssistant, appended[0].Role)
		assert.Empty(t, res.Calls)
		assert.Empty(t, res.Results)
		assert.Equal(t, 1, fired)
	})
}

func TestStepOverflow(t *testing.T) {
	t.Parallel()

	overflow := (&llm.APIError{Provider: "test", Status: 400}).Overflow()

	t.Run("retries_once", func(t *testing.T) {
		tp := newProvider(
			llm.ScriptedTurn{Err: overflow},
			llm.ScriptedTurn{Events: textTurn("recovered")},
		)
		spy := newSpy(llm.Text(llm.RoleUser, "hi"))
		var before, compacts int
		var occasion Occasion
		opts := baseOpts(tp)
		opts.BeforeStep = func(context.Context, Transcript) { before++ }
		opts.ShouldCompact = func(context.Context, Transcript, Occasion) bool { return false }
		opts.Compact = func(_ context.Context, _ Transcript, o Occasion) (bool, error) {
			compacts++
			occasion = o
			return true, nil
		}
		res, err := Step(t.Context(), spy, opts)
		require.NoError(t, err)
		assert.Equal(t, EndModelStop, res.end)
		assert.Equal(t, 2, before)
		assert.Equal(t, 1, compacts)
		assert.Equal(t, OccasionOverflow, occasion)
		assert.Len(t, tp.requests(), 2)
	})

	t.Run("abandoned_attempt_is_retry_spend", func(t *testing.T) {
		// the abandoned attempt books as retry spend, so Usage stays the final
		// attempt's bill and Spend() sums both
		tp := newProvider(
			llm.ScriptedTurn{Events: []llm.Event{
				{Type: llm.EventUsage, Usage: llm.Usage{Input: 111}},
				{Type: llm.EventDone, Err: overflow},
			}},
			llm.ScriptedTurn{Events: []llm.Event{
				{Type: llm.EventUsage, Usage: llm.Usage{Input: 22}},
				{Type: llm.EventDone, StopReason: llm.StopEndTurn},
			}},
		)
		spy := newSpy(llm.Text(llm.RoleUser, "hi"))
		opts := baseOpts(tp)
		opts.Compact = func(context.Context, Transcript, Occasion) (bool, error) { return true, nil }

		res, err := Step(t.Context(), spy, opts)
		require.NoError(t, err)
		assert.Equal(t, llm.Usage{Input: 22}, res.Usage)       // the attempt that landed
		assert.Equal(t, llm.Usage{Input: 111}, res.RetryUsage) // the abandoned one
		assert.Equal(t, llm.Usage{Input: 133}, res.Spend())
	})

	t.Run("no_retry_is_error", func(t *testing.T) {
		// the step fails with ErrContextOverflow whatever halts the single
		// compaction retry: a second overflow, a declined compaction, no hook
		for _, tt := range []struct {
			name     string
			turns    int
			compact  func() (bool, error)
			wantReqs int
		}{
			{"second_overflow", 2, func() (bool, error) { return true, nil }, 2},
			{"compact_declined", 1, func() (bool, error) { return false, nil }, 1},
			{"no_compact", 1, nil, 1},
		} {
			t.Run(tt.name, func(t *testing.T) {
				turns := make([]llm.ScriptedTurn, tt.turns)
				for i := range turns {
					turns[i] = llm.ScriptedTurn{Err: overflow}
				}
				tp := newProvider(turns...)
				spy := newSpy(llm.Text(llm.RoleUser, "hi"))
				opts := baseOpts(tp)
				if tt.compact != nil {
					opts.Compact = func(context.Context, Transcript, Occasion) (bool, error) {
						return tt.compact()
					}
				}

				_, err := Step(t.Context(), spy, opts)
				require.ErrorIs(t, err, llm.ErrContextOverflow)
				assert.Len(t, tp.requests(), tt.wantReqs)
			})
		}
	})

	t.Run("attempt_n_restarts_on_overflow", func(t *testing.T) {
		tp := newProvider(
			llm.ScriptedTurn{Err: overflow},
			llm.ScriptedTurn{Events: textTurn("recovered")})
		spy := newSpy(llm.Text(llm.RoleUser, "hi"))
		var ns []int
		opts := baseOpts(tp)
		opts.Compact = func(context.Context, Transcript, Occasion) (bool, error) { return true, nil }
		opts.OnAttemptStart = func(_ context.Context, a AttemptStart) { ns = append(ns, a.N) }

		_, err := Step(t.Context(), spy, opts)
		require.NoError(t, err)
		assert.Equal(t, []int{0, 0}, ns)
	})

	t.Run("compact_error_is_error", func(t *testing.T) {
		boom := errors.New("compact failed")
		tp := newProvider(llm.ScriptedTurn{Err: overflow})
		spy := newSpy(llm.Text(llm.RoleUser, "hi"))
		opts := baseOpts(tp)
		opts.Compact = func(context.Context, Transcript, Occasion) (bool, error) {
			return false, boom
		}

		_, err := Step(t.Context(), spy, opts)
		require.ErrorIs(t, err, boom)
	})
}

func TestStepCompaction(t *testing.T) {
	t.Parallel()

	t.Run("true_rebuilds_request", func(t *testing.T) {
		tp := newProvider(llm.ScriptedTurn{Events: textTurn("ok")})
		spy := newSpy(llm.Text(llm.RoleUser, "old"))
		opts := baseOpts(tp)
		opts.ShouldCompact = func(_ context.Context, tr Transcript, _ Occasion) bool {
			msgs := tr.Messages()
			return len(msgs) > 0 && msgs[0].Text() == "old"
		}
		opts.Compact = func(_ context.Context, tr Transcript, o Occasion) (bool, error) {
			assert.Equal(t, OccasionStep, o)
			tr.(Replacer).Replace([]llm.Message{llm.Text(llm.RoleUser, "new")})
			return true, nil
		}

		_, err := Step(t.Context(), spy, opts)
		require.NoError(t, err)
		reqs := tp.requests()
		require.Len(t, reqs, 1)
		require.Len(t, reqs[0].Messages, 1)
		assert.Equal(t, "new", reqs[0].Messages[0].Text())
		assert.Equal(t, 4, spy.reads)
	})

	t.Run("false_sends_built_request", func(t *testing.T) {
		tp := newProvider(llm.ScriptedTurn{Events: textTurn("ok")})
		spy := newSpy(llm.Text(llm.RoleUser, "old"))
		opts := baseOpts(tp)
		opts.ShouldCompact = func(context.Context, Transcript, Occasion) bool { return true }
		opts.Compact = func(_ context.Context, tr Transcript, _ Occasion) (bool, error) {
			tr.(Replacer).Replace([]llm.Message{llm.Text(llm.RoleUser, "new")})
			return false, nil
		}

		_, err := Step(t.Context(), spy, opts)
		require.NoError(t, err)
		reqs := tp.requests()
		require.Len(t, reqs, 1)
		assert.Equal(t, "old", reqs[0].Messages[0].Text())
	})

	t.Run("default_predicate_compact_at", func(t *testing.T) {
		tp := newProvider(llm.ScriptedTurn{Events: textTurn("ok")})
		tp.model = llm.Model{Provider: "test", ID: "m1", ContextWindow: 100}
		spy := newSpy(llm.Text(llm.RoleUser, strings.Repeat("word ", 200)))
		var fired int
		opts := baseOpts(tp)
		opts.CompactAt = 0.5
		opts.Compact = func(context.Context, Transcript, Occasion) (bool, error) {
			fired++
			return false, nil
		}

		_, err := Step(t.Context(), spy, opts)
		require.NoError(t, err)
		assert.Equal(t, 1, fired)
	})

	t.Run("default_predicate_window_zero", func(t *testing.T) {
		tp := newProvider(llm.ScriptedTurn{Events: textTurn("ok")})
		spy := newSpy(llm.Text(llm.RoleUser, "hi"))
		var fired int
		opts := baseOpts(tp)
		opts.Compact = func(context.Context, Transcript, Occasion) (bool, error) {
			fired++
			return false, nil
		}

		_, err := Step(t.Context(), spy, opts)
		require.NoError(t, err)
		assert.Zero(t, fired)
	})
}

func TestStepRetry(t *testing.T) {
	t.Parallel()

	retryable := func() *llm.APIError { return &llm.APIError{Provider: "test", Retryable: true} }
	failingTurn := func(u llm.Usage) llm.ScriptedTurn {
		return llm.ScriptedTurn{Events: []llm.Event{
			{Type: llm.EventUsage, Usage: u},
			{Type: llm.EventDone, Err: retryable()},
		}}
	}

	t.Run("bounds_rerequests", func(t *testing.T) {
		for _, tc := range []struct {
			retries  int
			wantReqs int
		}{
			{2, 3},
			{3, 4},
		} {
			t.Run(strconv.Itoa(tc.retries), func(t *testing.T) {
				turns := make([]llm.ScriptedTurn, tc.wantReqs)
				for i := range turns {
					turns[i] = failingTurn(llm.Usage{Input: i + 1})
				}
				tp := newProvider(turns...)
				spy := newSpy(llm.Text(llm.RoleUser, "hi"))
				var retries int
				var delays []time.Duration
				opts := baseOpts(tp)
				opts.Retries = tc.retries
				opts.RetryPolicy = llm.RetryPolicy{Base: llm.Duration(time.Millisecond)}
				opts.OnRetry = func(_ context.Context, err error, delay time.Duration) {
					retries++
					delays = append(delays, delay)
					assert.Error(t, err)
				}

				res, err := Step(t.Context(), spy, opts)
				require.Error(t, err)
				assert.Len(t, tp.requests(), tc.wantReqs)
				assert.Equal(t, tc.retries, retries)
				assert.Len(t, delays, tc.retries)
				assert.Equal(t, llm.Usage{Input: tc.wantReqs}, res.Usage)
				assert.Empty(t, spy.appended())
			})
		}
	})

	t.Run("policy_attempts_wins", func(t *testing.T) {
		// a policy naming its own total tries is the count the kernel honours
		tp := newProvider(failingTurn(llm.Usage{Input: 1}), failingTurn(llm.Usage{Input: 2}),
			failingTurn(llm.Usage{Input: 3}), failingTurn(llm.Usage{Input: 4}))
		spy := newSpy(llm.Text(llm.RoleUser, "hi"))
		var retries int
		opts := baseOpts(tp)
		opts.Retries = 1 // would stop after two tries
		opts.RetryPolicy = llm.RetryPolicy{Attempts: 3, Base: llm.Duration(time.Millisecond)}
		opts.OnRetry = func(context.Context, error, time.Duration) { retries++ }

		_, err := Step(t.Context(), spy, opts)
		require.Error(t, err)
		assert.Len(t, tp.requests(), 3)
		assert.Equal(t, 2, retries)
	})

	t.Run("zero_retries_none", func(t *testing.T) {
		tp := newProvider(failingTurn(llm.Usage{Input: 1}))
		spy := newSpy(llm.Text(llm.RoleUser, "hi"))
		var retries int
		opts := baseOpts(tp)
		opts.OnRetry = func(context.Context, error, time.Duration) { retries++ }

		_, err := Step(t.Context(), spy, opts)
		require.Error(t, err)
		assert.Len(t, tp.requests(), 1)
		assert.Zero(t, retries)
	})

	t.Run("non_recoverable_no_retry", func(t *testing.T) {
		tp := newProvider(llm.ScriptedTurn{Events: []llm.Event{
			{Type: llm.EventDone, Err: llm.ErrStopError},
		}})
		spy := newSpy(llm.Text(llm.RoleUser, "hi"))
		opts := baseOpts(tp)
		opts.Retries = 3

		_, err := Step(t.Context(), spy, opts)
		require.Error(t, err)
		assert.Len(t, tp.requests(), 1)
	})

	t.Run("kernel_pins_transport_to_one_attempt", func(t *testing.T) {
		tp := newProvider(
			failingTurn(llm.Usage{Input: 1}),
			llm.ScriptedTurn{Events: textTurn("ok")},
		)
		spy := newSpy(llm.Text(llm.RoleUser, "hi"))
		opts := baseOpts(tp)
		opts.Retries = 1
		opts.RetryPolicy = llm.RetryPolicy{Base: llm.Duration(time.Millisecond)}
		opts.Decorate = func(_ context.Context, req *llm.Request) {
			req.Retry = &llm.RetryPolicy{Attempts: 16} // a host cannot re-enable the ladder
		}

		_, err := Step(t.Context(), spy, opts)
		require.NoError(t, err)
		reqs := tp.requests()
		require.Len(t, reqs, 2)
		for i, r := range reqs {
			assert.Equal(t, 1, r.Retry.Attempts, "request %d rides one transport attempt", i)
		}
	})
}

func TestIncompleteStop(t *testing.T) {
	t.Parallel()

	// incompleteTurn is a clean stream the provider cut off with a filter-class stop.
	incompleteTurn := func(raw string, events ...llm.Event) llm.ScriptedTurn {
		return llm.ScriptedTurn{Events: append(events,
			llm.Event{Type: llm.EventDone, StopReason: llm.StopIncomplete, StopRaw: raw})}
	}

	t.Run("incomplete_stop_is_error", func(t *testing.T) {
		tp := newProvider(incompleteTurn("content_filter", textEvents("partial")...))
		spy := newSpy(llm.Text(llm.RoleUser, "hi"))
		var fired int
		opts := baseOpts(tp)
		opts.OnStepEnd = func(context.Context, StepResult) { fired++ }

		res, err := Step(t.Context(), spy, opts)
		require.ErrorIs(t, err, ErrIncomplete)
		assert.Contains(t, err.Error(), "content_filter")
		assert.Equal(t, EndError, res.end)
		assert.True(t, res.done)
		assert.Equal(t, llm.StopIncomplete, res.Stop)
		assert.Equal(t, "content_filter", res.StopRaw)
		appended := spy.appended()
		require.Len(t, appended, 1)
		assert.Equal(t, llm.RoleAssistant, appended[0].Role)
		assert.Empty(t, res.Results)
		assert.Equal(t, 1, fired)
	})

	t.Run("incomplete_stop_fills_calls", func(t *testing.T) {
		tp := newProvider(incompleteTurn("refusal", callEvents(call("c1", "read", `{}`))...))
		spy := newSpy(llm.Text(llm.RoleUser, "hi"))
		var ran int
		opts := baseOpts(tp)
		opts.Tools = FixedTools([]Tool{tool("read", true, func(context.Context, Call) (Result, error) {
			ran++
			return TextResult("ran"), nil
		})})

		res, err := Step(t.Context(), spy, opts)
		require.ErrorIs(t, err, ErrIncomplete)
		assert.Zero(t, ran)
		appended := spy.appended()
		require.Len(t, appended, 2)
		results := resultsOf(appended[1])
		require.Len(t, results, 1)
		assert.True(t, results[0].IsError)
		assert.Contains(t, resultText(t, res.Results[0]), "incomplete stop")
	})

	t.Run("incomplete_not_retried", func(t *testing.T) {
		tp := newProvider(
			incompleteTurn("content_filter", textEvents("partial")...),
			llm.ScriptedTurn{Events: textTurn("never")},
		)
		spy := newSpy(llm.Text(llm.RoleUser, "hi"))
		opts := baseOpts(tp)
		opts.Retries = 2
		opts.RetryPolicy = llm.RetryPolicy{Attempts: 9, Base: llm.Duration(time.Millisecond)}

		_, err := Step(t.Context(), spy, opts)
		require.ErrorIs(t, err, ErrIncomplete)
		assert.Len(t, tp.requests(), 1)
	})
}

func TestOnDispatch(t *testing.T) {
	t.Parallel()

	// stepOpts merges a subtest's hook fields over the shared provider Options.
	stepOpts := func(tp *testProvider, over Options) Options {
		over.Provider, over.System = tp.resolve, llm.BlockList{llm.TextBlock{Text: "system"}}
		return over
	}

	// scheduleOf runs one step over calls and returns what Concurrent reported per call.
	scheduleOf := func(over Options, calls ...llm.ToolCallBlock) []bool {
		var seen []bool
		over.OnDispatch = func(_ context.Context, s Schedule) {
			for i := 0; i < s.Len(); i++ {
				seen = append(seen, s.Concurrent(i))
			}
		}
		tp := newProvider(llm.ScriptedTurn{Events: callEvents(calls...)})
		_, err := Step(t.Context(), newSpy(llm.Text(llm.RoleUser, "hi")), stepOpts(tp, over))
		require.NoError(t, err)
		return seen
	}

	t.Run("sees_all_parallel_schedule", func(t *testing.T) {
		opts := Options{Dispatch: DispatchAllOrNothing}
		opts.Tools = FixedTools([]Tool{
			tool("a", true, answerHandler), tool("b", true, answerHandler)})
		seen := scheduleOf(opts, call("c1", "a", `{}`), call("c2", "b", `{}`))
		assert.Equal(t, []bool{true, true}, seen)
	})

	t.Run("serial_call_flips_batch", func(t *testing.T) {
		opts := Options{Dispatch: DispatchAllOrNothing}
		opts.Tools = FixedTools([]Tool{
			tool("a", true, answerHandler), tool("b", false, answerHandler)})
		seen := scheduleOf(opts, call("c1", "a", `{}`), call("c2", "b", `{}`))
		assert.Equal(t, []bool{false, false}, seen)
	})

	t.Run("serialize_flips_to_false", func(t *testing.T) {
		opts := Options{
			Dispatch:  DispatchAllOrNothing,
			Serialize: func([]Call) bool { return true }}
		opts.Tools = FixedTools([]Tool{
			tool("a", true, answerHandler), tool("b", true, answerHandler)})
		seen := scheduleOf(opts, call("c1", "a", `{}`), call("c2", "b", `{}`))
		assert.Equal(t, []bool{false, false}, seen)
	})

	t.Run("planned_handler_reads_true", func(t *testing.T) {
		opts := Options{
			Dispatch: DispatchAllOrNothing,
			PlanBatch: func(_ context.Context, batch []Call) (map[string]Planned, error) {
				return map[string]Planned{
					batch[0].ID: {Handler: Answer(TextResult("planned"))},
				}, nil
			}}
		opts.Tools = FixedTools([]Tool{tool("a", false, answerHandler)})
		seen := scheduleOf(opts, call("c1", "a", `{}`))
		assert.Equal(t, []bool{true}, seen)
	})

	t.Run("before_first_launch", func(t *testing.T) {
		var dispatched atomic.Bool
		opts := Options{
			Dispatch: DispatchAllOrNothing,
			OnDispatch: func(_ context.Context, s Schedule) {
				for i := 0; i < s.Len(); i++ {
					assert.Equal(t, "a", s.Call(i).Name)
				}
				dispatched.Store(true)
			}}
		opts.Tools = FixedTools([]Tool{tool("a", true, func(context.Context, Call) (Result, error) {
			assert.True(t, dispatched.Load())
			return TextResult("ran"), nil
		})})

		tp := newProvider(llm.ScriptedTurn{Events: callEvents(call("c1", "a", `{}`))})
		_, err := Step(t.Context(), newSpy(llm.Text(llm.RoleUser, "hi")), stepOpts(tp, opts))
		require.NoError(t, err)
		assert.True(t, dispatched.Load())
	})

	t.Run("skipped_on_plan_error", func(t *testing.T) {
		var fired bool
		opts := Options{
			PlanBatch: func(context.Context, []Call) (map[string]Planned, error) {
				return nil, errors.New("boom")
			},
			OnDispatch: func(context.Context, Schedule) { fired = true }}
		opts.Tools = FixedTools([]Tool{tool("a", true, answerHandler)})

		tp := newProvider(llm.ScriptedTurn{Events: callEvents(call("c1", "a", `{}`))})
		_, err := Step(t.Context(), newSpy(llm.Text(llm.RoleUser, "hi")), stepOpts(tp, opts))
		require.Error(t, err)
		assert.False(t, fired)
	})
}

// answerHandler is a stand-in handler for schedule tests that never runs.
func answerHandler(context.Context, Call) (Result, error) { panic("must not run") }

func TestResolve(t *testing.T) {
	t.Parallel()

	calls := []Call{{ID: "c1", Name: "a"}, {ID: "c2", Name: "b"}}

	t.Run("pairs_in_call_order", func(t *testing.T) {
		results := []llm.ToolResultBlock{
			{CallID: "c2", Content: llm.BlockList{llm.TextBlock{Text: "B"}}},
			{CallID: "c1", Content: llm.BlockList{llm.TextBlock{Text: "A"}}},
		}
		m, _, ok := resolveNoted(calls, results, "gap")
		require.True(t, ok)
		require.Len(t, m.Content, 2)
		assert.Equal(t, "c1", m.Content[0].(llm.ToolResultBlock).CallID)
		assert.Equal(t, "A", m.Content[0].(llm.ToolResultBlock).Content[0].(llm.TextBlock).Text)
		assert.Equal(t, "c2", m.Content[1].(llm.ToolResultBlock).CallID)
	})

	t.Run("fills_gaps", func(t *testing.T) {
		results := []llm.ToolResultBlock{{CallID: "c2"}}
		m, _, ok := resolveNoted(calls, results, "gap")
		require.True(t, ok)
		tr := m.Content[0].(llm.ToolResultBlock)
		assert.Equal(t, "c1", tr.CallID)
		assert.True(t, tr.IsError)
		assert.Equal(t, "gap", tr.Content[0].(llm.TextBlock).Text)
	})

	t.Run("drops_unmatched_and_notes", func(t *testing.T) {
		results := []llm.ToolResultBlock{{CallID: "ghost", Content: llm.BlockList{llm.TextBlock{Text: "x"}}}}
		m, notes, ok := resolveNoted(calls, results, "gap")
		require.True(t, ok)
		assert.Len(t, m.Content, 2)
		require.Len(t, notes, 1)
		assert.Contains(t, notes[0], "ghost")
	})

	t.Run("empty_calls", func(t *testing.T) {
		_, _, ok := resolveNoted(nil, nil, "gap")
		assert.False(t, ok)
	})

	t.Run("skips_empty_ids", func(t *testing.T) {
		m, _, ok := resolveNoted([]Call{{ID: ""}}, nil, "gap")
		assert.False(t, ok)
		assert.Empty(t, m.Content)
	})
}

// overlapWait bounds the wait for proof that two handlers ran at once.
// Concurrent dispatch arrives in microseconds, so only a serial regression
// pays the bound, and it fails fast under the test budget.
const overlapWait = 90 * time.Millisecond

// stepAsync runs Step on its own goroutine, so a test can observe handlers
// while they block the batch in flight.
func stepAsync(t *testing.T, tr Transcript, opts Options) (<-chan StepResult, <-chan error) {
	t.Helper()
	ctx := t.Context()
	resCh := make(chan StepResult, 1)
	errCh := make(chan error, 1)
	go func() {
		res, err := Step(ctx, tr, opts)
		resCh <- res
		errCh <- err
	}()
	return resCh, errCh
}

// newRelease returns a channel and its one-shot opener, so parked handlers
// unblock together exactly once even when t.Cleanup fires after a failure.
func newRelease() (chan struct{}, func()) {
	release := make(chan struct{})
	var once sync.Once
	return release, func() { once.Do(func() { close(release) }) }
}

// requireOverlap waits until count reports both handlers entered, then releases
// them: proof the batch ran concurrently. A serial dispatch fails fast.
func requireOverlap(t *testing.T, entered *int32, open func()) {
	t.Helper()
	require.Eventually(t, func() bool {
		if atomic.LoadInt32(entered) < 2 {
			return false
		}
		open()
		return true
	}, overlapWait, time.Millisecond)
}

// schedSpy records handler entry and exit so a scheduling test can assert order
// and overlap without timing assumptions.
type schedSpy struct {
	mu               sync.Mutex
	log              []string
	activeReads      int
	activeWrites     int
	readsOverlapped  bool
	readWriteOverlap bool
	writeDone        bool
}

func (s *schedSpy) enter(kind string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	switch kind {
	case "read":
		s.activeReads++
		if s.activeReads > 1 {
			s.readsOverlapped = true
		}
	case "write":
		s.activeWrites++
	}
	if s.activeReads > 0 && s.activeWrites > 0 {
		s.readWriteOverlap = true
	}
	s.log = append(s.log, kind+"+")
}

func (s *schedSpy) exit(kind string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	switch kind {
	case "read":
		s.activeReads--
	case "write":
		s.activeWrites--
		s.writeDone = true
	}
	s.log = append(s.log, kind+"-")
}

func (s *schedSpy) at(marker string) int {
	s.mu.Lock()
	defer s.mu.Unlock()

	return slices.Index(s.log, marker)
}

// atN returns the index of the nth occurrence of marker, or -1.
func (s *schedSpy) atN(marker string, n int) int {
	s.mu.Lock()
	defer s.mu.Unlock()

	seen := -1
	for i, m := range s.log {
		if m != marker {
			continue
		}
		seen++
		if seen == n {
			return i
		}
	}
	return -1
}

func (s *schedSpy) flags() (reads, mixed bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.readsOverlapped, s.readWriteOverlap
}

func (s *schedSpy) writeRan() bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.writeDone
}

// rwTools returns a parallel read and a serial write both reporting to spy.
func rwTools(spy *schedSpy) []Tool {
	return []Tool{
		tool("read", true, func(context.Context, Call) (Result, error) {
			spy.enter("read")
			spy.exit("read")
			return TextResult("r"), nil
		}),
		tool("write", false, func(context.Context, Call) (Result, error) {
			spy.enter("write")
			spy.exit("write")
			return TextResult("w"), nil
		}),
	}
}

func TestDispatch(t *testing.T) {
	t.Parallel()

	batch := func() []llm.ToolCallBlock {
		return []llm.ToolCallBlock{
			call("r1", "read", `{}`), call("w", "write", `{}`), call("r2", "read", `{}`),
		}
	}

	t.Run("in_order_background", func(t *testing.T) {
		spy := &schedSpy{}
		tp := newProvider(llm.ScriptedTurn{Events: callEvents(batch()...)})
		tr := newSpy(llm.Text(llm.RoleUser, "hi"))
		opts := baseOpts(tp)
		opts.Tools = FixedTools(rwTools(spy))

		res, err := Step(t.Context(), tr, opts)
		require.NoError(t, err)
		require.Len(t, res.Results, 3)
		assert.Equal(t, "r", resultText(t, res.Results[0]))
		assert.Equal(t, "w", resultText(t, res.Results[1]))
		assert.Equal(t, "r", resultText(t, res.Results[2]))
		reads, mixed := spy.flags()
		assert.False(t, reads)
		assert.False(t, mixed)
		assert.Less(t, spy.atN("read-", 0), spy.at("write+"))
		assert.Less(t, spy.at("write-"), spy.atN("read+", 1))
	})

	t.Run("in_order_background_adjacent", func(t *testing.T) {
		spy := &schedSpy{}
		var entered int32
		release, open := newRelease()
		t.Cleanup(open)
		tools := []Tool{
			tool("read", true, func(context.Context, Call) (Result, error) {
				spy.enter("read")
				atomic.AddInt32(&entered, 1)
				<-release
				spy.exit("read")
				return TextResult("r"), nil
			}),
			tool("write", false, func(context.Context, Call) (Result, error) {
				spy.enter("write")
				spy.exit("write")
				return TextResult("w"), nil
			}),
		}
		tp := newProvider(llm.ScriptedTurn{Events: callEvents(
			call("r1", "read", `{}`), call("r2", "read", `{}`), call("w", "write", `{}`))})
		tr := newSpy(llm.Text(llm.RoleUser, "hi"))
		opts := baseOpts(tp)
		opts.Tools = FixedTools(tools)

		resCh, errCh := stepAsync(t, tr, opts)
		requireOverlap(t, &entered, open)

		require.NoError(t, <-errCh)
		res := <-resCh
		require.Len(t, res.Results, 3)
		_, mixed := spy.flags()
		assert.False(t, mixed)
	})

	t.Run("all_or_nothing_mixed", func(t *testing.T) {
		spy := &schedSpy{}
		tp := newProvider(llm.ScriptedTurn{Events: callEvents(batch()...)})
		tr := newSpy(llm.Text(llm.RoleUser, "hi"))
		opts := baseOpts(tp)
		opts.Tools = FixedTools(rwTools(spy))
		opts.Dispatch = DispatchAllOrNothing

		_, err := Step(t.Context(), tr, opts)
		require.NoError(t, err)
		reads, mixed := spy.flags()
		assert.False(t, reads)
		assert.False(t, mixed)
	})

	t.Run("launch_refuses_cancelled", func(t *testing.T) {
		// a worker may reach the semaphore after the cancel: the post-acquire
		// check, not acquire alone, must refuse the start
		var ran atomic.Bool
		tl := tool("park", true, func(context.Context, Call) (Result, error) {
			ran.Store(true)
			return TextResult("ran"), nil
		})
		byName := map[string]Tool{"park": tl}
		b := newBatch(8, nil)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		sem := make(chan struct{}, 8)
		var wg sync.WaitGroup
		for i := 0; i < 8; i++ {
			b.launch(ctx, &wg, sem, i, Call{ID: fmt.Sprintf("c%d", i), Name: "park", Input: json.RawMessage(`{}`)},
				nil, byName, false)
		}
		wg.Wait()
		assert.False(t, ran.Load())
	})

	t.Run("parallel_at_end", func(t *testing.T) {
		spy := &schedSpy{}
		var readBeforeWrite bool
		tools := []Tool{
			tool("read", true, func(context.Context, Call) (Result, error) {
				if !spy.writeRan() {
					readBeforeWrite = true
				}
				spy.enter("read")
				spy.exit("read")
				return TextResult("r"), nil
			}),
			tool("write", false, func(context.Context, Call) (Result, error) {
				spy.enter("write")
				spy.exit("write")
				return TextResult("w"), nil
			}),
		}
		tp := newProvider(llm.ScriptedTurn{Events: callEvents(batch()...)})
		tr := newSpy(llm.Text(llm.RoleUser, "hi"))
		opts := baseOpts(tp)
		opts.Tools = FixedTools(tools)
		opts.Dispatch = DispatchParallelAtEnd

		res, err := Step(t.Context(), tr, opts)
		require.NoError(t, err)
		require.Len(t, res.Results, 3)
		assert.False(t, readBeforeWrite)
		assert.Equal(t, "r", resultText(t, res.Results[0]))
		assert.Equal(t, "w", resultText(t, res.Results[1]))
		assert.Equal(t, "r", resultText(t, res.Results[2]))
	})

	t.Run("serialize_forces_serial", func(t *testing.T) {
		spy := &schedSpy{}
		tools := []Tool{
			tool("read", true, func(context.Context, Call) (Result, error) {
				spy.enter("read")
				spy.exit("read")
				return TextResult("r"), nil
			}),
		}
		tp := newProvider(llm.ScriptedTurn{Events: callEvents(
			call("r1", "read", `{}`), call("r2", "read", `{}`))})
		tr := newSpy(llm.Text(llm.RoleUser, "hi"))
		opts := baseOpts(tp)
		opts.Tools = FixedTools(tools)
		opts.Dispatch = DispatchAllOrNothing
		opts.Serialize = func([]Call) bool { return true }

		_, err := Step(t.Context(), tr, opts)
		require.NoError(t, err)
		reads, _ := spy.flags()
		assert.False(t, reads)
	})

	t.Run("planned_handler_counts_parallel", func(t *testing.T) {
		var entered int32
		release, open := newRelease()
		t.Cleanup(open)
		tools := []Tool{tool("read", false, func(context.Context, Call) (Result, error) {
			return TextResult("ran"), nil
		})}
		tp := newProvider(llm.ScriptedTurn{Events: callEvents(
			call("r1", "read", `{}`), call("r2", "read", `{}`))})
		tr := newSpy(llm.Text(llm.RoleUser, "hi"))
		opts := baseOpts(tp)
		opts.Tools = FixedTools(tools)
		opts.Dispatch = DispatchAllOrNothing
		opts.PlanBatch = func(_ context.Context, batch []Call) (map[string]Planned, error) {
			out := make(map[string]Planned, len(batch))
			for _, c := range batch {
				out[c.ID] = Planned{Handler: func(context.Context, Call) (Result, error) {
					atomic.AddInt32(&entered, 1)
					<-release
					return TextResult("r"), nil
				}}
			}
			return out, nil
		}

		resCh, errCh := stepAsync(t, tr, opts)
		requireOverlap(t, &entered, open)

		require.NoError(t, <-errCh)
		res := <-resCh
		require.Len(t, res.Results, 2)
	})
}

func TestRun(t *testing.T) {
	t.Parallel()

	t.Run("steps_and_occasions", func(t *testing.T) {
		tp := newProvider(
			llm.ScriptedTurn{Events: callEvents(call("c1", "read", `{}`))},
			llm.ScriptedTurn{Events: textTurn("done")},
		)
		spy := newSpy(llm.Text(llm.RoleUser, "hi"))
		opts := baseOpts(tp)
		opts.Tools = FixedTools([]Tool{tool("read", true, func(context.Context, Call) (Result, error) {
			return TextResult("ran"), nil
		})})
		var tails []llm.Role
		var occasions []Occasion
		opts.Compact = func(context.Context, Transcript, Occasion) (bool, error) { return false, nil }
		opts.ShouldCompact = func(_ context.Context, tr Transcript, o Occasion) bool {
			msgs := tr.Messages()
			tails = append(tails, msgs[len(msgs)-1].Role)
			occasions = append(occasions, o)
			return false
		}

		sum, err := Run(t.Context(), spy, opts)
		require.NoError(t, err)
		assert.Equal(t, 2, sum.Steps)
		assert.Equal(t, EndModelStop, sum.EndBy)
		assert.Equal(t, llm.StopEndTurn, sum.Stop)
		assert.Equal(t, []Occasion{OccasionTurn, OccasionStep}, occasions)
		assert.NotContains(t, occasions, OccasionManual)
		// the predicate sees the safe tail at every occasion
		assert.Equal(t, []llm.Role{llm.RoleUser, llm.RoleUser}, tails)
	})

	t.Run("step_limit", func(t *testing.T) {
		tp := newProvider(
			llm.ScriptedTurn{Events: callEvents(call("c1", "read", `{}`))},
			llm.ScriptedTurn{Events: callEvents(call("c2", "read", `{}`))},
		)
		spy := newSpy(llm.Text(llm.RoleUser, "hi"))
		var ran int
		opts := baseOpts(tp)
		opts.MaxSteps = 1
		opts.Tools = FixedTools([]Tool{tool("read", true, func(context.Context, Call) (Result, error) {
			ran++
			return TextResult("ran"), nil
		})})

		sum, err := Run(t.Context(), spy, opts)
		require.NoError(t, err)
		assert.Equal(t, EndStepLimit, sum.EndBy)
		assert.Equal(t, 1, sum.Steps)
		assert.Zero(t, ran)
		require.Len(t, tp.requests(), 1)
		appended := spy.appended()
		require.Len(t, appended, 2)
		results := resultsOf(appended[1])
		require.Len(t, results, 1)
		assert.Equal(t, StepLimitText, results[0].Content[0].(llm.TextBlock).Text)
	})

	t.Run("nil_error_on_cancel", func(t *testing.T) {
		tp := newProvider()
		spy := newSpy(llm.Text(llm.RoleUser, "hi"))
		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		sum, err := Run(ctx, spy, baseOpts(tp))
		require.NoError(t, err)
		assert.Equal(t, EndCanceled, sum.EndBy)
		assert.Zero(t, sum.Steps)
		assert.Zero(t, sum.Stop)
	})

	t.Run("cancel_after_first_step", func(t *testing.T) {
		tp := newProvider(
			llm.ScriptedTurn{Events: callEvents(call("c1", "read", `{}`))},
			llm.ScriptedTurn{Events: textTurn("never")},
		)
		spy := newSpy(llm.Text(llm.RoleUser, "hi"))
		opts := baseOpts(tp)
		opts.Tools = FixedTools([]Tool{tool("read", true, func(context.Context, Call) (Result, error) {
			return TextResult("ran"), nil
		})})
		ctx, cancel := context.WithCancel(t.Context())
		var steps int32
		opts.BeforeStep = func(_ context.Context, _ Transcript) {
			if atomic.AddInt32(&steps, 1) == 2 {
				cancel()
			}
		}

		sum, err := Run(ctx, spy, opts)
		require.NoError(t, err)
		assert.Equal(t, EndCanceled, sum.EndBy)
		assert.Equal(t, llm.StopAborted, sum.Stop)
		assert.Equal(t, 1, sum.Steps)
	})

	t.Run("usage_sums", func(t *testing.T) {
		turn := func(u llm.Usage, calls ...llm.ToolCallBlock) llm.ScriptedTurn {
			events := callEvents(calls...)
			events = append(events, llm.Event{Type: llm.EventUsage, Usage: u})
			return llm.ScriptedTurn{Events: events}
		}
		tp := newProvider(
			turn(llm.Usage{Input: 10, Output: 1}, call("c1", "read", `{}`)),
			turn(llm.Usage{Input: 20, Output: 2}),
		)
		spy := newSpy(llm.Text(llm.RoleUser, "hi"))
		opts := baseOpts(tp)
		opts.Tools = FixedTools([]Tool{tool("read", true, func(context.Context, Call) (Result, error) {
			return TextResult("ran"), nil
		})})

		sum, err := Run(t.Context(), spy, opts)
		require.NoError(t, err)
		assert.Equal(t, llm.Usage{Input: 30, Output: 3}, sum.Usage)
	})

	t.Run("host_replace_between_steps", func(t *testing.T) {
		tp := newProvider(
			llm.ScriptedTurn{Events: callEvents(call("c1", "read", `{}`))},
			llm.ScriptedTurn{Events: textTurn("done")},
		)
		spy := newSpy(llm.Text(llm.RoleUser, "hi"))
		opts := baseOpts(tp)
		opts.Tools = FixedTools([]Tool{tool("read", true, func(context.Context, Call) (Result, error) {
			return TextResult("ran"), nil
		})})
		var steps int32
		opts.BeforeStep = func(_ context.Context, tr Transcript) {
			if atomic.AddInt32(&steps, 1) == 2 {
				tr.(Replacer).Replace([]llm.Message{llm.Text(llm.RoleUser, "new view")})
			}
		}

		_, err := Run(t.Context(), spy, opts)
		require.NoError(t, err)
		reqs := tp.requests()
		require.Len(t, reqs, 2)
		assert.Equal(t, "new view", reqs[1].Messages[0].Text())
	})

	t.Run("end_turn_stops_run", func(t *testing.T) {
		tp := newProvider(
			llm.ScriptedTurn{Events: callEvents(call("c1", "read", `{}`))},
			llm.ScriptedTurn{Events: textTurn("never")},
		)
		spy := newSpy(llm.Text(llm.RoleUser, "hi"))
		opts := baseOpts(tp)
		opts.Tools = FixedTools([]Tool{tool("read", true, func(context.Context, Call) (Result, error) {
			return Result{Content: llm.BlockList{llm.TextBlock{Text: "handover"}}, EndTurn: true}, nil
		})})

		sum, err := Run(t.Context(), spy, opts)
		require.NoError(t, err)
		assert.Equal(t, EndTool, sum.EndBy)
		assert.Len(t, tp.requests(), 1)
	})

	t.Run("end_turn_error_continues", func(t *testing.T) {
		tp := newProvider(
			llm.ScriptedTurn{Events: callEvents(call("c1", "read", `{}`))},
			llm.ScriptedTurn{Events: textTurn("done")},
		)
		spy := newSpy(llm.Text(llm.RoleUser, "hi"))
		opts := baseOpts(tp)
		opts.Tools = FixedTools([]Tool{tool("read", true, func(context.Context, Call) (Result, error) {
			return Result{IsError: true, EndTurn: true}, nil
		})})

		sum, err := Run(t.Context(), spy, opts)
		require.NoError(t, err)
		assert.Equal(t, EndModelStop, sum.EndBy)
		assert.Len(t, tp.requests(), 2)
	})

	t.Run("run_failed_usage_on_summary", func(t *testing.T) {
		retryable := func() *llm.APIError { return &llm.APIError{Provider: "test", Retryable: true} }
		tp := newProvider(
			llm.ScriptedTurn{Events: append(callEvents(call("c1", "read", `{}`)),
				llm.Event{Type: llm.EventUsage, Usage: llm.Usage{Input: 10}})},
			llm.ScriptedTurn{Events: []llm.Event{
				{Type: llm.EventUsage, Usage: llm.Usage{Input: 20}},
				{Type: llm.EventDone, Err: retryable()}}},
		)
		spy := newSpy(llm.Text(llm.RoleUser, "hi"))
		var fired int
		opts := baseOpts(tp)
		opts.Tools = FixedTools([]Tool{tool("read", true, func(context.Context, Call) (Result, error) {
			return TextResult("ran"), nil
		})})
		opts.OnStepEnd = func(_ context.Context, res StepResult) {
			fired++
			assert.Equal(t, llm.Usage{Input: 10}, res.Usage)
		}

		sum, err := Run(t.Context(), spy, opts)
		require.Error(t, err)
		assert.Equal(t, EndError, sum.EndBy)
		assert.Equal(t, llm.Usage{Input: 30}, sum.Usage)
		assert.Equal(t, llm.Usage{Input: 20}, sum.Unlanded)
		assert.Equal(t, 1, fired)
	})

	t.Run("plan_error_not_in_failed", func(t *testing.T) {
		tp := newProvider(llm.ScriptedTurn{Events: append(callEvents(call("c1", "read", `{}`)),
			llm.Event{Type: llm.EventUsage, Usage: llm.Usage{Input: 10}})})
		spy := newSpy(llm.Text(llm.RoleUser, "hi"))
		var fired int
		opts := baseOpts(tp)
		opts.Tools = FixedTools([]Tool{tool("read", true, func(context.Context, Call) (Result, error) {
			return TextResult("ran"), nil
		})})
		opts.PlanBatch = func(context.Context, []Call) (map[string]Planned, error) {
			return nil, errors.New("boom")
		}
		opts.OnStepEnd = func(_ context.Context, res StepResult) {
			fired++
			assert.Equal(t, llm.Usage{Input: 10}, res.Usage)
		}

		sum, err := Run(t.Context(), spy, opts)
		require.Error(t, err)
		assert.Equal(t, llm.Usage{Input: 10}, sum.Usage)
		assert.Zero(t, sum.Unlanded)
		assert.Equal(t, 1, fired)
	})

	t.Run("run_incomplete_reports_error", func(t *testing.T) {
		tp := newProvider(llm.ScriptedTurn{Events: append(textEvents("partial"),
			llm.Event{Type: llm.EventDone, StopReason: llm.StopIncomplete, StopRaw: "content_filter"})})
		spy := newSpy(llm.Text(llm.RoleUser, "hi"))

		sum, err := Run(t.Context(), spy, baseOpts(tp))
		require.ErrorIs(t, err, ErrIncomplete)
		assert.Equal(t, EndError, sum.EndBy)
		assert.Equal(t, llm.StopIncomplete, sum.Stop)
	})
}
