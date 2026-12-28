package tools

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jentfoo/ajent/llm"
	"github.com/jentfoo/ajent/pkg/agent"
	"github.com/jentfoo/ajent/pkg/llmtext"
)

// newEditRegistry builds a registry holding an edit tool bound to dir.
func newEditRegistry(dir string) (*Registry, *Tracker) {
	tr := NewTracker()
	reg := New()
	reg.Register(&editTool{policy: PathPolicy{Cwd: dir}, tracker: tr}, true)
	return reg, tr
}

// editCall builds an edit call replacing old with new in path.
func editCall(path, old, new string) agent.ToolCall {
	args, _ := json.Marshal(editParams{Path: path, Edits: []editOp{{OldText: old, NewText: new}}})
	return agent.ToolCall{ID: "c", Name: "edit", Input: args}
}

// guardedEdit registers edit against a fresh registry and returns its guarded
// wrapper plus the env backing it.
func guardedEdit(t *testing.T) (agent.Tool, *toolEnv) {
	t.Helper()

	e := newToolEnv(t.TempDir())
	r := New()
	r.Register(&editTool{policy: e.policy, tracker: e.tracker}, true)
	tool, ok := r.Get("edit")
	require.True(t, ok)
	return tool, e
}

func TestRegistryDeclarationOrder(t *testing.T) {
	t.Parallel()

	r := New()
	for _, n := range []string{"read", "write", "edit"} {
		r.Register(&fakeTool{name: n}, true)
	}
	assert.Equal(t, []string{"read", "write", "edit"}, r.Names())
	enabled := r.Enabled()
	got := make([]string, 0, len(enabled))
	for _, tool := range enabled {
		got = append(got, tool.Name())
	}
	assert.Equal(t, []string{"read", "write", "edit"}, got)
}

func TestRegistryEnableState(t *testing.T) {
	t.Parallel()

	// registration's enabled flag seeds the state, Get refusing disabled names
	t.Run("defaults", func(t *testing.T) {
		r := New()
		r.Register(&fakeTool{name: "bash"}, true)
		r.Register(&fakeTool{name: "find"}, false)

		assert.True(t, r.IsEnabled("bash"))
		assert.False(t, r.IsEnabled("find"))
		assert.False(t, r.IsEnabled("ghost")) // unregistered is never enabled

		_, ok := r.Get("bash")
		assert.True(t, ok) // enabled tools resolve
		_, ok = r.Get("find")
		assert.False(t, ok) // disabled ones do not
	})

	// SetEnabled replaces the whole set; unknown names are ignored
	t.Run("set_enabled_replaces", func(t *testing.T) {
		r := New()
		for _, n := range []string{"a", "b"} {
			r.Register(&fakeTool{name: n}, true)
		}
		r.SetEnabled([]string{"a", "ghost"}) // ghost is unknown and ignored
		assert.Equal(t, []string{"a"}, r.Names())

		r.SetEnabled(nil) // the set replaces, nothing survives
		assert.False(t, r.IsEnabled("a"))
	})

	t.Run("enable_promotes_disabled", func(t *testing.T) {
		r := New()
		for _, n := range []string{"a", "b"} {
			r.RegisterState("mcp: srv", &fakeTool{name: "srv__" + n}, StateDisabled)
		}

		assert.Empty(t, r.Schemas())
		_, ok := r.Get("srv__a")
		assert.False(t, ok) // disabled tools are not callable by name

		r.Enable([]string{"srv__b"}) // promotion widens to enabled
		names := r.Names()
		require.Len(t, names, 1)
		assert.Equal(t, "srv__b", names[0])
		assert.Len(t, r.Schemas(), 1) // promoted schema now reaches the prompt
	})

	t.Run("enable_is_additive", func(t *testing.T) {
		r := New()
		r.Register(&fakeTool{name: "read"}, true)
		r.Register(&fakeTool{name: "ls"}, false)

		r.Enable([]string{"ls"})
		assert.True(t, r.IsEnabled("read")) // Enable must not disable existing tools
		assert.True(t, r.IsEnabled("ls"))

		r.Enable([]string{"ghost"}) // unknown names ignored, no error
		assert.True(t, r.IsEnabled("ls"))
	})
}

func TestRegistrySchemaCacheInvalidatedBySetEnabled(t *testing.T) {
	t.Parallel()

	r := New()
	for _, n := range []string{"read", "write"} {
		r.Register(&fakeTool{name: n}, true)
	}
	schemas1 := r.Schemas()
	assert.Len(t, schemas1, 2)

	r.SetEnabled([]string{"write"}) // busts the cache
	schemas2 := r.Schemas()
	require.Len(t, schemas2, 1)
	assert.Equal(t, "write", schemas2[0].Name)
}

func TestRegistryMarkReadOnlyMetadata(t *testing.T) {
	t.Parallel()

	r := New()
	for _, n := range []string{"srv__a", "srv__b"} {
		r.RegisterFrom("mcp: srv", &fakeTool{name: n}, true)
	}
	assert.False(t, r.ReadOnly("srv__a")) // default is not read-only
	assert.False(t, r.ReadOnly("unknown"))

	r.MarkReadOnly([]string{"srv__b", "ghost"}) // ghost is unknown and ignored
	assert.True(t, r.ReadOnly("srv__b"))
	assert.False(t, r.ReadOnly("srv__a")) // unmarked stays false

	r.Unregister("mcp: srv") // the mark goes with its tool
	assert.False(t, r.ReadOnly("srv__b"))
}

