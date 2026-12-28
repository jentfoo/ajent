package app

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jentfoo/ajent/llm"
	llmconfig "github.com/jentfoo/ajent/llm/config"
	"github.com/jentfoo/ajent/llm/registry"
	llmtokens "github.com/jentfoo/ajent/llm/tokens"
	"github.com/jentfoo/ajent/pkg/agent"
	"github.com/jentfoo/ajent/pkg/command"
	"github.com/jentfoo/ajent/pkg/config"
	"github.com/jentfoo/ajent/pkg/session"
	"github.com/jentfoo/ajent/pkg/tokens"
	"github.com/jentfoo/ajent/pkg/tools"
	"github.com/jentfoo/ajent/pkg/tui"
)

func TestUIConsoleMCPNilWithoutManager(t *testing.T) {
	t.Parallel()

	// the adapter is a struct value, so an unwrapped return would hand callers
	// a non-nil interface over a nil manager and every call would panic
	c := &uiConsole{}
	assert.Nil(t, c.MCP())
}

func TestUIConsoleToolsChangedWritesThrough(t *testing.T) {
	t.Parallel()

	reg := tools.New()
	reg.Register(&stubTool{name: "read"}, true)
	reg.Register(&stubTool{name: "bash"}, false)

	set, _, err := config.Load(config.Options{Workspace: t.TempDir()})
	require.NoError(t, err)
	starts := newStartState(false)
	c := &uiConsole{tools: reg, set: set, starts: starts, refreshBase: func() {}}

	assert.NotPanics(t, func() { c.ToolsChanged() })

	// the enabled names land in session settings
	raw, layer, ok := set.Explain("tools.enabled")
	require.True(t, ok)
	assert.Equal(t, "session", layer)
	assert.JSONEq(t, `["read"]`, string(raw))
}

func TestUIConsoleDispatchedVsCommitted(t *testing.T) {
	t.Parallel()

	starts := newStartState(true) // a resumed branch with history
	c := &uiConsole{starts: starts}
	assert.False(t, c.Dispatched())

	starts.dispatched.mark() // the pump dispatches the first prompt
	starts.committed.mark()
	assert.True(t, c.Dispatched())
	assert.True(t, starts.committed.marked()) // dispatch commits the block too
}

