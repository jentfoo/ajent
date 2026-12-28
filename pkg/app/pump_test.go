package app

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jentfoo/ajent/llm"
	"github.com/jentfoo/ajent/pkg/agent"
	"github.com/jentfoo/ajent/pkg/command"
	"github.com/jentfoo/ajent/pkg/ctl"
	"github.com/jentfoo/ajent/pkg/plan"
	"github.com/jentfoo/ajent/pkg/refs"
	"github.com/jentfoo/ajent/pkg/tokens"
	"github.com/jentfoo/ajent/pkg/tools"
	"github.com/jentfoo/ajent/pkg/tui"
)

// newPumpTestUI returns a plain-mode UI over pipes with its output discarded.
func newPumpTestUI(t *testing.T) *tui.UI {
	t.Helper()

	inR, inW, err := os.Pipe()
	require.NoError(t, err)
	outR, outW, err := os.Pipe()
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = inR.Close()
		_ = inW.Close()
		_ = outR.Close()
		_ = outW.Close()
	})
	go func() { _, _ = io.Copy(io.Discard, outR) }() // status writes must not fill the pipe
	ui, err := tui.New(tui.Options{In: inR, Out: outW, Mode: tui.ModePlain})
	require.NoError(t, err)
	t.Cleanup(ui.Close)
	return ui
}

// scriptedAgent returns an agent over p with a throwaway state, for pump and drain tests.
func scriptedAgent(p *llm.ScriptedProvider) (*agent.Agent, *agent.State) {
	st := &agent.State{Model: llm.Model{ID: "test"}, Reasoning: llm.ReasoningConfig{}, Tokens: tokens.New(llm.Model{ID: "test"}, 0)}
	ag := agent.New(st, agent.Options{
		Provider: func(llm.Model) (llm.Provider, error) { return p, nil },
		Sinks:    []agent.Sink{agent.NopSink{}},
	})
	return ag, st
}

func TestDrainWaiterWait(t *testing.T) {
	t.Parallel()

	t.Run("no_drain_returns_at_once", func(t *testing.T) {
		var d drainWaiter
		d.wait(time.Hour) // must not block: nothing ever launched
	})

	t.Run("exiting_drain_releases", func(t *testing.T) {
		var d drainWaiter
		d.launch(func() {})
		require.Eventually(t, func() bool {
			d.mu.Lock()
			defer d.mu.Unlock()
			select {
			case <-d.done:
				return true
			default:
				return false
			}
		}, time.Second, time.Millisecond)
		d.wait(time.Hour)
	})

	t.Run("stuck_drain_is_bounded", func(t *testing.T) {
		var d drainWaiter
		blocked := make(chan struct{})
		d.launch(func() { <-blocked })
		d.wait(20 * time.Millisecond)
		select {
		case <-blocked:
			t.Fatal("wait must return before the drain exits")
		default:
		}
		close(blocked)
	})

	t.Run("exit_fires_wake", func(t *testing.T) {
		var d drainWaiter
		woke := make(chan struct{})
		d.wake = func() { close(woke) }
		d.launch(func() {})
		<-woke
	})
}

