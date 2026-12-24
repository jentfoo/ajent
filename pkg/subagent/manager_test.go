package subagent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jentfoo/ajent/llm"
	"github.com/jentfoo/ajent/pkg/agent"
	"github.com/jentfoo/ajent/pkg/tokens"
)

// wired fills the wiring-time inputs production always supplies: callbacks,
// the parent tool source and a job root tied to tb's lifetime. A test overrides
// only what it exercises on the returned struct.
func wired(tb testing.TB, base Options) Options {
	tb.Helper()

	if base.Model == nil {
		base.Model = func() llm.Model { return llm.Model{} }
	}
	if base.Reasoning == nil {
		base.Reasoning = func() llm.ReasoningConfig { return llm.ReasoningConfig{} }
	}
	if base.Parent == nil {
		base.Parent = func() *tokens.Accounting { return tokens.New(llm.Model{}, 0) }
	}
	if base.Notice == nil {
		base.Notice = func(string) {}
	}
	if base.Deliver == nil {
		base.Deliver = func(agent.Input) bool { return false }
	}
	if base.Tools == nil {
		base.Tools = &fakeSource{}
	}
	if base.Root == nil {
		base.Root = tb.Context()
	}
	return base
}

func TestJob(t *testing.T) {
	t.Parallel()

	t.Run("completes", func(t *testing.T) {
		p, _ := scripted([]llm.ScriptedTurn{
			{Events: summaryTurn("found it at pkg/a.go:12", llm.Usage{Input: 100, Output: 20})},
		})
		m := New(wired(t, Options{
			Provider: p,
			Model:    func() llm.Model { return llm.Model{ID: "child", ContextWindow: 8000} },
			Tools: &fakeSource{tools: []agent.Tool{
				&fakeTool{name: "read"}, roTool("grep")},
			},
		}))
		t.Cleanup(m.Close)

		id := m.start("find the bug", "", "")
		j, ok, _ := m.poll(t.Context(), id)
		require.True(t, ok)
		assert.Equal(t, StatusDone, j.Status)
		assert.Contains(t, j.Summary, "pkg/a.go:12")
	})

	t.Run("errors", func(t *testing.T) {
		p, _ := scripted([]llm.ScriptedTurn{{Err: errors.New("provider exploded")}})
		m := New(wired(t, Options{Provider: p}))
		t.Cleanup(m.Close)

		id := m.start("boom", "", "")
		j, ok, _ := m.poll(t.Context(), id)
		require.True(t, ok)
		assert.Equal(t, StatusError, j.Status)
		require.Error(t, j.Err)
	})

	t.Run("aborted_by_stop", func(t *testing.T) {
		m := New(wired(t, Options{Provider: func(llm.Model) (llm.Provider, error) { return &blockingProvider{}, nil }}))
		t.Cleanup(m.Close)

		id := m.start("long", "", "")
		require.NoError(t, m.Stop(id))
		j, ok, _ := m.poll(t.Context(), id)
		require.True(t, ok)
		assert.Equal(t, StatusAborted, j.Status)
	})
}

func TestCompletionNotification(t *testing.T) {
	t.Parallel()

	// a finished job reaches the user and the model when nobody is polling for it
	t.Run("notifies_at_completion_steers_at_boundary", func(t *testing.T) {
		c := newCapture()
		p, _ := scripted([]llm.ScriptedTurn{{Events: summaryTurn("s", llm.Usage{})}})
		m := New(wired(t, Options{
			Provider: p,
			Notice:   func(s string) { c.mu.Lock(); c.notices = append(c.notices, s); c.mu.Unlock() },
		}))
		t.Cleanup(m.Close)

		id := m.start("x", "", "")
		require.Eventually(t, func() bool { return c.noticeCount() == 1 }, 2*time.Second, 5*time.Millisecond)
		assert.Equal(t, []string{"Sub-agent " + id + " completed"}, c.noticeTexts())

		ins := m.Boundary() // the step boundary pulls the batched completion input
		require.Len(t, ins, 1)
		assert.Contains(t, ins[0].Text, id)
		assert.Equal(t, ins[0].Text, ins[0].Echo) // echoed live where the notice lands
		ins[0].Delivered()                        // simulate the message landing
		m.mu.Lock()
		assert.Empty(t, m.pending)
		m.mu.Unlock()
	})

	t.Run("suppressed_when_polling", func(t *testing.T) {
		c := newCapture()
		g := &gatedProvider{} // completion held until the poller is registered
		m := New(wired(t, Options{
			Provider: func(llm.Model) (llm.Provider, error) { return g, nil },
			Notice:   func(s string) { c.mu.Lock(); c.notices = append(c.notices, s); c.mu.Unlock() },
		}))
		t.Cleanup(m.Close)

		id := m.start("x", "", "")
		type pollRes struct {
			j  Job
			ok bool
		}
		res := make(chan pollRes, 1)
		go func() { // register the poller before the job can finish
			j, ok, _ := m.poll(t.Context(), id)
			res <- pollRes{j, ok}
		}()
		require.Eventually(t, func() bool { // the poller must be registered before release
			jj, ok := m.lookup(id)
			if !ok {
				return false
			}
			jj.mu.Lock()
			defer jj.mu.Unlock()
			return jj.pollers > 0
		}, 2*time.Second, 5*time.Millisecond)

		g.releaseAll()
		r := <-res
		require.True(t, r.ok)
		assert.Equal(t, StatusDone, r.j.Status)
		// a poll held the wait for this job and consumed it, so no notice or steer names it
		assert.Zero(t, c.noticeCount())
		assert.Empty(t, m.Boundary())
	})

	t.Run("idle_deliver_keeps_pending", func(t *testing.T) {
		c := newCapture()
		p, _ := scripted([]llm.ScriptedTurn{{Events: summaryTurn("s1", llm.Usage{})}})
		m := New(wired(t, Options{
			Provider: p,
			Deliver: func(in agent.Input) bool { // parent idle, ids stay pending
				c.mu.Lock()
				c.delivers = append(c.delivers, in)
				c.mu.Unlock()
				return false
			},
		}))
		t.Cleanup(m.Close)

		id := m.start("x", "", "")
		// completion alone offers nothing while the parent is idle: no timer exists
		// to fire, so the ids wait for the next turn start
		require.Eventually(t, func() bool {
			s, ok := jobStatus(m, id)
			return ok && s == StatusDone
		}, 2*time.Second, 5*time.Millisecond)
		assert.Empty(t, c.deliveredTexts())

		m.Flush() // a turn-start observer offers pending completions
		require.Eventually(t, func() bool { return len(c.deliveredTexts()) == 1 }, 2*time.Second, 5*time.Millisecond)

		m.Flush() // still undelivered (idle), the next turn start offers again
		require.Eventually(t, func() bool { return len(c.deliveredTexts()) == 2 }, 2*time.Second, 5*time.Millisecond)
	})

	t.Run("delivered_clears_only_named_ids", func(t *testing.T) {
		var mu sync.Mutex // offer runs from both the spawn completion and this test
		var delivered []agent.Input
		p, _ := scripted([]llm.ScriptedTurn{{Events: summaryTurn("one", llm.Usage{})}})
		m := New(wired(t, Options{
			Provider: p,
			Deliver: func(in agent.Input) bool {
				mu.Lock()
				delivered = append(delivered, in)
				mu.Unlock()
				return true
			},
		}))
		t.Cleanup(m.Close)

		id1 := m.start("a", "", "")
		m.mu.Lock()
		m.pending = []string{"sub-9", id1} // a second completion already queued but undelivered
		m.mu.Unlock()

		m.offer([]string{id1}) // delivers naming only id1, its confirm clears just that id
		mu.Lock()
		require.Len(t, delivered, 1)
		in := delivered[0]
		mu.Unlock()
		in.Delivered() // simulate the steer landing in context

		assert.Equal(t, []string{"sub-9"}, m.pending)
	})

	t.Run("idle_completion_never_starts_turn", func(t *testing.T) {
		p, _ := scripted([]llm.ScriptedTurn{{Events: summaryTurn("s", llm.Usage{})}})
		m := New(wired(t, Options{
			Provider: p,
			Deliver:  func(in agent.Input) bool { return false }, // parent idle
		}))
		t.Cleanup(m.Close)

		id := m.start("x", "", "")
		j, ok, _ := m.poll(t.Context(), id)
		require.True(t, ok)
		assert.Equal(t, StatusDone, j.Status)
		m.Flush() // still no deliverer for an idle agent, nothing must start a turn
	})

	t.Run("notice_copy", func(t *testing.T) {
		assert.Equal(t, "[tool] Sub-agent sub-1 completed. Call agent_poll with id sub-1 to retrieve the summary.",
			completionNotice([]string{"sub-1"}))
		assert.Equal(t, "[tool] Sub-agents sub-1, sub-2 completed. Poll each for its summary.",
			completionNotice([]string{"sub-1", "sub-2"}))
		assert.Empty(t, completionNotice(nil))
	})
}