func TestUIConsoleSetModel(t *testing.T) {
	t.Run("remasures_ledger", func(t *testing.T) {
		inR, inW, err := os.Pipe()
		require.NoError(t, err)
		outR, outW, err := os.Pipe()
		require.NoError(t, err)

		ui, err := tui.New(tui.Options{In: inR, Out: outW, Mode: tui.ModePlain})
		require.NoError(t, err)
		t.Cleanup(func() {
			ui.Close()
			_ = inR.Close()
			_ = inW.Close()
			_ = outR.Close()
			_ = outW.Close()
		})

		reg, _ := registry.NewRegistry(llmconfig.File{}, nil, registry.RegistryOptions{})
		st := &agent.State{
			Model:  llm.Model{ID: "p/big", ContextWindow: 200000},
			Tokens: tokens.New(llm.Model{ID: "p/big", ContextWindow: 8000}, 0),
		}
		// a nontrivial in-memory context exists before the switch.
		st.Messages = []llm.Message{
			llm.Text(llm.RoleUser, strings.Repeat("x ", 500)), // ~1000+ chars of prose
		}
		tk := st.Tokens
		tk.Add(llmtokens.EstimateMessages(st.Messages)) // the live ledger already tracks them
		require.Greater(t, tk.Context().Used, 1)

		set, _, err := config.Load(config.Options{Workspace: t.TempDir()})
		require.NoError(t, err)
		c := &uiConsole{ui: wrapUI(t, ui), set: set, reg: reg, st: st, lane: newStateLane(), q: &steerQueue{}}
		// switching to a smaller window must not leave Used at zero.
		c.SetModel(llm.Model{ID: "p/small", ContextWindow: 8000})

		assert.Greater(t, tk.Context().Used, 100)
	})

	t.Run("no_change_silent", func(t *testing.T) {
		inR, inW, err := os.Pipe()
		require.NoError(t, err)
		outR, outW, err := os.Pipe()
		require.NoError(t, err)

		ui, err := tui.New(tui.Options{In: inR, Out: outW, Mode: tui.ModePlain})
		require.NoError(t, err)
		t.Cleanup(func() {
			ui.Close()
			_ = inR.Close()
			_ = inW.Close()
			_ = outR.Close()
			_ = outW.Close()
		})

		reg, _ := registry.NewRegistry(llmconfig.File{}, nil, registry.RegistryOptions{})
		active := llm.Model{Provider: "p", ID: "same"}
		st := &agent.State{
			Model:  active,
			Tokens: tokens.New(active, 0),
		}

		// a real recorder so we can assert what does (and does not) get recorded
		trPath := filepath.Join(t.TempDir(), "s.jsonl")
		w, err := session.Create(trPath, session.SessionData{Version: session.Version()})
		require.NoError(t, err)
		set, _, err := config.Load(config.Options{Workspace: t.TempDir()})
		require.NoError(t, err)
		c := &uiConsole{ui: wrapUI(t, ui), set: set, reg: reg, st: st, rec: session.NewRecorder(w), lane: newStateLane(), q: &steerQueue{}}

		// re-selecting the same model must not record a change.
		c.SetModel(active)
		assert.NotContains(t, readFileString(t, trPath), "model_change")

		// selecting a different model still records the switch.
		c.SetModel(llm.Model{Provider: "p", ID: "other"})
		assert.Contains(t, readFileString(t, trPath), "model_change")
	})

	t.Run("keeps_session_only", func(t *testing.T) {
		// not parallel: t.Setenv pins AJENT_HOME for the user layer path

		home := t.TempDir()
		t.Setenv("AJENT_HOME", home)
		userCfg := filepath.Join(home, "config.json")

		inR, inW, err := os.Pipe()
		require.NoError(t, err)
		outR, outW, err := os.Pipe()
		require.NoError(t, err)
		ui, err := tui.New(tui.Options{In: inR, Out: outW, Mode: tui.ModePlain})
		require.NoError(t, err)
		t.Cleanup(func() {
			ui.Close()
			_ = inR.Close()
			_ = inW.Close()
			_ = outR.Close()
			_ = outW.Close()
		})

		set, _, err := config.Load(config.Options{Workspace: t.TempDir()})
		require.NoError(t, err)
		reg, _ := registry.NewRegistry(llmconfig.File{}, nil, registry.RegistryOptions{})
		active := llm.Model{Provider: "p", ID: "first"}
		st := &agent.State{Model: active, Tokens: tokens.New(active, 0)}
		c := &uiConsole{ui: wrapUI(t, ui), set: set, reg: reg, st: st, lane: newStateLane(), q: &steerQueue{}}

		// the same-model no-op must not create the file.
		c.SetModel(active)
		assert.NoFileExists(t, userCfg)

		c.SetModel(llm.Model{Provider: "p", ID: "picked"})

		// the change lands as a session override only, so no config layer is written.
		assert.NoFileExists(t, userCfg)
		rv, src, ok := set.Explain("model")
		require.True(t, ok)
		assert.Equal(t, "session", src)
		assert.JSONEq(t, `"p/picked"`, string(rv))
	})

	t.Run("preserves_reasoning_intent", func(t *testing.T) {
		// not parallel: t.Setenv pins AJENT_HOME for the user layer path

		home := t.TempDir()
		t.Setenv("AJENT_HOME", home)

		inR, inW, err := os.Pipe()
		require.NoError(t, err)
		outR, outW, err := os.Pipe()
		require.NoError(t, err)
		ui, err := tui.New(tui.Options{In: inR, Out: outW, Mode: tui.ModePlain})
		require.NoError(t, err)
		t.Cleanup(func() {
			ui.Close()
			_ = inR.Close()
			_ = inW.Close()
			_ = outR.Close()
			_ = outW.Close()
		})

		set, _, err := config.Load(config.Options{Workspace: t.TempDir()})
		require.NoError(t, err)
		reg, _ := registry.NewRegistry(llmconfig.File{}, nil, registry.RegistryOptions{})
		reasoning := llm.Model{
			Provider: "p", ID: "claude",
			Caps: llm.Capabilities{Reasoning: true},
		}
		st := &agent.State{Model: reasoning, Tokens: tokens.New(reasoning, 0)}
		c := &uiConsole{ui: wrapUI(t, ui), set: set, reg: reg, st: st, lane: newStateLane(), q: &steerQueue{}}

		// the user's explicit level choice persists as a session override, the
		// /reasoning pick owns that leaf now
		require.NoError(t, c.SetSessionSetting("reasoning.level", "high"))
		c.SetReasoning(llm.ReasoningConfig{Level: llm.LevelHigh})

		// switching to a model that cannot reason clamps only the live effective level.
		c.SetModel(llm.Model{Provider: "p", ID: "small"})
		assert.Equal(t, llm.LevelOff, st.Reasoning.Level)
		rl, layer, ok := set.Explain("reasoning.level")
		require.True(t, ok)
		assert.Equal(t, "session", layer)
		assert.JSONEq(t, `"high"`, string(rl)) // stored intent survives

		// switching back restores the user's original choice.
		c.SetModel(reasoning)
		assert.Equal(t, llm.LevelHigh, st.Reasoning.Level)
	})
}

