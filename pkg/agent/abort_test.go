package agent

import (
	"context"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jentfoo/ajent/llm"
)

// wellFormed reports whether every tool call in messages carries a matching result.
func wellFormed(msgs []llm.Message) bool {
	var calls int
	for _, m := range msgs {
		for _, b := range m.Content {
			switch blk := b.(type) {
			case llm.ToolCallBlock:
				calls++
			case llm.ToolResultBlock:
				if blk.CallID == "" {
					return false // an unanswered tool_use would 400 the next request
				}
				calls--
			}
		}
	}
	return calls == 0
}

func TestInterrupt(t *testing.T) {
	t.Parallel()

	// cancelling while a turn is streaming text: the partial assistant message stands with StopAborted
	t.Run("mid_stream", func(t *testing.T) {
		gp := &hangProvider{turn: textOnly("hello ")}
		catch := &resultCatcher{}
		a := newTestAgent(nil, gp, catch)

		errCh := make(chan error, 1)
		go func() { errCh <- a.Prompt(t.Context(), Input{Text: "x"}) }()

		require.Eventually(t, func() bool { return gp.current() != nil }, defaultTimeout, pollInterval)
		a.Interrupt()

		require.NoError(t, <-errCh) // an interrupt is a clean stop reason, not an error
		assert.Equal(t, llm.StopAborted, catch.result.Stop)
		// ending the turn closes the model stream: zero incoming tokens after interrupt
		s := gp.current()
		require.NotNil(t, s)
		require.Eventually(t, s.isClosed, defaultTimeout, pollInterval)
	})

	// synthetic results fill unanswered calls so the transcript stays well formed
	t.Run("during_tool_execution", func(t *testing.T) {
		block := make(chan struct{})
		set := &mapSet{tools: map[string]Tool{"bash": &stubTool{name: "bash", result: "ok", block: block}}}
		p := &llm.ScriptedProvider{Turns: []llm.ScriptedTurn{
			{Events: toolCallEvents("c1", "bash")},
		}}
		catch := &resultCatcher{}
		a := newTestAgent(nil, p, catch)
		a.opts.Tools = set

		errCh := make(chan error, 1)
		go func() { errCh <- a.Prompt(t.Context(), Input{Text: "x"}) }()
		require.Eventually(t, func() bool {
			return set.tools["bash"].(*stubTool).callCount() == 1
		}, defaultTimeout, pollInterval, "the tool must be executing before the interrupt")

		a.Interrupt()

		require.NoError(t, <-errCh)
		assert.Equal(t, llm.StopAborted, catch.result.Stop)
		assert.True(t, wellFormed(a.state.Messages)) // every tool call has a matching result
	})

	// two tools mid-execution both get synthetic results
	t.Run("two_unanswered_calls", func(t *testing.T) {
		block := make(chan struct{})
		set := &mapSet{tools: map[string]Tool{
			"a": &stubTool{name: "a", result: "ra", block: block, parallel: true},
			"b": &stubTool{name: "b", result: "rb", block: block, parallel: true},
		}}
		p := &llm.ScriptedProvider{Turns: []llm.ScriptedTurn{
			{Events: twoToolCalls("c1", "a", "c2", "b")},
		}}
		a := newTestAgent(nil, p, nil)
		a.opts.Tools = set
		a.state.Model.Caps.ParallelTools = true

		errCh := make(chan error, 1)
		go func() { errCh <- a.Prompt(t.Context(), Input{Text: "x"}) }()
		require.Eventually(t, func() bool {
			aTool := set.tools["a"].(*stubTool)
			bTool := set.tools["b"].(*stubTool)
			return aTool.callCount() == 1 && bTool.callCount() == 1
		}, defaultTimeout, pollInterval, "both tools must start before the interrupt")

		a.Interrupt()

		require.NoError(t, <-errCh)
		assert.True(t, wellFormed(a.state.Messages)) // every tool call has a matching result
	})

	// duplicate ids: the interrupt fill answers each slot under its own id
	t.Run("duplicate_call_ids", func(t *testing.T) {
		block := make(chan struct{})
		set := &mapSet{tools: map[string]Tool{
			"a": &stubTool{name: "a", result: "ra", block: block},
		}}
		p := &llm.ScriptedProvider{Turns: []llm.ScriptedTurn{
			{Events: twoToolCalls("c1", "a", "c1", "a")},
		}}
		a := newTestAgent(nil, p, nil)
		a.opts.Tools = set

		errCh := make(chan error, 1)
		go func() { errCh <- a.Prompt(t.Context(), Input{Text: "x"}) }()
		require.Eventually(t, func() bool {
			return set.tools["a"].(*stubTool).callCount() == 1
		}, defaultTimeout, pollInterval, "the first call must be executing before the interrupt")

		a.Interrupt()

		require.NoError(t, <-errCh)
		assert.True(t, wellFormed(a.state.Messages))
		var ids []string
		for _, m := range a.state.Messages {
			for _, b := range m.Content {
				if tr, ok := b.(llm.ToolResultBlock); ok {
					ids = append(ids, tr.CallID)
				}
			}
		}
		require.Len(t, ids, 2) // both slots answered, no result emitted twice
		assert.Equal(t, "c1", ids[0])
		assert.NotEqual(t, "c1", ids[1])
	})

	// an interrupt in the pop-before-claim window aborts the next turn unstreamed
	t.Run("claim_window_pends", func(t *testing.T) {
		p := &llm.ScriptedProvider{Turns: []llm.ScriptedTurn{{Events: textOnly("recovered")}}}
		catch := &resultCatcher{}
		a := newTestAgent(nil, p, catch)

		// park the agent in the window drive sits in between pop and claim
		a.mu.Lock()
		a.claimed = true
		a.mu.Unlock()

		a.Interrupt()
		a.mu.Lock()
		pended := a.interruptPending
		a.mu.Unlock()
		require.True(t, pended)

		var leadDropped, headDropped bool
		require.NoError(t, a.PromptBatch(t.Context(), []Input{
			{Before: []MessageInfo{{}}, Dropped: func() { leadDropped = true }},
			{Text: "x", Dropped: func() { headDropped = true }},
		}))
		assert.Empty(t, p.Requests()) // the provider was never reached
		assert.Equal(t, llm.StopAborted, catch.result.Stop)
		assert.True(t, leadDropped) // framing dropped with the head, none of it lands
		assert.True(t, headDropped)
		assert.Empty(t, a.state.Messages) // nothing appends for the aborted turn

		// the pend is consumed by the claim, so the next turn runs normally
		a.mu.Lock()
		pended = a.interruptPending
		a.mu.Unlock()
		assert.False(t, pended)
		require.NoError(t, a.Prompt(t.Context(), Input{Text: "y"}))
		assert.Equal(t, []string{"recovered"}, assistantTexts(a.state.Messages))
	})

	// an idle interrupt is ignored, not pended onto the next turn
	t.Run("idle_not_pended", func(t *testing.T) {
		p := &llm.ScriptedProvider{Turns: []llm.ScriptedTurn{{Events: textOnly("ok")}}}
		a := newTestAgent(nil, p, nil)

		a.Interrupt()
		a.mu.Lock()
		pended := a.interruptPending
		a.mu.Unlock()
		require.False(t, pended)

		require.NoError(t, a.Prompt(t.Context(), Input{Text: "x"}))
		assert.Equal(t, []string{"ok"}, assistantTexts(a.state.Messages))
	})

	// a steer queued behind a running turn drops with its callbacks, never landing
	t.Run("steer_dropped_once", func(t *testing.T) {
		block := make(chan struct{})
		set := &mapSet{tools: map[string]Tool{"bash": &stubTool{name: "bash", result: "ok", block: block}}}
		p := &llm.ScriptedProvider{Turns: []llm.ScriptedTurn{
			{Events: toolCallEvents("c1", "bash")},
		}}
		a := newTestAgent(nil, p, nil)
		a.opts.Tools = set

		var headDropped, headDelivered, headSettled int
		var steerDropped, steerDelivered, steerSettled int
		errCh := make(chan error, 1)
		go func() {
			errCh <- a.Prompt(t.Context(), Input{
				Text:      "head",
				Delivered: func() { headDelivered++ },
				Settled:   func() { headSettled++ },
				Dropped:   func() { headDropped++ },
			})
		}()
		require.Eventually(t, func() bool {
			return set.tools["bash"].(*stubTool).callCount() == 1
		}, defaultTimeout, pollInterval, "the tool must be executing before the interrupt")

		require.True(t, a.Steer(Input{
			Text:      "steered",
			Delivered: func() { steerDelivered++ },
			Settled:   func() { steerSettled++ },
			Dropped:   func() { steerDropped++ },
		}))
		a.Interrupt()

		require.NoError(t, <-errCh)
		assert.Equal(t, 1, steerDropped)
		assert.Zero(t, steerDelivered) // a dropped input never delivers
		assert.Zero(t, steerSettled)
		assert.Zero(t, headDropped) // the head landed, only the queued steer drops
		assert.Equal(t, 1, headDelivered)
		assert.Equal(t, 1, headSettled)
		assert.Len(t, p.Requests(), 1) // the abort never re-requests
		assert.NotContains(t, userTexts(a.state.Messages), "steered")
	})

	// a follow-up queued behind a running turn drops with its callbacks
	t.Run("follow_up_dropped_once", func(t *testing.T) {
		block := make(chan struct{})
		set := &mapSet{tools: map[string]Tool{"bash": &stubTool{name: "bash", result: "ok", block: block}}}
		p := &llm.ScriptedProvider{Turns: []llm.ScriptedTurn{
			{Events: toolCallEvents("c1", "bash")},
		}}
		a := newTestAgent(nil, p, nil)
		a.opts.Tools = set

		var dropped, delivered, settled int
		errCh := make(chan error, 1)
		go func() { errCh <- a.Prompt(t.Context(), Input{Text: "head"}) }()
		require.Eventually(t, func() bool {
			return set.tools["bash"].(*stubTool).callCount() == 1
		}, defaultTimeout, pollInterval, "the tool must be executing before the interrupt")

		require.True(t, a.FollowUp(Input{
			Text:      "next",
			Delivered: func() { delivered++ },
			Settled:   func() { settled++ },
			Dropped:   func() { dropped++ },
		}))
		a.Interrupt()

		require.NoError(t, <-errCh)
		assert.Equal(t, 1, dropped)
		assert.Zero(t, delivered)
		assert.Zero(t, settled)
		assert.Len(t, p.Requests(), 1) // the follow-up never started a turn
		assert.NotContains(t, userTexts(a.state.Messages), "next")
	})

	// a batch queued behind an active driver drops whole, each input exactly once
	t.Run("queued_batch_dropped", func(t *testing.T) {
		block := make(chan struct{})
		set := &mapSet{tools: map[string]Tool{"bash": &stubTool{name: "bash", result: "ok", block: block}}}
		p := &llm.ScriptedProvider{Turns: []llm.ScriptedTurn{
			{Events: toolCallEvents("c1", "bash")},
		}}
		a := newTestAgent(nil, p, nil)
		a.opts.Tools = set

		errCh := make(chan error, 1)
		go func() { errCh <- a.Prompt(t.Context(), Input{Text: "head"}) }()
		require.Eventually(t, func() bool {
			return set.tools["bash"].(*stubTool).callCount() == 1
		}, defaultTimeout, pollInterval, "the tool must be executing before the queueing")

		var dropped, delivered [2]int
		// behind a running turn: PromptBatch seeds and returns
		require.NoError(t, a.PromptBatch(t.Context(), []Input{
			{Text: "b0", Dropped: func() { dropped[0]++ }, Delivered: func() { delivered[0]++ }},
			{Text: "b1", Dropped: func() { dropped[1]++ }, Delivered: func() { delivered[1]++ }},
		}))
		a.Interrupt()

		require.NoError(t, <-errCh)
		assert.Equal(t, [2]int{1, 1}, dropped)
		assert.Zero(t, delivered)
		assert.Len(t, p.Requests(), 1)
		assert.NotContains(t, userTexts(a.state.Messages), "b0")
		assert.NotContains(t, userTexts(a.state.Messages), "b1")
	})

	// an interrupt during the settle window drops what an observer queued
	t.Run("settling_queue_dropped", func(t *testing.T) {
		p := &llm.ScriptedProvider{Turns: []llm.ScriptedTurn{{Events: textOnly("first")}}}
		a := newTestAgent(nil, p, nil)

		queued := make(chan struct{})
		release := make(chan struct{})
		var once sync.Once
		var accepted bool
		var dropped, delivered int
		a.opts.OnSettled = append(a.opts.OnSettled, func(context.Context) {
			once.Do(func() { // a later fire must not queue behind the interrupt
				accepted = a.Steer(Input{
					Text:      "during settle",
					Delivered: func() { delivered++ },
					Dropped:   func() { dropped++ },
				})
				close(queued)
			})
			<-release
		})

		errCh := make(chan error, 1)
		go func() { errCh <- a.Prompt(t.Context(), Input{Text: "x"}) }()
		<-queued

		a.Interrupt()
		close(release)

		require.NoError(t, <-errCh)
		assert.True(t, accepted)
		assert.Equal(t, 1, dropped)
		assert.Zero(t, delivered)
		assert.Len(t, p.Requests(), 1) // no second turn ran for the dropped steer
		assert.NotContains(t, userTexts(a.state.Messages), "during settle")
	})

	// a held prompt and a queued steer drop through their own paths, each once
	t.Run("held_prompt_and_steer_once", func(t *testing.T) {
		entered := make(chan struct{})
		release := make(chan struct{})
		p := &llm.ScriptedProvider{Turns: []llm.ScriptedTurn{{Events: textOnly("late")}}}
		a := newTestAgent(nil, p, nil)
		a.opts.AwaitInput = func(context.Context) {
			close(entered)
			<-release
		}

		var headDropped, headDelivered, steerDropped, steerDelivered int
		errCh := make(chan error, 1)
		go func() {
			errCh <- a.Prompt(t.Context(), Input{
				Text:      "head",
				Delivered: func() { headDelivered++ },
				Dropped:   func() { headDropped++ },
			})
		}()
		<-entered

		require.True(t, a.Steer(Input{
			Text:      "queued",
			Delivered: func() { steerDelivered++ },
			Dropped:   func() { steerDropped++ },
		}))
		a.Interrupt()
		close(release)

		require.NoError(t, <-errCh)
		assert.Equal(t, 1, headDropped) // the held prompt drops at its boundary
		assert.Zero(t, headDelivered)
		assert.Equal(t, 1, steerDropped) // the queued steer drops in Interrupt
		assert.Zero(t, steerDelivered)
		assert.Empty(t, p.Requests()) // the provider was never reached
		assert.Empty(t, a.state.Messages)
	})
}