func TestCompletionBatching(t *testing.T) {
	t.Parallel()

	// completions between boundaries ride one input naming every id
	t.Run("boundary_merges_batch", func(t *testing.T) {
		c := newCapture()
		g := &gatedProvider{}
		m := New(wired(t, Options{
			Provider: func(llm.Model) (llm.Provider, error) { return g, nil },
			Notice:   func(s string) { c.mu.Lock(); c.notices = append(c.notices, s); c.mu.Unlock() },
		}))
		t.Cleanup(m.Close)

		ids := []string{m.start("a", "", ""), m.start("b", "", ""), m.start("c", "", "")}
		g.releaseAll()
		// wait until every completion is enqueued, Boundary then returning them
		// all in one input (per-id marks are only set once delivered)
		require.Eventually(t, func() bool {
			m.mu.Lock()
			defer m.mu.Unlock()
			return slices.Contains(m.pending, ids[0]) && slices.Contains(m.pending, ids[1]) &&
				slices.Contains(m.pending, ids[2])
		}, 10*time.Second, 5*time.Millisecond)

		ins := m.Boundary()
		require.Len(t, ins, 1)
		assert.Contains(t, ins[0].Text, strings.Join(ids, ", "))
		// ids are now in flight, a second boundary pull sends nothing (per-id marks)
		assert.Empty(t, m.Boundary())
	})

	// the observed failure mode: a batch that queued mid-step must not name ids
	// the model polled before the message landed
	t.Run("boundary_drops_polled_ids", func(t *testing.T) {
		p, _ := scripted([]llm.ScriptedTurn{
			{Events: summaryTurn("one", llm.Usage{})},
			{Events: summaryTurn("two", llm.Usage{})},
		})
		m := New(wired(t, Options{Provider: p}))
		t.Cleanup(m.Close)

		id1 := m.start("a", "", "")
		id2 := m.start("b", "", "")
		for _, id := range []string{id1, id2} {
			require.Eventually(t, func() bool {
				s, ok := jobStatus(m, id)
				return ok && s == StatusDone
			}, 2*time.Second, 5*time.Millisecond)
		}

		_, ok, _ := m.poll(t.Context(), id1) // the model polls one result itself
		require.True(t, ok)

		ins := m.Boundary()
		require.Len(t, ins, 1)
		assert.Contains(t, ins[0].Text, id2)
		assert.NotContains(t, ins[0].Text, id1)
	})

	// every result polled before the boundary: no input at all
	t.Run("boundary_silent_when_all_polled", func(t *testing.T) {
		p, _ := scripted([]llm.ScriptedTurn{
			{Events: summaryTurn("one", llm.Usage{})},
			{Events: summaryTurn("two", llm.Usage{})},
		})
		m := New(wired(t, Options{Provider: p}))
		t.Cleanup(m.Close)

		ids := []string{m.start("a", "", ""), m.start("b", "", "")}
		for _, id := range ids {
			j, ok, _ := m.poll(t.Context(), id)
			require.True(t, ok)
			assert.Equal(t, StatusDone, j.Status)
		}
		assert.Empty(t, m.Boundary())
	})

	// an interrupt drops a queued steer without its Delivered, the marks needing to
	// release so the next turn start can re-offer the same ids
	t.Run("interrupt_reoffers_dropped_batch", func(t *testing.T) {
		c := newCapture()
		p, _ := scripted([]llm.ScriptedTurn{{Events: summaryTurn("s", llm.Usage{})}})
		m := New(wired(t, Options{
			Provider: p,
			Deliver: func(in agent.Input) bool {
				c.mu.Lock()
				c.delivers = append(c.delivers, in)
				c.mu.Unlock()
				return true
			},
		}))
		t.Cleanup(m.Close)

		id := m.start("x", "", "")
		require.Eventually(t, func() bool { // completion enqueued before the turn-start flush reads it
			m.mu.Lock()
			defer m.mu.Unlock()
			return slices.Contains(m.pending, id)
		}, 2*time.Second, 5*time.Millisecond)
		m.Flush() // the turn start queued the batch into the interrupted turn
		require.Eventually(t, func() bool { return len(c.deliveredTexts()) == 1 },
			2*time.Second, 5*time.Millisecond)

		m.Interrupted() // queued steer dropped, Delivered will never fire
		m.Flush()       // the next turn start re-offers the pending batch
		txts := c.deliveredTexts()
		require.Len(t, txts, 2)
		assert.Contains(t, txts[1], id)
	})

	// a poll claiming an id must also clear its notice-batch entry so the next
	// completion's keyed notice does not re-name work the model already retrieved
	t.Run("poll_clears_notice_batch", func(t *testing.T) {
		c := newCapture()
		g := &gatedProvider{}
		m := New(wired(t, Options{
			Provider: func(llm.Model) (llm.Provider, error) { return g, nil },
			Notice:   func(s string) { c.mu.Lock(); c.notices = append(c.notices, s); c.mu.Unlock() },
		}))
		t.Cleanup(m.Close)

		id1 := m.start("a", "", "")
		g.releaseAll()
		require.Eventually(t, func() bool { return c.noticeCount() == 1 }, 2*time.Second, 5*time.Millisecond)
		assert.Equal(t, "Sub-agent "+id1+" completed", c.lastNotice())

		_, ok, _ := m.poll(t.Context(), id1) // the model retrieves the result itself
		require.True(t, ok)

		id2 := m.start("b", "", "")
		g.releaseAll()
		require.Eventually(t, func() bool { return c.noticeCount() == 2 }, 2*time.Second, 5*time.Millisecond)
		assert.Equal(t, "Sub-agent "+id2+" completed", c.lastNotice())
	})

	// a leaked in-flight mark for an id that no longer exists must not stall the
	// boundary: take skips per-id marks, so unrelated completions still ride it
	t.Run("stranded_mark_never_stalls_boundary", func(t *testing.T) {
		p, _ := scripted([]llm.ScriptedTurn{{Events: summaryTurn("s", llm.Usage{})}})
		m := New(wired(t, Options{Provider: p}))
		t.Cleanup(m.Close)

		m.mu.Lock()
		m.inFlight = []string{"sub-9"} // a mark for a job that no longer exists
		m.mu.Unlock()

		id := m.start("x", "", "")
		require.Eventually(t, func() bool { // completion enqueued before the boundary reads it
			m.mu.Lock()
			defer m.mu.Unlock()
			return slices.Contains(m.pending, id)
		}, 2*time.Second, 5*time.Millisecond)

		ins := m.Boundary()
		require.Len(t, ins, 1)
		assert.Contains(t, ins[0].Text, id)
	})
}

