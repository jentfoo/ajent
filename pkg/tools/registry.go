package tools

import (
	"context"
	"slices"
	"strings"
	"sync"

	"github.com/go-analyze/bulk"

	"github.com/jentfoo/ajent/llm"
	"github.com/jentfoo/ajent/pkg/agent"
)

// Registry holds the tool set and its enable state. It satisfies agent.ToolSet,
// though a turn reads it only through Snapshot, so a step's handlers and the
// schemas it advertises come from one capture. MCP notification goroutines mutate
// it while the loop reads, so every method takes the mutex.
type Registry struct {
	mu        sync.RWMutex
	tools     []registeredTool // declaration order drives Names/Schemas
	groups    []ToolGroup      // ordered, /tools collapses each onto one row
	schema    []llm.ToolSchema // cached, invalidated by any state change
	byName    map[string]int   // tool name -> tools index, first registration wins
	guards    []Guard          // ordered, first non-allow wins inside Execute
	asker     Asker            // consulted on ActionAsk, installed with the guard chain
	tracker   *Tracker         // the read tracker shared by read/write/edit, nil when none
	sessionID string           // names the spill directory for the generic output bound
	onChange  func()           // fired after any tool-set mutation, outside the lock
}

// SourceBuiltin is the source label for tools registered by the core. MCP
// servers and extensions register under their own names.
const SourceBuiltin = "builtin"

// State is a tool's visibility to the model.
type State uint8

const (
	StateDisabled State = iota // known, not in the prompt, not callable
	StateEnabled               // in the prompt and callable
)

// registeredTool pairs a tool with its source label, enable state and whether
// it is safe to publish read-only (MCP annotations or config globs).
type registeredTool struct {
	tool     agent.Tool
	source   string // who registered it, for /tools grouping
	state    State
	readOnly bool // safe to expose to a sub-agent, default is not
}

// ToolGroup presents several physical tools as one toggleable row in /tools that
// always shares enable state, e.g. the sub-agent trio (agent_start/agent_poll/
// agent_list) shown once under the "subagents" label instead of three rows.
type ToolGroup struct {
	Name   string   // picker label, e.g. "subagents"
	Source string   // grouping header, SourceBuiltin sorts it with the core tools
	Tools  []string // member tool names, all enabled or disabled together
}

// Row is one toggleable /tools entry: a single tool name or an entire ToolGroup
// collapsed into one row that carries every physical member.
type Row struct {
	Name   string   // picker label, a tool name or the group's display name
	Source string   // grouping header (SourceBuiltin or an MCP server source)
	Names  []string // physical tool names this row toggles
}

func boolState(b bool) State {
	if b {
		return StateEnabled
	}
	return StateDisabled
}

// New returns an empty registry with no guards.
func New() *Registry { return &Registry{} }

// OnChanged installs the change observer fired after any tool-set mutation
// (registration, toggles, read-only marks, unregister), outside the registry
// lock so it may read the registry back. One observer: the session hub is the
// intended listener. Install before any mutation goroutine starts.
func (r *Registry) OnChanged(fn func()) {
	r.mu.Lock()
	r.onChange = fn
	r.mu.Unlock()
}

// unlockAndNotify releases r.mu and fires the change observer: it may read the
// registry back, so it never runs under the lock. End every mutation with this.
func (r *Registry) unlockAndNotify() {
	fn := r.onChange // captured under the caller's held lock
	r.mu.Unlock()
	if fn != nil {
		fn()
	}
}

// Register adds t to the registry under the builtin source, enabled when
// defaultEnabled is true. Order of registration drives Names and Schemas.
func (r *Registry) Register(t agent.Tool, defaultEnabled bool) {
	r.RegisterState(SourceBuiltin, t, boolState(defaultEnabled))
}

// RegisterFrom adds t to the registry under source, enabled when defaultEnabled
// is true. Source groups the tool in /tools (builtin, an MCP server name, an
// extension name). Order of registration drives Names and Schemas.
func (r *Registry) RegisterFrom(source string, t agent.Tool, defaultEnabled bool) {
	r.RegisterState(source, t, boolState(defaultEnabled))
}