func TestRunPump(t *testing.T) {
	t.Parallel()

	t.Run("dispatch_and_exit", func(t *testing.T) {
		t.Run("serves_then_exits_on_cancel", func(t *testing.T) {
			ui := newPumpTestUI(t)

			cmds := command.NewRegistry()
			handled := make(chan string, 4)
			cmds.Register(command.Command{
				Name: "ping", Description: "test",
				Handler: func(_ context.Context, arg string, _ command.Console) error {
					handled <- arg
					return nil
				},
			})
			console := &uiConsole{ui: wrapUI(t, ui), commands: cmds, lane: newStateLane(), q: &steerQueue{}}
			pump := make(chan pumpLine, 4)
			starts := newStartState(false)
			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan struct{})
			var drain drainWaiter
			stager := command.NewStager(ctx, nil, nil)
			go func() {
				runPump(ctx, pump, nil, console, nil,
					false, wrapUI(t, ui), starts,
					newSteerQueue(&fakeQueueUI{}, func(int) {}, stager.WaitReady, stager.TakeReady, noopDrop),
					newStateLane(), nil, &agent.State{Tokens: tokens.New(llm.Model{}, 0)}, nil, &sync.Once{}, func() {}, planHooks{}, &drain)
				close(done)
			}()

			pump <- pumpLine{kind: command.KindCommand, rest: "ping hi"}
			got := <-handled
			assert.Equal(t, "hi", got)

			cancel() // the driver's quit path: no close(pump), just the root context
			<-done
			// the channel outlives runPump, so a late sender can never hit a close
			require.NotPanics(t, func() { pump <- pumpLine{kind: command.KindCommand, rest: "ping late"} })
		})
	})

	t.Run("wake_flushes_deferred", func(t *testing.T) {
		inR, inW, err := os.Pipe()
		require.NoError(t, err)
		outR, outW, err := os.Pipe()
		require.NoError(t, err)
		t.Cleanup(func() {
			_ = inR.Close()
			_ = inW.Close()
			_ = outR.Close()
			_ = outW.Close()
		})
		go func() { _, _ = io.Copy(io.Discard, outR) }()
		ui, err := tui.New(tui.Options{In: inR, Out: outW, Mode: tui.ModePlain})
		require.NoError(t, err)
		t.Cleanup(ui.Close)

		cmds := command.NewRegistry()
		handled := make(chan string, 4)
		cmds.Register(command.Command{
			Name: "ping", Description: "test",
			Handler: func(_ context.Context, arg string, _ command.Console) error {
				handled <- arg
				return nil
			},
		})
		waitReady, takeReady := stagePair(t)
		q := newSteerQueue(&fakeQueueUI{}, func(int) {}, waitReady, takeReady, noopDrop)
		st := &agent.State{Model: llm.Model{ID: "m", Provider: "p"}, Tokens: tokens.New(llm.Model{ID: "m", Provider: "p"}, 0)}
		console := &uiConsole{ui: wrapUI(t, ui), commands: cmds, st: st, q: q, lane: newStateLane()}
		applied := make(chan struct{})
		console.deferred = append(console.deferred, func() { close(applied) })

		pump := make(chan pumpLine, 4)
		starts := newStartState(false)
		ctx, cancel := context.WithCancel(t.Context())
		t.Cleanup(cancel)
		done := make(chan struct{})
		var drain drainWaiter
		go func() {
			runPump(ctx, pump, nil, console, nil,
				false, wrapUI(t, ui), starts,
				q, newStateLane(), nil, st, nil, &sync.Once{}, func() {}, planHooks{}, &drain)
			close(done)
		}()

		pump <- pumpLine{wake: true}
		<-applied
		select {
		case <-handled:
			t.Fatal("a wake line must not dispatch a command")
		default:
		}

		cancel()
		<-done
	})

	t.Run("parked_hold", func(t *testing.T) {
		ui := newPumpTestUI(t)
		p := &llm.ScriptedProvider{Turns: []llm.ScriptedTurn{
			{Events: textTurn("kickoff reply")},
			{Events: textTurn("held reply")},
		}}
		ag, st := scriptedAgent(p)
		console := &uiConsole{ui: wrapUI(t, ui), commands: command.NewRegistry(), lane: newStateLane(), q: &steerQueue{}}
		waitReady, takeReady := stagePair(t)
		q := newSteerQueue(&fakeQueueUI{}, func(int) {}, waitReady, takeReady, noopDrop)

		var captured bool
		hooks := planHooks{
			beforePrompt: func(_ context.Context, in agent.Input) (agent.Input, plan.PromptVerdict) {
				if in.Injected {
					return in, plan.PromptPasses // the gate never captures injected input
				}
				captured = true // the gated submit starts the implementor's turn
				return agent.Input{Text: "kickoff", Injected: true}, plan.PromptTaken
			},
			parked: func() bool { return !captured },
		}

		pump := make(chan pumpLine, 4)
		starts := newStartState(false)
		ctx, cancel := context.WithCancel(t.Context())
		t.Cleanup(cancel)
		var drain drainWaiter
		go runPump(ctx, pump, ag, console, nil,
			false, wrapUI(t, ui), starts, q, newStateLane(), nil, st, nil, &sync.Once{}, func() {}, hooks, &drain)

		pump <- pumpLine{kind: command.KindPrompt, rest: "note", input: &agent.Input{Text: "note", Injected: true}}
		require.Eventually(t, func() bool { return q.pending() == 1 }, time.Second, time.Millisecond)
		assert.Empty(t, p.Requests()) // held at the gate, no turn started

		pump <- pumpLine{kind: command.KindPrompt, rest: "the plan", input: &agent.Input{Text: "the plan"}}
		require.Eventually(t, func() bool {
			return len(p.Requests()) == 2 && q.pending() == 0
		}, 5*time.Second, time.Millisecond)
		assert.Contains(t, texts(p.Requests()[0]), "kickoff") // the gated submit ran first
		assert.Contains(t, texts(p.Requests()[1]), "note")    // held input landed behind it
	})

	// a failed plan fork already hands the text back to the editor: the pump drops
	// the recovered submission rather than holding a copy the resubmit's kickoff
	// would deliver behind itself as a duplicate user message
	t.Run("parked_recovered_drops", func(t *testing.T) {
		ui := newPumpTestUI(t)
		p := &llm.ScriptedProvider{Turns: []llm.ScriptedTurn{{Events: textTurn("kickoff reply")}}}
		ag, st := scriptedAgent(p)
		console := &uiConsole{ui: wrapUI(t, ui), commands: command.NewRegistry(), lane: newStateLane(), q: &steerQueue{}}
		fake := &fakeQueueUI{}
		waitReady, takeReady := stagePair(t)
		q := newSteerQueue(fake, func(int) {}, waitReady, takeReady, noopDrop)

		recovered := make(chan struct{}) // the hook's recovery landed on the pump goroutine
		var attempts int
		var gateOpen bool
		hooks := planHooks{
			beforePrompt: func(_ context.Context, in agent.Input) (agent.Input, plan.PromptVerdict) {
				if in.Injected {
					return in, plan.PromptPasses
				}
				attempts++
				if attempts > 1 { // the resubmit's fork succeeds
					gateOpen = true
					return agent.Input{Text: "kickoff", Injected: true}, plan.PromptTaken
				}
				fake.SetInput(in.Text) // the failed fork's recovery, as the controller does it
				close(recovered)
				return in, plan.PromptRecovered
			},
			parked: func() bool { return !gateOpen },
		}

		pump := make(chan pumpLine, 4)
		starts := newStartState(false)
		ctx, cancel := context.WithCancel(t.Context())
		t.Cleanup(cancel)
		var drain drainWaiter
		go runPump(ctx, pump, ag, console, nil,
			false, wrapUI(t, ui), starts, q, newStateLane(), nil, st, nil, &sync.Once{}, func() {}, hooks, &drain)

		pump <- pumpLine{kind: command.KindPrompt, rest: "the plan"}
		<-recovered
		// the drop also clears offer's drain mark; that unlock orders the reads below
		require.Eventually(t, func() bool { return !q.drainLive() }, time.Second, time.Millisecond)
		assert.Equal(t, []string{"the plan"}, fake.set)
		assert.Empty(t, fake.queued)  // no dimmed row: the editor holds the only copy
		assert.Empty(t, p.Requests()) // nothing ran

		// the resubmit from the editor starts the kickoff, and nothing follows it
		pump <- pumpLine{kind: command.KindPrompt, rest: "the plan"}
		require.Eventually(t, func() bool { return len(p.Requests()) == 1 }, 5*time.Second, time.Millisecond)
		require.False(t, drain.wait(5*time.Second))
		assert.Len(t, p.Requests(), 1) // the recovered copy never ran behind the kickoff
		assert.Zero(t, q.pending())
	})

	t.Run("parked_skips_flush", func(t *testing.T) {
		ui := newPumpTestUI(t)
		p := &llm.ScriptedProvider{Turns: []llm.ScriptedTurn{
			{Events: textTurn("kickoff reply")},
			{Events: textTurn("later reply")},
		}}
		ag, st := scriptedAgent(p)
		console := &uiConsole{ui: wrapUI(t, ui), commands: command.NewRegistry(), lane: newStateLane(), q: &steerQueue{}}

		reg, err := tools.Builtins(tools.Options{Cwd: t.TempDir(), SessionID: "parked-flush"})
		require.NoError(t, err)
		stager := command.NewStager(t.Context(), reg, agent.NopSink{})
		var mu sync.Mutex
		var barEst int
		stager.SetOnChange(func(est int) { mu.Lock(); barEst = est; mu.Unlock() })
		q := newSteerQueue(&fakeQueueUI{}, func(int) {}, stager.WaitReady, stager.TakeReady, noopDrop)
		expander := refs.NewExpander(nil, agent.NopSink{}, tools.PathPolicy{Cwd: t.TempDir()}, nil)

		var captured bool
		hooks := planHooks{
			beforePrompt: func(_ context.Context, in agent.Input) (agent.Input, plan.PromptVerdict) {
				if captured || in.Injected {
					return in, plan.PromptPasses // approval taken, and the gate never captures injected input
				}
				captured = true // the gated submit starts the implementor's turn
				return agent.Input{Text: "kickoff", Injected: true}, plan.PromptTaken
			},
			parked: func() bool { return !captured },
		}

		pump := make(chan pumpLine, 4)
		starts := newStartState(false)
		ctx, cancel := context.WithCancel(t.Context())
		t.Cleanup(cancel)
		var drain drainWaiter
		go runPump(ctx, pump, ag, console, expander,
			false, wrapUI(t, ui), starts, q, newStateLane(), nil, st, nil, &sync.Once{}, func() {}, hooks, &drain)

		stager.Run("echo boom", false)
		require.Eventually(t, func() bool {
			mu.Lock()
			defer mu.Unlock()
			return barEst > 0 // the `!` output counts on the bar once staged
		}, 10*time.Second, time.Millisecond)

		// held at the gate: no turn, and the staged output was never consumed. The
		// gate never captures injected input, so it holds instead of approving
		pump <- pumpLine{kind: command.KindPrompt, rest: "note", input: &agent.Input{Text: "note", Injected: true}}
		require.Eventually(t, func() bool { return q.pending() == 1 }, time.Second, time.Millisecond)
		require.True(t, q.recall()) // Alt+Up: the held line leaves the queue
		mu.Lock()
		assert.Positive(t, barEst) // consuming it would have reported zero
		mu.Unlock()

		// the gated approval starts the implementor's turn without the staged output
		pump <- pumpLine{kind: command.KindPrompt, rest: "the plan"}
		require.Eventually(t, func() bool { return len(p.Requests()) == 1 }, 5*time.Second, time.Millisecond)
		assert.NotContains(t, texts(p.Requests()[0]), "User Ran")

		// a later prompt delivers the staged output instead of losing it
		pump <- pumpLine{kind: command.KindPrompt, rest: "and then?"}
		require.Eventually(t, func() bool { return len(p.Requests()) == 2 }, 5*time.Second, time.Millisecond)
		assert.Contains(t, texts(p.Requests()[1]), "User Ran: echo boom")
		assert.Contains(t, texts(p.Requests()[1]), "and then?")
	})

	t.Run("stale_prompt_recovers", func(t *testing.T) {
		ui := newPumpTestUI(t)
		wrapped := wrapUI(t, ui)
		p := &llm.ScriptedProvider{Turns: []llm.ScriptedTurn{{Events: textTurn("ran")}}}
		ag, st := scriptedAgent(p)
		console := &uiConsole{ui: wrapped, commands: command.NewRegistry(), lane: newStateLane(), q: &steerQueue{}}
		lane := newStateLane()
		waitReady, takeReady := stagePair(t)
		q := newSteerQueue(&fakeQueueUI{}, func(int) {}, waitReady, takeReady, noopDrop)
		expander := refs.NewExpander(nil, agent.NopSink{}, tools.PathPolicy{Cwd: t.TempDir()}, nil)
		log := &emitLog{}
		log.attach(wrapped.hub)

		pump := make(chan pumpLine, 4)
		starts := newStartState(false)
		ctx, cancel := context.WithCancel(t.Context())
		t.Cleanup(cancel)
		var drain drainWaiter

		// the line queues before the pump serves it, then the rewind completes and
		// bumps the generation: the line is aged out the moment it is dequeued
		line := pumpLine{kind: command.KindPrompt, rest: "stale question", queueID: "row-1"}
		line.gen = lane.stamp()
		pump <- line
		lane.bump()
		go runPump(ctx, pump, ag, console, expander,
			false, wrapped, starts, q, lane, nil, st, nil, &sync.Once{}, func() {}, planHooks{}, &drain)

		require.Eventually(t, func() bool {
			return len(log.named(ctl.EventQueueDropped)) > 0
		}, 5*time.Second, 5*time.Millisecond)

		var qd ctl.QueueDroppedData
		require.NoError(t, log.named(ctl.EventQueueDropped)[0].Decode(&qd))
		assert.Equal(t, rewindCauseRewind, qd.Cause)
		assert.Equal(t, []ctl.QueueRow{{ID: "row-1", Text: "stale question"}}, qd.Rows)
		assert.Empty(t, p.Requests()) // never dispatched onto the new branch
		assert.False(t, q.drainLive())

		// a line queued after the rewind carries the fresh generation and runs
		fresh := pumpLine{kind: command.KindPrompt, rest: "fresh question"}
		fresh.gen = lane.stamp()
		pump <- fresh
		require.Eventually(t, func() bool { return len(p.Requests()) == 1 },
			5*time.Second, 5*time.Millisecond)
		assert.Contains(t, texts(p.Requests()[0]), "fresh question")
	})

	t.Run("interrupt_during_hold", func(t *testing.T) {
		ui := newPumpTestUI(t)
		wrapped := wrapUI(t, ui)
		p := &llm.ScriptedProvider{Turns: []llm.ScriptedTurn{{Events: textTurn("ran")}}}
		st := &agent.State{Model: llm.Model{ID: "test"}, Reasoning: llm.ReasoningConfig{}, Tokens: tokens.New(llm.Model{ID: "test"}, 0)}
		entered := make(chan struct{})
		release := make(chan struct{})
		ag := agent.New(st, agent.Options{
			Provider: func(llm.Model) (llm.Provider, error) { return p, nil },
			Sinks:    []agent.Sink{agent.NopSink{}},
			// the typing gate's boundary hold, pinned like a user mid-message
			AwaitInput: func(context.Context) {
				close(entered)
				<-release
			},
		})
		console := &uiConsole{ui: wrapped, commands: command.NewRegistry(), lane: newStateLane(), q: &steerQueue{}}
		lane := newStateLane()
		waitReady, takeReady := stagePair(t)
		q := newSteerQueue(&fakeQueueUI{}, func(int) {}, waitReady, takeReady, noopDrop)
		expander := refs.NewExpander(nil, agent.NopSink{}, tools.PathPolicy{Cwd: t.TempDir()}, nil)
		log := &emitLog{}
		log.attach(wrapped.hub)

		pump := make(chan pumpLine, 4)
		starts := newStartState(false)
		ctx, cancel := context.WithCancel(t.Context())
		t.Cleanup(cancel)
		var drain drainWaiter
		go runPump(ctx, pump, ag, console, expander,
			false, wrapped, starts, q, lane, nil, st, nil, &sync.Once{}, func() {}, planHooks{}, &drain)

		line := pumpLine{kind: command.KindPrompt, rest: "held question", queueID: "row-held"}
		line.gen = lane.stamp()
		pump <- line
		<-entered // parked at the hold, its message not yet landed

		ag.Interrupt()
		close(release) // the hold returns into a cancelled turn

		require.Eventually(t, func() bool {
			return len(log.named(ctl.EventQueueDropped)) > 0
		}, 5*time.Second, 5*time.Millisecond)
		var qd ctl.QueueDroppedData
		require.NoError(t, log.named(ctl.EventQueueDropped)[0].Decode(&qd))
		assert.Equal(t, "interrupt", qd.Cause)
		assert.Equal(t, []ctl.QueueRow{{ID: "row-held", Text: "held question"}}, qd.Rows)
		assert.Empty(t, p.Requests()) // the turn never streamed
		assert.Empty(t, st.Messages)  // nothing landed in context either
	})

	// Esc during the direct dispatch's staged-command wait must stop the pending
	// prompt, not run it with the cancelled output attached
	t.Run("interrupt_during_flush", func(t *testing.T) {
		ui := newPumpTestUI(t)
		wrapped := wrapUI(t, ui)
		p := &llm.ScriptedProvider{Turns: []llm.ScriptedTurn{{Events: textTurn("ran")}}}
		ag, st := scriptedAgent(p)
		console := &uiConsole{ui: wrapped, commands: command.NewRegistry(), lane: newStateLane(), q: &steerQueue{}}

		// a real stager over a bash that blocks until cancelled: the dispatch
		// parks in its flush behind the running command, and only an interrupt
		// ends the wait before the command finishes
		ctx, cancel := context.WithCancel(t.Context())
		t.Cleanup(cancel)
		entered := make(chan struct{})
		release := make(chan struct{})
		reg := tools.New()
		reg.Register(holdBash{release: release, entered: entered}, true)
		stager := command.NewStager(ctx, reg, agent.NopSink{})
		t.Cleanup(stager.Cancel)

		// the flush's entry is the deterministic signal that the dispatch armed
		// and parked, so the interrupt cannot race the wait it must reach
		flushEntered := make(chan struct{})
		var once sync.Once
		waitReady := func(c context.Context) {
			once.Do(func() { close(flushEntered) })
			stager.WaitReady(c)
		}
		q := newSteerQueue(&fakeQueueUI{}, func(int) {}, waitReady, stager.TakeReady, noopDrop)
		expander := refs.NewExpander(nil, agent.NopSink{}, tools.PathPolicy{Cwd: t.TempDir()}, nil)
		log := &emitLog{}
		log.attach(wrapped.hub)

		pump := make(chan pumpLine, 4)
		starts := newStartState(false)
		var drain drainWaiter
		go runPump(ctx, pump, ag, console, expander,
			false, wrapped, starts, q, newStateLane(), nil, st, nil, &sync.Once{}, func() {}, planHooks{}, &drain)

		stager.Run("long job", false)
		<-entered // the `!` command runs, any flush behind it blocks

		pump <- pumpLine{kind: command.KindPrompt, rest: "held question", queueID: "row-flush"}
		<-flushEntered

		require.True(t, abortRunning(ag, q, stager)) // the Esc path: stops the command and the wait

		require.Eventually(t, func() bool {
			return len(log.named(ctl.EventQueueDropped)) > 0
		}, 5*time.Second, 5*time.Millisecond)
		var qd ctl.QueueDroppedData
		require.NoError(t, log.named(ctl.EventQueueDropped)[0].Decode(&qd))
		assert.Equal(t, "interrupt", qd.Cause)
		assert.Equal(t, []ctl.QueueRow{{ID: "row-flush", Text: "held question"}}, qd.Rows)
		assert.Empty(t, p.Requests())  // the prompt never started
		assert.False(t, q.drainLive()) // the queue is idle again
		assert.False(t, starts.dispatched.marked())

		// the run continues: the next prompt delivers, carrying the cancelled
		// command's output the stopped dispatch never took
		pump <- pumpLine{kind: command.KindPrompt, rest: "fresh question"}
		require.Eventually(t, func() bool { return len(p.Requests()) == 1 },
			5*time.Second, 5*time.Millisecond)
		assert.Contains(t, texts(p.Requests()[0]), "fresh question")
		assert.Contains(t, texts(p.Requests()[0]), "User Ran: long job")
	})
}