func TestPoll(t *testing.T) {
	t.Parallel()

	// a timeout payload reports progress, then the late completion still claims
	t.Run("timeout_then_completes", func(t *testing.T) {
		d := &delayedProvider{turn: summaryTurn("slow but done", llm.Usage{}), release: make(chan struct{})}
		m := New(wired(t, Options{
			Provider:    func(llm.Model) (llm.Provider, error) { return d, nil },
			PollTimeout: 30 * time.Millisecond,
		}))
		t.Cleanup(m.Close)

		id := m.start("slow", "", "")
		j1, ok, _ := m.poll(t.Context(), id)
		assert.False(t, ok)
		assert.Equal(t, StatusRunning, j1.Status)

		m.mu.Lock()
		var prog string
		if jj := m.jobs[normalizeID(id)]; jj != nil {
			prog = jj.pollProgress()
		}
		m.mu.Unlock()
		assert.Contains(t, prog, "still running after")

		close(d.release) // let the turn finish
		j2, ok, _ := m.poll(t.Context(), id)
		require.True(t, ok)
		assert.Equal(t, StatusDone, j2.Status)
		assert.Contains(t, j2.Summary, "slow but done")
	})

	t.Run("prefers_result_over_timeout", func(t *testing.T) {
		p, _ := scripted([]llm.ScriptedTurn{{Events: summaryTurn("done in time", llm.Usage{})}})
		m := New(wired(t, Options{Provider: p, PollTimeout: time.Nanosecond})) // the timer is always ready
		t.Cleanup(m.Close)

		id := m.start("x", "", "")
		j, ok := m.lookup(id)
		require.True(t, ok)
		<-j.done // finished before the poll registers, both select cases are ready

		got, complete, _ := m.poll(t.Context(), id)
		require.True(t, complete)
		assert.Equal(t, StatusDone, got.Status)
		assert.Contains(t, got.Summary, "done in time")
	})

	t.Run("claims_status_before_closed", func(t *testing.T) {
		release := make(chan struct{})
		entered := make(chan struct{}) // terminal Activity clear reached: status done, channel not yet closed
		var enteredOnce sync.Once
		unblock := make(chan struct{})
		m := New(wired(t, Options{
			Provider: func(llm.Model) (llm.Provider, error) {
				return &delayedProvider{release: release, turn: summaryTurn("done in time", llm.Usage{})}, nil
			},
			PollTimeout: time.Nanosecond, // timer always ready once the poll registers
			Activity: func(_, text string, _ int) {
				if text == "" { // spawn's terminal clear runs between finish and close(done)
					enteredOnce.Do(func() { close(entered) })
					<-unblock
				}
			},
		}))
		t.Cleanup(m.Close)

		id := m.start("x", "", "")
		close(release) // the provider turn returns, spawn reaches finish then blocks in Activity
		<-entered      // status is done while close(done) has not yet run

		j, ok, _ := m.poll(t.Context(), id) // timer fires inside the window and must claim
		assert.True(t, ok)
		assert.Equal(t, StatusDone, j.Status)
		assert.Contains(t, j.Summary, "done in time")

		close(unblock) // let spawn reach close(done), cleanup can proceed
	})
}