func TestRegistryEnabledNamesBySource(t *testing.T) {
	t.Parallel()

	r := New()
	r.RegisterFrom("mcp: x", &fakeTool{name: "x__1"}, true)
	r.RegisterFrom("mcp: x", &fakeTool{name: "x__2"}, false)
	r.Register(&fakeTool{name: "read"}, true)

	names := r.EnabledNames("mcp: x")
	assert.Equal(t, []string{"x__1"}, names) // only the enabled one from that source
}

func TestRegistryLookupIgnoresEnabled(t *testing.T) {
	t.Parallel()

	r := New()
	r.Register(&fakeTool{name: "ls"}, false)

	_, ok := r.Get("ls")
	assert.False(t, ok) // Get refuses a disabled tool

	got, ok := r.Lookup("ls")
	require.True(t, ok)
	assert.Equal(t, "ls", got.Name())

	_, ok = r.Lookup("ghost")
	assert.False(t, ok)
}

func TestRegistryDisabledListsDisabledOnly(t *testing.T) {
	t.Parallel()

	r := New()
	r.Register(&fakeTool{name: "read"}, true)
	r.Register(&fakeTool{name: "ls"}, false)
	r.Register(&fakeTool{name: "find"}, false)

	disabled := r.Disabled()
	got := make([]string, 0, len(disabled))
	for _, tool := range disabled {
		got = append(got, tool.Name())
	}
	assert.Equal(t, []string{"ls", "find"}, got)
}

func TestRegistryTrackerExposedByBuiltins(t *testing.T) {
	t.Parallel()

	reg, err := Builtins(Options{Cwd: t.TempDir(), SessionID: "t"})
	require.NoError(t, err)
	assert.NotNil(t, reg.Tracker())

	// a bare Registry has no tracker, so callers check for nil
	empty := New()
	assert.Nil(t, empty.Tracker())
}

func TestRegistryDryRun(t *testing.T) {
	t.Parallel()

	// a tool implementing DryRunner is consulted: a doomed call errors
	t.Run("dispatches_to_tool", func(t *testing.T) {
		dir := t.TempDir()
		e := newToolEnv(dir)
		e.writeFile("a.txt", "hello\n")
		reg, _ := newEditRegistry(dir)

		c := agent.ToolCall{ID: "c", Name: "edit", Input: json.RawMessage(`{"path":"a.txt","edits":[{"oldText":"missing","newText":"x"}]}`)}
		require.Error(t, reg.DryRun(c)) // edit implements DryRunner, a doomed call errors

		c.Input = json.RawMessage(`{"path":"a.txt","edits":[{"oldText":"hello","newText":"hi"}]}`)
		require.NoError(t, reg.DryRun(c))
	})

	// a non-dry tool cannot predict, never skipping the prompt on uncertainty
	t.Run("nil_for_non_dry_tool", func(t *testing.T) {
		e := newToolEnv(t.TempDir())
		reg := New()
		reg.Register(&readTool{policy: e.policy, tracker: e.tracker}, true)

		c := agent.ToolCall{ID: "c", Name: "read", Input: json.RawMessage(`{"path":"x"}`)}
		assert.NoError(t, reg.DryRun(c)) // cannot predict, never skip a prompt on uncertainty
	})

	t.Run("nil_for_unknown_tool", func(t *testing.T) {
		reg := New()
		c := agent.ToolCall{ID: "c", Name: "nope", Input: json.RawMessage(`{}`)}
		assert.NoError(t, reg.DryRun(c))
	})
}

func TestLsRegisteredDisabledInBuiltins(t *testing.T) {
	t.Parallel()

	reg, err := Builtins(Options{Cwd: t.TempDir(), SessionID: "test"})
	require.NoError(t, err)
	assert.NotContains(t, reg.Names(), "ls") // off by default like find and grep
	assert.NotContains(t, reg.Names(), "find")
	assert.NotContains(t, reg.Names(), "grep")

	reg.SetEnabled([]string{"read", "ls"})
	assert.Contains(t, reg.Names(), "ls")
}

func TestGitToolsRegisteredDisabled(t *testing.T) {
	t.Parallel()

	reg, err := Builtins(Options{Cwd: t.TempDir(), SessionID: "test"})
	require.NoError(t, err)
	for _, name := range []string{ToolGitStatus, ToolGitLog, ToolGitShow, ToolGitDiff} {
		assert.NotContains(t, reg.Names(), name) // off by default like find and grep
		assert.Contains(t, ReadOnlyBuiltins, name)
		assert.True(t, reg.ReadOnly(name)) // disabled yet marked read-only at construction
	}

	reg.SetEnabled([]string{ToolGitLog})
	assert.Contains(t, reg.Names(), ToolGitLog)
	_, ok := reg.Get(ToolGitLog)
	assert.True(t, ok)
}