// fakeRecoveryUI records what recoverPrompt does to the surface it recovers
// onto. headless models serve mode: no editor exists and every notice reports.
type fakeRecoveryUI struct {
	headless  bool
	drops     []ctl.QueueDroppedData
	prepended []string
	reports   []string // Notify texts, wire-reported
	locals    []string // NotifyLocal texts, local chrome only
}

func (f *fakeRecoveryUI) QueueDropped(cause string, rows []ctl.QueueRow) {
	f.drops = append(f.drops, ctl.QueueDroppedData{Rows: rows, Cause: cause})
}
func (f *fakeRecoveryUI) Interactive() bool                   { return !f.headless }
func (f *fakeRecoveryUI) PrependInput(text string)            { f.prepended = append(f.prepended, text) }
func (f *fakeRecoveryUI) Notify(msg string, _ tui.Level)      { f.reports = append(f.reports, msg) }
func (f *fakeRecoveryUI) NotifyLocal(msg string, _ tui.Level) { f.locals = append(f.locals, msg) }

func TestRecoverPrompt(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		loss promptLoss
		line pumpLine
		text string
		ui   fakeRecoveryUI
		want fakeRecoveryUI // every seam the recovery touches, recorded wholesale
	}{
		{
			name: "typed_line_returns_to_editor",
			loss: lostToRewind,
			line: pumpLine{kind: command.KindPrompt, rest: "typed question"},
			text: "typed question",
			want: fakeRecoveryUI{
				prepended: []string{"typed question"},
				locals:    []string{"prompt returned; the session rewound while it waited"},
			},
		},
		{
			name: "interrupted_line_returns_too",
			loss: lostToInterrupt,
			line: pumpLine{kind: command.KindPrompt, rest: "typed question"},
			text: "typed question",
			want: fakeRecoveryUI{
				prepended: []string{"typed question"},
				locals:    []string{"prompt returned; the interrupt stopped it before it started"},
			},
		},
		{
			name: "blank_line_recovers_nothing",
			loss: lostToInterrupt,
			line: pumpLine{kind: command.KindPrompt, rest: "   "},
			want: fakeRecoveryUI{},
		},
		{
			name: "remote_origin_row_only",
			loss: lostToRewind,
			line: pumpLine{kind: command.KindPrompt, rest: "controller question",
				queueID: "row-1", origin: submitOriginController},
			text: "controller question",
			want: fakeRecoveryUI{
				drops: []ctl.QueueDroppedData{{Cause: rewindCauseRewind,
					Rows: []ctl.QueueRow{{ID: "row-1", Text: "controller question"}}}},
				locals: []string{"controller prompt dropped; the session rewound while it waited"},
			},
		},
		{
			name: "remote_row_resolves",
			loss: lostToInterrupt,
			line: pumpLine{kind: command.KindPrompt, rest: "controller question",
				queueID: "row-1", origin: submitOriginController},
			text: "controller question",
			want: fakeRecoveryUI{
				drops: []ctl.QueueDroppedData{{Cause: "interrupt",
					Rows: []ctl.QueueRow{{ID: "row-1", Text: "controller question"}}}},
				locals: []string{"controller prompt dropped; the interrupt stopped it before it started"},
			},
		},
		{
			name: "remote_without_pending_id",
			loss: lostToRewind,
			line: pumpLine{kind: command.KindPrompt, rest: "uncorrelated question", origin: submitOriginController},
			want: fakeRecoveryUI{
				locals: []string{"controller prompt dropped; the session rewound while it waited"},
			},
		},
		{
			// an assembled input carries its sender's correlation on the input itself
			name: "assembled_row_resolves",
			loss: lostToInterrupt,
			line: pumpLine{kind: command.KindPrompt, rest: "argv question", origin: submitOriginController,
				input: &agent.Input{Text: "argv question", QueueIDs: []string{"row-3"}}},
			text: "argv question",
			want: fakeRecoveryUI{
				drops: []ctl.QueueDroppedData{{Cause: "interrupt",
					Rows: []ctl.QueueRow{{ID: "row-3", Text: "argv question"}}}},
				locals: []string{"controller prompt dropped; the interrupt stopped it before it started"},
			},
		},
		{
			name: "serve_drops_with_notice",
			loss: lostToRewind,
			ui:   fakeRecoveryUI{headless: true},
			line: pumpLine{kind: command.KindPrompt, rest: "queued question",
				queueID: "row-2", origin: submitOriginController},
			text: "queued question",
			want: fakeRecoveryUI{
				headless: true,
				drops: []ctl.QueueDroppedData{{Cause: rewindCauseRewind,
					Rows: []ctl.QueueRow{{ID: "row-2", Text: "queued question"}}}},
				reports: []string{"prompt dropped; the session rewound while it waited"},
			},
		},
		{
			name: "serve_reports_interrupt",
			loss: lostToInterrupt,
			ui:   fakeRecoveryUI{headless: true},
			line: pumpLine{kind: command.KindPrompt, rest: "queued question",
				queueID: "row-2", origin: submitOriginController},
			text: "queued question",
			want: fakeRecoveryUI{
				headless: true,
				drops: []ctl.QueueDroppedData{{Cause: "interrupt",
					Rows: []ctl.QueueRow{{ID: "row-2", Text: "queued question"}}}},
				reports: []string{"prompt dropped; the interrupt stopped it before it started"},
			},
		},
		{
			name: "serve_without_row_reports",
			loss: lostToInterrupt,
			ui:   fakeRecoveryUI{headless: true},
			line: pumpLine{kind: command.KindPrompt, rest: "argv question"},
			text: "argv question",
			want: fakeRecoveryUI{
				headless: true,
				reports:  []string{"prompt dropped; the interrupt stopped it before it started"},
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ui := tc.ui
			recoverPrompt(&ui, tc.line, tc.text, tc.loss)
			assert.Equal(t, tc.want, ui)
		})
	}

	// an image-only submission refiles its blocks under a fresh slot, so the
	// recovered draft can resubmit them; the token's id is table-global
	t.Run("image_only_refiles_slot", func(t *testing.T) {
		var ui fakeRecoveryUI
		recoverPrompt(&ui, pumpLine{kind: command.KindPrompt, rest: " ",
			blocks: llm.BlockList{llm.ImageBlock{MediaType: "image/png", Data: []byte("png")}}}, "", lostToInterrupt)
		require.Len(t, ui.prepended, 1)
		assert.Regexp(t, `^\[image #\d+\]$`, ui.prepended[0])
		assert.Empty(t, ui.drops)
	})
}