func TestReserve(t *testing.T) {
	t.Parallel()

	t.Run("claims_in_batch_order", func(t *testing.T) {
		m := New(wired(t, Options{Provider: func(llm.Model) (llm.Provider, error) { return &blockingProvider{}, nil }}))
		t.Cleanup(m.Close)

		m.Reserve([]agent.ToolCall{
			{ID: "c1", Name: startToolName}, {ID: "c2", Name: startToolName}, {ID: "c3", Name: startToolName},
		})
		// claimed out of order, as the parallel goroutines would
		assert.Equal(t, "sub-3", m.start("c", "", "c3"))
		assert.Equal(t, "sub-1", m.start("a", "", "c1"))
		assert.Equal(t, "sub-2", m.start("b", "", "c2"))
	})

	// concurrent claims hammer the reserve-then-claim path: ids must always match
	// the reservation each call id held, whatever order the goroutines win
	t.Run("concurrent_claims_keep_ids", func(t *testing.T) {
		m := New(wired(t, Options{Provider: func(llm.Model) (llm.Provider, error) { return &blockingProvider{}, nil }}))
		t.Cleanup(m.Close)

		const n = 4
		calls := make([]agent.ToolCall, 0, n)
		want := map[string]string{}
		for i := range n {
			id := fmt.Sprintf("call-%d", i)
			calls = append(calls, agent.ToolCall{ID: id, Name: startToolName})
			want[id] = fmt.Sprintf("sub-%d", i+1)
		}

		for range 100 { // shuffled claim orders across many fresh managers
			m2 := New(wired(t, Options{Provider: func(llm.Model) (llm.Provider, error) { return &blockingProvider{}, nil }}))
			t.Cleanup(m2.Close)
			m2.Reserve(calls)

			var mu sync.Mutex
			got := map[string]string{}
			var wg sync.WaitGroup
			for _, c := range calls {
				wg.Add(1)
				go func(c agent.ToolCall) {
					defer wg.Done()
					id := m2.start("task", "", c.ID)
					mu.Lock()
					got[c.ID] = id
					mu.Unlock()
				}(c)
			}
			wg.Wait()
			assert.Equal(t, want, got)
		}
	})

	t.Run("ignores_other_tools", func(t *testing.T) {
		m := New(wired(t, Options{Provider: func(llm.Model) (llm.Provider, error) { return &blockingProvider{}, nil }}))
		t.Cleanup(m.Close)

		m.Reserve([]agent.ToolCall{
			{ID: "r1", Name: "read"}, {ID: "c1", Name: startToolName}, {ID: "g1", Name: "grep"},
		})
		assert.Equal(t, "sub-1", m.start("a", "", "c1"))
	})

	// a host-driven start, or a call id the batch never named, still gets a number
	t.Run("unreserved_start_takes_next", func(t *testing.T) {
		m := New(wired(t, Options{Provider: func(llm.Model) (llm.Provider, error) { return &blockingProvider{}, nil }}))
		t.Cleanup(m.Close)

		m.Reserve([]agent.ToolCall{{ID: "c1", Name: startToolName}})
		assert.Equal(t, "sub-2", m.start("host", "", ""))
		assert.Equal(t, "sub-1", m.start("a", "", "c1"))
		assert.Equal(t, "sub-3", m.start("stray", "", "unknown-call"))
	})

	// an interrupted turn leaves reservations nothing will claim, the next batch
	// dropping them and their numbers simply skipped
	t.Run("new_batch_supersedes", func(t *testing.T) {
		m := New(wired(t, Options{Provider: func(llm.Model) (llm.Provider, error) { return &blockingProvider{}, nil }}))
		t.Cleanup(m.Close)

		m.Reserve([]agent.ToolCall{{ID: "c1", Name: startToolName}, {ID: "c2", Name: startToolName}})
		m.Reserve([]agent.ToolCall{{ID: "c9", Name: startToolName}})
		assert.Equal(t, "sub-3", m.start("later", "", "c9"))
		assert.Equal(t, "sub-4", m.start("dropped", "", "c1"))
	})
}

func TestPollBatchDetection(t *testing.T) {
	t.Parallel()

	m := New(wired(t, Options{}))
	t.Cleanup(m.Close)

	m.enterPoll()
	assert.False(t, m.leavePoll())

	m.enterPoll() // a arrives
	m.enterPoll() // b overlaps it
	assert.True(t, m.leavePoll())
	assert.True(t, m.leavePoll())

	m.enterPoll() // the group emptied, the mark must not leak into the next poll
	assert.False(t, m.leavePoll())
}

func TestOnComplete(t *testing.T) {
	t.Parallel()

	// a completion whose poller left empty-handed is re-armed, exactly once
	t.Run("orphan_recovered", func(t *testing.T) {
		c := newCapture()
		release := make(chan struct{})
		m := New(wired(t, Options{
			Provider: func(llm.Model) (llm.Provider, error) {
				return &delayedProvider{release: release, turn: summaryTurn("final", llm.Usage{})}, nil
			},
			Notice: func(msg string) { c.mu.Lock(); c.notices = append(c.notices, msg); c.mu.Unlock() },
		}))
		t.Cleanup(m.Close)

		id := m.start("x", "", "")
		j, ok := m.lookup(id)
		require.True(t, ok)

		j.mu.Lock() // a poll registered and about to leave on its timeout
		j.pollers++
		j.mu.Unlock()

		close(release)
		<-j.done // completes while the poller is still counted, onComplete stays silent
		assert.Zero(t, c.noticeCount())

		j.mu.Lock() // the poll departs without the result, as Poll's defer does
		j.pollers--
		orphan := j.pollers == 0 && !j.consumed
		j.mu.Unlock()
		require.True(t, orphan)
		m.onComplete(j)
		m.onComplete(j) // a re-arm racing its own completion must not fire twice

		require.Equal(t, 1, c.noticeCount())
		assert.Equal(t, "Sub-agent "+id+" completed", c.lastNotice())
		ins := m.Boundary()
		require.Len(t, ins, 1)
		assert.Contains(t, ins[0].Text, id)
	})

	t.Run("running_job_ignored", func(t *testing.T) {
		c := newCapture()
		m := New(wired(t, Options{
			Provider: func(llm.Model) (llm.Provider, error) { return &blockingProvider{}, nil },
			Notice:   func(msg string) { c.mu.Lock(); c.notices = append(c.notices, msg); c.mu.Unlock() },
		}))
		t.Cleanup(m.Close)

		id := m.start("x", "", "")
		j, ok := m.lookup(id)
		require.True(t, ok)

		m.onComplete(j) // the job has not finished, nothing to deliver
		assert.Zero(t, c.noticeCount())
		assert.Empty(t, m.Boundary())
	})
}

func TestEnqueueSerializesNotices(t *testing.T) {
	t.Parallel()

	// publishes serialize, so near-simultaneous completions land in append order
	c := newCapture()
	var mu sync.Mutex // guards held, written from the Notice callback goroutine
	held := false     // the first notice's publish is paused mid-flight
	release := make(chan struct{})
	var unblock sync.Once
	m := New(wired(t, Options{
		Provider: func(llm.Model) (llm.Provider, error) { return &blockingProvider{}, nil },
		Notice: func(s string) {
			if strings.Contains(s, "sub-1") && !strings.Contains(s, "sub-2") {
				mu.Lock()
				held = true
				mu.Unlock()
				<-release // hold it open while the second completion enqueues
			}
			c.mu.Lock()
			c.notices = append(c.notices, s)
			c.mu.Unlock()
		},
	}))
	t.Cleanup(m.Close)
	t.Cleanup(func() { unblock.Do(func() { close(release) }) }) // unwind on an earlier failure

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		m.enqueue("sub-1")
	}()
	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return held
	}, 2*time.Second, 5*time.Millisecond)

	done := make(chan struct{})
	wg.Add(1)
	go func() { // a second completion lands while the first is still on screen
		defer wg.Done()
		defer close(done)
		m.enqueue("sub-2")
	}()

	// serialized publishes: sub-2 cannot finish until the blocked publish returns
	require.Never(t, func() bool {
		select {
		case <-done:
			return true
		default:
			return false
		}
	}, 50*time.Millisecond, 5*time.Millisecond)

	unblock.Do(func() { close(release) })
	wg.Wait()
	assert.Equal(t, "Sub-agents sub-1, sub-2 completed", c.lastNotice())
}

