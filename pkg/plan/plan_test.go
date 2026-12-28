package plan

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestControllerStart(t *testing.T) {
	t.Parallel()

	t.Run("applies_planning_scope", func(t *testing.T) {
		c, f := started(t)
		assert.Equal(t, PhasePlanning, c.phase)
		assert.False(t, c.Parked())
		assert.Empty(t, c.Focus()) // planning uses the unguided summary
		assert.Equal(t, plannerModel, c.planner)
		assert.Equal(t, implementorModel, c.implementor)
		assert.Equal(t, []string{"read", "grep", "find", "ls", "bash", "git_status",
			"git_log", "git_show", "git_diff", "agent_start",
			AskUserTool, DevImplementTool}, f.lastTools())
		assert.Len(t, f.added, 4)
		// planning stays on the current branch, but must run on the planner model
		require.Len(t, f.forks, 1)
		assert.Equal(t, "trunk-tip", f.forks[0].head)
		assert.Equal(t, plannerModel, f.forks[0].model)
	})

	t.Run("prefills_editor", func(t *testing.T) {
		f := newFakeHost()
		c := New(f.host())
		require.Empty(t, c.Start(t.Context(), "add a flag"))
		assert.Equal(t, []string{"add a flag"}, f.inputs)
	})

	t.Run("cancelled_pick_does_nothing", func(t *testing.T) {
		f := newFakeHost()
		f.pickOK = false
		c := New(f.host())
		assert.Equal(t, "cancelled", c.Start(t.Context(), ""))
		assert.False(t, c.Active())
		assert.Empty(t, f.toolSets)
	})

	t.Run("refuses_while_running", func(t *testing.T) {
		f := newFakeHost()
		f.running = true
		c := New(f.host())
		assert.Contains(t, c.Start(t.Context(), ""), "turn is running")
	})

	t.Run("refuses_when_active", func(t *testing.T) {
		c, _ := started(t)
		assert.Contains(t, c.Start(t.Context(), ""), "already running")
	})

	// planning runs on the branch it is already on, so the fork in place is
	// reported rather than fatal
	t.Run("failed_fork_still_plans", func(t *testing.T) {
		f := newFakeHost()
		f.forkErr = assert.AnError
		c := New(f.host())
		require.Empty(t, c.Start(t.Context(), ""))
		assert.Equal(t, PhasePlanning, c.phase)
		assert.Equal(t, plannerModel, c.planner)
		assert.Len(t, f.toolSets, 1) // the planning scope still applies
		assert.Contains(t, f.notices[len(f.notices)-2], "could not complete the branch switch")
	})

	t.Run("captures_tool_set", func(t *testing.T) {
		c, _ := started(t)
		assert.True(t, c.toolsCaptured)
		assert.Equal(t, []string{"read", "write", "edit", "bash"}, c.savedTools)
	})

	t.Run("unwired_tool_names_capture_nothing", func(t *testing.T) {
		h := newFakeHost().host()
		h.ToolNames = nil
		c := New(h)
		require.Empty(t, c.Start(t.Context(), ""))
		assert.False(t, c.toolsCaptured)
		assert.Nil(t, c.savedTools)
	})

	t.Run("restart_resets_stale_capture", func(t *testing.T) {
		c, f := started(t)
		c.Stop()

		h := f.host()
		h.ToolNames = nil // the second run cannot capture
		c.h = h
		require.Empty(t, c.Start(t.Context(), ""))
		assert.False(t, c.toolsCaptured)
		assert.Nil(t, c.savedTools) // the first run's set does not linger
	})
}

