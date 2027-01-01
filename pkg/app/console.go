package app

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/jentfoo/ajent/pkg/mcp"

	"github.com/jentfoo/ajent/llm"
	"github.com/jentfoo/ajent/llm/registry"
	llmtokens "github.com/jentfoo/ajent/llm/tokens"
	"github.com/jentfoo/ajent/pkg/agent"
	"github.com/jentfoo/ajent/pkg/command"
	"github.com/jentfoo/ajent/pkg/config"
	"github.com/jentfoo/ajent/pkg/permit"
	"github.com/jentfoo/ajent/pkg/session"
	"github.com/jentfoo/ajent/pkg/subagent"
	"github.com/jentfoo/ajent/pkg/tokens"
	"github.com/jentfoo/ajent/pkg/tools"
	"github.com/jentfoo/ajent/pkg/tui"
	tuisink "github.com/jentfoo/ajent/pkg/tui/sink"
)

// uiConsole implements command.Console over the objects the driver already
// holds: the UI, model registry, agent state, tool registry and session recorder.
// q is the state gate: while a drain goroutine owns State, writes queue and the
// pump applies them once it exits.
type uiConsole struct {
	ui         *hubUI
	dialogs    *interactionBroker // the brokered dialog surface, nil in tests without one
	set        *config.Set
	reg        *registry.Registry
	thresholds config.ModelThresholds // per-model compaction triggers declared in models.json
	st         *agent.State
	tools      *tools.Registry
	commands   *command.Registry
	rec        *session.Recorder
	sess       *sessRec              // the open transcript, nil when recording is off
	comp       *compactor            // nil when session recording is off
	mcp        mcpAdapter            // the MCP server manager adapter, or nil
	agents     agentsAdapter         // the sub-agent manager adapter, or nil
	permit     *permit.Barrier       // live permission gate, nil when tools are disabled
	hub        *sessionHub           // control plane, rename tracking
	help       *helpController       // docs answers behind /help; nil when the build carried no docs
	bench      *modelBenchController // /model-bench runs; nil without a provider seam
	reload     reloadDeps            // what /reload re-applies beyond the fields above

	// q gates state writes against a live drain goroutine
	q *steerQueue
	// lane serializes applied state writes and the handler reads (Model, Reasoning,
	// Usage) against branch swaps (rewind, fork, the compactor's swap), so a bare
	// State access can never interleave with the transaction replacing what it reads
	lane *stateLane
	// snap is the settled transcript copy mid-turn readers use
	snap *turnSnapshot
	// deferred holds state writes queued while a turn owned State: command
	// handlers from the pump goroutine, control verbs from the executor
	// goroutine. deferMu orders before the state lane, which no lane holder
	// (branch swaps) ever takes.
	deferred []func()
	deferMu  sync.Mutex

	starts *startState // shared with the driver pump
	quit   func()      // idempotent driver quit, /exit and friends

	// refreshBase re-measures the constant request overhead and republishes the
	// bar, for the changes that resize the tool block between turns.
	refreshBase func()

	toneOnce sync.Once // the background query costs a round trip and cannot change
	tone     tui.Tone
}

func (c *uiConsole) Notify(msg string, level tui.Level) { c.ui.Notify(msg, level) }
func (c *uiConsole) Print(markdown string)              { c.ui.Print(markdown) }

func (c *uiConsole) Pick(ctx context.Context, prompt string, items []tui.PickItem, opts tui.PickOptions) (int, error) {
	return c.dialogs.Pick(ctx, prompt, items, opts)
}

func (c *uiConsole) MultiPick(ctx context.Context, prompt string, items []tui.PickItem, opts tui.MultiPickOptions) ([]int, error) {
	return c.dialogs.MultiPick(ctx, prompt, items, opts)
}

func (c *uiConsole) Select(ctx context.Context, prompt string, options []tui.Option) (int, error) {
	return c.dialogs.Select(ctx, prompt, options)
}

func (c *uiConsole) Confirm(ctx context.Context, prompt string) (bool, error) {
	return c.dialogs.Confirm(ctx, prompt)
}

func (c *uiConsole) Input(ctx context.Context, label, placeholder string) (string, error) {
	return c.dialogs.Input(ctx, label, placeholder)
}

func (c *uiConsole) InputSecret(ctx context.Context, label, placeholder string) (string, error) {
	return c.dialogs.InputSecret(ctx, label, placeholder)
}