func TestConcurrencyBoundedBySemaphore(t *testing.T) {
	t.Parallel()

	const total, max = 8, 4
	g := &gatedProvider{}
	m := New(wired(t, Options{
		Provider:      func(llm.Model) (llm.Provider, error) { return g, nil },
		MaxConcurrent: max,
	}))
	t.Cleanup(m.Close)

	var ids []string
	for i := 0; i < total; i++ {
		ids = append(ids, m.start("job "+strconv.Itoa(i), "", ""))
	}
	// exactly max run at once proves the semaphore holds the rest queued
	require.Eventually(t, func() bool { return g.active.Load() == int32(max) }, time.Second, 5*time.Millisecond)

	g.releaseAll()
	for _, id := range ids {
		j, ok, _ := m.poll(t.Context(), id)
		require.True(t, ok)
		assert.Equal(t, StatusDone, j.Status)
	}
	assert.LessOrEqual(t, g.peak.Load(), int32(max))
}

// gateProvider hands each stream its own release channel, so a test can unblock
// jobs one at a time and observe activation order.
type gateProvider struct {
	mu    sync.Mutex
	gates []chan struct{}
}

func (p *gateProvider) Name() string { return "scripted" }

func (p *gateProvider) Stream(ctx context.Context, _ llm.Request) (llm.Stream, error) {
	p.mu.Lock()
	rel := make(chan struct{})
	p.gates = append(p.gates, rel)
	p.mu.Unlock()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-rel:
	}
	return &llm.SliceStream{Events: summaryTurn("done", llm.Usage{})}, nil
}

// release unblocks the stream at index i.
func (p *gateProvider) release(i int) {
	p.mu.Lock()
	defer p.mu.Unlock()

	close(p.gates[i])
}

// pending reports how many streams are currently held open.
func (p *gateProvider) pending() int {
	p.mu.Lock()
	defer p.mu.Unlock()

	return len(p.gates)
}

// stubJob builds a dispatch-ready job without spawning its goroutine.
func stubJob(m *Manager, num int) *job {
	ctx, cancel := context.WithCancel(m.ctx)
	return &job{id: "sub-" + strconv.Itoa(num), num: num, ctx: ctx, cancel: cancel,
		done: make(chan struct{}), grant: make(chan struct{})}
}

func TestDispatchGrantsInJobOrder(t *testing.T) {
	t.Parallel()

	m := New(wired(t, Options{
		Provider:      func(llm.Model) (llm.Provider, error) { return &blockingProvider{}, nil },
		MaxConcurrent: 2,
	}))
	t.Cleanup(m.Close)

	// waiters arrive out of number order, dispatch must still grant sub-1 then sub-2
	granted := func(j *job) bool {
		m.mu.Lock()
		defer m.mu.Unlock()
		return j.granted
	}

	j1, j2, j3 := stubJob(m, 1), stubJob(m, 2), stubJob(m, 3)
	m.mu.Lock()
	m.waiters = []*job{j3, j1, j2} // arrival raced ahead of the numbers
	m.dispatchLocked()
	m.mu.Unlock()

	require.Eventually(t, func() bool { return granted(j1) && granted(j2) }, time.Second, 5*time.Millisecond)
	assert.False(t, granted(j3)) // the cap is reached, sub-3 stays queued

	j3.cancel()
	m.releaseSlot() // a slot frees; the cancelled waiter must not take it
	assert.False(t, granted(j3))

	j4 := stubJob(m, 4)
	m.mu.Lock()
	m.waiters = append(m.waiters, j4)
	m.dispatchLocked()
	m.mu.Unlock()
	assert.True(t, granted(j4)) // the live waiter took the freed slot

	m.mu.Lock()
	assert.Equal(t, 2, m.running) // grants and releases stay balanced
	m.mu.Unlock()
}

// grantedOf reads one job's grant flag under the manager lock.
func (m *Manager) grantedOf(id string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()

	return m.jobs[id].granted
}

func TestClaimHold(t *testing.T) {
	t.Parallel()

	// an unclaimed reservation holds back higher numbers while its hold is live
	t.Run("keeps_activation_in_id_order", func(t *testing.T) {
		m := New(wired(t, Options{
			Provider:      func(llm.Model) (llm.Provider, error) { return &blockingProvider{}, nil },
			MaxConcurrent: 2,
		}))
		t.Cleanup(m.Close)
		m.claimHold = time.Hour // only a real claim moves the line in this test

		m.Reserve([]agent.ToolCall{
			{ID: "c1", Name: startToolName}, {ID: "c2", Name: startToolName}, {ID: "c3", Name: startToolName},
		})
		// claims race registration and land sub-1, then sub-3, with sub-2 still unclaimed
		id1 := m.start("a", "", "c1")
		id3 := m.start("c", "", "c3")
		assert.True(t, m.grantedOf(id1))  // no lower number is pending, sub-1 runs free
		assert.False(t, m.grantedOf(id3)) // the unclaimed sub-2 holds it back

		id2 := m.start("b", "", "c2") // the last sibling claims; activation follows ids
		assert.True(t, m.grantedOf(id2))
		assert.False(t, m.grantedOf(id3)) // the cap is reached: sub-2 runs before sub-3
	})

	t.Run("expires_without_claim", func(t *testing.T) {
		m := New(wired(t, Options{
			Provider:      func(llm.Model) (llm.Provider, error) { return &blockingProvider{}, nil },
			MaxConcurrent: 2,
		}))
		t.Cleanup(m.Close)
		m.claimHold = 20 * time.Millisecond

		m.Reserve([]agent.ToolCall{
			{ID: "c1", Name: startToolName}, {ID: "c2", Name: startToolName}, {ID: "c3", Name: startToolName},
		})
		id3 := m.start("c", "", "c3")       // c1 and c2 never claim
		require.Eventually(t, func() bool { // the hold lapses and sub-3 runs alone
			return m.grantedOf(id3)
		}, time.Second, 5*time.Millisecond)
	})
}

