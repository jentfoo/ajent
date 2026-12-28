package plan

import (
	"context"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jentfoo/ajent/llm"
	"github.com/jentfoo/ajent/pkg/agent"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// handOff drives planning through dev_implement to the awaiting-plan gate.
func handOff(t *testing.T, c *Controller, plan string) {
	t.Helper()

	require.True(t, call(t, c, DevImplementTool, `{"plan":`+quote(plan)+`}`).EndTurn)
	in, ok := c.Advance(t.Context(), done())
	require.False(t, ok) // the gate starts no turn
	require.Empty(t, in.Text)
}

// submitPlan puts the (possibly edited) plan through the pump seam.
func submitPlan(t *testing.T, c *Controller, text string) agent.Input {
	t.Helper()

	in, verdict := c.BeforePrompt(t.Context(), agent.Input{Text: text})
	require.Equal(t, PromptTaken, verdict)
	return in
}

func quote(s string) string { return `"` + strings.ReplaceAll(s, `"`, `\"`) + `"` }

func TestControllerBeforePrompt(t *testing.T) {
	t.Parallel()

	t.Run("first_goal_gains_contract", func(t *testing.T) {
		c, _ := started(t)
		in, verdict := c.BeforePrompt(t.Context(), agent.Input{Text: "add a flag"})
		require.Equal(t, PromptTaken, verdict)
		assert.Equal(t, "add a flag", in.Text) // the echoed line is untouched
		require.Len(t, in.Blocks, 1)
		assert.Contains(t, in.Blocks[0].(llm.TextBlock).Text, "planning, not implementing")
	})

	t.Run("later_goals_pass_through", func(t *testing.T) {
		c, _ := started(t)
		_, verdict := c.BeforePrompt(t.Context(), agent.Input{Text: "add a flag"})
		require.Equal(t, PromptTaken, verdict)
		_, verdict = c.BeforePrompt(t.Context(), agent.Input{Text: "also this"})
		assert.Equal(t, PromptPasses, verdict)
	})

	t.Run("injected_input_passes_through", func(t *testing.T) {
		c, _ := started(t)
		_, verdict := c.BeforePrompt(t.Context(), agent.Input{Text: "argv prompt", Injected: true})
		assert.Equal(t, PromptPasses, verdict)
	})

	t.Run("edited_plan_becomes_kickoff", func(t *testing.T) {
		c, f := started(t)
		handOff(t, c, "draft plan")
		in := submitPlan(t, c, "edited plan")

		assert.Equal(t, PhaseImplementing, c.phase)
		assert.Contains(t, in.Text, "<plan>\nedited plan\n</plan>")
		assert.NotContains(t, in.Text, "draft plan")
		require.NotEmpty(t, f.forks)
		last := f.forks[len(f.forks)-1]
		assert.Empty(t, last.head) // a brand-new root
		assert.Equal(t, implementorModel, last.model)
	})

	// flushed staging would otherwise pin itself ahead of the kickoff
	t.Run("kickoff_drops_flushed_context", func(t *testing.T) {
		c, _ := started(t)
		handOff(t, c, "draft plan")
		in, verdict := c.BeforePrompt(t.Context(), agent.Input{
			Text:   "edited plan",
			Blocks: llm.BlockList{llm.ImageBlock{MediaType: "image/png", Data: []byte("img")}},
			Before: []agent.MessageInfo{{Message: llm.Text(llm.RoleUser, "User Ran: make test")}},
			After:  func(context.Context) []llm.Message { return []llm.Message{llm.Text(llm.RoleUser, "read pair")} },
		})
		require.Equal(t, PromptTaken, verdict)

		assert.Equal(t, PhaseImplementing, c.phase)
		assert.Contains(t, in.Text, "<plan>\nedited plan\n</plan>")
		assert.Empty(t, in.Before) // staged results never reach the new root
		assert.Empty(t, in.Blocks)
		assert.Nil(t, in.After)     // planned reads never land behind the kickoff
		assert.True(t, in.Prepared) // workflow text, the expansion seam skips it
	})

	t.Run("injected_input_never_approves", func(t *testing.T) {
		c, _ := started(t)
		handOff(t, c, "draft plan")
		_, verdict := c.BeforePrompt(t.Context(), agent.Input{Text: "staged flush", Injected: true})

		assert.Equal(t, PromptPasses, verdict) // the gate is untouched, nothing becomes approved
		assert.Equal(t, PhaseAwaitingPlan, c.phase)
		assert.Empty(t, c.approvedPlan)
	})

	// the gate is the hand-off, so a failed switch leaves it standing: nothing
	// approved, no scope change, the text back in the editor for a resubmit
	t.Run("failed_fork_keeps_gate", func(t *testing.T) {
		c, f := started(t)
		handOff(t, c, "the plan")
		before := len(f.toolSets)
		f.mu.Lock()
		f.forkErr = assert.AnError
		f.mu.Unlock()

		in, verdict := c.BeforePrompt(t.Context(), agent.Input{Text: "edited plan"})
		assert.Equal(t, PromptRecovered, verdict) // the text is back in the editor, the pump drops it
		assert.Equal(t, agent.Input{Text: "edited plan"}, in)
		assert.Equal(t, PhaseAwaitingPlan, c.phase)
		assert.Empty(t, c.approvedPlan)
		assert.Equal(t, "the plan", c.draftPlan)
		assert.Equal(t, []string{"the plan", "edited plan"}, f.inputs)
		assert.Len(t, f.toolSets, before)
		assert.Contains(t, f.notices[len(f.notices)-1], assert.AnError.Error())
	})

	t.Run("resubmit_after_fork_failure", func(t *testing.T) {
		c, f := started(t)
		handOff(t, c, "the plan")
		f.mu.Lock()
		f.forkErr = assert.AnError
		f.mu.Unlock()
		_, verdict := c.BeforePrompt(t.Context(), agent.Input{Text: "the plan"})
		assert.Equal(t, PromptRecovered, verdict)

		f.mu.Lock()
		f.forkErr = nil
		f.mu.Unlock()
		in := submitPlan(t, c, "the plan")

		assert.Equal(t, PhaseImplementing, c.phase)
		assert.Contains(t, in.Text, "<plan>\nthe plan\n</plan>")
		assert.Equal(t, implementorModel, f.forks[len(f.forks)-1].model)
	})

	// without a reset the next error re-pauses with zero attempts left
	t.Run("hand_continue_resets_retries", func(t *testing.T) {
		c, _ := started(t)
		handOff(t, c, "the plan")
		submitPlan(t, c, "the plan")

		failed := agent.TurnResult{Stop: llm.StopError, Err: assert.AnError}
		for i := 0; i < maxExecRetries; i++ {
			in, ok := c.Advance(t.Context(), failed)
			require.True(t, ok) // the retries the budget allows
			assert.Contains(t, in.Text, "Continue the implementation")
		}
		_, ok := c.Advance(t.Context(), failed)
		require.False(t, ok) // budget spent: paused in place

		_, verdict := c.BeforePrompt(t.Context(), agent.Input{Text: "keep going"})
		assert.Equal(t, PromptPasses, verdict) // the input passes through untouched
		for i := 0; i < maxExecRetries; i++ {
			in, ok := c.Advance(t.Context(), failed)
			require.True(t, ok) // a fresh budget retries instead of re-pausing
			assert.Contains(t, in.Text, "Continue the implementation")
		}
	})

	// injected input is not hand continuation, so it leaves the budget alone
	t.Run("injected_submit_keeps_budget", func(t *testing.T) {
		c, f := started(t)
		handOff(t, c, "the plan")
		submitPlan(t, c, "the plan")

		failed := agent.TurnResult{Stop: llm.StopError, Err: assert.AnError}
		_, ok := c.Advance(t.Context(), failed)
		require.True(t, ok) // one retry spent

		_, verdict := c.BeforePrompt(t.Context(), agent.Input{Text: "staged flush", Injected: true})
		assert.Equal(t, PromptPasses, verdict)

		_, ok = c.Advance(t.Context(), failed)
		require.True(t, ok) // the second error still retries rather than pausing
		assert.Contains(t, f.notices[len(f.notices)-1], "(2/3)")
	})

	t.Run("idle_controller_passes_through", func(t *testing.T) {
		c := New(newFakeHost().host())
		_, verdict := c.BeforePrompt(t.Context(), agent.Input{Text: "hi"})
		assert.Equal(t, PromptPasses, verdict)
	})
}

// stalled drives the workflow to a review that ended with no verdict and holds
// its dialog open. release lets the answer land and waits for Advance to return.
func stalled(t *testing.T) (c *Controller, f *fakeHost, release func()) {
	t.Helper()

	c, f = started(t)
	gate := make(chan struct{})
	f.mu.Lock()
	f.askGate, f.askOpened = gate, make(chan struct{}, 1)
	f.mu.Unlock()
	handOff(t, c, "the plan")
	submitPlan(t, c, "the plan")
	_, ok := c.Advance(t.Context(), done())
	require.True(t, ok)

	advanced := make(chan struct{})
	go func() {
		defer close(advanced)
		c.Advance(t.Context(), done()) // the review ended with no verdict
	}()
	<-f.askOpened

	var once sync.Once
	release = func() {
		once.Do(func() {
			close(gate)
			<-advanced
		})
	}
	t.Cleanup(release)
	return c, f, release
}

// within fails the test when fn does not return before a generous bound, for
// calls that must not block behind the open dialog.
func within(t *testing.T, fn func()) {
	t.Helper()

	returned := make(chan struct{})
	go func() {
		defer close(returned)
		fn()
	}()
	select {
	case <-returned:
	case <-time.After(2 * time.Second):
		t.Fatal("call blocked behind the open dialog")
	}
}

func TestControllerStalledReviewer(t *testing.T) {
	t.Parallel()

	// the dialog holds the drain but not the lock: a gate query and a stop answer
	// while it is open, and the stop restores scope at once
	t.Run("open_dialog_blocks_nothing", func(t *testing.T) {
		c, f, release := stalled(t)
		var parked bool
		var status string
		within(t, func() { parked = c.Parked() })
		within(t, func() { status = c.Status() })
		assert.False(t, parked)                       // reviewing, not the plan gate
		assert.Contains(t, status, "phase=reviewing") // and still observable

		within(t, c.Stop)
		assert.Equal(t, PhaseDone, c.phase)
		assert.Equal(t, []string{"read", "write", "edit", "bash"}, f.lastTools())
		assert.Equal(t, 1, f.dropped)

		release() // the late "Request revisions" changes nothing
		assert.Equal(t, PhaseDone, c.phase)
		assert.Equal(t, 1, f.dropped)
	})

	// a stop that found a turn running defers its restore to the boundary, which
	// for an open dialog is the dialog's return
	t.Run("deferred_stop_completes_on_return", func(t *testing.T) {
		c, f, release := stalled(t)
		f.mu.Lock()
		f.askIndex = 1 // "Accept and finish" lands after the stop
		f.running = true
		f.mu.Unlock()
		within(t, c.Stop)
		assert.Equal(t, 1, f.aborted)
		assert.Equal(t, PhaseReviewing, c.phase) // the boundary completes it

		release()
		assert.Equal(t, PhaseDone, c.phase)
		assert.Equal(t, []string{"read", "write", "edit", "bash"}, f.lastTools())
		assert.Equal(t, 1, f.dropped)
		assert.Contains(t, f.notices[len(f.notices)-1], "stopped")
	})

	// the answer lands after the stop already restored: nothing applies twice
	t.Run("late_answer_is_moot", func(t *testing.T) {
		c, f, release := stalled(t)
		f.mu.Lock()
		f.askIndex = 1 // "Accept and finish"
		f.mu.Unlock()
		within(t, c.Stop)
		f.mu.Lock()
		forks, notices := len(f.forks), len(f.notices)
		f.mu.Unlock()

		release()
		assert.Equal(t, PhaseDone, c.phase)
		assert.Equal(t, 1, f.dropped)
		assert.Len(t, f.forks, forks)     // no second restore
		assert.Len(t, f.notices, notices) // and no completion on top of the stop
	})

	// Esc or a failed dialog pauses in place like a nil Ask
	t.Run("dismissed_dialog_pauses", func(t *testing.T) {
		c, f, release := stalled(t)
		f.mu.Lock()
		f.askIndex = 1
		f.askErr = assert.AnError
		f.mu.Unlock()

		release()
		assert.Equal(t, PhaseReviewing, c.phase)
		assert.Equal(t, 0, f.dropped)
	})
}

func TestControllerAdvance(t *testing.T) {
	t.Parallel()

	t.Run("plan_fills_editor_only", func(t *testing.T) {
		c, f := started(t)
		before := len(f.forks)
		handOff(t, c, "the plan")
		assert.Equal(t, PhaseAwaitingPlan, c.phase)
		assert.True(t, c.Parked())
		assert.Contains(t, f.inputs, "the plan")
		assert.Len(t, f.forks, before) // nothing branches until the user submits
	})

	t.Run("planner_question_stays", func(t *testing.T) {
		c, _ := started(t)
		_, ok := c.Advance(t.Context(), done())
		assert.False(t, ok)
		assert.Equal(t, PhasePlanning, c.phase) // no transition was recorded
	})

	t.Run("implementor_stop_starts_review", func(t *testing.T) {
		c, f := started(t)
		handOff(t, c, "the plan")
		submitPlan(t, c, "the plan")
		assert.Equal(t, implementFocus, c.Focus())

		in, ok := c.Advance(t.Context(), done())
		require.True(t, ok)
		assert.Equal(t, PhaseReviewing, c.phase)
		assert.Equal(t, reviewFocus, c.Focus())
		assert.True(t, in.Prepared) // quoted @ paths stay literal for the reviewer
		assert.Contains(t, in.Text, "<plan>\nthe plan\n</plan>")
		assert.Contains(t, in.Text, "M main.go")
		last := f.forks[len(f.forks)-1]
		assert.Equal(t, c.planTip, last.head) // review round 1 forks the plan tip
		assert.Equal(t, plannerModel, last.model)
	})

	// the reviewer has no other transcript to learn from
	t.Run("unreported_round_falls_back", func(t *testing.T) {
		c, f := started(t)
		f.mu.Lock()
		f.messages = []llm.Message{llm.Text(llm.RoleAssistant, "wrote the flag and its test")}
		f.mu.Unlock()
		handOff(t, c, "the plan")
		submitPlan(t, c, "the plan")

		in, ok := c.Advance(t.Context(), done())
		require.True(t, ok)
		assert.Contains(t, in.Text, "<implementation_summary>")
		assert.Contains(t, in.Text, "wrote the flag and its test")
	})

	t.Run("reported_summary_wins", func(t *testing.T) {
		c, f := started(t)
		f.mu.Lock()
		f.messages = []llm.Message{llm.Text(llm.RoleAssistant, "trailing chatter")}
		f.mu.Unlock()
		handOff(t, c, "the plan")
		submitPlan(t, c, "the plan")
		require.True(t, call(t, c, DevReviewTool, `{"summary":"added the flag"}`).EndTurn)

		in, ok := c.Advance(t.Context(), done())
		require.True(t, ok)
		assert.Contains(t, in.Text, "added the flag")
		assert.NotContains(t, in.Text, "trailing chatter")
	})

	t.Run("complete_restores_scope", func(t *testing.T) {
		c, f := started(t)
		handOff(t, c, "the plan")
		submitPlan(t, c, "the plan")
		_, ok := c.Advance(t.Context(), done())
		require.True(t, ok)
		require.True(t, call(t, c, DevCompleteTool, `{}`).EndTurn)

		_, ok = c.Advance(t.Context(), done())
		assert.False(t, ok)
		assert.Equal(t, PhaseDone, c.phase)
		assert.Equal(t, []string{"read", "write", "edit", "bash"}, f.lastTools())
		assert.Equal(t, 1, f.dropped)
	})

	t.Run("revise_opens_new_root", func(t *testing.T) {
		c, f := started(t)
		handOff(t, c, "the plan")
		submitPlan(t, c, "the plan")
		_, ok := c.Advance(t.Context(), done())
		require.True(t, ok)
		require.True(t, call(t, c, DevReviseTool, `{"instructions":"handle the empty case"}`).EndTurn)

		in, ok := c.Advance(t.Context(), done())
		require.True(t, ok)
		assert.Equal(t, PhaseImplementing, c.phase)
		assert.True(t, in.Prepared) // instructions quote paths as pointers
		assert.Contains(t, in.Text, "handle the empty case")
		assert.Contains(t, in.Text, "<plan>\nthe plan\n</plan>")
		assert.Empty(t, f.forks[len(f.forks)-1].head)

		// the next review continues the review branch rather than the plan tip
		_, ok = c.Advance(t.Context(), done())
		require.True(t, ok)
		assert.Equal(t, c.reviewTip, f.forks[len(f.forks)-1].head)
	})

	t.Run("aborted_turn_stops", func(t *testing.T) {
		c, f := started(t)
		_, ok := c.Advance(t.Context(), agent.TurnResult{Stop: llm.StopAborted})
		assert.False(t, ok)
		assert.Equal(t, PhaseDone, c.phase)
		assert.Equal(t, []string{"read", "write", "edit", "bash"}, f.lastTools())
	})

	t.Run("implementor_error_retries", func(t *testing.T) {
		c, _ := started(t)
		handOff(t, c, "the plan")
		submitPlan(t, c, "the plan")

		failed := agent.TurnResult{Stop: llm.StopError, Err: assert.AnError}
		for i := 1; i <= maxExecRetries; i++ {
			in, ok := c.Advance(t.Context(), failed)
			require.True(t, ok)
			assert.Contains(t, in.Text, "Continue the implementation")
			assert.Equal(t, PhaseImplementing, c.phase)
		}
		_, ok := c.Advance(t.Context(), failed)
		assert.False(t, ok)
		assert.Equal(t, PhaseImplementing, c.phase) // paused in place, not advanced
	})

	// reviewing a truncated round would judge work that never finished
	t.Run("truncated_turn_retries", func(t *testing.T) {
		c, _ := started(t)
		handOff(t, c, "the plan")
		submitPlan(t, c, "the plan")

		in, ok := c.Advance(t.Context(), agent.TurnResult{Stop: llm.StopMaxTokens})
		require.True(t, ok)
		assert.Contains(t, in.Text, "Continue the implementation")
		assert.True(t, in.Prepared)
		assert.Equal(t, PhaseImplementing, c.phase)
	})

	// the review branch is the point of the transition: a failed switch pauses in
	// implementing rather than reviewing the wrong context, report intact
	t.Run("failed_fork_keeps_implementing", func(t *testing.T) {
		c, f := started(t)
		handOff(t, c, "the plan")
		submitPlan(t, c, "the plan")
		require.True(t, call(t, c, DevReviewTool, `{"summary":"added the flag"}`).EndTurn)
		before := len(f.toolSets)
		f.mu.Lock()
		f.forkErr = assert.AnError
		f.mu.Unlock()

		_, ok := c.Advance(t.Context(), done())
		assert.False(t, ok) // no kickoff
		assert.Equal(t, PhaseImplementing, c.phase)
		assert.Len(t, f.toolSets, before)
		assert.Contains(t, f.notices[len(f.notices)-1], assert.AnError.Error())
		assert.Contains(t, f.notices[len(f.notices)-1], "paused in place")

		f.mu.Lock()
		f.forkErr = nil
		f.mu.Unlock()
		in, ok := c.Advance(t.Context(), done()) // the next clean boundary retries
		require.True(t, ok)
		assert.Equal(t, PhaseReviewing, c.phase)
		assert.Contains(t, in.Text, "added the flag")
	})

	// a failed round fork spends no revision round and stays reviewing
	t.Run("failed_fork_keeps_reviewing", func(t *testing.T) {
		c, f := started(t)
		handOff(t, c, "the plan")
		submitPlan(t, c, "the plan")
		_, ok := c.Advance(t.Context(), done())
		require.True(t, ok)
		f.mu.Lock()
		f.forkErr = assert.AnError
		f.mu.Unlock()

		require.True(t, call(t, c, DevReviseTool, `{"instructions":"handle the empty case"}`).EndTurn)
		_, ok = c.Advance(t.Context(), done())
		assert.False(t, ok)
		assert.Equal(t, PhaseReviewing, c.phase)
		assert.Equal(t, 1, c.round())

		f.mu.Lock()
		f.forkErr = nil
		f.mu.Unlock()
		require.True(t, call(t, c, DevReviseTool, `{"instructions":"handle the empty case"}`).EndTurn)
		in, ok := c.Advance(t.Context(), done()) // the reviewer asks again
		require.True(t, ok)
		assert.Equal(t, PhaseImplementing, c.phase)
		assert.Equal(t, 2, c.round())
		assert.Contains(t, in.Text, "handle the empty case")
	})

	t.Run("revision_cap_reports", func(t *testing.T) {
		c, f := started(t)
		handOff(t, c, "the plan")
		submitPlan(t, c, "the plan")
		for i := 0; i < maxRevisions; i++ {
			_, ok := c.Advance(t.Context(), done()) // implementation -> review
			require.True(t, ok)
			require.True(t, call(t, c, DevReviseTool, `{"instructions":"round `+strconv.Itoa(i)+`"}`).EndTurn)
			if _, ok = c.Advance(t.Context(), done()); !ok {
				break
			}
		}
		assert.Equal(t, PhaseDone, c.phase)
		require.NotEmpty(t, f.notices) // the cap is reported, not silently dropped
		assert.Contains(t, f.notices[len(f.notices)-1], "revision limit")
	})

	t.Run("stalled_reviewer_decides", func(t *testing.T) {
		for _, tc := range []struct {
			askIndex  int
			wantPhase Phase
		}{
			{1, PhaseDone},      // "Accept and finish"
			{2, PhaseReviewing}, // "Keep reviewing"
		} {
			c, f := started(t)
			f.askIndex = tc.askIndex
			handOff(t, c, "the plan")
			submitPlan(t, c, "the plan")
			_, ok := c.Advance(t.Context(), done())
			require.True(t, ok)

			_, ok = c.Advance(t.Context(), done()) // review ended with no verdict
			assert.False(t, ok)
			assert.Equal(t, tc.wantPhase, c.phase)
		}
	})

	// nil Ask is documented valid on Host; the stall pauses in place
	t.Run("stalled_reviewer_nil_ask", func(t *testing.T) {
		f := newFakeHost()
		h := f.host()
		h.Ask = nil
		c := New(h)
		require.Empty(t, c.Start(t.Context(), ""))
		handOff(t, c, "the plan")
		submitPlan(t, c, "the plan")
		_, ok := c.Advance(t.Context(), done())
		require.True(t, ok)

		_, ok = c.Advance(t.Context(), done()) // review ended with no verdict
		assert.False(t, ok)
		assert.Equal(t, PhaseReviewing, c.phase) // paused in place, not stopped
		assert.Contains(t, f.notices[len(f.notices)-1], "without a verdict")
	})
}