// RegisterState adds t under source with the given state. MCP servers register
// their bridged tools through this. A tool that does not bound its own output is
// wrapped with the generic bound, so no registered tool can flood the context.
func (r *Registry) RegisterState(source string, t agent.Tool, s State) {
	r.mu.Lock()
	r.registerLocked(source, t, s)
	r.schema = nil // schema cache is stale until rebuilt
	r.unlockAndNotify()
}

// registerLocked appends t under source at the end of the declaration order,
// wrapped in the generic output bound unless it bounds itself. The first
// registration of a name owns the index. Callers must hold r.mu.
func (r *Registry) registerLocked(source string, t agent.Tool, s State) {
	if _, ok := t.(SelfBounding); !ok {
		t = &boundTool{t: t, sessionID: r.sessionID}
	}
	r.tools = append(r.tools, registeredTool{tool: t, source: source, state: s})
	name := t.Name()
	if _, ok := r.byName[name]; !ok { // first registration wins, matching scan order
		if r.byName == nil {
			r.byName = make(map[string]int)
		}
		r.byName[name] = len(r.tools) - 1
	}
}

// RegisterGroup records g as one toggleable /tools row over its member tools.
// Members must already be registered. The group is presentation plus shared state,
// never a registration of new tools. Duplicate names replace the earlier entry.
func (r *Registry) RegisterGroup(g ToolGroup) {
	r.mu.Lock()
	if i := slices.IndexFunc(r.groups, func(t ToolGroup) bool { return t.Name == g.Name }); i >= 0 {
		r.groups[i] = g
	} else {
		r.groups = append(r.groups, g)
	}
	r.unlockAndNotify()
}

// Unregister drops every tool registered under source. Used on disconnect and
// re-discovery so a dead server's tools stop being offered.
func (r *Registry) Unregister(source string) {
	r.ReplaceSource(source, nil, nil)
}

// ReplaceSource swaps every tool registered under source for tools in one lock
// hold, so no reader sees the source empty between the old list leaving and the
// new one landing. state maps each tool's name to the state it lands with; nil
// or an unmapped name registers disabled. The change observer fires once.
func (r *Registry) ReplaceSource(source string, tools []agent.Tool, state func(name string) State) {
	r.mu.Lock()
	r.tools = bulk.SliceFilterInPlace(func(rt registeredTool) bool { return rt.source != source }, r.tools)
	r.rebuildIndexLocked()
	for _, t := range tools {
		var s State
		if state != nil {
			s = state(t.Name())
		}
		r.registerLocked(source, t, s)
	}
	r.schema = nil // schema cache is stale until rebuilt
	r.unlockAndNotify()
}

// rebuildIndexLocked recomputes the name index. Callers must hold r.mu.
func (r *Registry) rebuildIndexLocked() {
	m := make(map[string]int, len(r.tools))
	for i := range r.tools {
		name := r.tools[i].tool.Name()
		if _, ok := m[name]; !ok {
			m[name] = i
		}
	}
	r.byName = m
}

// findLocked returns the registered tool for name. Callers must hold r.mu.
func (r *Registry) findLocked(name string) (registeredTool, bool) {
	i, ok := r.byName[name]
	if !ok {
		return registeredTool{}, false
	}
	return r.tools[i], true
}

// InstallGate replaces the gate around every Execute: guards run in order and
// first non-allow wins, while asker resolves their Ask verdicts into a final
// allow or deny. Installed atomically so a call never runs against guards
// without their asker — an Ask nothing can resolve breaks the request like a
// dangling tool call. Guards may be empty (no gating at all).
func (r *Registry) InstallGate(guards []Guard, asker Asker) {
	if len(guards) > 0 && asker == nil {
		panic("tools: gate with guards requires an asker to resolve Ask verdicts")
	}
	r.mu.Lock()
	defer r.mu.Unlock()

	r.guards = slices.Clone(guards)
	r.asker = asker
}

// DryRunner is implemented by tools that can predict whether a call would fail,
// so the permission layer skips prompts for doomed calls and lets Execute return
// its natural error.
type DryRunner interface {
	DryRun(call agent.ToolCall) error
}

// Change is the file delta a call would make, rendered before it runs.
type Change struct {
	Path          string
	Before, After string
}

// Previewer is implemented by tools that can render what a call would change, so
// the change is shown before the call is vetted rather than after it applies.
type Previewer interface {
	Preview(call agent.ToolCall) (Change, error)
}