func (c *uiConsole) ColorProfile() tui.ColorProfile { return c.ui.ColorProfile() }
func (c *uiConsole) SetTheme(pal tui.Palette)       { c.ui.SetTheme(pal) }

// DetectTone reaches the local terminal and is local-only chrome, like
// ColorProfile: serve mode never asks, so nothing promotes past a nil UI.
func (c *uiConsole) DetectTone() tui.Tone {
	c.toneOnce.Do(func() { c.tone = c.ui.DetectTone() })
	return c.tone
}

func (c *uiConsole) Models() *registry.Registry { return c.reg }
func (c *uiConsole) Tools() *tools.Registry     { return c.tools }

// Model, Reasoning and Usage copy the live fields under the state lane, the one
// point every console write and branch swap already holds, so a handler on the
// pump goroutine never races a control verb's write. They return copies, never
// the state pointer.
func (c *uiConsole) Model() llm.Model {
	c.lane.lock()
	defer c.lane.unlock()
	return c.st.Model
}

func (c *uiConsole) Reasoning() llm.ReasoningConfig {
	c.lane.lock()
	defer c.lane.unlock()
	return c.st.Reasoning
}

func (c *uiConsole) Usage() command.UsageSnapshot {
	c.lane.lock()
	defer c.lane.unlock()
	return command.UsageOf(c.st.Tokens)
}

// MCP returns the MCP server manager, nil when none was built. The adapter is
// a struct value, so returning it unwrapped would hand callers a non-nil
// interface over a nil *mcp.Manager and every method call would panic.
func (c *uiConsole) MCP() command.MCPServers {
	if c.mcp.m == nil {
		return nil
	}
	return c.mcp
}
func (c *uiConsole) Commands() *command.Registry { return c.commands }
func (c *uiConsole) Settings() *config.Set       { return c.set }

// SettledMessages returns the transcript for a reader that may run mid-turn:
// the live list at rest, else the copy the last turn end settled.
func (c *uiConsole) SettledMessages() []llm.Message {
	if !c.stateOwned() {
		return c.st.Messages // at rest, the pump serializes every reader and writer
	}
	return c.snap.messages()
}

// stateOwned reports whether a drain goroutine owns or is settling State, so
// console state writes must queue behind it
func (c *uiConsole) stateOwned() bool {
	return c.q.drainLive()
}

// queueState runs fn now when State is at rest, landing any older queued writes
// ahead of it, else queues it for the pump to land once the drain exits and
// says so. Nothing lands until it applies.
func (c *uiConsole) queueState(label string, fn func()) {
	c.deferMu.Lock()
	// the drain check runs under the state lane: dispatch commits the queue's
	// draining mark there, so a caller holding the lane either lands before the
	// next dispatch reads State or sees the drain and defers. The control
	// executor relies on that to mutate console state off the pump.
	c.lane.lock()
	if !c.stateOwned() {
		defer c.lane.unlock() // a panicking fn must not wedge the lane
		defer c.deferMu.Unlock()
		// a drain exit the wake has not flushed yet leaves older writes queued:
		// land them ahead of fn, so the batch cannot overtake this write
		pending := c.deferred
		c.deferred = nil
		for _, p := range pending {
			p()
		}
		fn()
		return
	}
	c.lane.unlock()
	c.deferred = append(c.deferred, fn)
	c.deferMu.Unlock()
	c.ui.Notify(label+" queued; applies after this turn", tui.LevelInfo)
	// a drain that exited between the check and the append leaves no wake to
	// flush this write, so land it now when the state is already free
	c.applyDeferred()
}

// applyState runs one state write under the state lane, so a rewind or fork
// swapping State in place cannot interleave with the bare State writes a queued
// console write makes. Blocking is bounded by one transaction.
func (c *uiConsole) applyState(fn func()) {
	c.lane.lock()
	defer c.lane.unlock()
	fn()
}

// applyDeferred lands queued state writes; a live drain keeps them queued. The
// pump runs this at each dispatch and at drain exit, and each landed write
// joins the state lane like an immediate one
func (c *uiConsole) applyDeferred() {
	c.deferMu.Lock()
	defer c.deferMu.Unlock()
	if len(c.deferred) == 0 || c.stateOwned() {
		return
	}
	pending := c.deferred
	c.deferred = nil
	// deferMu stays held across the claim and the run: a writer arriving
	// mid-batch blocks, then queues behind it or lands after it, never on top
	c.applyState(func() {
		for _, fn := range pending {
			fn()
		}
	})
}

