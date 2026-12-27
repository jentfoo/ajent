package projinit

import (
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/go-analyze/bulk"

	"github.com/jentfoo/ajent/pkg/agent"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jentfoo/ajent/llm"
	"github.com/jentfoo/ajent/pkg/tools"
)

func TestTerminal(t *testing.T) {
	t.Parallel()

	// only queued/running keep a plan phase open; anything else ends it
	cases := []struct {
		name   string
		status string
		want   bool
	}{
		{"queued_waits", "queued", false},
		{"running_waits", "running", false},
		{"done_terminal", "done", true},
		{"error_terminal", "error", true},
		{"aborted_terminal", "aborted", true},
		{"missing_terminal", "", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := agent.ToolResult{Details: map[string]string{"status": tc.status}}
			assert.Equal(t, tc.want, terminal(res))
		})
	}
	assert.True(t, terminal(agent.ToolResult{})) // no Details at all
}

func TestSurvey(t *testing.T) {
	t.Parallel()

	t.Run("reads_then_starts_then_polls", func(t *testing.T) {
		dir := t.TempDir()
		writeTree(t, dir, "README.md", "pkg/a/a.go", "cmd/b/b.go", "main.go")
		start, poll := startStub(), pollStub()
		r := New(Options{Cwd: dir, Sink: agent.NopSink{}, Notify: func(string, agent.Level) {}, Started: nopStarted, Registry: newRegistry(t, dir, start, poll)})

		in, err := r.Survey(t.Context())
		require.NoError(t, err)

		names := toolNames(agent.BeforeMessages(in.Before))
		require.NotEmpty(t, names)
		assert.Equal(t, "read", names[0])

		first := slices.Index(names, "agent_start")
		require.Positive(t, first)
		starts := strings.Count(strings.Join(names, " "), "agent_start")
		// every start precedes every poll, so the fan-out is parallel not serial
		assert.Equal(t, slices.Repeat([]string{"agent_start"}, starts), names[first:first+starts])
		assert.Equal(t, slices.Repeat([]string{"agent_poll"}, starts), names[first+starts:])
		assert.Equal(t, distillNew, in.Text)
		assert.True(t, in.Injected)
	})

	t.Run("build_task_is_first", func(t *testing.T) {
		dir := t.TempDir()
		writeTree(t, dir, "pkg/a/a.go")
		start, poll := startStub(), pollStub()
		r := New(Options{Cwd: dir, Sink: agent.NopSink{}, Notify: func(string, agent.Level) {}, Started: nopStarted, Registry: newRegistry(t, dir, start, poll)})

		_, err := r.Survey(t.Context())
		require.NoError(t, err)

		calls := start.inputs()
		require.NotEmpty(t, calls)
		assert.Equal(t, buildTask, calls[0]["task"])
		for _, c := range calls[1:] {
			assert.Contains(t, c["task"], "Stay inside those paths")
		}
	})

	t.Run("summaries_reach_context", func(t *testing.T) {
		dir := t.TempDir()
		writeTree(t, dir, "README.md", "pkg/a/a.go")
		r := New(Options{Cwd: dir, Sink: agent.NopSink{}, Notify: func(string, agent.Level) {}, Started: nopStarted, Registry: newRegistry(t, dir, startStub(), pollStub())})

		in, err := r.Survey(t.Context())
		require.NoError(t, err)
		assert.Contains(t, strings.Join(resultTexts(agent.BeforeMessages(in.Before)), "\n"), "summary of sub-1")
	})

	t.Run("existing_file_corrects", func(t *testing.T) {
		dir := t.TempDir()
		writeTree(t, dir, "README.md", "AGENTS.md", "pkg/a/a.go")
		r := New(Options{Cwd: dir, Sink: agent.NopSink{}, Notify: func(string, agent.Level) {}, Started: nopStarted, Registry: newRegistry(t, dir, startStub(), pollStub())})

		in, err := r.Survey(t.Context())
		require.NoError(t, err)
		assert.Equal(t, distillUpdate, in.Text)
		// both files are read, the existing one last so it sits nearest the instruction
		reads := resultTexts(agent.BeforeMessages(in.Before))
		require.GreaterOrEqual(t, len(reads), 2)
	})

	t.Run("unreadable_agents_file_fails", func(t *testing.T) {
		dir := t.TempDir()
		writeTree(t, dir, "README.md", "AGENTS.md", "pkg/a.go")
		start := startStub()
		// stubs only, so the read failure is not masked by a real tool
		r := New(Options{
			Cwd: dir, Sink: agent.NopSink{}, Notify: func(string, agent.Level) {}, Started: nopStarted,
			Registry: stubRegistry(readStub(agentsFile), start, pollStub()),
		})

		// the update prompt corrects content it never saw, so a failed read must not pick it
		_, err := r.Survey(t.Context())
		require.ErrorIs(t, err, ErrAgentsUnreadable)
		assert.Contains(t, err.Error(), "permission denied")
		assert.Empty(t, start.inputs()) // the survey stops before spawning anything
	})

	t.Run("truncated_agents_file_fails", func(t *testing.T) {
		dir := t.TempDir()
		writeTree(t, dir, "README.md", "AGENTS.md", "pkg/a.go")
		start := startStub()
		// a successful read that still hid the file's tail: the mark, not an error.
		// Every read carries it, and the gate only inspects the AGENTS.md one
		read := &stubTool{name: "read", exec: func(agent.ToolCall) agent.ToolResult {
			return agent.ToolResult{
				Content: llm.BlockList{llm.TextBlock{Text: "... truncated at line 1000 of 2000"}},
				Details: map[string]string{tools.ReadTruncatedDetail: "true"},
			}
		}}
		r := New(Options{
			Cwd: dir, Sink: agent.NopSink{}, Notify: func(string, agent.Level) {}, Started: nopStarted,
			Registry: stubRegistry(read, start, pollStub()),
		})

		// the update drafts a whole-file write, so a read that hid the tail must not pick it
		_, err := r.Survey(t.Context())
		require.ErrorIs(t, err, ErrAgentsIncomplete)
		assert.Empty(t, start.inputs()) // the survey stops before spawning anything
	})

	t.Run("oversized_agents_file_fails", func(t *testing.T) {
		dir := t.TempDir()
		// sized past both read bounds, so whichever axis cuts the read comes back partial
		lim := tools.ReadFileLimit()
		n := 2 * lim.Lines
		lineLen := lim.Bytes/n + 1
		body := strings.Repeat(strings.Repeat("x", lineLen)+"\n", n)
		require.NoError(t, os.WriteFile(filepath.Join(dir, agentsFile), []byte(body), 0o644))
		start := startStub()
		r := New(Options{
			Cwd: dir, Sink: agent.NopSink{}, Notify: func(string, agent.Level) {}, Started: nopStarted,
			Registry: newRegistry(t, dir, start, pollStub()),
		})

		_, err := r.Survey(t.Context())
		require.ErrorIs(t, err, ErrAgentsIncomplete)
		assert.Empty(t, start.inputs()) // no investigation runs on a head the file outgrew
	})

	t.Run("byte_bound_agents_file_fails", func(t *testing.T) {
		dir := t.TempDir()
		// half the line bound but double the byte one, so the byte axis alone refuses
		lim := tools.ReadFileLimit()
		n := lim.Lines / 2
		lineLen := 2*lim.Bytes/n + 1
		body := strings.Repeat(strings.Repeat("y", lineLen)+"\n", n)
		require.NoError(t, os.WriteFile(filepath.Join(dir, agentsFile), []byte(body), 0o644))
		start := startStub()
		r := New(Options{
			Cwd: dir, Sink: agent.NopSink{}, Notify: func(string, agent.Level) {}, Started: nopStarted,
			Registry: newRegistry(t, dir, start, pollStub()),
		})

		_, err := r.Survey(t.Context())
		require.ErrorIs(t, err, ErrAgentsIncomplete)
		assert.Empty(t, start.inputs())
	})

	t.Run("file_at_read_limit_corrects", func(t *testing.T) {
		dir := t.TempDir()
		writeTree(t, dir, "README.md", "pkg/a.go")
		// exactly the line bound reads whole: the limit itself is not truncation
		body := strings.Repeat(strings.Repeat("x", 39)+"\n", tools.ReadFileLimit().Lines)
		require.NoError(t, os.WriteFile(filepath.Join(dir, agentsFile), []byte(body), 0o644))
		r := New(Options{Cwd: dir, Sink: agent.NopSink{}, Notify: func(string, agent.Level) {}, Started: nopStarted, Registry: newRegistry(t, dir, startStub(), pollStub())})

		in, err := r.Survey(t.Context())
		require.NoError(t, err)
		assert.Equal(t, distillUpdate, in.Text)
	})

	t.Run("failed_readme_keeps_correction", func(t *testing.T) {
		dir := t.TempDir()
		writeTree(t, dir, "README.md", "AGENTS.md", "pkg/a.go")
		r := New(Options{
			Cwd: dir, Sink: agent.NopSink{}, Notify: func(string, agent.Level) {}, Started: nopStarted,
			Registry: stubRegistry(readStub("README.md"), startStub(), pollStub()),
		})

		// only the correction premise is load-bearing: a failed README still reads as survey data
		in, err := r.Survey(t.Context())
		require.NoError(t, err)
		assert.Equal(t, distillUpdate, in.Text)
	})

	t.Run("retries_until_terminal", func(t *testing.T) {
		dir := t.TempDir()
		writeTree(t, dir, "pkg/a/a.go")
		var mu sync.Mutex
		seen := map[string]int{}
		poll := &stubTool{name: "agent_poll", exec: func(call agent.ToolCall) agent.ToolResult {
			id := decodeID(call.Input)
			mu.Lock()
			seen[id]++
			n := seen[id]
			mu.Unlock()
			if n == 1 {
				return agent.ToolResult{
					Content: llm.BlockList{llm.TextBlock{Text: "still running after 1s"}},
					Details: map[string]string{"id": id, "status": "running"},
				}
			}
			return agent.ToolResult{
				Content: llm.BlockList{llm.TextBlock{Text: "summary of " + id}},
				Details: map[string]string{"id": id, "status": "done"},
			}
		}}
		r := New(Options{Cwd: dir, Sink: agent.NopSink{}, Notify: func(string, agent.Level) {}, Started: nopStarted, Registry: newRegistry(t, dir, startStub(), poll)})

		in, err := r.Survey(t.Context())
		require.NoError(t, err)
		texts := strings.Join(resultTexts(agent.BeforeMessages(in.Before)), "\n")
		assert.Contains(t, texts, "summary of sub-1")
		assert.NotContains(t, texts, "still running") // only the terminal pair is kept
	})

	t.Run("unknown_status_is_terminal", func(t *testing.T) {
		dir := t.TempDir()
		writeTree(t, dir, "pkg/a/a.go")
		poll := &stubTool{name: "agent_poll", exec: func(agent.ToolCall) agent.ToolResult {
			return agent.ToolResult{Content: llm.BlockList{llm.TextBlock{Text: "who knows"}}}
		}}
		r := New(Options{Cwd: dir, Sink: agent.NopSink{}, Notify: func(string, agent.Level) {}, Started: nopStarted, Registry: newRegistry(t, dir, startStub(), poll)})

		in, err := r.Survey(t.Context()) // a missing status must not spin the poll loop
		require.NoError(t, err)
		assert.Contains(t, strings.Join(resultTexts(agent.BeforeMessages(in.Before)), "\n"), "who knows")
	})

	t.Run("refused_starts_are_named", func(t *testing.T) {
		dir := t.TempDir()
		writeTree(t, dir, "pkg/a.go")
		start := &stubTool{name: "agent_start", exec: func(agent.ToolCall) agent.ToolResult {
			return agent.ToolResult{
				Content: llm.BlockList{llm.TextBlock{Text: "denied by user"}},
				IsError: true,
			}
		}}
		r := New(Options{Cwd: dir, Sink: agent.NopSink{}, Notify: func(string, agent.Level) {}, Started: nopStarted, Registry: newRegistry(t, dir, start, pollStub())})

		_, err := r.Survey(t.Context())
		// a refused spawn is not a missing tool, the notice must not say otherwise
		require.ErrorIs(t, err, ErrNoneStarted)
		require.NotErrorIs(t, err, ErrNoSubAgents)
		assert.Contains(t, err.Error(), "the build (denied by user)")
	})

	t.Run("partial_refusal_warns_once", func(t *testing.T) {
		dir := t.TempDir()
		writeTree(t, dir, "pkg/a.go")
		var n int
		start := &stubTool{name: "agent_start", exec: func(agent.ToolCall) agent.ToolResult {
			n++ // startAll is sequential, so call order picks the refused task
			if n == 1 {
				return agent.ToolResult{
					Content: llm.BlockList{llm.TextBlock{Text: "denied by user"}},
					IsError: true,
				}
			}
			id := "sub-" + strconv.Itoa(n)
			return agent.ToolResult{
				Content: llm.BlockList{llm.TextBlock{Text: "Sub-agent " + id + " started."}},
				Details: map[string]string{"id": id},
			}
		}}
		var warns []string
		r := New(Options{
			Cwd: dir, Sink: agent.NopSink{}, Started: nopStarted,
			Registry: newRegistry(t, dir, start, pollStub()),
			Notify: func(msg string, level agent.Level) {
				if level == agent.LevelWarn {
					warns = append(warns, msg)
				}
			},
		})

		in, err := r.Survey(t.Context()) // the survivors still carry a survey to distill
		require.NoError(t, err)
		assert.Equal(t, distillNew, in.Text)
		require.Len(t, warns, 1) // one user-facing notice naming every refused task
		assert.Contains(t, warns[0], "the build (denied by user)")
	})

	t.Run("all_started_stays_quiet", func(t *testing.T) {
		dir := t.TempDir()
		writeTree(t, dir, "pkg/a.go")
		var warns int
		r := New(Options{
			Cwd: dir, Sink: agent.NopSink{}, Started: nopStarted,
			Registry: newRegistry(t, dir, startStub(), pollStub()),
			Notify: func(_ string, level agent.Level) {
				if level == agent.LevelWarn {
					warns++
				}
			},
		})

		_, err := r.Survey(t.Context())
		require.NoError(t, err)
		assert.Zero(t, warns) // a fully successful spawn reports nothing new
	})

	t.Run("call_ids_unique_across_runs", func(t *testing.T) {
		dir := t.TempDir()
		writeTree(t, dir, "README.md", "pkg/a.go")
		r := New(Options{Cwd: dir, Sink: agent.NopSink{}, Notify: func(string, agent.Level) {}, Started: nopStarted, Registry: newRegistry(t, dir, startStub(), pollStub())})

		first, err := r.Survey(t.Context())
		require.NoError(t, err)
		second, err := r.Survey(t.Context())
		require.NoError(t, err)

		// Before stays in State, so a repeated tool_use id 400s every later request
		seen := bulk.SliceToSet(callIDs(agent.BeforeMessages(first.Before)))
		ids := callIDs(agent.BeforeMessages(second.Before))
		require.NotEmpty(t, ids)
		for _, id := range ids {
			_, dup := seen[id]
			assert.False(t, dup, id)
		}
	})

	t.Run("after_seed_ids_unique", func(t *testing.T) {
		dir := t.TempDir()
		writeTree(t, dir, "README.md", "pkg/a.go")
		r := New(Options{Cwd: dir, Sink: agent.NopSink{}, Notify: func(string, agent.Level) {}, Started: nopStarted, Registry: newRegistry(t, dir, startStub(), pollStub())})
		// seeded ids must not collide with a resumed transcript's ids
		r.Seed([]llm.Message{{Content: llm.BlockList{
			llm.ToolCallBlock{ID: r.seq.CallID(3, "read-1")},
			llm.ToolCallBlock{ID: "ref-9-read-x"},
		}}})

		in, err := r.Survey(t.Context())
		require.NoError(t, err)
		ids := callIDs(agent.BeforeMessages(in.Before))
		require.NotEmpty(t, ids)
		for _, id := range ids {
			assert.True(t, strings.HasPrefix(id, "init-4-"), id) // the seed raised it past run 3
		}
	})

	t.Run("reports_each_started_id", func(t *testing.T) {
		dir := t.TempDir()
		writeTree(t, dir, "pkg/a.go")
		var got []string
		r := New(Options{
			Sink: agent.NopSink{}, Notify: func(string, agent.Level) {},
			Cwd: dir, Registry: newRegistry(t, dir, startStub(), pollStub()),
			Started: func(id string) { got = append(got, id) },
		})

		_, err := r.Survey(t.Context())
		require.NoError(t, err)
		assert.Equal(t, []string{"sub-1", "sub-2"}, got) // the caller stops these by id
	})

	t.Run("without_read", func(t *testing.T) {
		dir := t.TempDir()
		writeTree(t, dir, "README.md")
		// an empty registry has no read, drafting blind could overwrite a file the model never saw
		_, err := New(Options{Cwd: dir, Sink: agent.NopSink{}, Notify: func(string, agent.Level) {}, Started: nopStarted, Registry: tools.New()}).Survey(t.Context())
		require.ErrorIs(t, err, ErrNoRead)
	})

	t.Run("unlistable_cwd_fails", func(t *testing.T) {
		dir := t.TempDir()
		start := startStub()
		r := New(Options{
			Cwd: filepath.Join(dir, "proj[v2]"), Sink: agent.NopSink{}, Notify: func(string, agent.Level) {}, Started: nopStarted,
			Registry: stubRegistry(readStub(""), start, pollStub()),
		})

		// a cwd that cannot be listed may hold READMEs and AGENTS.md no one saw
		_, err := r.Survey(t.Context())
		require.ErrorIs(t, err, fs.ErrNotExist)
		assert.Empty(t, start.inputs()) // the survey stops before spawning anything
	})

	t.Run("disabled_subagents_report", func(t *testing.T) {
		dir := t.TempDir()
		writeTree(t, dir, "README.md")
		start := startStub()
		reg := newRegistry(t, dir, start, pollStub())
		reg.SetEnabled([]string{"read"}) // both stubs registered but off
		r := New(Options{Cwd: dir, Sink: agent.NopSink{}, Notify: func(string, agent.Level) {}, Started: nopStarted, Registry: reg})

		_, err := r.Survey(t.Context())
		// disabled is not missing: the notice must name the toggle, not unavailability
		require.ErrorIs(t, err, ErrSubAgentsDisabled)
		require.NotErrorIs(t, err, ErrNoSubAgents)
		assert.Empty(t, start.inputs()) // nothing spawned
	})

	t.Run("partially_disabled_still_blocked", func(t *testing.T) {
		dir := t.TempDir()
		writeTree(t, dir, "README.md")
		start := startStub()
		reg := newRegistry(t, dir, start, pollStub())
		reg.SetEnabled([]string{"read", "agent_start"}) // only agent_poll is off
		r := New(Options{Cwd: dir, Sink: agent.NopSink{}, Notify: func(string, agent.Level) {}, Started: nopStarted, Registry: reg})

		_, err := r.Survey(t.Context())
		require.ErrorIs(t, err, ErrSubAgentsDisabled)
		assert.Empty(t, start.inputs())
	})

	t.Run("without_subagents", func(t *testing.T) {
		dir := t.TempDir()
		writeTree(t, dir, "README.md")
		// an empty registry has no read and no sub-agent tools
		_, err := New(Options{Cwd: dir, Sink: agent.NopSink{}, Notify: func(string, agent.Level) {}, Started: nopStarted, Registry: newRegistry(t, dir)}).Survey(t.Context())
		require.ErrorIs(t, err, ErrNoSubAgents)
	})
}