func TestBuiltinsReadOnlyMetadata(t *testing.T) {
	t.Parallel()

	reg, err := Builtins(Options{Cwd: t.TempDir(), SessionID: "test"})
	require.NoError(t, err)
	// the drift guard for the construction-time mark: a reader renamed or dropped
	// from the registry fails here instead of silently losing its read-only grant
	for _, name := range ReadOnlyBuiltins {
		assert.True(t, reg.ReadOnly(name), name)
	}
	for _, name := range []string{"write", "edit", ToolBash} { // never marked by construction
		assert.False(t, reg.ReadOnly(name), name)
	}
}

func TestRegistryUnitsCollapsesGroup(t *testing.T) {
	t.Parallel()

	r := New()
	for _, n := range []string{"read", "write"} {
		r.Register(&fakeTool{name: n}, true)
	}
	for _, n := range []string{"agent_start", "agent_poll", "agent_list"} {
		r.RegisterFrom(SourceBuiltin, &fakeTool{name: n}, true)
	}
	r.RegisterGroup(ToolGroup{
		Name:   "subagents",
		Source: SourceBuiltin,
		Tools:  []string{"agent_start", "agent_poll", "agent_list"},
	})

	rows := r.Units(r.All())
	var plain [][]string
	for _, row := range rows {
		if row.Name == "subagents" { // the trio is one builtin row ahead of any MCP group
			assert.Equal(t, SourceBuiltin, row.Source)
			assert.ElementsMatch(t, []string{"agent_start", "agent_poll", "agent_list"}, row.Names)
		}
		if row.Name != "read" && row.Name != "write" {
			continue
		}
		plain = append(plain, row.Names)
	}
	assert.Len(t, plain, 2) // read and write remain their own rows
}

func TestRegistryUnitsPartialGroupFallsBack(t *testing.T) {
	t.Parallel()

	r := New()
	r.Register(&fakeTool{name: "ls"}, false)
	r.RegisterFrom(SourceBuiltin, &fakeTool{name: "agent_start"}, true) // enabled
	r.RegisterFrom(SourceBuiltin, &fakeTool{name: "agent_poll"}, false) // disabled
	r.RegisterGroup(ToolGroup{
		Name:   "subagents",
		Source: SourceBuiltin,
		Tools:  []string{"agent_start", "agent_poll"},
	})

	// only agent_poll is disabled and offered, the group is not fully present
	rows := r.Units(r.Disabled())
	require.Len(t, rows, 2) // ls + a lone agent_poll row
	var sawPoll bool
	for _, row := range rows {
		if row.Name == "agent_poll" { // offered individually, not as the group
			sawPoll = true
			assert.Equal(t, []string{"agent_poll"}, row.Names)
		}
	}
	assert.True(t, sawPoll)
}

func TestRegistryGroupTogglesTogether(t *testing.T) {
	t.Parallel()

	r := New()
	for _, n := range []string{"read", "write"} {
		r.Register(&fakeTool{name: n}, true)
	}
	for _, n := range []string{"agent_start", "agent_poll", "agent_list"} {
		r.RegisterFrom(SourceBuiltin, &fakeTool{name: n}, false) // start disabled
	}
	r.RegisterGroup(ToolGroup{
		Name:   "subagents",
		Source: SourceBuiltin,
		Tools:  []string{"agent_start", "agent_poll", "agent_list"},
	})

	assert.False(t, r.IsEnabled("agent_start"))

	r.Enable([]string{"subagents"}) // one label widens the whole trio
	for _, n := range []string{"agent_start", "agent_poll", "agent_list"} {
		assert.True(t, r.IsEnabled(n))
	}

	// SetEnabled through a group name disables all members not selected again
	r.SetEnabled([]string{"read", "subagents"})
	for _, n := range []string{"agent_start", "agent_poll", "agent_list"} {
		assert.True(t, r.IsEnabled(n)) // re-selected via the group label
	}
	assert.False(t, r.IsEnabled("write")) // write was dropped

	r.SetEnabled([]string{"read"}) // no group name: every member goes off together
	for _, n := range []string{"agent_start", "agent_poll", "agent_list"} {
		assert.False(t, r.IsEnabled(n))
	}
}

func TestRegistryUnitsRowNamesAndSource(t *testing.T) {
	t.Parallel()

	r := New()
	for _, n := range []string{"agent_start", "agent_poll"} {
		r.RegisterFrom(SourceBuiltin, &fakeTool{name: n}, true)
	}
	r.RegisterGroup(ToolGroup{
		Name:   "subagents",
		Source: SourceBuiltin,
		Tools:  []string{"agent_start", "agent_poll"},
	})

	rows := r.Units(r.All())
	assert.Len(t, rows, 1) // only the collapsed group row
	row := rows[0]
	assert.Equal(t, "subagents", row.Name)
	assert.Equal(t, SourceBuiltin, row.Source)
	assert.ElementsMatch(t, []string{"agent_start", "agent_poll"}, row.Names)

	// a mixed member state still collapses when all are present in offered
	r.SetEnabled([]string{"agent_poll"})
	rows = r.Units(r.All())
	assert.Len(t, rows, 1)
}