// Agents returns nil when no sub-agent manager was built, so /agents reports
// unavailable instead of calling through a nil *subagent.Manager.
func (c *uiConsole) Agents() command.Agents {
	if c.agents.m == nil {
		return nil
	}
	return c.agents
}

// SaveSetting delegates to the config Set, surfacing warnings and failures.
// Save already updates the in-memory Set, so later reads see the new value.
func (c *uiConsole) SaveSetting(layer, key string, value any) error {
	warns, err := c.set.Save(layer, key, value)
	for _, w := range warns {
		c.ui.Notify(w, tui.LevelWarn)
	}
	return err
}

func (c *uiConsole) SessionName() string {
	entries, ok := sessionEntries(c.sess)
	if !ok {
		return ""
	}
	return session.NameOf(entries)
}

func (c *uiConsole) SetSessionName(name string) error {
	if c.sess == nil || c.rec == nil {
		return errors.New("session recording is off; this session cannot be named")
	}
	canonical, err := session.ValidateName(name)
	if err != nil {
		return err
	}
	if err := c.sess.store.NameConflict(config.Cwd(), canonical, c.sess.w.Path()); err != nil {
		return err
	}
	if err := c.rec.Rename(canonical); err != nil {
		return err
	}
	// a --session create or another rename may have claimed the name between
	// the conflict check and the entry landing. Settle it like a create race.
	effective, note := renameSettle(c.sess.store, config.Cwd(), canonical, c.sess.w.Path(), c.rec)
	if note != "" {
		c.ui.Notify(note, tui.LevelWarn)
	}
	canonical = effective
	c.hub.setSessionName(canonical) // snapshots report the live name
	return nil
}

// keyPermissionMode is the dotted config key driving the live permission barrier.
const keyPermissionMode = "permissions.mode"

// SetSessionSetting applies a dotted key as a session override and records it so a
// resume restores it, mirroring ToolsChanged. permissions.mode is the exception: it
// drives the live barrier but never records a setting_change entry, so a resumed
// session always starts from the configured (or default) mode.
func (c *uiConsole) SetSessionSetting(key string, value any) error {
	if key == keyPermissionMode && c.permit != nil {
		s := fmt.Sprint(value)
		if m, ok := permit.ParseMode(s); ok {
			c.permit.SetMode(m) // the barrier's hook mirrors the segment and event
		}
	}
	if key == "compaction.threshold" {
		c.queueState("compaction threshold", func() { c.applyCompactThreshold(value) })
	}
	if err := c.set.SetSession(key, value); err != nil {
		return err
	}
	if key == "images.block" {
		applyImagesBlock(c.set) // live flip, from the just-applied value
	}
	// permission mode is applied for this run only and never written to a
	// setting_change entry, so it cannot be restored on resume.
	if c.rec != nil && key != keyPermissionMode {
		return c.rec.SettingChange(key, value)
	}
	return nil
}

// ResetSessionSetting clears key's session override so lower config layers apply
// again. The reset records a null setting_change (SeedSession reads it back as a
// removal) except for permissions.mode, which never persists like its override.
func (c *uiConsole) ResetSessionSetting(key string) error {
	if err := c.set.ClearSession(key); err != nil {
		return err
	}
	if c.rec != nil && key != keyPermissionMode {
		if err := c.rec.SettingChange(key, nil); err != nil {
			return err
		}
	}
	c.reapplyResolved(key)
	return nil
}

// reapplyResolved refreshes the live surface key's override had driven, reading
// the resolved settings that now fold every lower layer. Startup-only keys are
// absent: their objects read config only at startup or /reload.
func (c *uiConsole) reapplyResolved(key string) {
	switch {
	case key == keyPermissionMode:
		if c.permit == nil {
			return
		}
		// the resolved mode is authoritative on every start, so it is what a reset returns to
		if m, ok := permit.ParseMode(c.set.Settings().Permissions.Mode); ok {
			c.permit.SetMode(m) // the barrier's hook mirrors the segment and event
		}
	case key == "compaction.threshold":
		v := c.set.Settings().Compaction.Threshold
		c.queueState("compaction threshold", func() { c.applyCompactThreshold(v) })
	case key == "images.block":
		applyImagesBlock(c.set)
	case key == "tools.enabled" && c.tools != nil:
		// mirrors ToolsChanged's live side effects, minus its re-recording
		c.tools.SetEnabled(c.set.Settings().Tools.Enabled)
		if c.mcp.m != nil {
			c.mcp.RefreshStatus()
		}
		if c.starts.committed.marked() {
			c.refreshBase()
		}
	case key == "model":
		c.reapplyModel()
	case key == "reasoning" || strings.HasPrefix(key, "reasoning."):
		c.reapplyReasoning()
	}
}