func TestControllerStop(t *testing.T) {
	t.Parallel()

	t.Run("idle_restores_scope", func(t *testing.T) {
		c, f := started(t)
		c.Stop()
		assert.Equal(t, PhaseDone, c.phase)
		assert.Equal(t, []string{"read", "write", "edit", "bash"}, f.lastTools())
		assert.Equal(t, 1, f.dropped)
		assert.Empty(t, c.Status())
	})

	t.Run("running_aborts_first", func(t *testing.T) {
		c, f := started(t)
		f.mu.Lock()
		f.running = true
		f.mu.Unlock()

		c.Stop()
		assert.Equal(t, 1, f.aborted)
		assert.Equal(t, PhasePlanning, c.phase) // the turn boundary completes it

		f.mu.Lock()
		f.running = false
		f.mu.Unlock()
		_, ok := c.Advance(t.Context(), done())
		assert.False(t, ok)
		assert.Equal(t, PhaseDone, c.phase)
	})

	t.Run("idle_controller_notifies", func(t *testing.T) {
		f := newFakeHost()
		c := New(f.host())
		c.Stop()
		assert.Contains(t, f.notices, "no plan workflow is running")
	})

	// the restore is reported, not fatal: scope and tools still restore
	t.Run("failed_fork_still_restores", func(t *testing.T) {
		c, f := started(t)
		handOff(t, c, "the plan")
		f.mu.Lock()
		f.forkErr = assert.AnError
		f.mu.Unlock()

		c.Stop()
		assert.Equal(t, PhaseDone, c.phase)
		assert.Equal(t, []string{"read", "write", "edit", "bash"}, f.lastTools())
		assert.Equal(t, 1, f.dropped)
		assert.Contains(t, f.notices[len(f.notices)-2], "could not complete the branch switch")
	})

	t.Run("review_stop_targets_live_head", func(t *testing.T) {
		c, f := started(t)
		handOff(t, c, "the plan")
		submitPlan(t, c, "the plan")

		_, ok := c.Advance(t.Context(), done()) // round-1 review forks the plan tip
		require.True(t, ok)

		// one revision later the recorded tip trails the newest review round
		require.True(t, call(t, c, DevReviseTool, `{"instructions":"round 2"}`).EndTurn)
		_, ok = c.Advance(t.Context(), done()) // re-enters implementation on a fresh root
		require.True(t, ok)
		stale := c.reviewTip
		require.NotEmpty(t, stale)

		_, ok = c.Advance(t.Context(), done()) // round-2 implementation ends, review re-forks
		require.True(t, ok)

		f.mu.Lock()
		live := f.head
		f.mu.Unlock()

		c.Stop() // reviewing ends on its live branch, not either recorded tip
		last := f.forks[len(f.forks)-1]
		assert.Equal(t, live, last.head)
		assert.NotEqual(t, c.planTip, last.head) // the round-1 fork point must not be reused
		assert.NotEqual(t, stale, last.head)     // nor the pre-revision review tip
		assert.Equal(t, implementorModel, last.model)
	})

	t.Run("gate_stop_returns_plan_tip", func(t *testing.T) {
		c, f := started(t)
		handOff(t, c, "the plan")

		c.Stop()
		last := f.forks[len(f.forks)-1]
		assert.Equal(t, c.planTip, last.head) // a parked gate is pre-implementation
	})

	t.Run("empty_capture_restored", func(t *testing.T) {
		c, f := started(t)
		handOff(t, c, "the plan")
		submitPlan(t, c, "the plan")
		_, ok := c.Advance(t.Context(), done())
		require.True(t, ok)

		c.savedTools, c.toolsCaptured = []string{}, true // every tool was off at /plan
		require.True(t, call(t, c, DevCompleteTool, `{}`).EndTurn)
		_, ok = c.Advance(t.Context(), done())
		require.False(t, ok)

		assert.Empty(t, f.lastTools()) // the captured empty set restores verbatim
	})

	t.Run("no_capture_skipped", func(t *testing.T) {
		c, f := started(t)
		handOff(t, c, "the plan")
		submitPlan(t, c, "the plan")
		_, ok := c.Advance(t.Context(), done())
		require.True(t, ok)

		c.savedTools, c.toolsCaptured = nil, false // ToolNames was never wired
		require.True(t, call(t, c, DevCompleteTool, `{}`).EndTurn)
		_, ok = c.Advance(t.Context(), done())
		require.False(t, ok)

		assert.NotEmpty(t, f.lastTools()) // applying nothing would disable every tool
	})
}

func TestControllerToolsFor(t *testing.T) {
	t.Parallel()

	c, _ := started(t)
	impl := c.toolsFor(PhaseImplementing)
	assert.Equal(t, []string{"read", "write", "edit", "bash", DevReviewTool}, impl)

	c.savedTools = nil // a workflow started without a readable tool set
	assert.Equal(t, []string{"read", "write", "edit", "bash", DevReviewTool},
		c.toolsFor(PhaseImplementing))
	c.savedTools = []string{"read", "write", "edit", "bash"}

	review := c.toolsFor(PhaseReviewing)
	assert.Contains(t, review, DevReviseTool)
	assert.Contains(t, review, DevCompleteTool)
	assert.NotContains(t, review, "write") // read-only by construction
	assert.NotContains(t, review, "edit")
	assert.NotContains(t, review, DevImplementTool)
}

func TestControllerStatus(t *testing.T) {
	t.Parallel()

	f := newFakeHost()
	c := New(f.host())

	t.Run("wired_publishes_segments", func(t *testing.T) {
		assert.Empty(t, c.Status())

		require.Empty(t, c.Start(t.Context(), ""))
		assert.Contains(t, c.Status(), "phase=planning")
		assert.Contains(t, c.Status(), "round=1/4")
		assert.Contains(t, f.statuses, "plan: planning (r1/4)")
	})

	t.Run("nil_callback_no_panic", func(t *testing.T) {
		h := newFakeHost().host()
		h.Status = nil
		c := New(h)

		require.Empty(t, c.Start(t.Context(), "")) // the first transition publishes planning
		assert.Equal(t, PhasePlanning, c.phase)

		handOff(t, c, "the plan") // awaiting-plan gate
		submitPlan(t, c, "the plan")
		_, ok := c.Advance(t.Context(), done())
		require.True(t, ok)
		assert.Equal(t, PhaseReviewing, c.phase)

		c.Stop() // the idle/done branch clears the segment
		assert.Equal(t, PhaseDone, c.phase)
	})
}