func TestUIConsoleMutatorsQueueMidTurn(t *testing.T) {
	t.Parallel()

	ui := newPumpTestUI(t)
	release := make(chan struct{})
	entered := make(chan struct{})

	p := &llm.ScriptedProvider{Turns: []llm.ScriptedTurn{
		{Events: mainToolTurn()},
		{Events: textTurn("done")},
	}}
	st := &agent.State{Model: llm.Model{ID: "big", Provider: "p"}, Tokens: tokens.New(llm.Model{ID: "big", Provider: "p"}, 0)}
	ag := agent.New(st, agent.Options{
		Provider: func(llm.Model) (llm.Provider, error) { return p, nil },
		Sinks:    []agent.Sink{agent.NopSink{}},
		Tools:    singleToolSet{tool: holdBash{release: release, entered: entered}},
		Env:      agent.Environment{Cwd: "/repo", OS: "linux/amd64"},
	})

	set, _, err := config.Load(config.Options{Workspace: t.TempDir()})
	require.NoError(t, err)
	reg, _ := registry.NewRegistry(llmconfig.File{}, nil, registry.RegistryOptions{})
	waitReady, takeReady := stagePair(t)
	q := newSteerQueue(&fakeQueueUI{}, func(int) {}, waitReady, takeReady, noopDrop)
	c := &uiConsole{ui: wrapUI(t, ui), set: set, reg: reg, st: st, q: q, lane: newStateLane()}

	starts := newStartState(false)
	var drain drainWaiter
	q.offer(agent.Input{Text: "run"}, "run", 0) // marks draining, like the pump
	startDrain(wrapUI(t, ui), false, ag, q, []agent.Input{{Text: "run"}}, starts, planHooks{}, &drain, armedQueue(t, q))

	<-entered // the turn owns State from here until it settles

	modelBefore := st.Model.Key()
	reasoningBefore := st.Reasoning
	c.SetModel(llm.Model{Provider: "p", ID: "small"})
	c.SetReasoning(llm.ReasoningConfig{Level: llm.LevelHigh})
	assert.Equal(t, modelBefore, st.Model.Key()) // queued, nothing moved
	assert.Equal(t, reasoningBefore, st.Reasoning)
	assert.NotEqual(t, "session", set.Source("model")) // and nothing was recorded

	c.applyDeferred() // the drain is still live, the queue holds
	assert.Equal(t, modelBefore, st.Model.Key())

	close(release) // unpin the tool call so the turn can end
	drain.wait(5 * time.Second)

	c.applyDeferred() // what the drain-exit wake line triggers
	assert.Equal(t, "p/small", st.Model.Key())
	assert.Equal(t, llm.LevelHigh, st.Reasoning.Level)
	assert.Equal(t, "session", set.Source("model"))
}

// deferRig wires one console over a fresh state for the deferred-write tests:
// offer marks the drain the way a dispatch does, stopDrain ends it the way a
// turn exit does, and every write records its landing order.
type deferRig struct {
	c       *uiConsole
	st      *agent.State
	q       *steerQueue
	applied []string // landing order, read only after every writer joined
}

func newDeferRig(t *testing.T) *deferRig {
	t.Helper()

	st := &agent.State{
		Model:  llm.Model{ID: "big", Provider: "p"},
		Tokens: tokens.New(llm.Model{ID: "big", Provider: "p"}, 0),
	}
	waitReady, takeReady := stagePair(t)
	q := newSteerQueue(&fakeQueueUI{}, func(int) {}, waitReady, takeReady, noopDrop)
	return &deferRig{
		c:  &uiConsole{ui: wrapUI(t, newPumpTestUI(t)), st: st, q: q, lane: newStateLane()},
		st: st,
		q:  q,
	}
}

// switchTo builds one state write that moves the model onto id and records
// the landing under name.
func (r *deferRig) switchTo(name, id string) func() {
	return func() {
		r.st.Model = llm.Model{ID: id, Provider: "p"}
		r.applied = append(r.applied, name)
	}
}