// Preview reports whether call's effect is previewable and returns the delta it
// would make. Tools without one report ok=false.
func (r *Registry) Preview(call agent.ToolCall) (Change, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	rt, found := r.findLocked(call.Name)
	if !found {
		return Change{}, false
	}
	pv, ok := unwrap(rt.tool).(Previewer)
	if !ok {
		return Change{}, false
	}
	ch, err := pv.Preview(call)
	if err != nil {
		return Change{}, false
	}
	return ch, true
}

// Close tears down every registered tool, in declaration order. pkg/app calls it
// on each run's exit paths so a background process never outlives the agent that
// started it.
func (r *Registry) Close() {
	r.mu.RLock()
	tools := slices.Clone(r.tools)
	r.mu.RUnlock()
	for _, rt := range tools {
		rt.tool.Close()
	}
}

// DryRun reports whether call would fail before running. Tools without a dry run
// (or an unknown name) report nil, so a caller only skips a prompt on a definite
// failure rather than guessing.
func (r *Registry) DryRun(call agent.ToolCall) error {
	r.mu.RLock()
	defer r.mu.RUnlock()

	rt, found := r.findLocked(call.Name)
	if !found {
		return nil // unknown tool: leave it to Execute's natural error path
	}
	d, ok := unwrap(rt.tool).(DryRunner)
	if !ok {
		return nil // cannot predict, do not skip the prompt on uncertainty
	}
	return d.DryRun(call)
}

// gate is the guard chain registered tools execute through, with the asker
// resolving its Ask verdicts. Get, Lookup and Snapshot capture one under the
// lock, so a tool runs one stable chain however InstallGate moves under it.
type gate struct {
	guards []Guard
	asker  Asker
}

// gateLocked returns the live gate. Callers must hold r.mu.
func (r *Registry) gateLocked() gate {
	return gate{guards: slices.Clone(r.guards), asker: r.asker}
}

// MustSerialize reports whether any call in batch would open an approval dialog
// under the current guard chain, so dispatch runs them one at a time to keep
// prompts in submission order.
func (r *Registry) MustSerialize(calls []agent.ToolCall) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()

	return r.gateLocked().prompts(calls)
}

// prompts reports whether any call in batch reaches an Ask under g, the one
// verdict that opens a dialog. It mirrors Execute's first-non-allow-wins walk
// (probed on a bare context: these are model calls, so the user-initiated
// exemption never applies): a Deny resolves without prompting and only an Ask
// forces serial execution. A denial ends its own call's scan but not the
// batch's, since later calls can still prompt.
func (g gate) prompts(calls []agent.ToolCall) bool {
	if len(g.guards) == 0 {
		return false // no gate: nothing can prompt
	}
	for _, call := range calls {
		for _, guard := range g.guards {
			d := guard(context.Background(), call)
			if d.Action == ActionAllow {
				continue
			}
			// first non-allow wins inside Execute, an Ask is what prompts
			if d.Action == ActionAsk {
				return true
			}
			break // denied: this call won't prompt; keep scanning other calls
		}
	}
	return false
}

// Enabled returns every currently enabled tool in declaration order.
func (r *Registry) Enabled() []agent.Tool {
	r.mu.RLock()
	defer r.mu.RUnlock()

	out := make([]agent.Tool, 0, len(r.tools))
	for _, rt := range r.tools {
		if rt.state == StateEnabled {
			out = append(out, rt.tool)
		}
	}
	return out
}

// expandGroupNamesLocked replaces any registered group name in want with its
// member tool names, so /tools can toggle an entire group through one label.
// Callers that pass physical names are unaffected. Callers must hold r.mu.
func (r *Registry) expandGroupNamesLocked(want map[string]struct{}) {
	for i := range r.groups {
		g := &r.groups[i]
		if _, ok := want[g.Name]; !ok {
			continue
		}
		delete(want, g.Name)
		for _, m := range g.Tools {
			want[m] = struct{}{}
		}
	}
}

// SetEnabled replaces the enabled set with names: unknown names are ignored,
// and currently enabled tools not listed become disabled. Use Enable to widen
// the set within a session instead.
func (r *Registry) SetEnabled(names []string) {
	r.setEnabled(names, true)
}