func TestGuardedToolPreviewOrdering(t *testing.T) {
	t.Parallel()

	t.Run("renders_before_the_guard", func(t *testing.T) {
		e := newToolEnv(t.TempDir())
		e.writeFile("a.txt", "hello world\n")
		e.readExec(t.Context(), `{"path":"a.txt"}`)

		r := New()
		r.Register(&editTool{policy: e.policy, tracker: e.tracker}, true)
		dc := &diffCatcher{}
		var diffsAtGuard int
		r.InstallGate([]Guard{func(context.Context, agent.ToolCall) Decision {
			diffsAtGuard = len(dc.calls)
			return Allow(agent.ToolCall{})
		}}, gateAsk)
		tool, ok := r.Get("edit")
		require.True(t, ok)

		res, err := tool.Execute(t.Context(), editCall("a.txt", "world", "ajent"), dc)
		require.NoError(t, err)
		assert.False(t, res.IsError)

		assert.Equal(t, 1, diffsAtGuard) // already rendered by the time the guard ran
		require.Len(t, dc.calls, 1)      // and not a second time from Execute
		assert.Equal(t, "hello world\n", dc.last().Before)
		assert.Equal(t, "hello ajent\n", dc.last().After)
	})

	t.Run("renders_even_when_denied", func(t *testing.T) {
		e := newToolEnv(t.TempDir())
		e.writeFile("a.txt", "hello world\n")
		e.readExec(t.Context(), `{"path":"a.txt"}`)

		r := New()
		r.Register(&editTool{policy: e.policy, tracker: e.tracker}, true)
		r.InstallGate([]Guard{func(context.Context, agent.ToolCall) Decision { return Deny("nope") }}, gateAsk)
		tool, ok := r.Get("edit")
		require.True(t, ok)

		dc := &diffCatcher{}
		res, err := tool.Execute(t.Context(), editCall("a.txt", "world", "ajent"), dc)
		require.NoError(t, err)
		assert.True(t, res.IsError) // the record shows what was proposed and refused
		require.Len(t, dc.calls, 1)
		assert.Equal(t, "hello ajent\n", dc.last().After)

		got, readErr := os.ReadFile(e.policy.Cwd + "/a.txt")
		require.NoError(t, readErr)
		assert.Equal(t, "hello world\n", string(got)) // nothing touched disk
	})

	t.Run("renders_once_when_asker_reasks", func(t *testing.T) {
		e := newToolEnv(t.TempDir())
		e.writeFile("a.txt", "hello world\n")
		e.readExec(t.Context(), `{"path":"a.txt"}`)

		r := New()
		r.Register(&editTool{policy: e.policy, tracker: e.tracker}, true)
		r.InstallGate([]Guard{func(context.Context, agent.ToolCall) Decision {
			return Decision{Action: ActionAsk, Reason: "approval"}
		}}, func(context.Context, agent.ToolCall) Decision {
			return Decision{Action: ActionAsk}
		})
		tool, ok := r.Get("edit")
		require.True(t, ok)

		dc := &diffCatcher{}
		_, err := tool.Execute(t.Context(), editCall("a.txt", "world", "ajent"), dc)
		require.NoError(t, err)
		assert.Len(t, dc.calls, 1) // rendered once despite the re-ask
	})

	t.Run("bad_args_render_nothing", func(t *testing.T) {
		tool, _ := guardedEdit(t)
		dc := &diffCatcher{}
		c := agent.ToolCall{ID: "c", Name: "edit", Input: json.RawMessage(`{"path":`)}
		res, err := tool.Execute(t.Context(), c, dc)
		require.NoError(t, err)
		assert.True(t, res.IsError)
		assert.Empty(t, dc.calls)
	})

	t.Run("nil_output_is_safe", func(t *testing.T) {
		tool, e := guardedEdit(t)
		e.writeFile("a.txt", "hello world\n")
		e.readExec(t.Context(), `{"path":"a.txt"}`)
		_, err := tool.Execute(t.Context(), editCall("a.txt", "world", "ajent"), agent.NewOutput(agent.NopSink{}, "c"))
		require.NoError(t, err)
	})
}

func TestGuardedToolPreviewSkipsNonPreviewers(t *testing.T) {
	t.Parallel()

	r := New()
	inner := &recordingTool{}
	r.Register(inner, true)
	tool, ok := r.Get("bash")
	require.True(t, ok)

	dc := &diffCatcher{}
	_, err := tool.Execute(t.Context(), callWith(json.RawMessage(`{}`)), dc)
	require.NoError(t, err)
	assert.True(t, inner.done)
	assert.Empty(t, dc.calls)
}

func TestRegistryConcurrentRegisterAndSetEnabled(t *testing.T) {
	t.Parallel()

	r := New()
	for _, n := range []string{"read", "write"} {
		r.Register(&fakeTool{name: n}, true)
	}
	r.RegisterGroup(ToolGroup{
		Name:   "pair",
		Source: SourceBuiltin,
		Tools:  []string{"read", "write"},
	})

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() { // concurrent group registration mutates r.groups under the lock
			defer wg.Done()
			r.RegisterGroup(ToolGroup{
				Name:   "pair",
				Source: SourceBuiltin,
				Tools:  []string{"read", "write"},
			})
		}()
		wg.Add(1)
		go func() { // concurrent SetEnabled reads r.groups via expansion
			defer wg.Done()
			r.SetEnabled([]string{"pair"})
		}()
	}
	wg.Wait()

	for _, n := range []string{"read", "write"} {
		assert.True(t, r.IsEnabled(n))
	}
}