func TestActivationFollowsJobOrder(t *testing.T) {
	t.Parallel()

	// one slot and three queued jobs, the drain must go sub-1, sub-2, sub-3
	g := &gateProvider{}
	m := New(wired(t, Options{
		Provider:      func(llm.Model) (llm.Provider, error) { return g, nil },
		MaxConcurrent: 1,
	}))
	t.Cleanup(m.Close)

	for i := 0; i < 3; i++ {
		m.start("job", "", "")
	}
	require.Eventually(t, func() bool { // sub-1's stream is the one held open
		return g.pending() == 1
	}, time.Second, 5*time.Millisecond)

	g.release(0) // sub-1 completes, its slot goes to sub-2 not whoever raced
	require.Eventually(t, func() bool {
		s2, _ := jobStatus(m, "sub-2")
		s3, _ := jobStatus(m, "sub-3")
		return s2 == StatusRunning && s3 == StatusQueued && g.pending() == 2
	}, time.Second, 5*time.Millisecond)

	g.release(1)
	require.Eventually(t, func() bool {
		s3, _ := jobStatus(m, "sub-3")
		return s3 == StatusRunning
	}, time.Second, 5*time.Millisecond)
}

func TestShutdownCancelsRunningJobs(t *testing.T) {
	t.Parallel()

	b := &blockingProvider{}
	c := newCapture()
	m := New(wired(t, Options{
		Provider: func(llm.Model) (llm.Provider, error) { return b, nil },
		Activity: c.recordRow,
	}))
	id := m.start("long", "", "")
	m.Close() // must cancel and return promptly

	j, ok, _ := m.poll(t.Context(), id)
	require.True(t, ok)
	assert.Equal(t, StatusAborted, j.Status)

	// the activity row was cleared on close (empty text for the key)
	require.Eventually(t, func() bool { return c.rowText(id) == "" }, time.Second, 5*time.Millisecond)
}

func TestActivityRow(t *testing.T) {
	t.Parallel()

	// the row appears at start, before any child output
	t.Run("start_publishes", func(t *testing.T) {
		g := &gatedProvider{}
		c := newCapture()
		m := New(wired(t, Options{
			Provider: func(llm.Model) (llm.Provider, error) { return g, nil },
			Activity: c.recordRow,
		}))
		t.Cleanup(m.Close)

		id := m.start("one", "", "")
		// the row appears immediately while the job is queued/running and pinned open
		assert.Equal(t, "sub-1  one", c.rowText(id))

		g.releaseAll()
		m.poll(t.Context(), id)
		require.Eventually(t, func() bool { return c.rowText(id) == "" }, time.Second, 5*time.Millisecond)
	})

	// the row spans nudge turns, owned by the job not one turn
	t.Run("row_survives_nudge_turn", func(t *testing.T) {
		toolTurn := []llm.Event{
			{Type: llm.EventToolCallStart, Index: 0, ToolCallID: "c1", ToolName: "read"},
			{Type: llm.EventToolCallEnd, Index: 0, Block: llm.ToolCallBlock{
				ID: "c1", Name: "read", Input: json.RawMessage(`{"path":"x.go"}`)}},
			{Type: llm.EventDone, StopReason: llm.StopToolUse},
		}
		p, _ := scripted([]llm.ScriptedTurn{
			{Events: thinkingOnlyTurn()}, // no text, the run nudges for a summary
			{Events: toolTurn},
			{Events: summaryTurn("final", llm.Usage{})},
		})
		c := newCapture()
		m := New(wired(t, Options{
			Provider: p,
			Tools: &fakeSource{tools: []agent.Tool{&fakeTool{name: "read", result: "ok"}},
				readOnly: map[string]bool{"read": true}},
			Activity: c.recordRow,
		}))
		t.Cleanup(m.Close)

		id := m.start("task", "", "")
		j, ok, _ := m.poll(t.Context(), id)
		require.True(t, ok)
		require.Equal(t, StatusDone, j.Status)

		c.mu.Lock()
		rows := slices.Clone(c.rows)
		ranks := slices.Clone(c.ranks)
		c.mu.Unlock()

		// exactly one clear, and it is the last publish: spawn's terminal clear
		var clears []int
		for i, r := range rows {
			if r == id+"|" {
				clears = append(clears, i)
			}
		}
		require.Len(t, clears, 1)
		assert.Equal(t, len(rows)-1, clears[0])
		for _, rank := range ranks { // every publish carries the job number as its rank
			assert.Equal(t, 1, rank)
		}
	})

	// a job cancelled before acquiring its slot still clears the row Start published (no childSink ever ran)
	t.Run("queued_cancelled_clears", func(t *testing.T) {
		g := &blockingProvider{}
		c := newCapture()
		m := New(wired(t, Options{
			Provider: func(llm.Model) (llm.Provider, error) { return g, nil },
			Activity: c.recordRow,
		}))
		t.Cleanup(m.Close)

		m.start("one", "", "")
		m.start("two", "", "") // queued behind the blocking first job
		// both jobs show a row: sub-1 is running/pinned open, sub-2 waits on the slot.
		assert.Equal(t, "sub-1  one", c.rowText("sub-1"))
		assert.Equal(t, "sub-2  two", c.rowText("sub-2"))

		// cancel the queued second job, its row still cleared even though it never ran.
		require.NoError(t, m.Stop("sub-2"))
		require.Eventually(t, func() bool { return c.rowText("sub-2") == "" }, time.Second, 5*time.Millisecond)
	})
}

// Tally publishes with every status segment publish: two running, then both done.
func TestTallyPublishesBesideStatus(t *testing.T) {
	t.Parallel()

	g := &gatedProvider{}
	var mu sync.Mutex // Tally runs from concurrent job goroutines
	var last Tally
	m := New(wired(t, Options{
		Provider: func(llm.Model) (llm.Provider, error) { return g, nil },
		Tally:    func(tc Tally) { mu.Lock(); last = tc; mu.Unlock() },
	}))
	t.Cleanup(m.Close)

	m.start("one", "", "")
	m.start("two", "", "")
	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return last.Running == 2 && last.Queued == 0
	}, 2*time.Second, 5*time.Millisecond)

	g.releaseAll()
	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return last.Done == 2 && last.Running == 0
	}, 2*time.Second, 5*time.Millisecond)

	mu.Lock()
	defer mu.Unlock()
	assert.Equal(t, Tally{Done: 2}, last)
	assert.Equal(t, map[string]int{"running": 0, "queued": 0, "done": 2}, last.Counts())
}