func TestUIConsoleDeferredWriteOrder(t *testing.T) {
	t.Parallel()

	t.Run("queued_writes_land_in_order", func(t *testing.T) {
		r := newDeferRig(t)

		r.q.offer(agent.Input{Text: "run"}, "run", 0) // marks draining, like the pump
		r.c.queueState("model one", r.switchTo("one", "m1"))
		r.c.queueState("model two", r.switchTo("two", "m2"))
		assert.Equal(t, "big", r.st.Model.ID) // queued behind the drain, nothing moved

		r.q.stopDrain()
		r.c.applyDeferred() // what the drain-exit wake line triggers
		assert.Equal(t, []string{"one", "two"}, r.applied)
		assert.Equal(t, "m2", r.st.Model.ID) // the later submission wins
	})

	t.Run("inline_write_lands_queued_first", func(t *testing.T) {
		r := newDeferRig(t)

		r.q.offer(agent.Input{Text: "run"}, "run", 0) // marks draining, like the pump
		r.c.queueState("model one", r.switchTo("one", "m1"))
		r.q.stopDrain() // the wake has not run, one is still queued

		// the at-rest write lands the stranded batch ahead of itself
		r.c.queueState("model two", r.switchTo("two", "m2"))
		assert.Equal(t, []string{"one", "two"}, r.applied)
		assert.Equal(t, "m2", r.st.Model.ID)
	})

	t.Run("batch_holds_off_inline_write", func(t *testing.T) {
		r := newDeferRig(t)

		r.q.offer(agent.Input{Text: "run"}, "run", 0) // marks draining, like the pump
		r.c.queueState("model one", r.switchTo("one", "m1"))
		r.q.stopDrain()

		// the hook parks the first claimant (the batch), later claims run free
		parked := make(chan struct{})
		release := make(chan struct{})
		var first atomic.Bool
		r.c.lane.hook = func() {
			if !first.CompareAndSwap(false, true) {
				return
			}
			close(parked)
			<-release
		}

		batch := make(chan struct{})
		go func() {
			defer close(batch)
			r.c.applyDeferred()
		}()
		<-parked // the batch took the queue and paused before its lane claim

		wrote := make(chan struct{})
		go func() {
			defer close(wrote)
			r.c.queueState("model two", r.switchTo("two", "m2"))
		}()
		// deferMu held across the claim parks the inline writer behind the
		// batch. deferMu already free means the racy order: the inline write
		// completes here and the batch lands on top of it
		if r.c.deferMu.TryLock() {
			r.c.deferMu.Unlock()
			<-wrote
		}
		close(release)
		<-batch
		<-wrote

		assert.Equal(t, []string{"one", "two"}, r.applied) // each once, batch ahead
		assert.Equal(t, "m2", r.st.Model.ID)               // the later submission wins
	})
}

func TestUIConsoleSettledMessages(t *testing.T) {
	t.Parallel()

	settled := []llm.Message{llm.Text(llm.RoleUser, "before")}
	live := append(slices.Clone(settled), llm.Text(llm.RoleAssistant, "streaming"))
	st := &agent.State{Messages: live}
	snap := &turnSnapshot{st: st}
	snap.seed(settled)

	waitReady, takeReady := stagePair(t)
	q := newSteerQueue(&fakeQueueUI{}, func(int) {}, waitReady, takeReady, noopDrop)
	c := &uiConsole{st: st, q: q, snap: snap}

	q.offer(agent.Input{Text: "run"}, "run", 0) // marks draining, like the pump
	assert.Equal(t, settled, c.SettledMessages())

	q.stopDrain()
	assert.Equal(t, live, c.SettledMessages())
}