// entryWrapped reports whether the stored registry entry under name is the
// generic bound wrapper rather than the raw tool.
func entryWrapped(r *Registry, name string) bool {
	rt, ok := r.findLocked(name)
	if !ok {
		return false
	}
	_, wrapped := rt.tool.(*boundTool)
	return wrapped
}

// stubTool returns a fixed result and error, so tests can drive the generic
// output bound.
type stubTool struct {
	name string
	res  agent.ToolResult
	err  error
}

func (s *stubTool) Name() string { return s.name }
func (s *stubTool) Label(agent.ToolCall) string {
	return s.name
}
func (s *stubTool) Description() string    { return "test tool" }
func (s *stubTool) Schema() llm.ToolSchema { return llm.ToolSchema{Name: s.name} }
func (s *stubTool) Mode() agent.ExecutionMode {
	return agent.ModeParallel
}
func (s *stubTool) Close() {}
func (s *stubTool) Execute(context.Context, agent.ToolCall, agent.Output) (agent.ToolResult, error) {
	return s.res, s.err
}

func TestRegistryGenericOutputBound(t *testing.T) {
	t.Parallel()

	exec := func(res agent.ToolResult, resErr error) (agent.ToolResult, error) {
		t.Helper()

		r := New()
		r.sessionID = "bound-test"
		r.Register(&stubTool{name: "srv__dump", res: res, err: resErr}, true)
		tool, ok := r.Get("srv__dump")
		require.True(t, ok)
		return tool.Execute(t.Context(), callWith([]byte(`{}`)), agent.NewOutput(agent.NopSink{}, "c"))
	}

	// oversized text spills and the footer names the file, fields surviving
	t.Run("oversized_result_spills", func(t *testing.T) {
		var b strings.Builder
		for i := 0; i < OtherLimit().Lines+50; i++ {
			b.WriteString("row\n")
		}
		res, err := exec(agent.ToolResult{
			Content: llmBlock(b.String()),
			Display: "display",
			Details: "details",
		}, nil)
		require.NoError(t, err)
		out := textOf(res)
		assert.Contains(t, out, "truncated: 200/250 lines shown")
		m := regexp.MustCompile(`@([^;\s]+)`).FindStringSubmatch(out)
		require.NotNil(t, m)
		dat, err := os.ReadFile(m[1])
		require.NoError(t, err)
		assert.Equal(t, b.String(), string(dat)) // spill holds the complete text
		assert.Equal(t, "display", res.Display)  // the bound rewrites content only
		assert.Equal(t, "details", res.Details)
	})

	// an oversized result returned alongside an error is bounded like a clean
	// one, the original error passing through intact
	t.Run("oversized_error_result_bounded", func(t *testing.T) {
		var b strings.Builder
		for i := 0; i < OtherLimit().Lines+50; i++ {
			b.WriteString("row\n")
		}
		boom := errors.New("boom")
		res, err := exec(agent.ToolResult{Content: llmBlock(b.String())}, boom)
		require.ErrorIs(t, err, boom)
		out := textOf(res)
		assert.Contains(t, out, "truncated: 200/250 lines shown")
		m := regexp.MustCompile(`@([^;\s]+)`).FindStringSubmatch(out)
		require.NotNil(t, m)
		dat, err := os.ReadFile(m[1])
		require.NoError(t, err)
		assert.Equal(t, b.String(), string(dat)) // spill holds the complete text
	})

	// within the bound the original blocks pass through byte-identical
	t.Run("in_bound_result_unchanged", func(t *testing.T) {
		res, err := exec(agent.ToolResult{
			Content: llm.BlockList{llm.TextBlock{Text: "one"}, llm.TextBlock{Text: "two"}},
		}, nil)
		require.NoError(t, err)
		require.Len(t, res.Content, 2)
		joined, ok := llmtext.AsText(res.Content)
		require.True(t, ok)
		assert.Equal(t, "one\ntwo", joined)
	})

	// an in-bound error result keeps its content byte-identical, error intact
	t.Run("in_bound_error_unchanged", func(t *testing.T) {
		boom := errors.New("boom")
		res, err := exec(agent.ToolResult{Content: llm.BlockList{llm.TextBlock{Text: "partial"}}}, boom)
		require.ErrorIs(t, err, boom)
		joined, ok := llmtext.AsText(res.Content)
		require.True(t, ok)
		assert.Equal(t, "partial", joined)
	})

	// a tool registered through the SelfBounded adapter never spills: the payload
	// is the deliverable (the sub-agent trio), so it reaches the model whole
	t.Run("self_bounded_adapter_skips_wrap", func(t *testing.T) {
		var b strings.Builder
		for i := 0; i < OtherLimit().Lines+50; i++ {
			b.WriteString("row\n")
		}
		r := New()
		r.sessionID = "bound-test"
		r.Register(SelfBounded(&stubTool{name: "srv__whole", res: agent.ToolResult{
			Content: llmBlock(b.String()),
		}}), true)
		tool, ok := r.Get("srv__whole")
		require.True(t, ok)
		_, wrapped := tool.(*boundTool) // the precondition of this whole test
		require.False(t, wrapped)

		out, err := tool.Execute(t.Context(), callWith([]byte(`{}`)), agent.NewOutput(agent.NopSink{}, "c"))
		require.NoError(t, err)
		got, ok := llmtext.AsText(out.Content)
		require.True(t, ok)
		assert.Equal(t, b.String(), got) // every line passes through, no spill footer
	})

	// non-text content cannot be rebuilt faithfully, so it stays whole, an
	// image block that is not a decodable image kept with a note beside it
	t.Run("non_text_content_untouched", func(t *testing.T) {
		res, err := exec(agent.ToolResult{
			Content: llm.BlockList{llm.ImageBlock{Data: []byte{1}}},
		}, nil)
		require.NoError(t, err)
		_, ok := llmtext.AsText(res.Content)
		assert.False(t, ok)
		require.Len(t, res.Content, 2)
		assert.IsType(t, llm.ImageBlock{}, res.Content[0]) // image block preserved, not rewritten
	})

	// one non-text block must not disable bounding for the text beside it:
	// the oversized text spills on its own while the image rides along whole
	t.Run("mixed_image_text_bounds_per_block", func(t *testing.T) {
		var b strings.Builder
		for i := 0; i < OtherLimit().Lines+50; i++ {
			b.WriteString("row\n")
		}
		res, err := exec(agent.ToolResult{Content: llm.BlockList{
			llm.ImageBlock{Data: []byte{1}},
			llm.TextBlock{Text: b.String()},
		}}, nil)
		require.NoError(t, err)

		require.NotEmpty(t, res.Content)
		img, ok := res.Content[0].(llm.ImageBlock) // image first, untouched by the bound
		require.True(t, ok)
		assert.Equal(t, []byte{1}, img.Data)

		var parts []string
		for _, blk := range res.Content { // join the text blocks (the note included)
			if tb, isText := blk.(llm.TextBlock); isText {
				parts = append(parts, tb.Text)
			}
		}
		text := strings.Join(parts, "")
		assert.Contains(t, text, "truncated: 200/250 lines shown")
		assert.Less(t, len(text), len(b.String())) // the oversized body did not pass through whole
		m := regexp.MustCompile(`@([^;\s]+)`).FindStringSubmatch(text)
		require.NotNil(t, m)
		dat, err := os.ReadFile(m[1])
		require.NoError(t, err)
		assert.Equal(t, b.String(), string(dat)) // spill holds that block's complete text
	})

	// a self-bounding tool is never double-bounded by the registry
	t.Run("self_bounding_tool_unwrapped", func(t *testing.T) {
		r := New()
		r.Register(&readTool{policy: PathPolicy{Cwd: t.TempDir()}, tracker: NewTracker()}, true)
		assert.False(t, entryWrapped(r, "read"))
	})
}