func TestPublishStatus(t *testing.T) {
	t.Parallel()

	// a status was published naming the live count, not just an opaque marker
	t.Run("segment_names_live_counts", func(t *testing.T) {
		g := &gatedProvider{}
		var mu sync.Mutex // publishStatus runs from concurrent job goroutines
		var statuses []string
		m := New(wired(t, Options{
			Provider:      func(llm.Model) (llm.Provider, error) { return g, nil },
			MaxConcurrent: 2,
			Status: func(text, short string) {
				if text == "" {
					return
				}
				mu.Lock()
				statuses = append(statuses, text)
				mu.Unlock()
			},
		}))
		t.Cleanup(m.Close)

		id1 := m.start("one", "", "")
		m.start("two", "", "")
		g.releaseAll()
		m.poll(t.Context(), id1)

		// completed jobs stay listed alongside live ones
		jobs := m.List()
		assert.Len(t, jobs, 2)
		assert.Contains(t, jobs[0].ID, "sub-")

		mu.Lock()
		found := slices.ContainsFunc(statuses, func(s string) bool {
			return strings.HasPrefix(s, "subagents: ") && (strings.Contains(s, "running") || strings.Contains(s, "done"))
		})
		mu.Unlock()
		assert.True(t, found)
	})

	// a finished job's stale age must not feed the oldest-live note
	t.Run("age_ignores_finished_jobs", func(t *testing.T) {
		var mu sync.Mutex // publishStatus runs from concurrent job goroutines
		var last string
		m := New(wired(t, Options{
			Provider: func(llm.Model) (llm.Provider, error) { return &blockingProvider{}, nil },
			Status: func(text, _ string) {
				if text == "" {
					return
				}
				mu.Lock()
				last = text
				mu.Unlock()
			},
		}))
		t.Cleanup(m.Close)

		id := m.start("stuck", "", "") // pinned running by the blocking provider
		require.Eventually(t, func() bool {
			s, ok := jobStatus(m, id)
			return ok && s == StatusRunning
		}, 2*time.Second, 5*time.Millisecond)

		// a finished job whose entry lingers far past its runtime
		old := stubJob(m, 2)
		m.mu.Lock()
		m.jobs[old.id] = old
		m.mu.Unlock()
		t.Cleanup(old.cancel)
		old.finish(StatusDone, "", nil)
		old.mu.Lock()
		old.started = time.Now().Add(-10 * time.Minute)
		old.mu.Unlock()

		m.publishStatus()
		mu.Lock()
		defer mu.Unlock()
		assert.Contains(t, last, "1 running")
		assert.Contains(t, last, "1 done")
		assert.NotContains(t, last, "(oldest 10m")
	})

	t.Run("publishes_on_activation", func(t *testing.T) {
		g := &gatedProvider{}
		var mu sync.Mutex // Status runs from concurrent job goroutines
		var last string
		m := New(wired(t, Options{
			Provider:      func(llm.Model) (llm.Provider, error) { return g, nil },
			MaxConcurrent: 4,
			Status: func(text, _ string) {
				mu.Lock()
				last = text
				mu.Unlock()
			},
		}))
		t.Cleanup(m.Close)

		m.start("one", "", "")
		m.start("two", "", "")
		require.Eventually(t, func() bool {
			mu.Lock()
			defer mu.Unlock()
			return strings.Contains(last, "2 running")
		}, 2*time.Second, 5*time.Millisecond)
	})
}

func TestListOrdersByJobNumber(t *testing.T) {
	t.Parallel()

	m := New(wired(t, Options{
		Provider:      func(llm.Model) (llm.Provider, error) { return &blockingProvider{}, nil },
		MaxConcurrent: 2,
	}))
	t.Cleanup(m.Close)

	var want []string
	for i := 0; i < 12; i++ {
		want = append(want, m.start("job", "", ""))
	}
	jobs := m.List()
	require.Len(t, jobs, len(want))
	assert.Contains(t, jobs[0].ID, "sub-") // entries are snapshots carrying the sub- ids
	got := make([]string, 0, len(jobs))
	for _, j := range jobs {
		got = append(got, j.ID)
	}
	assert.Equal(t, want, got)
}