func TestRunCommandRecoversPanickingHandler(t *testing.T) {
	t.Parallel()

	ui := newPumpTestUI(t)
	hubUI := wrapUI(t, ui)
	var log emitLog
	log.attach(hubUI.hub)

	cmds := command.NewRegistry()
	cmds.Register(command.Command{
		Name: "boom", Description: "test",
		Handler: func(context.Context, string, command.Console) error { panic("kaboom") },
	})
	handled := make(chan struct{}, 1)
	cmds.Register(command.Command{
		Name: "fine", Description: "test",
		Handler: func(context.Context, string, command.Console) error {
			handled <- struct{}{}
			return nil
		},
	})
	console := &uiConsole{ui: hubUI, commands: cmds, lane: newStateLane(), q: &steerQueue{}}

	boom, ok := cmds.Get("boom")
	require.True(t, ok)
	require.NotPanics(t, func() { runCommand(t.Context(), boom, "", console) })

	// the fault surfaces as an error notice, never a dead session
	require.Eventually(t, func() bool { return len(log.named(ctl.EventNotice)) > 0 },
		time.Second, time.Millisecond)
	var nd ctl.NoticeData
	require.NoError(t, log.named(ctl.EventNotice)[0].Decode(&nd))
	assert.Contains(t, nd.Text, "/boom")
	assert.Contains(t, nd.Text, "kaboom")
	assert.Equal(t, "error", nd.Level)

	// the pump keeps dispatching after a fault
	fine, ok := cmds.Get("fine")
	require.True(t, ok)
	runCommand(t.Context(), fine, "", console)
	<-handled
}