// probeStub implements Previewer and DryRunner without self-bounding, so the
// registry wraps it: the capability probes must still reach the inner tool.
type probeStub struct {
	stubTool
}

func (p *probeStub) Preview(agent.ToolCall) (Change, error) {
	return Change{Path: "/tmp/probe", Before: "a", After: "b"}, nil
}

func (p *probeStub) DryRun(agent.ToolCall) error { return nil }

func TestRegistryWrappedToolProbes(t *testing.T) {
	t.Parallel()

	r := New()
	r.Register(&probeStub{stubTool{name: "pv"}}, true)

	// the registry wrapped it: the precondition of this whole test
	require.True(t, entryWrapped(r, "pv"), "probeStub must be wrapped for this test to mean anything")

	t.Run("preview_reaches_inner", func(t *testing.T) {
		ch, ok := r.Preview(agent.ToolCall{Name: "pv"})
		require.True(t, ok)
		assert.Equal(t, "/tmp/probe", ch.Path)
	})

	t.Run("dry_run_reaches_inner", func(t *testing.T) {
		assert.NoError(t, r.DryRun(agent.ToolCall{Name: "pv"}))
	})

	// the guarded wrapper's inline preview render must unwrap too
	t.Run("guarded_execute_renders_preview", func(t *testing.T) {
		tool, ok := r.Get("pv")
		require.True(t, ok)
		var d diffCatcher
		_, err := tool.Execute(t.Context(), agent.ToolCall{ID: "c", Name: "pv"}, &d)
		require.NoError(t, err)
		require.Len(t, d.calls, 1)
		assert.Equal(t, "/tmp/probe", d.last().Path)
	})
}

// closeSpy records whether its Close ran.
type closeSpy struct {
	stubTool
	closed bool
}

func (c *closeSpy) Close() { c.closed = true }