func TestClose(t *testing.T) {
	t.Parallel()

	provider := func(llm.Model) (llm.Provider, error) { return &blockingProvider{}, nil }

	t.Run("cancels_jobs_immediately", func(t *testing.T) {
		m := New(wired(t, Options{Provider: provider}))
		id := m.start("long", "", "")
		j, ok := m.lookup(id)
		require.True(t, ok)

		m.Close()
		select { // cancellation is synchronous, no bounded-wait needed to observe it
		case <-j.ctx.Done():
		default:
			assert.Fail(t, "job context still live after Close")
		}
	})

	// a root seeded by the host cascades into jobs without waiting on Close
	t.Run("root_cancel_reaches_jobs", func(t *testing.T) {
		root, stop := context.WithCancel(t.Context())
		m := New(wired(t, Options{Provider: provider, Root: root}))
		t.Cleanup(m.Close)
		id := m.start("long", "", "")
		j, ok := m.lookup(id)
		require.True(t, ok)

		stop()
		select {
		case <-j.ctx.Done():
		default:
			assert.Fail(t, "root cancellation did not reach the job")
		}
	})

	// a start landing after shutdown aborts in place: no goroutine, no waitgroup Add
	t.Run("start_after_close_aborts", func(t *testing.T) {
		m := New(wired(t, Options{Provider: provider}))
		m.Close()

		id := m.start("late", "", "")
		j, ok := m.lookup(id)
		require.True(t, ok)
		assert.Equal(t, StatusAborted, j.statusOf())
	})

	// the driver window between an app-root cancel and Close: same in-place abort,
	// so no job goroutine can appear once the host root is dead
	t.Run("start_after_root_cancel_aborts", func(t *testing.T) {
		root, stop := context.WithCancel(t.Context())
		m := New(wired(t, Options{Provider: provider, Root: root}))
		t.Cleanup(m.Close)
		stop()

		id := m.start("late", "", "")
		j, ok := m.lookup(id)
		require.True(t, ok)
		select {
		case <-j.done:
		default:
			assert.Fail(t, "aborted job not done")
		}
		assert.Equal(t, StatusAborted, j.statusOf())
	})

	// start's Add-under-lock against Close's Wait; -race reports unsynchronized use
	t.Run("start_racing_close", func(t *testing.T) {
		m := New(wired(t, Options{Provider: provider}))
		closed := make(chan struct{})
		go func() {
			defer close(closed)
			m.Close()
		}()
		for i := 0; i < 50; i++ {
			m.start("x", "", "")
		}
		<-closed
	})

	// a straggler finishing after the clears must not repaint the UI
	t.Run("straggler_republishes_nothing", func(t *testing.T) {
		p := &stuckProvider{entered: make(chan struct{}), release: make(chan struct{})}
		var mu sync.Mutex // publishes land from the straggler's goroutine
		var rows, statuses []string
		m := New(wired(t, Options{
			Provider: func(llm.Model) (llm.Provider, error) { return p, nil },
			Activity: func(key, text string, rank int) {
				mu.Lock()
				rows = append(rows, key+"|"+text)
				mu.Unlock()
			},
			Status: func(text, _ string) {
				mu.Lock()
				statuses = append(statuses, text)
				mu.Unlock()
			},
		}))
		m.closeWait = 0 // the pinned job holds the waitgroup, so the bound trips at once

		id := m.start("stuck", "", "")
		<-p.entered // the job is pinned in its stream, cancel cannot free it
		m.Close()   // clears the row and the status segment with the job still stuck

		mu.Lock()
		rows = nil
		statuses = nil
		mu.Unlock()

		close(p.release) // the straggler finishes, after the UI was cleared
		m.wg.Wait()      // its tail and cleanup have run, the assertion window is closed

		j, ok := m.lookup(id)
		require.True(t, ok)
		assert.Equal(t, StatusAborted, j.statusOf()) // its own bookkeeping still completed

		mu.Lock()
		defer mu.Unlock()
		assert.Empty(t, statuses)
		assert.Empty(t, rows)
	})

	// a publish already in flight when Close runs must land before the clears, so
	// the clears are the final UI writes
	t.Run("clear_is_final_publish", func(t *testing.T) {
		held := make(chan struct{})
		release := make(chan struct{})
		var once sync.Once
		var unblock sync.Once
		var mu sync.Mutex // the Status callback runs on another goroutine
		var published []string
		m := New(wired(t, Options{
			Provider: func(llm.Model) (llm.Provider, error) { return &blockingProvider{}, nil },
			Status: func(text, _ string) {
				if text != "" {
					once.Do(func() { close(held) })
					<-release // hold the segment publish open while Close tries to clear
				}
				mu.Lock()
				published = append(published, text)
				mu.Unlock()
			},
		}))
		t.Cleanup(m.Close)
		t.Cleanup(func() { unblock.Do(func() { close(release) }) }) // unwind on an earlier failure

		live := stubJob(m, 1) // one queued job, so the segment publish is non-empty
		m.mu.Lock()
		m.jobs[live.id] = live
		m.mu.Unlock()
		live.setQueued(time.Now())

		go m.publishStatus() // computes the segment, blocks mid-callback holding pubMu
		<-held

		closed := make(chan struct{})
		go func() {
			defer close(closed)
			m.Close() // blocks on pubMu until the held publish lands
		}()

		unblock.Do(func() { close(release) }) // the held publish lands, then Close's clear
		<-closed

		mu.Lock()
		defer mu.Unlock()
		require.Len(t, published, 2)
		assert.NotEmpty(t, published[0])
		assert.Empty(t, published[1])
	})

	// a done completion landing after the clears fires no keyed notice either
	t.Run("completion_notice_suppressed", func(t *testing.T) {
		c := newCapture()
		m := New(wired(t, Options{
			Provider: func(llm.Model) (llm.Provider, error) { return &blockingProvider{}, nil },
			Notice:   func(msg string) { c.mu.Lock(); c.notices = append(c.notices, msg); c.mu.Unlock() },
		}))
		id := m.start("x", "", "")
		m.Close() // the blocked job aborts and its tail drains inside the wait

		m.enqueue(id) // a completion racing past the clears
		assert.Zero(t, c.noticeCount())
	})
}

func TestStopAllCancelsEverything(t *testing.T) {
	t.Parallel()

	b := &blockingProvider{}
	m := New(wired(t, Options{Provider: func(llm.Model) (llm.Provider, error) { return b, nil }}))
	t.Cleanup(m.Close)
	var ids []string
	for i := 0; i < 3; i++ {
		ids = append(ids, m.start("x", "", ""))
	}
	n := m.StopAll()
	assert.Equal(t, 3, n)
	for _, id := range ids {
		j, ok, _ := m.poll(t.Context(), id)
		require.True(t, ok)
		assert.Equal(t, StatusAborted, j.Status)
	}
}

func TestChildSpendRollsIntoParentLedger(t *testing.T) {
	t.Parallel()

	parent := tokens.New(llm.Model{ID: "parent", ContextWindow: 8000}, 0)
	p, _ := scripted([]llm.ScriptedTurn{{Events: summaryTurn("s", llm.Usage{Input: 200, Output: 40})}})
	m := New(wired(t, Options{
		Provider: p,
		Parent:   func() *tokens.Accounting { return parent },
	}))
	t.Cleanup(m.Close)

	id := m.start("q", "", "")
	j, ok, _ := m.poll(t.Context(), id)
	require.True(t, ok)
	assert.Equal(t, StatusDone, j.Status)

	require.Eventually(t, func() bool { return !tokens.Zero(parent.ChildTotal()) }, time.Second, 5*time.Millisecond)
	child := parent.ChildTotal()
	assert.Equal(t, 200, child.Input)
	assert.Equal(t, 40, child.Output)
	// the delegated subset is also part of total
	total := parent.Total()
	assert.GreaterOrEqual(t, total.Input, child.Input)
}

func TestParentContextUnchangedByChild(t *testing.T) {
	t.Parallel()

	parent := tokens.New(llm.Model{ID: "parent", ContextWindow: 8000}, 0)
	g := &gatedProvider{}
	m := New(wired(t, Options{
		Provider:      func(llm.Model) (llm.Provider, error) { return g, nil },
		Parent:        func() *tokens.Accounting { return parent },
		MaxConcurrent: 1,
	}))
	t.Cleanup(m.Close)

	id := m.start("q", "", "")
	require.Eventually(t, func() bool { return g.active.Load() == 1 }, time.Second, 5*time.Millisecond) // child streaming
	before := parent.Context().Used
	g.releaseAll()
	_, ok, _ := m.poll(t.Context(), id)
	require.True(t, ok)
	assert.Equal(t, before, parent.Context().Used)
}

// jobStatus returns id's live status, with ok=false when unknown.
func jobStatus(m *Manager, id string) (Status, bool) {
	j, ok := m.lookup(id)
	if !ok {
		return 0, false
	}
	return j.statusOf(), true
}