func TestUIConsoleStateReads(t *testing.T) {
	t.Parallel()

	m := llm.Model{Provider: "p", ID: "m", ContextWindow: 200000}
	medium := llm.ReasoningConfig{Level: llm.LevelMedium, Retain: llm.RetainAll}
	st := &agent.State{Model: m, Reasoning: medium, Tokens: tokens.New(m, 0)}
	st.Tokens.Response("p/m", llm.Usage{Input: 1000, Output: 200}, 900, true)
	set, _, err := config.Load(config.Options{Workspace: t.TempDir()})
	require.NoError(t, err)
	reg, _ := registry.NewRegistry(llmconfig.File{}, nil, registry.RegistryOptions{})
	waitReady, takeReady := stagePair(t)
	q := newSteerQueue(&fakeQueueUI{}, func(int) {}, waitReady, takeReady, noopDrop)
	c := &uiConsole{ui: wrapUI(t, newPumpTestUI(t)), set: set, reg: reg, st: st, lane: newStateLane(), q: q}

	t.Run("copies_live_fields", func(t *testing.T) {
		assert.Equal(t, m, c.Model())
		assert.Equal(t, medium, c.Reasoning())
		assert.Equal(t, command.UsageOf(st.Tokens), c.Usage())
	})

	t.Run("sees_landed_write", func(t *testing.T) {
		c.SetReasoning(llm.ReasoningConfig{Level: llm.LevelHigh})
		assert.Equal(t, llm.LevelHigh, c.Reasoning().Level)
	})

	// a live drain keeps the write queued, so the read stays at the last landed
	// value until the pump flushes it
	t.Run("queued_write_stays_unread", func(t *testing.T) {
		before := c.Reasoning()
		q.offer(agent.Input{Text: "run"}, "run", 0) // marks draining, like the pump
		c.SetReasoning(llm.ReasoningConfig{Level: llm.LevelLow})
		assert.Equal(t, before, c.Reasoning())

		q.stopDrain()
		c.applyDeferred()
		assert.Equal(t, llm.LevelLow, c.Reasoning().Level)
	})
}

func TestTurnSnapshotMidTurn(t *testing.T) {
	t.Parallel()

	release := make(chan struct{})
	entered := make(chan struct{})

	st := &agent.State{
		Model:    llm.Model{ID: "m", Provider: "p"},
		Tokens:   tokens.New(llm.Model{ID: "m", Provider: "p"}, 0),
		Messages: []llm.Message{llm.Text(llm.RoleAssistant, "earlier")},
	}
	snap := &turnSnapshot{st: st}
	snap.seed(st.Messages)

	p := &llm.ScriptedProvider{Turns: []llm.ScriptedTurn{
		{Events: mainToolTurn()},
		{Events: textTurn("done")},
	}}
	ag := agent.New(st, agent.Options{
		Provider: func(llm.Model) (llm.Provider, error) { return p, nil },
		Sinks:    []agent.Sink{agent.NopSink{}, snap},
		Tools:    singleToolSet{tool: holdBash{release: release, entered: entered}},
		Env:      agent.Environment{Cwd: "/repo", OS: "linux/amd64"},
	})
	go func() { _ = ag.Prompt(t.Context(), agent.Input{Text: "run"}) }()

	<-entered // mid-turn: the copy still holds the seed
	require.Len(t, snap.messages(), 1)

	close(release)
	require.Eventually(t, func() bool {
		msgs := snap.messages()
		return len(msgs) > 1 && msgs[len(msgs)-1].Role == llm.RoleAssistant
	}, 5*time.Second, time.Millisecond)
}

// readFileString returns a file's contents as text for assertions.
func readFileString(t *testing.T, path string) string {
	t.Helper()

	b, err := os.ReadFile(path)
	require.NoError(t, err)
	return string(b)
}

func TestUIConsoleSetSessionSettingAppliesCompactThreshold(t *testing.T) {
	t.Parallel()

	inR, inW, err := os.Pipe()
	require.NoError(t, err)
	outR, outW, err := os.Pipe()
	require.NoError(t, err)

	ui, err := tui.New(tui.Options{In: inR, Out: outW, Mode: tui.ModePlain})
	require.NoError(t, err)
	t.Cleanup(func() {
		ui.Close()
		_ = inR.Close()
		_ = inW.Close()
		_ = outR.Close()
		_ = outW.Close()
	})

	f := llmconfig.File{Providers: map[string]llmconfig.ProviderConfig{
		"p": {Flavor: llm.FlavorAnthropic, Models: []llmconfig.ModelConfig{
			{ID: "big", ContextWindow: ptrTo(200000)},
		}},
	}}
	reg, _ := registry.NewRegistry(f, nil, registry.RegistryOptions{})
	model, err := reg.Resolve("p/big")
	require.NoError(t, err)

	st := &agent.State{Model: model, Tokens: tokens.New(model, 0)}
	st.Messages = []llm.Message{llm.Text(llm.RoleUser, strings.Repeat("x ", 500))}
	tk := st.Tokens
	tk.Add(llmtokens.EstimateMessages(st.Messages))
	used := tk.Context().Used
	require.Greater(t, used, 1)

	set, _, err := config.Load(config.Options{Workspace: t.TempDir()})
	require.NoError(t, err)
	comp := &compactor{}
	comp.autoDisabled.Store(true)
	comp.stalled.Store(true)
	comp.warned.Store(true)
	c := &uiConsole{ui: wrapUI(t, ui), set: set, reg: reg, thresholds: config.ModelThresholds{}, st: st, comp: comp, lane: newStateLane(), q: &steerQueue{}}
	require.NoError(t, c.SetSessionSetting("compaction.threshold", 0.5))

	assert.Equal(t, 100000, tk.Context().Compact) // a fraction of the 200k window
	assert.Equal(t, used, tk.Context().Used)
	assert.False(t, comp.autoDisabled.Load())
	assert.False(t, comp.stalled.Load())
	assert.False(t, comp.warned.Load())
}