func TestStartDrain(t *testing.T) {
	t.Parallel()

	t.Run("parked_gate", func(t *testing.T) {
		t.Run("parked_queue_holds", func(t *testing.T) {
			ui := newPumpTestUI(t)
			p := &llm.ScriptedProvider{Turns: []llm.ScriptedTurn{{Events: textTurn("planned")}}}
			ag, _ := scriptedAgent(p)

			waitReady, takeReady := stagePair(t)
			q := newSteerQueue(&fakeQueueUI{}, func(int) {}, waitReady, takeReady, noopDrop)
			q.offer(agent.Input{Text: "seed"}, "seed", 0) // marks draining, like the pump
			require.True(t, q.offer(agent.Input{Text: "steering"}, "steering", 0))
			starts := newStartState(false)
			var drain drainWaiter
			hooks := planHooks{
				advance: func(context.Context) (agent.Input, bool) { return agent.Input{}, false },
				parked:  func() bool { return true },
			}
			armed := armedQueue(t, q)
			startDrain(wrapUI(t, ui), false, ag, q, []agent.Input{{Text: "plan"}}, starts, hooks, &drain, armed)
			drain.wait(5 * time.Second)

			require.True(t, starts.dispatched.marked())
			require.Len(t, p.Requests(), 1) // the queued prompt never ran as a turn
			assert.Equal(t, 1, q.pending())
			assert.False(t, q.offer(agent.Input{Text: "next"}, "next", 0)) // idle again
		})

		t.Run("unparked_queue_delivers", func(t *testing.T) {
			ui := newPumpTestUI(t)
			p := &llm.ScriptedProvider{Turns: []llm.ScriptedTurn{
				{Events: textTurn("planned")},
				{Events: textTurn("steered")},
			}}
			ag, _ := scriptedAgent(p)

			waitReady, takeReady := stagePair(t)
			q := newSteerQueue(&fakeQueueUI{}, func(int) {}, waitReady, takeReady, noopDrop)
			q.offer(agent.Input{Text: "seed"}, "seed", 0) // marks draining, like the pump
			require.True(t, q.offer(agent.Input{Text: "steering"}, "steering", 0))
			starts := newStartState(false)
			var drain drainWaiter
			armed := armedQueue(t, q)
			startDrain(wrapUI(t, ui), false, ag, q, []agent.Input{{Text: "plan"}}, starts, planHooks{}, &drain, armed)
			drain.wait(5 * time.Second)

			require.Len(t, p.Requests(), 2) // no workflow: steering delivers as before
			assert.Contains(t, texts(p.Requests()[1]), "steering")
		})
	})

	t.Run("idle_exit", func(t *testing.T) {
		t.Run("restores_when_recording", func(t *testing.T) {
			ui := newPumpTestUI(t)
			p := &llm.ScriptedProvider{Turns: []llm.ScriptedTurn{{Events: textTurn("done")}}}
			ag, _ := scriptedAgent(p)

			waitReady, takeReady := stagePair(t)
			q := newSteerQueue(&fakeQueueUI{}, func(int) {}, waitReady, takeReady, noopDrop)
			starts := newStartState(false)
			var drain drainWaiter
			armed := armedQueue(t, q)
			startDrain(wrapUI(t, ui), true, ag, q, []agent.Input{{Text: "run"}}, starts, planHooks{}, &drain, armed)

			assert.False(t, ui.Idle()) // the dispatch owns Esc's interrupt role at once

			drain.wait(5 * time.Second)
			assert.True(t, ui.Idle()) // the exit restores the double-Esc rewind gesture
		})

		t.Run("no_restore_when_unrecorded", func(t *testing.T) {
			ui := newPumpTestUI(t)
			p := &llm.ScriptedProvider{Turns: []llm.ScriptedTurn{{Events: textTurn("done")}}}
			ag, _ := scriptedAgent(p)

			waitReady, takeReady := stagePair(t)
			q := newSteerQueue(&fakeQueueUI{}, func(int) {}, waitReady, takeReady, noopDrop)
			starts := newStartState(false)
			var drain drainWaiter
			armed := armedQueue(t, q)
			startDrain(wrapUI(t, ui), false, ag, q, []agent.Input{{Text: "run"}}, starts, planHooks{}, &drain, armed)

			drain.wait(5 * time.Second)
			assert.False(t, ui.Idle()) // recording off: Esc never returns to rewind
		})
	})

	t.Run("interrupt_lands_fill", func(t *testing.T) {
		ui := newPumpTestUI(t)

		release := make(chan struct{})
		entered := make(chan struct{})
		set := singleToolSet{tool: holdBash{release: release, entered: entered}}
		p := &llm.ScriptedProvider{Turns: []llm.ScriptedTurn{{Events: mainToolTurn()}}}
		st := &agent.State{Model: llm.Model{ID: "test"}, Reasoning: llm.ReasoningConfig{}, Tokens: tokens.New(llm.Model{ID: "test"}, 0)}
		ag := agent.New(st, agent.Options{
			Provider: func(llm.Model) (llm.Provider, error) { return p, nil },
			Sinks:    []agent.Sink{agent.NopSink{}},
			Tools:    set,
			Env:      agent.Environment{Cwd: "/repo", OS: "linux/amd64"},
		})

		waitReady, takeReady := stagePair(t)
		q := newSteerQueue(&fakeQueueUI{}, func(int) {}, waitReady, takeReady, noopDrop)
		q.offer(agent.Input{Text: "run"}, "run", 0) // marks draining, like the pump
		starts := newStartState(false)
		var drain drainWaiter
		armed := armedQueue(t, q)
		startDrain(wrapUI(t, ui), false, ag, q, []agent.Input{{Text: "run"}}, starts, planHooks{}, &drain, armed)

		<-entered // the turn is pinned inside its tool call

		ag.Interrupt()
		drain.wait(5 * time.Second)

		require.True(t, starts.dispatched.marked())
		assert.False(t, ag.Running())
		// the dangling tool_use must be answered: a tool_result for c1 follows it
		var answered bool
		for _, m := range st.Messages {
			for _, b := range m.Content {
				if tr, ok := b.(llm.ToolResultBlock); ok && tr.CallID == "c1" {
					answered = true
				}
			}
		}
		assert.True(t, answered)
	})
}