func TestRegistryCloseFanOut(t *testing.T) {
	t.Parallel()

	// the wrapper is the stored entry, so teardown must reach through it
	t.Run("delegates_through_wrapper", func(t *testing.T) {
		r := New()
		spy := &closeSpy{stubTool: stubTool{name: "srv__x"}}
		r.Register(spy, true)
		require.True(t, entryWrapped(r, "srv__x")) // the precondition of this whole test

		r.Close()
		assert.True(t, spy.closed)
	})

	// a SelfBounded tool is stored raw and embeds the interface, so Close
	// reaches it without any delegation
	t.Run("self_bounded_reached_directly", func(t *testing.T) {
		r := New()
		spy := &closeSpy{stubTool: stubTool{name: "srv__x"}}
		r.Register(SelfBounded(spy), true)
		require.False(t, entryWrapped(r, "srv__x"))

		r.Close()
		assert.True(t, spy.closed)
	})
}

// schemaNames returns the tool names of schemas, in order.
func schemaNames(schemas []llm.ToolSchema) []string {
	out := make([]string, len(schemas))
	for i, s := range schemas {
		out[i] = s.Name
	}
	return out
}

func TestRegistrySnapshot(t *testing.T) {
	t.Parallel()

	// a snapshot reports the state it was taken at through every later
	// mutation, and the next snapshot reports the new state
	t.Run("frozen_through_mutations", func(t *testing.T) {
		r := New()
		r.Register(&fakeTool{name: "read"}, true)
		r.RegisterState("mcp: srv", &fakeTool{name: "srv__a"}, StateEnabled)
		r.RegisterState("mcp: srv", &fakeTool{name: "srv__b"}, StateDisabled)
		before := r.Snapshot()

		r.RegisterState("mcp: late", &fakeTool{name: "late__x"}, StateEnabled)
		r.Unregister("mcp: srv")
		r.SetEnabled([]string{"read", "late__x"})

		assert.Equal(t, []string{"read", "srv__a"}, before.Names())
		assert.Equal(t, []string{"read", "srv__a"}, schemaNames(before.Schemas()))
		tool, ok := before.Get("srv__a")
		require.True(t, ok) // the captured handler outlives its registration
		_, err := tool.Execute(t.Context(), callWith([]byte(`{}`)), agent.NewOutput(agent.NopSink{}, "c"))
		require.NoError(t, err)
		_, ok = before.Get("srv__b")
		assert.False(t, ok) // disabled at the read
		_, ok = before.Get("late__x")
		assert.False(t, ok) // registered after the read

		assert.Equal(t, []string{"read", "late__x"}, r.Snapshot().Names())
	})

	// the live gate moving after the read changes nothing the snapshot runs
	t.Run("execute_through_captured_chain", func(t *testing.T) {
		r := New()
		inner := &recordingTool{}
		r.Register(inner, true)
		r.InstallGate([]Guard{func(context.Context, agent.ToolCall) Decision { return Deny("blocked") }}, gateAsk)
		tool, ok := r.Snapshot().Get("bash")
		require.True(t, ok)

		r.InstallGate(nil, nil)
		res, err := tool.Execute(t.Context(), callWith([]byte(`{}`)), agent.NewOutput(agent.NopSink{}, "c"))
		require.NoError(t, err)
		assert.True(t, res.IsError)
		assert.False(t, inner.done) // still the chain the snapshot captured

		live, ok := r.Get("bash")
		require.True(t, ok)
		_, err = live.Execute(t.Context(), callWith([]byte(`{}`)), agent.NewOutput(agent.NopSink{}, "c"))
		require.NoError(t, err)
		assert.True(t, inner.done) // the live gate lets it through
	})

	t.Run("serialize_through_captured_chain", func(t *testing.T) {
		r := New()
		r.Register(&recordingTool{}, true)
		ask := func(context.Context, agent.ToolCall) Decision {
			return Decision{Action: ActionAsk, Reason: "approval"}
		}
		r.InstallGate([]Guard{ask}, gateAsk)
		ser, ok := r.Snapshot().(agent.Serializer)
		require.True(t, ok)

		r.InstallGate(nil, nil) // the live gate stops asking
		assert.False(t, r.MustSerialize([]agent.ToolCall{callWith(nil)}))
		assert.True(t, ser.MustSerialize([]agent.ToolCall{callWith(nil)})) // the captured chain still asks
	})

	t.Run("snapshot_of_itself", func(t *testing.T) {
		r := New()
		r.Register(&fakeTool{name: "read"}, true)
		snap := r.Snapshot()
		assert.Same(t, snap, snap.Snapshot())
	})

	t.Run("empty_registry", func(t *testing.T) {
		snap := New().Snapshot()
		assert.Empty(t, snap.Names())
		assert.Empty(t, snap.Schemas())
		_, ok := snap.Get("read")
		assert.False(t, ok)
	})

	// the schemas are a copy: a caller editing its request cannot reshape the snapshot
	t.Run("schemas_are_copies", func(t *testing.T) {
		r := New()
		r.Register(&fakeTool{name: "read"}, true)
		snap := r.Snapshot()
		snap.Schemas()[0].Name = "mutated"
		assert.Equal(t, []string{"read"}, schemaNames(snap.Schemas()))
	})
}