func TestUIConsoleImagesBlock(t *testing.T) {
	// not parallel: every case pins the process-wide images flag

	t.Run("live_flip_without_reset", func(t *testing.T) {
		set := loadTestConfig(t)
		tools.SetImagesEnabled(false)
		t.Cleanup(func() { tools.SetImagesEnabled(true) })

		c := &uiConsole{set: set}
		require.NoError(t, c.SetSessionSetting("images.block", false))
		assert.True(t, tools.ImagesEnabled())
		require.NoError(t, c.SetSessionSetting("images.block", true))
		assert.False(t, tools.ImagesEnabled())
	})

	t.Run("reset_returns_to_config", func(t *testing.T) {
		set := loadTestConfig(t)
		tools.SetImagesEnabled(false)
		t.Cleanup(func() { tools.SetImagesEnabled(true) })

		c := &uiConsole{set: set}
		require.NoError(t, c.SetSessionSetting("images.block", true))
		assert.False(t, tools.ImagesEnabled())
		require.NoError(t, c.ResetSessionSetting("images.block"))
		assert.True(t, tools.ImagesEnabled()) // the config default (block off) applies again
	})
}

func TestUIConsolePermissionModeAppliesButNotRecorded(t *testing.T) {
	t.Parallel()

	reg := tools.New()
	reg.Register(&stubTool{name: "read"}, true)
	barrier := wiredBarrier(reg)
	set, _, err := config.Load(config.Options{Workspace: t.TempDir()})
	require.NoError(t, err)

	c := &uiConsole{set: set, permit: barrier}
	require.Equal(t, "allow-read", barrier.Mode().String())

	require.NoError(t, c.SetSessionSetting("permissions.mode", "auto"))
	assert.Equal(t, "auto", barrier.Mode().String()) // applied live
}

func ptrTo[T any](v T) *T { return &v }

func TestUIConsoleResetSessionSettingReappliesLive(t *testing.T) {
	// not parallel: every subtest asserts against the compiled-in defaults, so
	// AJENT_HOME must pin away any real user config for the whole test
	t.Setenv("AJENT_HOME", t.TempDir())

	t.Run("compact_threshold_returns_to_default", func(t *testing.T) {
		ui := newPumpTestUI(t)
		f := llmconfig.File{Providers: map[string]llmconfig.ProviderConfig{
			"p": {Flavor: llm.FlavorAnthropic, Models: []llmconfig.ModelConfig{
				{ID: "big", ContextWindow: ptrTo(200000)},
			}},
		}}
		reg, _ := registry.NewRegistry(f, nil, registry.RegistryOptions{})
		model, err := reg.Resolve("p/big")
		require.NoError(t, err)

		st := &agent.State{Model: model, Tokens: tokens.New(model, 0)}
		set, _, err := config.Load(config.Options{Workspace: t.TempDir()})
		require.NoError(t, err)
		c := &uiConsole{ui: wrapUI(t, ui), set: set, reg: reg, st: st, lane: newStateLane(), q: &steerQueue{}}

		require.NoError(t, c.SetSessionSetting("compaction.threshold", 0.5))
		assert.Equal(t, 100000, st.Tokens.Context().Compact)
		require.NoError(t, c.ResetSessionSetting("compaction.threshold"))
		assert.InDelta(t, 0.8, set.Settings().Compaction.Threshold, 1e-09)
		assert.Equal(t, 160000, st.Tokens.Context().Compact) // the compiled-in default again
	})

	t.Run("reasoning_falls_back_to_resolved", func(t *testing.T) {
		ui := newPumpTestUI(t)
		f := llmconfig.File{Providers: map[string]llmconfig.ProviderConfig{
			"p": {Flavor: llm.FlavorAnthropic, Models: []llmconfig.ModelConfig{
				{ID: "big", ContextWindow: ptrTo(200000), Reasoning: ptrTo(true)},
			}},
		}}
		reg, _ := registry.NewRegistry(f, nil, registry.RegistryOptions{})
		model, err := reg.Resolve("p/big")
		require.NoError(t, err)
		st := &agent.State{Model: model, Tokens: tokens.New(model, 0)}
		set, _, err := config.Load(config.Options{Workspace: t.TempDir()})
		require.NoError(t, err)
		c := &uiConsole{ui: wrapUI(t, ui), set: set, reg: reg, st: st, lane: newStateLane(), q: &steerQueue{}}

		c.SetReasoning(llm.ReasoningConfig{Level: llm.LevelHigh})
		require.NoError(t, c.SetSessionSetting("reasoning.level", "high"))
		assert.Equal(t, llm.LevelHigh, st.Reasoning.Level)
		require.NoError(t, c.ResetSessionSetting("reasoning.level"))
		assert.Equal(t, llm.LevelMedium, st.Reasoning.Level) // the compiled-in default
		_, layer, ok := set.Explain("reasoning.level")
		require.True(t, ok)
		assert.Equal(t, "default", layer)
	})

	t.Run("permission_mode_returns_to_configured", func(t *testing.T) {
		reg := tools.New()
		reg.Register(&stubTool{name: "read"}, true)
		barrier := wiredBarrier(reg)
		set, _, err := config.Load(config.Options{Workspace: t.TempDir()})
		require.NoError(t, err)

		c := &uiConsole{set: set, permit: barrier}
		require.NoError(t, c.SetSessionSetting("permissions.mode", "auto"))
		assert.Equal(t, "auto", barrier.Mode().String())
		require.NoError(t, c.ResetSessionSetting("permissions.mode"))
		assert.Equal(t, "allow-read", barrier.Mode().String()) // the configured default
	})
}