func TestPromptInput(t *testing.T) {
	t.Parallel()

	surveyed := []agent.MessageInfo{{Message: llm.Text(llm.RoleUser, "survey pair")}}

	t.Run("assembled_input_skips_expansion", func(t *testing.T) {
		var armed int
		line := pumpLine{
			kind:   command.KindPrompt,
			rest:   "/init",
			input:  &agent.Input{Text: "distill this", Before: surveyed, Injected: true},
			onTurn: func() { armed++ },
		}
		// a nil expander proves this path never reaches @ expansion
		in, echo, pending := promptInput(line, nil, func(string) { t.Error("unexpected notice") })
		assert.Zero(t, pending)

		assert.Equal(t, "distill this", in.Text)
		assert.True(t, in.Injected)
		assert.True(t, in.Prepared)    // assembled by its sender, the seam must not re-expand
		assert.Equal(t, "/init", echo) // a label, not the whole instruction
		assert.Equal(t, 1, armed)      // armed as it becomes a turn
		// the survey's own pairs ride unchanged; staged shell output attaches at
		// delivery now, never at the submit seam
		assert.Equal(t, surveyed, in.Before)
	})

	t.Run("assembled_input_without_hook", func(t *testing.T) {
		line := pumpLine{kind: command.KindPrompt, input: &agent.Input{Text: "x"}}
		in, echo, _ := promptInput(line, nil, func(string) {})
		assert.Equal(t, "x", in.Text)
		assert.True(t, in.Prepared)
		assert.Empty(t, echo)
	})

	t.Run("typed_prompt_expands", func(t *testing.T) {
		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "a.go"), []byte("package a\n"), 0o644))
		reg, err := tools.Builtins(tools.Options{Cwd: dir})
		require.NoError(t, err)
		expander := refs.NewExpander(reg, agent.NopSink{}, tools.PathPolicy{Cwd: dir}, nil)

		line := pumpLine{kind: command.KindPrompt, rest: "look at @a.go"}
		in, echo, pending := promptInput(line, expander, func(string) {})

		assert.Contains(t, in.Text, "@a.go")
		assert.Equal(t, in.Text, echo) // a typed prompt echoes itself
		assert.False(t, in.Injected)
		assert.True(t, in.Prepared) // expanded here, the seam must not re-expand
		assert.Positive(t, pending) // the read is sized before it lands
		assert.Empty(t, in.Before)  // staged shell output attaches at delivery, not submit
		require.NotNil(t, in.After)
		assert.Equal(t, []string{"ref-1-r-a.go"}, callIDs(in.After(t.Context())))
	})

	t.Run("expansion_notices_surface", func(t *testing.T) {
		dir := t.TempDir()
		reg, err := tools.Builtins(tools.Options{Cwd: dir})
		require.NoError(t, err)
		expander := refs.NewExpander(reg, agent.NopSink{}, tools.PathPolicy{Cwd: dir}, nil)

		var warned []string
		line := pumpLine{kind: command.KindPrompt, rest: "see @missing.go"}
		_, _, _ = promptInput(line, expander, func(n string) { warned = append(warned, n) })
		require.Len(t, warned, 1)
		assert.Contains(t, warned[0], "missing.go")
	})

	// only dispatched prompts reach this path: escaped text that looks like a
	// command or shell line was already classified, so it echoes verbatim
	dir := t.TempDir()
	reg, err := tools.Builtins(tools.Options{Cwd: dir})
	require.NoError(t, err)
	echoExpander := refs.NewExpander(reg, agent.NopSink{}, tools.PathPolicy{Cwd: dir}, nil)
	for _, tc := range []struct {
		name string
		in   string
		want string
	}{
		{"prompt_echoes", "refactor the parser", "refactor the parser"},
		{"blank_prompt_silent", "   ", ""},
		{"escaped_shell_echos", "!git status", "!git status"},
		{"multiline_echos_verbatim", "line one\nline two", "line one\nline two"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			line := pumpLine{kind: command.KindPrompt, rest: tc.in}
			_, echo, _ := promptInput(line, echoExpander, func(string) {})
			assert.Equal(t, tc.want, echo)
		})
	}
}

func TestSubmitEstimate(t *testing.T) {
	t.Parallel()

	text := agent.Input{Text: "a short prompt"}

	t.Run("text_only", func(t *testing.T) {
		assert.Positive(t, submitEstimate(text, 0))
	})

	// injected pairs are the larger half of a survey, the bucket must count them
	t.Run("before_weighted", func(t *testing.T) {
		withBefore := text
		withBefore.Before = []agent.MessageInfo{{Message: llm.Text(llm.RoleUser, strings.Repeat("payload ", 200))}}
		assert.Greater(t, submitEstimate(withBefore, 0), submitEstimate(text, 0))
	})

	// @ reads have not run yet, so their measured size is carried in separately
	t.Run("pending_carried", func(t *testing.T) {
		assert.Equal(t, submitEstimate(text, 0)+500, submitEstimate(text, 500))
	})
}