// Enable additively enables the named tools from either state, leaving others
// untouched. Unknown names are ignored. The enabled set only widens within a
// session, so this is the /tools path after the first prompt. SetEnabled is the
// free-selection path before it.
func (r *Registry) Enable(names []string) {
	r.setEnabled(names, false)
}

// setEnabled applies names over the registry: replace demotes every enabled
// tool not listed, otherwise the set only widens.
func (r *Registry) setEnabled(names []string, replace bool) {
	r.mu.Lock()
	want := bulk.SliceToSet(names)
	r.expandGroupNamesLocked(want)
	for i := range r.tools {
		if _, ok := want[r.tools[i].tool.Name()]; ok {
			r.tools[i].state = StateEnabled
		} else if replace && r.tools[i].state == StateEnabled {
			r.tools[i].state = StateDisabled
		}
	}
	r.schema = nil // the tool block in the prompt changed, so bust the cache
	r.unlockAndNotify()
}

// IsEnabled reports whether name is registered and enabled.
func (r *Registry) IsEnabled(name string) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()

	rt, ok := r.findLocked(name)
	return ok && rt.state == StateEnabled
}

// Get returns a guard-wrapped callable tool by name. Only enabled tools answer.
// Use Lookup when a caller needs the tool regardless of state.
func (r *Registry) Get(name string) (agent.Tool, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	rt, ok := r.findLocked(name)
	if !ok || rt.state != StateEnabled {
		return nil, false
	}
	return &guardedTool{t: rt.tool, gate: r.gateLocked()}, true
}

// Lookup returns a guard-wrapped tool by name regardless of enable state. Use
// Get when the call should respect the enabled set (agent-initiated calls). A
// user-explicit @dir listing or ! shell command runs through Lookup so a
// disabled tool still serves the direct request.
func (r *Registry) Lookup(name string) (agent.Tool, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	rt, ok := r.findLocked(name)
	if !ok {
		return nil, false
	}
	return &guardedTool{t: rt.tool, gate: r.gateLocked()}, true
}

// Disabled returns currently disabled tools in declaration order, for the
// post-first-prompt /tools mode that can only widen the set.
func (r *Registry) Disabled() []agent.Tool {
	r.mu.RLock()
	defer r.mu.RUnlock()

	out := make([]agent.Tool, 0, len(r.tools))
	for _, rt := range r.tools {
		if rt.state == StateDisabled {
			out = append(out, rt.tool)
		}
	}
	return out
}

// All returns every registered tool in declaration order regardless of enable
// state, for the pre-first-prompt /tools picker that selects freely.
func (r *Registry) All() []agent.Tool {
	r.mu.RLock()
	defer r.mu.RUnlock()

	out := make([]agent.Tool, 0, len(r.tools))
	for _, rt := range r.tools {
		out = append(out, rt.tool)
	}
	return out
}

// Units collapses offered tools into toggleable /tools rows: a registered group
// whose every member is present in offered becomes one row carrying all members,
// so the sub-agent trio toggles together. Otherwise each tool stays its own row.
// A partially-offered group (e.g. widen mode after a non-atomic change) falls back
// to per-member rows rather than silently enabling missing tools.
func (r *Registry) Units(offered []agent.Tool) []Row {
	r.mu.RLock()
	defer r.mu.RUnlock()

	return r.unitsLocked(offered)
}

// RowState is one toggleable /tools row with the state it was captured at:
// enabled when every member is on, read-only when every member is marked.
type RowState struct {
	Row
	Enabled  bool
	ReadOnly bool
}

// Rows captures every toggleable row over all registered tools, any state,
// with its enabled and read-only state in one lock hold, so a reshape landing
// mid-read cannot split a row's flags from its members.
func (r *Registry) Rows() []RowState {
	r.mu.RLock()
	defer r.mu.RUnlock()

	all := make([]agent.Tool, 0, len(r.tools))
	var on, marked []string
	for _, rt := range r.tools {
		all = append(all, rt.tool)
		if rt.state == StateEnabled {
			on = append(on, rt.tool.Name())
		}
		if rt.readOnly {
			marked = append(marked, rt.tool.Name())
		}
	}
	enabled, readOnly := bulk.SliceToSet(on), bulk.SliceToSet(marked)
	rows := r.unitsLocked(all)
	out := make([]RowState, 0, len(rows))
	for _, row := range rows {
		out = append(out, RowState{Row: row,
			Enabled:  AllPresent(row.Names, enabled),
			ReadOnly: AllPresent(row.Names, readOnly)})
	}
	return out
}