func TestUIConsoleResetModelSwitchesBackToConfigured(t *testing.T) {
	// not parallel: t.Setenv pins AJENT_HOME for the user layer path
	t.Setenv("AJENT_HOME", t.TempDir())

	home, err := config.UserPath(config.ConfigFileName)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(home, []byte(`{"model":"p/big"}`), 0o600))

	ui := newPumpTestUI(t)
	f := llmconfig.File{Providers: map[string]llmconfig.ProviderConfig{
		"p": {Flavor: llm.FlavorAnthropic, Models: []llmconfig.ModelConfig{
			{ID: "big", ContextWindow: ptrTo(200000)},
			{ID: "small", ContextWindow: ptrTo(10000)},
		}},
	}}
	reg, _ := registry.NewRegistry(f, nil, registry.RegistryOptions{})
	big, err := reg.Resolve("p/big")
	require.NoError(t, err)
	small, err := reg.Resolve("p/small")
	require.NoError(t, err)

	st := &agent.State{Model: big, Tokens: tokens.New(big, 0)}
	set, _, err := config.Load(config.Options{Workspace: t.TempDir()})
	require.NoError(t, err)
	c := &uiConsole{ui: wrapUI(t, ui), set: set, reg: reg, st: st, lane: newStateLane(), q: &steerQueue{}}

	c.SetModel(small) // the override this reset must undo
	assert.Equal(t, "p/small", st.Model.Key())

	require.NoError(t, c.ResetSessionSetting("model"))
	assert.Equal(t, "p/big", st.Model.Key()) // switched back onto the configured model
	_, layer, ok := set.Explain("model")     // and the override is gone, not re-pinned
	require.True(t, ok)
	assert.Equal(t, "user", layer)
}

func TestUIConsoleDefaultModelSuffixApplies(t *testing.T) {
	// not parallel: t.Setenv pins AJENT_HOME for the user layer path
	t.Setenv("AJENT_HOME", t.TempDir())

	f := llmconfig.File{Providers: map[string]llmconfig.ProviderConfig{
		"p": {Flavor: llm.FlavorAnthropic, Models: []llmconfig.ModelConfig{
			{ID: "big", ContextWindow: ptrTo(200000)},
			{ID: "small", ContextWindow: ptrTo(10000)},
		}},
	}}
	reg, _ := registry.NewRegistry(f, nil, registry.RegistryOptions{})
	big, err := reg.Resolve("p/big")
	require.NoError(t, err)

	console := func(model string) *uiConsole {
		home, err := config.UserPath(config.ConfigFileName)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(home, []byte(`{"model":"`+model+`"}`), 0o600))
		set, _, err := config.Load(config.Options{Workspace: t.TempDir()})
		require.NoError(t, err)
		st := &agent.State{Model: big, Tokens: tokens.New(big, 0)}
		ui := newPumpTestUI(t)
		return &uiConsole{ui: wrapUI(t, ui), set: set, reg: reg, st: st,
			lane: newStateLane(), q: &steerQueue{}}
	}

	t.Run("unique_suffix_applies", func(t *testing.T) {
		c := console("ig") // a unique id suffix, per the documented match order
		c.reapplyModel()
		assert.Equal(t, "p/big", c.st.Model.Key())
	})

	t.Run("ambiguous_falls_back", func(t *testing.T) {
		c := console("p/") // both keys contain it
		c.reapplyModel()
		assert.Equal(t, "p/big", c.st.Model.Key())
	})
}