func TestRegistryReplaceSource(t *testing.T) {
	t.Parallel()

	t.Run("state_per_name", func(t *testing.T) {
		r := New()
		r.Register(&fakeTool{name: "read"}, true)
		list := []agent.Tool{&fakeTool{name: "srv__a"}, &fakeTool{name: "srv__b"}}
		r.ReplaceSource("mcp: srv", list, func(name string) State { return boolState(name == "srv__a") })

		assert.Equal(t, []string{"srv__a"}, r.EnabledNames("mcp: srv"))
		assert.Equal(t, []string{"srv__b"}, r.DisabledNames("mcp: srv"))
		assert.Equal(t, []string{"read", "srv__a"}, r.Names()) // builtins first, then the list in its order
		assert.True(t, entryWrapped(r, "srv__a"))              // the generic bound applies as on RegisterState
	})

	// nil state registers everything disabled, as a config-off server does
	t.Run("nil_state_disables_all", func(t *testing.T) {
		r := New()
		r.ReplaceSource("mcp: srv", []agent.Tool{&fakeTool{name: "srv__a"}}, nil)
		assert.Empty(t, r.EnabledNames("mcp: srv"))
		assert.Equal(t, []string{"srv__a"}, r.DisabledNames("mcp: srv"))
	})

	// the previous list leaves whole, so nothing of it answers afterwards
	t.Run("drops_previous_list", func(t *testing.T) {
		r := New()
		r.ReplaceSource("mcp: srv", []agent.Tool{&fakeTool{name: "srv__a"}}, nil)
		r.ReplaceSource("mcp: srv", []agent.Tool{&fakeTool{name: "srv__b"}}, nil)
		assert.Equal(t, []string{"srv__b"}, r.AllNames("mcp: srv"))
		_, ok := r.Lookup("srv__a")
		assert.False(t, ok)
		assert.False(t, r.IsEnabled("srv__a"))
	})

	// one swap, one change event: /tools and the status ratio repaint once
	t.Run("notifies_once", func(t *testing.T) {
		r := New()
		var changes int
		r.OnChanged(func() { changes++ })
		r.ReplaceSource("mcp: srv", []agent.Tool{&fakeTool{name: "srv__a"}, &fakeTool{name: "srv__b"}}, nil)
		assert.Equal(t, 1, changes)
	})

	// a reader looping through swaps always sees the whole list: the source
	// never stands empty between the old list leaving and the new one landing
	t.Run("never_empty_under_readers", func(t *testing.T) {
		const src = "mcp: srv"
		r := New()
		list := []agent.Tool{&fakeTool{name: "srv__a"}, &fakeTool{name: "srv__b"}, &fakeTool{name: "srv__c"}}
		r.ReplaceSource(src, list, nil)
		require.Len(t, r.AllNames(src), 3)

		var reads atomic.Int64
		var short atomic.Bool // a reader caught the source below its full list
		var done atomic.Bool
		var wg sync.WaitGroup
		for range 4 {
			wg.Go(func() {
				for !done.Load() {
					reads.Add(1)
					if len(r.AllNames(src)) != 3 || len(r.Rows()) != 3 {
						short.Store(true)
					}
				}
			})
		}
		for range 200 {
			r.ReplaceSource(src, list, nil)
		}
		done.Store(true)
		wg.Wait()

		assert.Positive(t, reads.Load())
		assert.False(t, short.Load(), "a reader saw the source mid-swap")
	})
}

func TestRegistryRows(t *testing.T) {
	t.Parallel()

	// a group collapses whenever every member is registered, whatever its state:
	// enabled and read-only then read as every member on / every member marked
	t.Run("rows_mirror_registry", func(t *testing.T) {
		r := New()
		r.Register(&fakeTool{name: "alpha"}, true)
		r.Register(&fakeTool{name: "beta"}, false)
		r.RegisterGroup(ToolGroup{Name: "pair", Source: SourceBuiltin, Tools: []string{"alpha", "beta"}})
		r.RegisterFrom("mcp: srv", &fakeTool{name: "srv__x"}, true)
		r.Register(&fakeTool{name: "gamma"}, true)
		r.Register(&fakeTool{name: "delta"}, true)
		r.RegisterGroup(ToolGroup{Name: "duo", Source: SourceBuiltin, Tools: []string{"gamma", "delta"}})
		r.MarkReadOnly([]string{"alpha", "beta", "srv__x"})

		assert.Equal(t, []RowState{
			{Row: Row{Name: "pair", Source: SourceBuiltin, Names: []string{"alpha", "beta"}}, ReadOnly: true},
			{Row: Row{Name: "srv__x", Source: "mcp: srv", Names: []string{"srv__x"}}, Enabled: true, ReadOnly: true},
			{Row: Row{Name: "duo", Source: SourceBuiltin, Names: []string{"gamma", "delta"}}, Enabled: true},
		}, r.Rows())
	})

	t.Run("enabled_follows_members", func(t *testing.T) {
		r := New()
		r.Register(&fakeTool{name: "alpha"}, true)
		r.Register(&fakeTool{name: "beta"}, false)
		r.RegisterGroup(ToolGroup{Name: "pair", Source: SourceBuiltin, Tools: []string{"alpha", "beta"}})
		assert.False(t, r.Rows()[0].Enabled) // one member still off

		r.Enable([]string{"beta"})
		assert.True(t, r.Rows()[0].Enabled) // both members on now
	})
}