// reapplyModel switches back onto the configured model when one resolves, so a
// reset undoes a /model override live instead of at the next start. An unset or
// unresolvable default keeps the running model.
func (c *uiConsole) reapplyModel() {
	key := c.set.Settings().Model
	if key == "" || key == c.Model().Key() {
		return
	}
	m, err := c.reg.Resolve(key)
	if err != nil {
		c.ui.Notify("model: configured default unavailable: "+err.Error(), tui.LevelWarn)
		return
	}
	c.queueState("model "+key, func() {
		c.applyModel(m) // silent rebase: the reset already dropped any override
	})
}

// reapplyReasoning rebuilds the live reasoning config from the resolved settings,
// mirroring what a fresh start derives.
func (c *uiConsole) reapplyReasoning() {
	rc := reasoningFor(c.set.Settings().Reasoning, c.Model())
	hide := c.set.Settings().Reasoning.Hide
	c.queueState("reasoning", func() {
		c.st.Reasoning = rc
		c.st.HideThinking = hide
		c.ui.SetStatusSegment(segment(segReasoning, levelOrEmpty(rc), ""))
	})
}

// SetThinkingHidden gates whether thinking streams to the UI. The command
// package's editors record the reasoning.hide session setting themselves, and
// this applies the live half.
func (c *uiConsole) SetThinkingHidden(hide bool) {
	c.queueState("reasoning", func() { c.st.HideThinking = hide })
}

// applyCompactThreshold re-resolves the live model's compaction point, so a
// /settings edit moves the trigger, context bar and compaction tail at once
// instead of waiting for a restart. A new point also re-arms automatic retries
// after an earlier fold could not reduce the session.
func (c *uiConsole) applyCompactThreshold(value any) {
	f, ok := value.(float64)
	if !ok {
		return
	}
	m, err := c.reg.Resolve(c.st.Model.Key())
	if err != nil {
		return
	}
	c.st.Model = m
	// the edit names the new default; a model declaring its own keeps it
	th, ok := c.thresholds[m.Key()]
	if !ok {
		th = f
	}
	at := tokens.CompactAt(m.ContextWindow, th)
	if c.comp != nil {
		c.comp.resumeAuto()
	}
	t := c.st.Tokens
	t.SetWindow(m, at) // keeps every context term, SetModel would blank the bar
	c.ui.SetContext(tuisink.ContextInfo(t.Context()))
}

func (c *uiConsole) SetModel(m llm.Model) {
	// picking the already-active model is a no-op: nothing to rebase, record or
	// announce, so a stray /model does not spam the history with an unchanged line.
	if c.st != nil && m.Key() == c.Model().Key() {
		return
	}
	c.queueState("model "+m.Key(), func() {
		c.applyModel(m)
		// record a session override so Explain and Settings report (session), keeping
		// the choice for this run without rewriting any config layer.
		_ = c.set.SetSession("model", m.Key())
		c.ui.Notify("model: "+m.Key(), tui.LevelInfo)
		if c.rec != nil {
			c.rec.ModelChange(m, "command")
		}
	})
}

// applyModel rebases the registry, agent state, token ledger and status line onto
// m without persisting or recording anything, so /reload can adopt a model the
// config files name without pinning a session override. Unconditional: the same
// key can now carry a different window or threshold.
func (c *uiConsole) applyModel(m llm.Model) {
	// keep the stored reasoning override untouched so a temporary switch does not lose
	// the user's choice. Recompute only the live effective level for display (buildRequest
	// already clamps requests) from the raw preference, restoring it on switching back.
	lvl := llm.LevelMedium
	// "default" is the module's no-directive state, not an ajent level: ajent
	// always sends one, so it reads like an unparsable name and falls back
	if parsed, ok := llm.ParseLevel(c.set.Settings().Reasoning.Level); ok && parsed != llm.LevelUnset {
		lvl = parsed
	}
	c.st.Model = m
	c.st.Reasoning.Level = llm.ClampLevel(m, lvl)
	c.reg.SetActive(m)
	if c.comp != nil {
		c.comp.resumeAuto() // a different window may reduce where the last one could not
	}
	showReasoningIndicator(c.ui, c.set, c.st)

	// rebase the ledger onto the new model, dropping every context term for its
	// window and reserve, so a mid-session /model rescales the bar immediately.
	t := c.st.Tokens
	t.SetModel(c.st.Model, compactFor(c.thresholds, compactionDefault(c.set), c.st.Model))
	c.ui.SetModelOf(c.st.Model)
	// SetModel zeroed the ledger, so Used would read empty regardless of real
	// occupancy. Remeasure against the actual in-memory messages: a switch to a
	// smaller window must reflect that it now overflows, or threshold auto-compaction
	// could never fire on this model.
	t.Reseed(llmtokens.EstimateFor(c.st.Model, c.st.Reasoning.Retain, c.st.Messages))
	c.ui.SetContext(tuisink.ContextInfo(t.Context()))
}