// unitsLocked is Units for a caller holding r.mu.
func (r *Registry) unitsLocked(offered []agent.Tool) []Row {
	present := bulk.SliceToSetBy(func(t agent.Tool) string { return t.Name() }, offered)
	sourceOf := make(map[string]string, len(r.tools))
	for i := range r.tools {
		sourceOf[r.tools[i].tool.Name()] = r.tools[i].source
	}
	ownerOf := make(map[string]*ToolGroup) // member name -> owning group, first wins
	for i := range r.groups {
		for _, m := range r.groups[i].Tools {
			if _, ok := ownerOf[m]; !ok {
				ownerOf[m] = &r.groups[i]
			}
		}
	}
	var rows []Row
	covered := make(map[*ToolGroup]bool)        // group already emitted as a row
	seen := make(map[string]bool, len(offered)) // tool names consumed by a group row
	for _, t := range offered {
		name := t.Name()
		if seen[name] {
			continue
		}

		g := ownerOf[name]
		switch {
		case g == nil: // a plain tool stands alone
			rows = append(rows, Row{Name: name, Source: sourceOf[name], Names: []string{name}})
			seen[name] = true
		case covered[g]: // already emitted as one row, skip its remaining members
		default:
			members := g.Tools
			if AllPresent(members, present) {
				rows = append(rows, Row{Name: g.Name, Source: g.Source, Names: slices.Clone(members)})
				covered[g] = true
				for _, m := range members {
					seen[m] = true
				}
			} else { // partial group: offer this member individually
				rows = append(rows, Row{Name: name, Source: sourceOf[name], Names: []string{name}})
				seen[name] = true
			}
		}
	}
	return rows
}

// AllPresent reports whether every member appears in present.
func AllPresent(members []string, present map[string]struct{}) bool {
	return !slices.ContainsFunc(members, func(m string) bool { _, ok := present[m]; return !ok })
}

// EnabledNames returns the currently enabled names registered under source. The
// MCP manager captures this before re-registering a server so a live tool-list
// refresh does not reset which tools are exposed.
func (r *Registry) EnabledNames(source string) []string {
	r.mu.RLock()
	defer r.mu.RUnlock()

	out := make([]string, 0, len(r.tools))
	for _, rt := range r.tools {
		if rt.source == source && rt.state == StateEnabled {
			out = append(out, rt.tool.Name())
		}
	}
	return out
}

// DisabledNames returns the currently disabled (inactive) names registered under
// source. The MCP status ratio treats a config-disabled or /tools-deselected tool
// as inactive but still discovered.
func (r *Registry) DisabledNames(source string) []string {
	r.mu.RLock()
	defer r.mu.RUnlock()

	out := make([]string, 0, len(r.tools))
	for _, rt := range r.tools {
		if rt.source == source && rt.state == StateDisabled {
			out = append(out, rt.tool.Name())
		}
	}
	return out
}

// AllNames returns every registered name under source, regardless of state. The
// MCP status ratio counts a server's live offering from it.
func (r *Registry) AllNames(source string) []string {
	r.mu.RLock()
	defer r.mu.RUnlock()

	out := make([]string, 0, len(r.tools))
	for _, rt := range r.tools {
		if rt.source == source {
			out = append(out, rt.tool.Name())
		}
	}
	return out
}

// MarkReadOnly records that the named tools are safe to publish read-only. Unknown
// names are ignored. The mark lives on the (source, tool) pair and is dropped with
// an Unregister. The sub-agent bridge filters its published set on this metadata.
func (r *Registry) MarkReadOnly(names []string) {
	want := bulk.SliceToSet(names)
	r.mu.Lock()
	for i := range r.tools {
		if _, ok := want[r.tools[i].tool.Name()]; ok {
			r.tools[i].readOnly = true
		}
	}
	r.unlockAndNotify()
}

// ReadOnly reports whether name is marked safe to publish read-only.
func (r *Registry) ReadOnly(name string) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()

	rt, ok := r.findLocked(name)
	return ok && rt.readOnly
}

// Tracker returns the read tracker shared by read/write/edit, or nil when none.
func (r *Registry) Tracker() *Tracker { return r.tracker }