func TestUIConsoleApplyModelDefaultLevel(t *testing.T) {
	// not parallel: t.Setenv pins AJENT_HOME for the user layer path
	t.Setenv("AJENT_HOME", t.TempDir())

	// the module parses "default" as its no-directive zero, but ajent always
	// sends a level, so a config naming it keeps the compiled-in default
	home, err := config.UserPath(config.ConfigFileName)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(home, []byte(`{"reasoning":{"level":"default"}}`), 0o600))
	set, _, err := config.Load(config.Options{Workspace: t.TempDir()})
	require.NoError(t, err)
	reg, _ := registry.NewRegistry(llmconfig.File{}, nil, registry.RegistryOptions{})
	m := llm.Model{Provider: "p", ID: "m", Caps: llm.Capabilities{Reasoning: true}}
	ui := newPumpTestUI(t)
	c := &uiConsole{ui: wrapUI(t, ui), set: set, reg: reg,
		st: &agent.State{Tokens: tokens.New(m, 0)}, lane: newStateLane(), q: &steerQueue{}}

	c.applyModel(m)
	assert.Equal(t, llm.LevelMedium, c.st.Reasoning.Level)
}

func TestUIConsoleReasoningRetainDoesNotLatch(t *testing.T) {
	// not parallel: t.Setenv pins AJENT_HOME for the user layer path
	t.Setenv("AJENT_HOME", t.TempDir())

	ui := newPumpTestUI(t)
	local := llm.Model{Provider: "local", ID: "lm",
		Caps: llm.Capabilities{Reasoning: true, RetainDefault: llm.RetainAll}}
	priced := llm.Model{Provider: "p", ID: "big",
		Caps: llm.Capabilities{Reasoning: true}}
	st := &agent.State{Model: local,
		Reasoning: reasoningFor(config.Reasoning{}, local), Tokens: tokens.New(local, 0)}
	set, _, err := config.Load(config.Options{Workspace: t.TempDir()})
	require.NoError(t, err)
	reg, _ := registry.NewRegistry(llmconfig.File{}, nil, registry.RegistryOptions{})
	c := &uiConsole{ui: wrapUI(t, ui), set: set, reg: reg, st: st, lane: newStateLane(), q: &steerQueue{}}

	require.Equal(t, llm.RetainAll, st.Reasoning.Retain) // the flavor default

	// a level pick through the generic sink, then a switch to priced caps
	c.SetReasoning(llm.ReasoningConfig{Level: llm.LevelHigh, Retain: st.Reasoning.Retain})
	require.NoError(t, c.SetSessionSetting("reasoning.level", "high"))
	c.SetModel(priced)

	_, _, ok := set.Explain("reasoning.retain")
	assert.False(t, ok) // no layer holds the resolved flavor value
}

func TestUIConsoleResetRecordsNullSettingChange(t *testing.T) {
	t.Parallel()

	ui := newPumpTestUI(t)
	path := filepath.Join(t.TempDir(), "s.jsonl")
	w, err := session.Create(path, session.SessionData{Version: session.Version()})
	require.NoError(t, err)
	set, _, err := config.Load(config.Options{Workspace: t.TempDir()})
	require.NoError(t, err)
	c := &uiConsole{ui: wrapUI(t, ui), set: set, rec: session.NewRecorder(w)}

	require.NoError(t, c.SetSessionSetting("compaction.auto", false))
	require.NoError(t, c.ResetSessionSetting("compaction.auto"))

	entries, _, err := session.Read(path)
	require.NoError(t, err)
	ov := session.SettingOverrides(entries)
	assert.JSONEq(t, `null`, string(ov["compaction.auto"]))

	// a resumed run seeds the same map: the reset must drop the override a
	// live Set still holds, leaving the resolved default in charge
	resumed := loadTestConfig(t)
	require.NoError(t, resumed.SetSession("compaction.auto", false))
	assert.False(t, resumed.Settings().Compaction.Auto)
	resumed.SeedSession(ov)
	assert.True(t, resumed.Settings().Compaction.Auto)
}