func (c *uiConsole) SetReasoning(rc llm.ReasoningConfig) {
	c.queueState("reasoning "+rc.Level.String(), func() { c.applyReasoning(rc) })
}

// applyReasoning sets the live reasoning config. Persistence belongs to the
// editor that owns the change, so resolved values never latch into a layer.
func (c *uiConsole) applyReasoning(rc llm.ReasoningConfig) {
	c.st.Reasoning = rc
	// keep the status indicator in step with a non-default level.
	c.ui.SetStatusSegment(segment(segReasoning, levelOrEmpty(rc), ""))
	c.ui.Notify("reasoning: "+rc.Level.String(), tui.LevelInfo)
}

func (c *uiConsole) ToolsChanged() {
	if c.tools == nil {
		return
	}
	// the dotted config key, applySetting still accepts the legacy "tools" alias
	names := c.tools.Names()
	_ = c.set.SetSession("tools.enabled", names)
	if c.rec != nil {
		_ = c.rec.SettingChange("tools.enabled", names)
	}
	if c.mcp.m != nil {
		// late registrations consult this set, so a reshape stays authoritative over
		// the snapshot taken when the run resumed
		c.mcp.SetRestore(names)
		c.mcp.RefreshStatus()
	}
	// a wider tool block occupies context immediately, not at the next turn. Before
	// the block is committed schemas are not in the base at all, so nothing to redo.
	if c.starts.committed.marked() {
		c.refreshBase()
	}
}

// Dispatched reports whether this run has sent a prompt. A resumed session
// reports false until its first prompt, keeping /tools selection free.
func (c *uiConsole) Dispatched() bool {
	return c.starts.dispatched.marked()
}

// Compact reduces the session context toward the compaction threshold. An empty
// instructions string runs an unguided pass, refused while a turn streams.
func (c *uiConsole) Compact(ctx context.Context, instructions string) error {
	if c.comp == nil {
		c.ui.Notify("compaction needs an open session", tui.LevelWarn)
		return nil
	}
	_, err := c.comp.run(ctx, nil, agent.CompactManual, instructions)
	return err
}

// Help answers one question about ajent from the embedded docs. It returns at
// once: the answer lands on its own goroutine through Print and notices.
func (c *uiConsole) Help(ctx context.Context, question string) error {
	if c.help == nil { // unwired docs warn instead of panicking or calling
		c.ui.Notify("help unavailable: this build carries no embedded docs", tui.LevelWarn)
		return nil
	}
	c.help.ask(ctx, question)
	return nil
}

// StartModelBench hands the picked models to the bench controller, which runs
// on its own goroutine. The session is never touched: the models under bench
// are request targets only, so State, the registry's active model and the
// ledger stay exactly as they were.
func (c *uiConsole) StartModelBench(ctx context.Context, models []llm.Model, concurrent bool) error {
	return c.bench.start(ctx, models, concurrent)
}

func (c *uiConsole) Exit() {
	c.quit()
}

// turnSnapshot keeps a stable copy of the transcript as of the last turn end, the
// one source off-loop readers (/copy) may read while a turn still appends.
type turnSnapshot struct {
	agent.NopSink
	st  *agent.State
	mu  sync.Mutex
	msg []llm.Message
}

// seed installs the starting transcript, before any turn runs.
func (s *turnSnapshot) seed(msg []llm.Message) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.msg = msg
}

// TurnEnd snapshots the transcript on the loop goroutine, which owns it here.
func (s *turnSnapshot) TurnEnd(agent.TurnResult) {
	msg := slices.Clone(s.st.Messages)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.msg = msg
}

// messages returns the last settled transcript copy.
func (s *turnSnapshot) messages() []llm.Message {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.msg
}