// Schemas returns the enabled tool schemas in declaration order, cached.
func (r *Registry) Schemas() []llm.ToolSchema {
	r.mu.Lock() // caches into r.schema, so it needs the write lock
	defer r.mu.Unlock()

	if r.schema != nil {
		return slices.Clone(r.schema)
	}
	out := make([]llm.ToolSchema, 0, len(r.tools))
	for _, rt := range r.tools {
		if rt.state == StateEnabled {
			out = append(out, schemaOf(rt.tool))
		}
	}
	r.schema = out
	return slices.Clone(out)
}

// schemaOf returns the schema t is advertised with.
func schemaOf(t agent.Tool) llm.ToolSchema {
	schema := t.Schema()
	return llm.ToolSchema{
		Name:        t.Name(),
		Description: t.Description(),
		Parameters:  schema.Parameters,
		Deferred:    schema.Deferred,
		Grammar:     schema.Grammar,
	}
}

// Names returns the enabled tool names in declaration order.
func (r *Registry) Names() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()

	out := make([]string, 0, len(r.tools))
	for _, rt := range r.tools {
		if rt.state == StateEnabled {
			out = append(out, rt.tool.Name())
		}
	}
	return out
}

// Snapshot captures the enabled tools in one lock hold: an immutable view whose
// Get, Schemas and Names agree with each other and with the gate its tools
// execute through, whatever lands in the registry afterwards. The loop takes one
// per step.
func (r *Registry) Snapshot() agent.ToolSet {
	r.mu.RLock()
	defer r.mu.RUnlock()

	s := &snapshot{byName: make(map[string]agent.Tool, len(r.tools)), gate: r.gateLocked()}
	for _, rt := range r.tools {
		if rt.state != StateEnabled {
			continue
		}
		name := rt.tool.Name()
		s.names = append(s.names, name)
		s.schemas = append(s.schemas, schemaOf(rt.tool))
		s.byName[name] = &guardedTool{t: rt.tool, gate: s.gate}
	}
	return s
}

var _ agent.ToolSet = (*Registry)(nil)

// snapshot is the immutable view Registry.Snapshot captures: one hold's enabled
// names and schemas in declaration order, the tools behind them and their gate.
type snapshot struct {
	names   []string
	schemas []llm.ToolSchema
	byName  map[string]agent.Tool
	gate    gate
}

var (
	_ agent.ToolSet    = (*snapshot)(nil)
	_ agent.Serializer = (*snapshot)(nil)
)

func (s *snapshot) Get(name string) (agent.Tool, bool) {
	t, ok := s.byName[name]
	return t, ok
}

func (s *snapshot) Schemas() []llm.ToolSchema { return slices.Clone(s.schemas) }
func (s *snapshot) Names() []string           { return slices.Clone(s.names) }

// Snapshot returns s: a snapshot is already one capture.
func (s *snapshot) Snapshot() agent.ToolSet { return s }

// MustSerialize answers from the captured gate, so a step's serial verdict
// holds however the live chain moves after the read.
func (s *snapshot) MustSerialize(calls []agent.ToolCall) bool { return s.gate.prompts(calls) }

// guardedTool runs a captured guard chain and its asker inside Execute.
type guardedTool struct {
	t    agent.Tool
	gate gate
}

func (g *guardedTool) Name() string { return g.t.Name() }
func (g *guardedTool) Label(c agent.ToolCall) string {
	return g.t.Label(c)
}
func (g *guardedTool) Description() string       { return g.t.Description() }
func (g *guardedTool) Schema() llm.ToolSchema    { return g.t.Schema() }
func (g *guardedTool) Mode() agent.ExecutionMode { return g.t.Mode() }
func (g *guardedTool) Close()                    {}

// Execute vets the call through every guard, then delegates to the wrapped tool.
// A denial becomes an error result carrying its reason and nothing touches disk.
// The result's image blocks are normalized once here, at the single entry every
// registered tool passes through, so an oversized result cannot poison history.
func (g *guardedTool) Execute(ctx context.Context, c agent.ToolCall, out agent.Output) (agent.ToolResult, error) {
	// the change is rendered before the call is vetted, so an approval dialog sits
	// below the full diff rather than repeating a truncated copy of it. Once, not
	// per guard, and in every mode including the ones that never prompt.
	if pv, ok := unwrap(g.t).(Previewer); ok {
		if ch, err := pv.Preview(c); err == nil {
			out.Diff(ch.Path, ch.Before, ch.After)
		}
	}

	for _, guard := range g.gate.guards {
		d := guard(ctx, c)
		if d.Action == ActionAllow {
			continue
		}
		// Ask consults the asker. An unresolved or re-ask result refuses like a
		// plain denial.
		if d.Action != ActionAsk {
			return denied(d.Reason)
		}
		resolved := g.gate.asker(ctx, c)
		if resolved.Action != ActionAllow {
			reason := resolved.Reason
			if reason == "" { // ask treated as a denial carries the original reason
				reason = d.Reason
			}
			return denied(reason)
		}
	}
	res, err := g.t.Execute(ctx, c, out)
	if len(res.Content) > 0 {
		res.Content = NormalizeImageBlocks(res.Content)
	}
	return res, err
}

// denied builds an error result carrying the denial's reason. Reasons are already
// self-framing ("refused ...", "permission required ..."), so no prefix is added.
func denied(reason string) (agent.ToolResult, error) {
	if strings.TrimSpace(reason) == "" { // guards always carry a reason, stay safe anyway
		reason = "permission required"
	}
	return agent.ToolResult{
		Content: llm.BlockList{llm.TextBlock{Text: reason}},
		IsError: true,
	}, nil
}

// SelfBounding marks a tool that bounds its own model-visible output (the
// built-ins do, reading pages with offset instead of spilling). The registry
// wraps every other registered tool with the generic bound. The unexported
// method keeps the marker pkg-local.
type SelfBounding interface {
	agent.Tool
	selfBounding()
}

// SelfBounded marks t as bounding its own model-visible output, so RegisterState
// skips the generic spill wrapper. For out-of-package tools that cannot implement
// the pkg-local marker: use only where the payload is the deliverable (the
// sub-agent trio), never for arbitrary tool output.
func SelfBounded(t agent.Tool) agent.Tool {
	return selfBounded{Tool: t}
}

type selfBounded struct{ agent.Tool }

func (selfBounded) selfBounding() {}

// boundTool bounds a non-self-bounding tool's model-visible output through the
// shared recovery path: past OtherLimit the complete text spills to a per-session
// file and the footer names it, so one runaway tool cannot flood the context.
type boundTool struct {
	t         agent.Tool
	sessionID string
}

func (b *boundTool) Name() string { return b.t.Name() }
func (b *boundTool) Label(c agent.ToolCall) string {
	return b.t.Label(c)
}
func (b *boundTool) Description() string    { return b.t.Description() }
func (b *boundTool) Schema() llm.ToolSchema { return b.t.Schema() }
func (b *boundTool) Mode() agent.ExecutionMode {
	return b.t.Mode()
}

// Close delegates; the wrapper is the stored registry entry, so teardown
// must reach through it.
func (b *boundTool) Close() { b.t.Close() }

// Execute delegates and then bounds each text block's model-visible content,
// per block, so a non-text block passes through untouched and an in-bound
// text block stays byte-identical. Error results are bounded the same, the
// error passing through intact. Display, Details, IsError and EndTurn are
// preserved as set.
func (b *boundTool) Execute(ctx context.Context, c agent.ToolCall, out agent.Output) (agent.ToolResult, error) {
	res, err := b.t.Execute(ctx, c, out)
	if len(res.Content) == 0 {
		return res, err
	}
	var bounded llm.BlockList
	var cut bool
	for _, blk := range res.Content {
		tb, ok := blk.(llm.TextBlock)
		if !ok {
			bounded = append(bounded, blk) // not boundable without rewriting meaning
			continue
		}
		text, truncated := truncateOutput(b.sessionID, b.t.Name(), tb.Text, OtherLimit(), "")
		if !truncated {
			bounded = append(bounded, blk) // within the bound: block stays byte-identical
			continue
		}
		bounded = append(bounded, llm.TextBlock{Text: text})
		cut = true
	}
	if cut {
		res.Content = bounded
	}
	return res, err
}

// unwrap returns the tool beneath any generic-bound wrappers.
func unwrap(t agent.Tool) agent.Tool {
	for {
		bt, ok := t.(*boundTool)
		if !ok {
			return t
		}
		t = bt.t
	}
}