// mcpAdapter adapts *mcp.Manager to command.MCPServers so /mcp works without
// pkg/command importing pkg/mcp.
type mcpAdapter struct{ m *mcp.Manager }

func (a mcpAdapter) ServerNames() []string { return a.m.ServerNames() }
func (a mcpAdapter) LoadOnFirstMessage(ctx context.Context) {
	a.m.LoadOnFirstMessage(ctx)
}
func (a mcpAdapter) Status(ctx context.Context) []command.MCPServerStatus {
	src := a.m.Status(ctx)
	out := make([]command.MCPServerStatus, len(src))
	for i, s := range src {
		out[i] = command.MCPServerStatus{
			Name:      s.Name,
			Transport: s.Transport,
			State:     s.State,
			ToolCount: s.ToolCount,
			Latency:   s.Latency,
		}
	}
	return out
}
func (a mcpAdapter) Connect(ctx context.Context, name string) error { return a.m.Connect(ctx, name) }
func (a mcpAdapter) Disconnect(name string)                         { a.m.Disconnect(name) }
func (a mcpAdapter) Reload(ctx context.Context) error               { return a.m.Reload(ctx) }
func (a mcpAdapter) Logs(name string) []string                      { return a.m.Logs(name) }
func (a mcpAdapter) RefreshStatus()                                 { a.m.RefreshStatus() }

// SetRestore keeps a /tools reshape authoritative over tools that register later.
func (a mcpAdapter) SetRestore(names []string) { a.m.SetRestore(names) }

// Groups maps the manager's tool groups onto /tools headers.
func (a mcpAdapter) Groups() []command.MCPGroup {
	src := a.m.ToolGroups()
	out := make([]command.MCPGroup, len(src))
	for i, g := range src {
		out[i] = command.MCPGroup{Source: g.Source, Label: g.Label}
	}
	return out
}

// agentsAdapter adapts *subagent.Manager to command.Agents so /agents works
// without pkg/command importing pkg/subagent.
type agentsAdapter struct{ m *subagent.Manager }

func (a agentsAdapter) List() []command.AgentJob {
	src := a.m.List()
	out := make([]command.AgentJob, len(src))
	for i, j := range src {
		out[i] = command.AgentJob{
			ID:      j.ID,
			Status:  j.Status.String(),
			Task:    j.Task,
			Elapsed: j.Elapsed(), // queue wait for queued/aborted-before-run, else active runtime
		}
	}
	return out
}
func (a agentsAdapter) Stop(id string) error { return a.m.Stop(id) }
func (a agentsAdapter) StopAll() int         { return a.m.StopAll() }

// registryAdapter adapts *tools.Registry to mcp.Registrar so pkg/mcp never imports
// pkg/tools. The State enums are numerically identical, so a direct cast bridges them.
type registryAdapter struct{ reg *tools.Registry }

func (a registryAdapter) Unregister(source string) { a.reg.Unregister(source) }
func (a registryAdapter) ReplaceSource(source string, list []agent.Tool, state func(string) mcp.State) {
	a.reg.ReplaceSource(source, list, func(name string) tools.State { return tools.State(state(name)) })
}
func (a registryAdapter) EnabledNames(source string) []string { return a.reg.EnabledNames(source) }
func (a registryAdapter) DisabledNames(source string) []string {
	return a.reg.DisabledNames(source)
}
func (a registryAdapter) AllNames(source string) []string { return a.reg.AllNames(source) }
func (a registryAdapter) MarkReadOnly(names []string)     { a.reg.MarkReadOnly(names) }

// levelOf maps a warn flag onto the matching notice level.
func levelOf(warn bool) tui.Level {
	if warn {
		return tui.LevelWarn
	}
	return tui.LevelInfo
}

// levelOrEmpty returns the reasoning segment text, or "" at the default level.
func levelOrEmpty(rc llm.ReasoningConfig) string {
	if rc.Level == llm.LevelMedium {
		return ""
	}
	return rc.Level.String()
}

// showReasoningIndicator shows the reasoning level in the status bar when it
// differs from the resolved default, clearing it otherwise.
func showReasoningIndicator(ui *hubUI, set *config.Set, st *agent.State) {
	var text string
	if d, _, ok := set.Explain("reasoning.level"); ok && string(d) != `"medium"` {
		text = st.Reasoning.Level.String() // an explicit config choice stays visible even when clamped
	} else {
		text = levelOrEmpty(st.Reasoning)
	}
	ui.SetStatusSegment(segment(segReasoning, text, ""))
}
