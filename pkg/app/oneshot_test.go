package app

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/go-analyze/bulk"

	"github.com/jentfoo/ajent/llm"
	llmconfig "github.com/jentfoo/ajent/llm/config"
	"github.com/jentfoo/ajent/llm/registry"
	"github.com/jentfoo/ajent/pkg/agent"
	"github.com/jentfoo/ajent/pkg/config"
	"github.com/jentfoo/ajent/pkg/ctl"
	"github.com/jentfoo/ajent/pkg/llmtext"
	"github.com/jentfoo/ajent/pkg/session"
	"github.com/jentfoo/ajent/pkg/tools"
)

// scopeRegistry mirrors a live headless registry: the built-ins, the sub-agent trio, and one
// MCP server offering a read-only tool, a writer and a tool its config left disabled.
func scopeRegistry(t *testing.T) *tools.Registry {
	t.Helper()

	reg, err := tools.Builtins(tools.Options{Cwd: t.TempDir()})
	require.NoError(t, err)

	for _, name := range []string{"agent_start", "agent_poll", "agent_list"} {
		reg.RegisterFrom(tools.SourceBuiltin, &stubTool{name: name}, true)
	}
	reg.MarkReadOnly([]string{"agent_start", "agent_poll", "agent_list"})

	reg.RegisterState("srv", &stubTool{name: "srv__search"}, tools.StateEnabled)
	reg.RegisterState("srv", &stubTool{name: "srv__deploy"}, tools.StateEnabled)
	reg.RegisterState("srv", &stubTool{name: "srv__off"}, tools.StateDisabled)
	reg.MarkReadOnly([]string{"srv__search", "srv__off"})
	return reg
}

func TestHeadlessTools(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		scope       ToolScope
		allow, deny []string
		want        []string
	}{
		{
			// the default scope is auto+write, which offers the full set
			name:  "default_offers_everything",
			scope: ToolScopeDefault,
			want: []string{"agent_list", "agent_poll", "agent_start", "bash", "edit",
				"find", "git_diff", "git_log", "git_show", "git_status", "grep", "ls",
				"read", "srv__deploy", "srv__search", "write"},
		},
		{
			name:  "allow_all_offers_everything",
			scope: ToolScopeAllowAll,
			want: []string{"agent_list", "agent_poll", "agent_start", "bash", "edit",
				"find", "git_diff", "git_log", "git_show", "git_status", "grep", "ls",
				"read", "srv__deploy", "srv__search", "write"},
		},
		{
			name:  "read_only_keeps_readers",
			scope: ToolScopeReadOnly,
			want: []string{"agent_list", "agent_poll", "agent_start", "find",
				"git_diff", "git_log", "git_show", "git_status", "grep", "ls",
				"read", "srv__search"},
		},
		{
			name:  "allow_tools_adds_bash",
			scope: ToolScopeDefault,
			allow: []string{"bash"},
			want: []string{"agent_list", "agent_poll", "agent_start", "bash", "edit",
				"find", "git_diff", "git_log", "git_show", "git_status", "grep", "ls",
				"read", "srv__deploy", "srv__search", "write"},
		},
		{
			name:  "auto_drops_core_writers",
			scope: ToolScopeAuto,
			want: []string{"agent_list", "agent_poll", "agent_start", "bash", "find",
				"git_diff", "git_log", "git_show", "git_status", "grep", "ls",
				"read", "srv__deploy", "srv__search"},
		},
		{
			name:  "autowrite_offers_everything",
			scope: ToolScopeAutoWrite,
			want: []string{"agent_list", "agent_poll", "agent_start", "bash", "edit",
				"find", "git_diff", "git_log", "git_show", "git_status", "grep", "ls",
				"read", "srv__deploy", "srv__search", "write"},
		},
		{
			name:  "deny_tools_wins",
			scope: ToolScopeAllowAll,
			allow: []string{"write"},
			deny:  []string{"write", "edit", "bash"},
			want: []string{"agent_list", "agent_poll", "agent_start", "find",
				"git_diff", "git_log", "git_show", "git_status", "grep", "ls",
				"read", "srv__deploy", "srv__search"},
		},
		{
			name:  "none_offers_nothing",
			scope: ToolScopeNone,
			want:  nil,
		},
		{
			// the none scope is a guarantee, so --allow-tools cannot widen it
			name:  "none_ignores_allow_and_deny",
			scope: ToolScopeNone,
			allow: []string{"bash", "write"},
			deny:  []string{"read"},
			want:  nil,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := headlessTools(scopeRegistry(t), tc.scope, tc.allow, tc.deny)
			assert.Equal(t, tc.want, got)
		})
	}

	t.Run("applies_to_the_registry", func(t *testing.T) {
		reg := scopeRegistry(t)
		reg.SetEnabled(headlessTools(reg, ToolScopeReadOnly, nil, nil))
		_, ok := reg.Get("write")
		assert.False(t, ok) // Get only returns enabled tools
		_, ok = reg.Get("grep")
		assert.True(t, ok)
	})
}

// TestHeadlessOutcome pins the scripting contract: exit codes and the json
// status a `-p` consumer reads, including the precedence of error over
// aborted over an empty answer.
func TestHeadlessOutcome(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		err    error
		res    agent.TurnResult
		answer string
		status string
		code   int
	}{
		{"clean_answer", nil, agent.TurnResult{Stop: llm.StopEndTurn}, "hi", statusOK, ExitOK},
		{"prompt_error", errors.New("boom"), agent.TurnResult{}, "hi", statusError, ExitTurn},
		{"turn_error", nil, agent.TurnResult{Err: errors.New("boom")}, "hi", statusError, ExitTurn},
		{"stop_error", nil, agent.TurnResult{Stop: llm.StopError}, "hi", statusError, ExitTurn},
		{"aborted", nil, agent.TurnResult{Stop: llm.StopAborted}, "hi", statusEmpty, ExitTurn},
		{"no_answer", nil, agent.TurnResult{Stop: llm.StopEndTurn}, "", statusEmpty, ExitTurn},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			status, code := headlessOutcome(tc.err, tc.res, tc.answer)
			assert.Equal(t, tc.status, status)
			assert.Equal(t, tc.code, code)
		})
	}
}

func TestFinalAnswer(t *testing.T) {
	t.Parallel()

	t.Run("last_assistant_wins", func(t *testing.T) {
		msgs := []llm.Message{
			llm.Text(llm.RoleAssistant, "first"),
			llm.Text(llm.RoleUser, "again"),
			llm.Text(llm.RoleAssistant, "second"),
		}
		assert.Equal(t, "second", llmtext.FinalAnswer(msgs))
	})

	t.Run("joins_text_blocks", func(t *testing.T) {
		msgs := []llm.Message{{Role: llm.RoleAssistant, Content: llm.BlockList{
			llm.ThinkingBlock{Text: "hidden"},
			llm.TextBlock{Text: "one"},
			llm.TextBlock{Text: " "},
			llm.TextBlock{Text: "two"},
		}}}
		assert.Equal(t, "one\ntwo", llmtext.FinalAnswer(msgs))
	})

	t.Run("no_assistant_message", func(t *testing.T) {
		assert.Empty(t, llmtext.FinalAnswer(nil))
		assert.Empty(t, llmtext.FinalAnswer([]llm.Message{llm.Text(llm.RoleUser, "hi")}))
	})
}

// textAndCallTurn scripts one step that speaks before calling a tool, so a
// multi-step turn has prose to stream ahead of its final answer.
func textAndCallTurn(text, id, name, args string) []llm.Event {
	return []llm.Event{
		{Type: llm.EventMessageStart},
		{Type: llm.EventTextStart, Index: 0},
		{Type: llm.EventTextDelta, Index: 0, Text: text},
		{Type: llm.EventTextEnd, Index: 0, Block: llm.TextBlock{Text: text}},
		{Type: llm.EventToolCallStart, Index: 1, ToolCallID: id, ToolName: name},
		{Type: llm.EventToolCallEnd, Index: 1, Block: llm.ToolCallBlock{
			ID: id, Name: name, Input: json.RawMessage(args)}},
		{Type: llm.EventDone, StopReason: llm.StopToolUse},
	}
}

// headlessHarness isolates a run: its own workspace, AJENT_HOME and scripted
// provider, so nothing reaches the developer's real config or transcripts. A
// non-empty projectCfg is written as the workspace's .ajent/config.json.
func headlessHarness(t *testing.T, o HeadlessOptions, projectCfg string, turns []llm.ScriptedTurn) (int, string, string) {
	t.Helper()

	t.Chdir(t.TempDir())
	if os.Getenv("AJENT_HOME") == "" { // a test may pre-set it to break the session store
		t.Setenv("AJENT_HOME", t.TempDir())
	}
	if projectCfg != "" {
		require.NoError(t, os.MkdirAll(".ajent", 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(".ajent", "config.json"), []byte(projectCfg), 0o600))
	}

	o.Set = loadTestConfig(t)
	o.Reg, _ = registry.NewRegistry(llmconfig.File{}, nil, registry.RegistryOptions{})
	if o.Active.ID == "" {
		o.Active = llm.Model{Provider: "p", ID: "m", ContextWindow: 100000}
	}
	sp := &llm.ScriptedProvider{ProviderName: "p", Turns: turns}
	var out, errw bytes.Buffer
	o.Out, o.Errw = &out, &errw
	o.Provider = func(llm.Model) (llm.Provider, error) { return sp, nil }

	code := RunHeadless(o)
	return code, out.String(), errw.String()
}

// loadTestConfig loads config for the harness's isolated workspace.
func loadTestConfig(t *testing.T) *config.Set {
	t.Helper()

	set, _, err := config.Load(config.Options{Workspace: config.Cwd()})
	require.NoError(t, err)
	return set
}

// newestSessionLabel returns the only transcript's resume label, failing when
// none or several exist.
func newestSessionLabel(t *testing.T) string {
	t.Helper()

	store, err := session.NewStore()
	require.NoError(t, err)
	list, err := store.List(config.Cwd())
	require.NoError(t, err)
	require.Len(t, list, 1)
	return list[0].Label()
}

// wantResumeHint builds the exact trailing text a finished one-shot prints,
// spelled out here so a drift from the interactive wording fails loudly.
func wantResumeHint(label string) string {
	return "\nRun `ajent --resume " + label + "` to resume this session.\n"
}

func TestRunHeadless(t *testing.T) {
	t.Run("fresh_store_failure_degrades_to_no_recording", func(t *testing.T) {
		// sessions exists as a file, so store.Create cannot make a transcript
		home := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(home, "sessions"), nil, 0o644))
		t.Setenv("AJENT_HOME", home)

		code, out, errw := headlessHarness(t, HeadlessOptions{Prompt: "hi", Output: OutputText}, "",
			[]llm.ScriptedTurn{{Events: textTurn("all done")}})
		assert.Equal(t, ExitOK, code) // an unattended run still answers
		assert.Equal(t, "all done\n", out)
		assert.Contains(t, errw, "session recording disabled")
	})

	t.Run("explicit_target_failure_exits_usage", func(t *testing.T) {
		code, _, errw := headlessHarness(t,
			HeadlessOptions{Prompt: "hi", Output: OutputText, SessMode: ResumeID, SessTarget: "nope"}, "", nil)
		assert.Equal(t, ExitUsage, code)
		assert.Contains(t, errw, "session:")
	})

	t.Run("text_answer_exits_zero", func(t *testing.T) {
		code, out, _ := headlessHarness(t, HeadlessOptions{Prompt: "hi", Output: OutputText}, "",
			[]llm.ScriptedTurn{{Events: textTurn("all done")}})
		assert.Equal(t, ExitOK, code)
		assert.Equal(t, "all done\n"+wantResumeHint(newestSessionLabel(t)), out)
	})

	// a refusal or content-filter stop is an error turn, not a silent empty one:
	// exit 2 with the provider's reason on stderr and status error in json
	t.Run("refusal_stop_exits_error", func(t *testing.T) {
		refused := []llm.Event{
			{Type: llm.EventTextStart, Index: 0},
			{Type: llm.EventTextDelta, Index: 0, Text: "partial"},
			{Type: llm.EventDone, StopReason: llm.StopIncomplete, StopRaw: "content_filter"},
		}
		code, _, errw := headlessHarness(t, HeadlessOptions{Prompt: "hi", Output: OutputText}, "",
			[]llm.ScriptedTurn{{Events: refused}})
		assert.Equal(t, ExitTurn, code)
		assert.Contains(t, errw, "incomplete stop (content_filter)")
	})

	// an allow verdict from the classifier runs the call with no dialog
	t.Run("auto_scope_allow_runs_unattended", func(t *testing.T) {
		turns := []llm.ScriptedTurn{
			{Events: textAndCallTurn("checking", "t1", "bash", `{"command":"stat ."}`)},
			{Events: textTurn("allow")}, // the classifier's scripted verdict
			{Events: textTurn("done with stat")},
		}
		code, out, errw := headlessHarness(t,
			HeadlessOptions{Prompt: "hi", Output: OutputText, Scope: ToolScopeAuto}, "", turns)
		assert.Equal(t, ExitOK, code)
		assert.Contains(t, out, "done with stat")
		assert.Contains(t, errw, "Tool auto allowed")
	})

	// a deny verdict refuses the call and the turn carries on without it
	t.Run("auto_scope_deny_refuses", func(t *testing.T) {
		turns := []llm.ScriptedTurn{
			{Events: textAndCallTurn("checking", "t1", "bash", `{"command":"stat ."}`)},
			{Events: textTurn("deny")},
			{Events: textTurn("understood, skipping")},
		}
		code, out, _ := headlessHarness(t,
			HeadlessOptions{Prompt: "hi", Output: OutputText, Scope: ToolScopeAuto}, "", turns)
		assert.Equal(t, ExitOK, code)
		assert.Contains(t, out, "understood, skipping")
	})

	// no scope flag: the default is auto+write, so a workspace write runs with no
	// classifier turn scripted, and bash is offered
	t.Run("default_scope_runs_autowrite", func(t *testing.T) {
		turns := []llm.ScriptedTurn{
			{Events: textAndCallTurn("writing", "t1", "write", `{"path":"notes.txt","content":"hello"}`)},
			{Events: textTurn("wrote it")},
		}
		code, out, _ := headlessHarness(t,
			HeadlessOptions{Prompt: "hi", Output: OutputText}, "", turns)
		assert.Equal(t, ExitOK, code)
		assert.Contains(t, out, "wrote it")
	})

	t.Run("headless_mode_block_all_refuses", func(t *testing.T) {
		turns := []llm.ScriptedTurn{
			{Events: textAndCallTurn("writing", "t1", "write", `{"path":"blocked.txt","content":"x"}`)},
			{Events: textTurn("cannot write, stopping")},
		}
		code, out, _ := headlessHarness(t,
			HeadlessOptions{Prompt: "hi", Output: OutputText},
			`{"permissions":{"headlessMode":"block-all"}}`, turns)
		assert.Equal(t, ExitOK, code)
		assert.Contains(t, out, "cannot write")
		_, err := os.ReadFile("blocked.txt")
		assert.Error(t, err) // the refusal held
	})

	// a scope flag beats the configured headless mode
	t.Run("scope_flag_beats_headless_mode", func(t *testing.T) {
		turns := []llm.ScriptedTurn{
			{Events: textAndCallTurn("writing", "t1", "write", `{"path":"notes.txt","content":"hello"}`)},
			{Events: textTurn("wrote it")},
		}
		code, out, _ := headlessHarness(t,
			HeadlessOptions{Prompt: "hi", Output: OutputText, Scope: ToolScopeAutoWrite},
			`{"permissions":{"headlessMode":"block-all"}}`, turns)
		assert.Equal(t, ExitOK, code)
		assert.Contains(t, out, "wrote it")
	})

	// an unparseable mode name falls back to auto+write with a warning
	t.Run("headless_mode_unknown_warns", func(t *testing.T) {
		turns := []llm.ScriptedTurn{{Events: textTurn("all done")}}
		code, _, errw := headlessHarness(t,
			HeadlessOptions{Prompt: "hi", Output: OutputText},
			`{"permissions":{"headlessMode":"nonsense"}}`, turns)
		assert.Equal(t, ExitOK, code)
		assert.Contains(t, errw, "unknown permissions.headlessMode")
	})

	// a workspace-confined write passes statically, no classifier turn scripted
	t.Run("autowrite_runs_workspace_write", func(t *testing.T) {
		turns := []llm.ScriptedTurn{
			{Events: textAndCallTurn("writing", "t1", "write", `{"path":"notes.txt","content":"hello"}`)},
			{Events: textTurn("wrote it")},
		}
		code, out, _ := headlessHarness(t,
			HeadlessOptions{Prompt: "hi", Output: OutputText, Scope: ToolScopeAutoWrite}, "", turns)
		assert.Equal(t, ExitOK, code)
		assert.Contains(t, out, "wrote it")
		b, err := os.ReadFile("notes.txt")
		require.NoError(t, err)
		assert.Equal(t, "hello", string(b))
	})

	// an --allow-tools name pre-grants its session allow, so the offered write
	// runs under auto with no classifier turn scripted between
	t.Run("auto_scope_allow_tools_grant_runs", func(t *testing.T) {
		turns := []llm.ScriptedTurn{
			{Events: textAndCallTurn("writing", "t1", "write", `{"path":"notes.txt","content":"hello"}`)},
			{Events: textTurn("wrote it")},
		}
		code, out, _ := headlessHarness(t, HeadlessOptions{
			Prompt: "hi", Output: OutputText, Scope: ToolScopeAuto, AllowTools: []string{"write"},
		}, "", turns)
		assert.Equal(t, ExitOK, code)
		assert.Contains(t, out, "wrote it")
	})

	// `bash` as an allow entry permits every shell call outright, so no
	// classifier turn is scripted between the call and the final answer
	t.Run("auto_scope_allow_tools_bash_runs_all", func(t *testing.T) {
		turns := []llm.ScriptedTurn{
			{Events: textAndCallTurn("checking", "t1", "bash", `{"command":"stat ."}`)},
			{Events: textTurn("done with stat")},
		}
		code, out, errw := headlessHarness(t, HeadlessOptions{
			Prompt: "hi", Output: OutputText, Scope: ToolScopeAuto, AllowTools: []string{"bash"},
		}, "", turns)
		assert.Equal(t, ExitOK, code)
		assert.Contains(t, out, "done with stat")
		assert.NotContains(t, errw, "Tool auto allowed") // allow list, not a verdict
	})

	// an unknown bash command stays model-classified under auto even with an
	// unrelated allow entry present
	t.Run("auto_scope_unlisted_bash_still_classified", func(t *testing.T) {
		turns := []llm.ScriptedTurn{
			{Events: textAndCallTurn("checking", "t1", "bash", `{"command":"stat ."}`)},
			{Events: textTurn("deny")},
			{Events: textTurn("understood, skipping")},
		}
		code, out, _ := headlessHarness(t, HeadlessOptions{
			Prompt: "hi", Output: OutputText, Scope: ToolScopeAuto, AllowTools: []string{"python3"},
		}, "", turns)
		assert.Equal(t, ExitOK, code)
		assert.Contains(t, out, "understood, skipping")
	})

	// read-only runs auto, and a bash grant cannot cover a redirect: the line is
	// refused outright, no model review of an unparseable line unattended
	t.Run("read_only_grant_redirect_refuses", func(t *testing.T) {
		turns := []llm.ScriptedTurn{
			{Events: textAndCallTurn("checking", "t1", "bash", `{"command":"echo hi > out.txt"}`)},
			{Events: textTurn("understood, skipping")},
		}
		code, out, errw := headlessHarness(t, HeadlessOptions{
			Prompt: "hi", Output: OutputText, Scope: ToolScopeReadOnly, AllowTools: []string{"bash"},
		}, "", turns)
		assert.Equal(t, ExitOK, code)
		assert.Contains(t, out, "understood, skipping")
		assert.Contains(t, errw, "permission not given")
	})

	// a multi-word entry naming no tool grants nothing, and the run says so
	t.Run("allow_tools_multiword_warns", func(t *testing.T) {
		turns := []llm.ScriptedTurn{{Events: textTurn("done")}}
		code, _, errw := headlessHarness(t, HeadlessOptions{
			Prompt: "hi", Output: OutputText, AllowTools: []string{"git status"},
		}, "", turns)
		assert.Equal(t, ExitOK, code)
		assert.Contains(t, errw, "--allow-tools: git status names no tool")
	})

	// an out-of-workspace write under auto+write refuses with the documented
	// message rather than a missing-UI one the script cannot interpret
	t.Run("autowrite_out_of_scope_write_refuses", func(t *testing.T) {
		turns := []llm.ScriptedTurn{
			{Events: textAndCallTurn("writing", "t1", "write",
				`{"path":"/etc/ajent-must-not-write.txt","content":"no"}`)},
			{Events: textTurn("understood, staying in the workspace")},
		}
		code, out, errw := headlessHarness(t,
			HeadlessOptions{Prompt: "hi", Output: OutputText, Scope: ToolScopeAutoWrite}, "", turns)
		assert.Equal(t, ExitOK, code)
		assert.Contains(t, out, "staying in the workspace")
		assert.Contains(t, errw, "tool failed: write: permission not given")
	})

	// a config-declared safe command runs with no model review under auto
	t.Run("auto_scope_safe_command_skips_review", func(t *testing.T) {
		cfg := `{"permissions":{"safeCommands":["stat"]}}`
		turns := []llm.ScriptedTurn{
			{Events: textAndCallTurn("checking", "t1", "bash", `{"command":"stat ."}`)},
			{Events: textTurn("done with stat")},
		}
		code, out, errw := headlessHarness(t,
			HeadlessOptions{Prompt: "hi", Output: OutputText, Scope: ToolScopeAuto}, cfg, turns)
		assert.Equal(t, ExitOK, code)
		assert.Contains(t, out, "done with stat")
		assert.NotContains(t, errw, "Tool auto allowed") // granted by config, not a verdict
	})

	// a doomed out-of-workspace edit surfaces its natural error instead of a
	// permission refusal, matching the interactive barrier's dry-run carve-out
	t.Run("autowrite_doomed_edit_reports_error", func(t *testing.T) {
		turns := []llm.ScriptedTurn{
			{Events: textAndCallTurn("editing", "t1", "edit",
				`{"path":"/etc/ajent-missing.txt","old":"a","new":"b"}`)},
			{Events: textTurn("noted the failure")},
		}
		code, out, errw := headlessHarness(t,
			HeadlessOptions{Prompt: "hi", Output: OutputText, Scope: ToolScopeAutoWrite}, "", turns)
		assert.Equal(t, ExitOK, code)
		assert.Contains(t, out, "noted the failure")
		assert.NotContains(t, errw, "permission not given") // the tool's own error surfaced
	})

	// a piped invocation without -p reaches RunHeadless as a bare --resume:
	// it must refuse with a usage error rather than silently start fresh
	t.Run("bare_resume_pick_refused", func(t *testing.T) {
		t.Chdir(t.TempDir())
		t.Setenv("AJENT_HOME", t.TempDir())
		set, _, err := config.Load(config.Options{Workspace: config.Cwd()})
		require.NoError(t, err)
		reg, _ := registry.NewRegistry(llmconfig.File{}, nil, registry.RegistryOptions{})
		model := llm.Model{Provider: "p", ID: "m", ContextWindow: 100000}

		run := func(prompt string, mode ResumeMode, turns []llm.ScriptedTurn) (int, string) {
			sp := &llm.ScriptedProvider{ProviderName: "p", Turns: turns}
			var out, errw bytes.Buffer
			code := RunHeadless(HeadlessOptions{
				Prompt: prompt, Output: OutputText, Set: set, Reg: reg,
				Active: model, SessMode: mode, Out: &out, Errw: &errw,
				Provider: func(llm.Model) (llm.Provider, error) { return sp, nil },
			})
			return code, errw.String()
		}

		// seed one saved transcript so the picker would have a choice to make
		code, errw := run("first question", ResumeNewSession,
			[]llm.ScriptedTurn{{Events: textTurn("first answer")}})
		require.Equal(t, ExitOK, code, errw)

		code, errw = run("piped question", ResumePick, nil)
		assert.Equal(t, ExitUsage, code)
		assert.Contains(t, errw, "session:")

		// the refused run opened no stray transcript beside the seeded one
		store, serr := session.NewStore()
		require.NoError(t, serr)
		list, lerr := store.List(config.Cwd())
		require.NoError(t, lerr)
		require.Len(t, list, 1)
	})

	// scripts decode every line --output json emits, so it stays a pure event
	// stream ending at its result line: the resume hint only rides text output
	t.Run("json_stream_ends_in_result", func(t *testing.T) {
		code, out, _ := headlessHarness(t, HeadlessOptions{Prompt: "hi", Output: OutputJSON}, "",
			[]llm.ScriptedTurn{{Events: textTurn("all done")}})
		assert.Equal(t, ExitOK, code)

		lines := decodeLines(t, out)
		require.NotEmpty(t, lines)
		last := lines[len(lines)-1]
		assert.Equal(t, "result", last["type"])
		assert.Equal(t, statusOK, last["status"])
		assert.Equal(t, "all done", last["text"])
		assert.NotContains(t, out, "--resume")
	})

	// a named session resumes by that name, so the hint names it too
	t.Run("named_session_hints_name", func(t *testing.T) {
		code, out, _ := headlessHarness(t,
			HeadlessOptions{Prompt: "hi", Output: OutputText, SessMode: ResumeSessionName, SessTarget: "nightly"},
			"", []llm.ScriptedTurn{{Events: textTurn("all done")}})
		assert.Equal(t, ExitOK, code)
		assert.Equal(t, "all done\n"+wantResumeHint("nightly"), out)
	})

	// a run that appends nothing must not leave its session-entry-only transcript
	// behind for --continue to adopt as the most recent conversation
	t.Run("abandoned_transcript_removed", func(t *testing.T) {
		code, _, _ := headlessHarness(t, HeadlessOptions{Prompt: "", Output: OutputText}, "", nil)
		assert.Equal(t, ExitTurn, code) // an empty prompt starts no turn

		store, serr := session.NewStore()
		require.NoError(t, serr)
		list, lerr := store.List(config.Cwd())
		require.NoError(t, lerr)
		assert.Empty(t, list)
	})

	t.Run("empty_answer_exits_two", func(t *testing.T) {
		code, out, _ := headlessHarness(t, HeadlessOptions{Prompt: "hi", Output: OutputText}, "",
			[]llm.ScriptedTurn{{Events: textTurn("")}})
		assert.Equal(t, ExitTurn, code)
		// the recorded prompt keeps the transcript resumable even without an answer
		assert.Equal(t, wantResumeHint(newestSessionLabel(t)), out)
	})

	t.Run("provider_error_exits_two", func(t *testing.T) {
		code, _, _ := headlessHarness(t, HeadlessOptions{Prompt: "hi", Output: OutputText}, "",
			[]llm.ScriptedTurn{{Err: errors.New("no credentials")}})
		assert.Equal(t, ExitTurn, code)
	})

	t.Run("tool_call_runs_at_allow_all", func(t *testing.T) {
		code, out, _ := headlessHarness(t, HeadlessOptions{Prompt: "hi", Output: OutputJSON, Scope: ToolScopeAllowAll}, "",
			[]llm.ScriptedTurn{
				{Events: devCallTurn("c1", "bash", `{"command":"echo hello"}`)},
				{Events: textTurn("it said hello")},
			})
		assert.Equal(t, ExitOK, code)

		lines := decodeLines(t, out)
		var result map[string]any
		for _, l := range lines {
			if l["type"] == "tool_result" {
				result = l
			}
		}
		require.NotNil(t, result)
		assert.NotContains(t, result, "error")
		assert.Contains(t, result["output"], "hello")
	})

	t.Run("denied_command_still_completes", func(t *testing.T) {
		code, out, _ := headlessHarness(t, HeadlessOptions{Prompt: "hi", Output: OutputJSON, Scope: ToolScopeAllowAll},
			`{"permissions":{"deniedCommands":["echo"]}}`,
			[]llm.ScriptedTurn{
				{Events: devCallTurn("c1", "bash", `{"command":"echo hello"}`)},
				{Events: textTurn("that was refused")},
			})
		assert.Equal(t, ExitOK, code) // a denial is a tool result, the turn adapts

		lines := decodeLines(t, out)
		var result map[string]any
		for _, l := range lines {
			if l["type"] == "tool_result" {
				result = l
			}
		}
		require.NotNil(t, result)
		assert.Equal(t, true, result["error"])
		assert.Contains(t, result["output"], "denied by configuration")
	})

	t.Run("text_streams_every_step", func(t *testing.T) {
		code, out, errw := headlessHarness(t, HeadlessOptions{Prompt: "hi", Output: OutputText, Scope: ToolScopeAllowAll}, "",
			[]llm.ScriptedTurn{
				{Events: textAndCallTurn("let me check", "c1", "bash", `{"command":"echo hello"}`)},
				{Events: textTurn("all done")},
			})
		assert.Equal(t, ExitOK, code)
		assert.Equal(t, "let me check\nall done\n"+wantResumeHint(newestSessionLabel(t)), out) // prose from both steps, in order
		assert.Contains(t, errw, "tool: ")                                                     // progress never touches stdout
	})

	t.Run("expands_at_references", func(t *testing.T) {
		dir := t.TempDir()
		t.Chdir(dir)
		t.Setenv("AJENT_HOME", t.TempDir())
		require.NoError(t, os.WriteFile(filepath.Join(dir, "a.go"), []byte("package a\n"), 0o600))

		set, _, err := config.Load(config.Options{Workspace: config.Cwd()})
		require.NoError(t, err)
		reg, _ := registry.NewRegistry(llmconfig.File{}, nil, registry.RegistryOptions{})
		sp := &llm.ScriptedProvider{ProviderName: "p",
			Turns: []llm.ScriptedTurn{{Events: textTurn("package a")}}}

		var out, errw bytes.Buffer
		code := RunHeadless(HeadlessOptions{
			Prompt: "explain @a.go", Output: OutputText,
			Set:    set,
			Reg:    reg,
			Active: llm.Model{Provider: "p", ID: "m", ContextWindow: 100000},
			Out:    &out, Errw: &errw,
			Provider: func(llm.Model) (llm.Provider, error) { return sp, nil },
		})
		require.Equal(t, ExitOK, code)

		reqs := sp.Requests()
		require.Len(t, reqs, 1)
		msgs := reqs[0].Messages
		require.Len(t, msgs, 3)
		assert.Equal(t, llm.TextBlock{Text: "explain @a.go"}, msgs[0].Content[0])
		// the read follows the message that asked for it
		call, ok := msgs[1].Content[0].(llm.ToolCallBlock)
		require.True(t, ok)
		assert.Equal(t, "read", call.Name)
		res, ok := msgs[2].Content[0].(llm.ToolResultBlock)
		require.True(t, ok)
		assert.Equal(t, call.ID, res.CallID)
	})

	t.Run("continue_resumes_the_transcript", func(t *testing.T) {
		t.Chdir(t.TempDir())
		t.Setenv("AJENT_HOME", t.TempDir())
		set, _, err := config.Load(config.Options{Workspace: config.Cwd()})
		require.NoError(t, err)
		reg, _ := registry.NewRegistry(llmconfig.File{}, nil, registry.RegistryOptions{})
		model := llm.Model{Provider: "p", ID: "m", ContextWindow: 100000}

		run := func(prompt string, mode ResumeMode, turns []llm.ScriptedTurn) *llm.ScriptedProvider {
			sp := &llm.ScriptedProvider{ProviderName: "p", Turns: turns}
			var out, errw bytes.Buffer
			code := RunHeadless(HeadlessOptions{
				Prompt: prompt, Output: OutputText, Set: set, Reg: reg,
				Active: model, SessMode: mode, Out: &out, Errw: &errw,
				Provider: func(llm.Model) (llm.Provider, error) { return sp, nil },
			})
			require.Equal(t, ExitOK, code, errw.String())
			return sp
		}

		run("first question", ResumeNewSession, []llm.ScriptedTurn{{Events: textTurn("first answer")}})
		sp := run("second question", ResumeContinue, []llm.ScriptedTurn{{Events: textTurn("second answer")}})

		// the resumed branch reaches the provider, so the model sees the prior turn
		reqs := sp.Requests()
		require.NotEmpty(t, reqs)
		var seen []string
		for _, m := range reqs[0].Messages {
			for _, b := range m.Content {
				if tb, ok := b.(llm.TextBlock); ok {
					seen = append(seen, tb.Text)
				}
			}
		}
		assert.Contains(t, seen, "first question")
		assert.Contains(t, seen, "first answer")
		assert.Contains(t, seen, "second question")
	})

	t.Run("session_name_resumes_the_transcript", func(t *testing.T) {
		t.Chdir(t.TempDir())
		t.Setenv("AJENT_HOME", t.TempDir())
		set, _, err := config.Load(config.Options{Workspace: config.Cwd()})
		require.NoError(t, err)
		reg, _ := registry.NewRegistry(llmconfig.File{}, nil, registry.RegistryOptions{})
		model := llm.Model{Provider: "p", ID: "m", ContextWindow: 100000}

		run := func(prompt string, turns []llm.ScriptedTurn) *llm.ScriptedProvider {
			sp := &llm.ScriptedProvider{ProviderName: "p", Turns: turns}
			var out, errw bytes.Buffer
			code := RunHeadless(HeadlessOptions{
				Prompt: prompt, Output: OutputText, Set: set, Reg: reg,
				Active: model, SessMode: ResumeSessionName, SessTarget: "nightly",
				Out: &out, Errw: &errw,
				Provider: func(llm.Model) (llm.Provider, error) { return sp, nil },
			})
			require.Equal(t, ExitOK, code, errw.String())
			return sp
		}

		run("first question", []llm.ScriptedTurn{{Events: textTurn("first answer")}})
		sp := run("second question", []llm.ScriptedTurn{{Events: textTurn("second answer")}})

		// the second run resumed the named transcript, so the first turn is in context
		reqs := sp.Requests()
		require.NotEmpty(t, reqs)
		var seen []string
		for _, m := range reqs[0].Messages {
			for _, b := range m.Content {
				if tb, ok := b.(llm.TextBlock); ok {
					seen = append(seen, tb.Text)
				}
			}
		}
		assert.Contains(t, seen, "first question")
		assert.Contains(t, seen, "first answer")

		store, serr := session.NewStore()
		require.NoError(t, serr)
		list, lerr := store.List(config.Cwd())
		require.NoError(t, lerr)
		require.Len(t, list, 1) // one transcript, reused by name
		assert.Equal(t, "nightly", list[0].Name)
	})

	t.Run("prompt_records_for_recall", func(t *testing.T) {
		t.Chdir(t.TempDir())
		t.Setenv("AJENT_HOME", t.TempDir())
		set, _, err := config.Load(config.Options{Workspace: config.Cwd()})
		require.NoError(t, err)
		reg, _ := registry.NewRegistry(llmconfig.File{}, nil, registry.RegistryOptions{})
		model := llm.Model{Provider: "p", ID: "m", ContextWindow: 100000}

		sp := &llm.ScriptedProvider{ProviderName: "p", Turns: []llm.ScriptedTurn{{Events: textTurn("answer")}}}
		var out, errw bytes.Buffer
		code := RunHeadless(HeadlessOptions{
			Prompt: "recall me", Output: OutputText, Set: set, Reg: reg,
			Active: model, SessMode: ResumeNewSession,
			Out: &out, Errw: &errw,
			Provider: func(llm.Model) (llm.Provider, error) { return sp, nil },
		})
		require.Equal(t, ExitOK, code, errw.String())

		// the prompt recalls from both surfaces a typed line feeds: editor history
		// for ↑/↓ and the unmarked transcript entry for Ctrl+R
		store, serr := session.NewStore()
		require.NoError(t, serr)
		transcripts, terr := store.Prompts(config.Cwd())
		require.NoError(t, terr)
		recalled := make([]string, 0, len(transcripts))
		for _, p := range transcripts {
			recalled = append(recalled, p.Text)
		}
		assert.Contains(t, recalled, "recall me")
		hist, herr := session.NewEditorHistory(store, config.Cwd(), secretPrefix)
		require.NoError(t, herr)
		assert.Contains(t, hist.Recent(), "recall me")
	})

	// a one-shot's prompt is its own transcript form (no editor escape), so the
	// append-time exclusion alone must keep it out of both recall surfaces.
	t.Run("secret_prompt_not_recalled", func(t *testing.T) {
		t.Chdir(t.TempDir())
		t.Setenv("AJENT_HOME", t.TempDir())
		set, _, err := config.Load(config.Options{Workspace: config.Cwd()})
		require.NoError(t, err)
		reg, _ := registry.NewRegistry(llmconfig.File{}, nil, registry.RegistryOptions{})
		model := llm.Model{Provider: "p", ID: "m", ContextWindow: 100000}

		sp := &llm.ScriptedProvider{ProviderName: "p", Turns: []llm.ScriptedTurn{{Events: textTurn("answer")}}}
		var out, errw bytes.Buffer
		code := RunHeadless(HeadlessOptions{
			Prompt: "secret:hunter2", Output: OutputText, Set: set, Reg: reg,
			Active: model, SessMode: ResumeNewSession,
			Out: &out, Errw: &errw,
			Provider: func(llm.Model) (llm.Provider, error) { return sp, nil },
		})
		require.Equal(t, ExitOK, code, errw.String())

		store, serr := session.NewStore()
		require.NoError(t, serr)
		hist, herr := session.NewEditorHistory(store, config.Cwd(), secretPrefix)
		require.NoError(t, herr)
		assert.Empty(t, hist.Recent())
		idx := session.NewPromptIndex(store, config.Cwd(), secretPrefix) // Ctrl+R backfill excludes it too
		assert.Empty(t, session.PromptTexts(idx.Prompts()))
	})

	t.Run("no_model_exits_one", func(t *testing.T) {
		t.Chdir(t.TempDir())
		t.Setenv("AJENT_HOME", t.TempDir())
		set, _, err := config.Load(config.Options{Workspace: config.Cwd()})
		require.NoError(t, err)
		reg, _ := registry.NewRegistry(llmconfig.File{}, nil, registry.RegistryOptions{})

		var out, errw bytes.Buffer
		code := RunHeadless(HeadlessOptions{
			Prompt: "hi", Set: set, Reg: reg,
			SessMode: ResumeNewSession, Out: &out, Errw: &errw,
		})
		assert.Equal(t, ExitUsage, code)
		assert.Contains(t, errw.String(), "no model configured")
	})
}

// controlHoldCommand pins one bash call until marker appears beside it, the
// deterministic trigger a control test attaches against.
const controlHoldCommand = `while [ ! -e marker ]; do sleep 0.05; done`

func TestRunHeadlessControl(t *testing.T) {
	// not parallel: AJENT_HOME isolates the control dir, cwd the workspace

	t.Run("oneshot_socket_serves_observers", func(t *testing.T) {
		ws := t.TempDir()
		t.Chdir(ws)
		home := shortHome(t)
		require.NoError(t, os.WriteFile(filepath.Join(home, config.ConfigFileName),
			[]byte(`{"control": {"oneshot": true}}`), 0o600))

		set := loadTestConfig(t)
		reg, _ := registry.NewRegistry(llmconfig.File{}, nil, registry.RegistryOptions{})
		sp := &llm.ScriptedProvider{ProviderName: "p", Turns: []llm.ScriptedTurn{
			{Events: textAndCallTurn("working", "t1", "bash",
				`{"command":"`+controlHoldCommand+`"}`)},
			{Events: textTurn("done")},
		}}
		var out, errw bytes.Buffer
		code := make(chan int, 1)
		go func() {
			code <- RunHeadless(HeadlessOptions{
				Set: set, Reg: reg,
				Active: llm.Model{Provider: "p", ID: "m", ContextWindow: 100000},
				Prompt: "hi", Output: OutputText, Scope: ToolScopeAllowAll,
				Out: &out, Errw: &errw,
				Provider: func(llm.Model) (llm.Provider, error) { return sp, nil },
			})
		}()

		var sockPath string
		require.Eventually(t, func() bool {
			p, ok := onlySocket(t)
			if !ok {
				return false
			}
			sockPath = p
			// the record lands after the bind: a scanner accepts either order
			_, serr := os.Stat(strings.TrimSuffix(p, ".sock") + ".json")
			return serr == nil
		}, 10*time.Second, 5*time.Millisecond)

		// the discovery record lands beside the socket: what a web picker reads
		b, rerr := os.ReadFile(strings.TrimSuffix(sockPath, ".sock") + ".json")
		require.NoError(t, rerr)
		var inst ctl.Instance
		require.NoError(t, json.Unmarshal(b, &inst))
		assert.True(t, inst.Oneshot)
		assert.Equal(t, os.Getpid(), inst.PID)
		assert.NotEmpty(t, inst.SessionID)

		cl := dialControl(t, sockPath)
		h := cl.hello()
		assert.False(t, h.Serve)       // not serve mode: the flag drove one turn
		assert.False(t, h.Interactive) // and no terminal renders it
		assert.NotEmpty(t, h.Session.ID)
		assert.NotEmpty(t, h.TranscriptPath)

		// the socket binds before the turn starts, so an observer attaching in
		// that window reads not-running: wait for the bash hold to pin the turn
		var last json.RawMessage
		require.Eventually(t, func() bool {
			rp := cl.call("s1", ctl.MethodState, map[string]any{})
			if rp.Error != nil {
				return false
			}
			last = rp.Result
			var probe ctl.State
			return json.Unmarshal(last, &probe) == nil && probe.Running
		}, ctlWait, 5*time.Millisecond)
		var st ctl.State
		require.NoError(t, json.Unmarshal(last, &st))
		assert.False(t, st.Idle) // no prompt ever rests in a one-shot

		rp := cl.call("s2", ctl.MethodSubmit, map[string]any{"line": "another"})
		require.Nil(t, rp.Error) // steering into the pinned turn succeeds

		// non-prompt lines have no headless surface to run on
		rp = cl.call("s3", ctl.MethodSubmit, map[string]any{"line": "/model"})
		require.NotNil(t, rp.Error)
		assert.Equal(t, ctl.CodeUnavailable, rp.Error.Code)

		// the seat claim refuses too, so --attach reads as read-only
		rp = cl.call("s4", ctl.MethodAttach, map[string]any{"control": true})
		require.NotNil(t, rp.Error)
		assert.Equal(t, ctl.CodeUnavailable, rp.Error.Code)

		rp = cl.call("s5", ctl.MethodModelsGet, map[string]any{})
		require.NotNil(t, rp.Error) // no console wires into a one-shot

		// release the hold: the turn ends clean and the socket goes with it
		require.NoError(t, os.WriteFile(filepath.Join(ws, "marker"), nil, 0o644))
		cl.awaitExit(t)
		assert.Equal(t, ExitOK, <-code)
		assert.Contains(t, out.String(), "done\n") // the drain sink stays in the chain
		_, ok := onlySocket(t)
		assert.False(t, ok)

		// the steered line landed on the transcript under its controller origin
		entries, _, rerr := session.Read(h.TranscriptPath)
		require.NoError(t, rerr)
		steered := bulk.SliceFilter(func(e session.Entry) bool {
			if e.Type != session.TypeMessage {
				return false
			}
			var md session.MessageData
			require.NoError(t, e.Decode(&md))
			return md.Origin == "controller"
		}, entries)
		require.Len(t, steered, 1)
	})

	t.Run("oneshot_interrupt_aborts_run", func(t *testing.T) {
		ws := t.TempDir()
		t.Chdir(ws)
		home := shortHome(t)
		require.NoError(t, os.WriteFile(filepath.Join(home, config.ConfigFileName),
			[]byte(`{"control": {"oneshot": true}}`), 0o600))

		set := loadTestConfig(t)
		reg, _ := registry.NewRegistry(llmconfig.File{}, nil, registry.RegistryOptions{})
		sp := &llm.ScriptedProvider{ProviderName: "p", Turns: []llm.ScriptedTurn{
			{Events: textAndCallTurn("working", "t1", "bash",
				`{"command":"`+controlHoldCommand+`"}`)},
		}}
		var out, errw bytes.Buffer
		code := make(chan int, 1)
		go func() {
			code <- RunHeadless(HeadlessOptions{
				Set: set, Reg: reg,
				Active: llm.Model{Provider: "p", ID: "m", ContextWindow: 100000},
				Prompt: "hi", Output: OutputText, Scope: ToolScopeAllowAll,
				Out: &out, Errw: &errw,
				Provider: func(llm.Model) (llm.Provider, error) { return sp, nil },
			})
		}()

		var sockPath string
		require.Eventually(t, func() bool {
			p, ok := onlySocket(t)
			if !ok {
				return false
			}
			sockPath = p
			return true
		}, 10*time.Second, 5*time.Millisecond)

		cl := dialControl(t, sockPath)
		cl.hello()

		// the bash hold pins the turn, so the interrupt has something to abort
		require.Eventually(t, func() bool {
			rp := cl.call("s1", ctl.MethodState, map[string]any{})
			if rp.Error != nil {
				return false
			}
			var probe ctl.State
			return json.Unmarshal(rp.Result, &probe) == nil && probe.Running
		}, ctlWait, 5*time.Millisecond)

		rp := cl.call("s2", ctl.MethodInterrupt, map[string]any{})
		require.Nil(t, rp.Error) // the one-shot serves its own stop
		var res ctl.InterruptResult
		require.NoError(t, json.Unmarshal(rp.Result, &res))
		assert.Equal(t, "turn", res.Stopped)

		// the aborted turn is the run's last: no answer, exit 2, socket gone
		cl.awaitExit(t)
		assert.Equal(t, ExitTurn, <-code)
		assert.Contains(t, errw.String(), "interrupted before an answer")
		_, ok := onlySocket(t)
		assert.False(t, ok)
	})

	t.Run("default_off_binds_nothing", func(t *testing.T) {
		code, _, errw := headlessHarness(t, HeadlessOptions{Prompt: "hi", Output: OutputText}, "",
			[]llm.ScriptedTurn{{Events: textTurn("all done")}})
		assert.Equal(t, ExitOK, code)
		assert.NotContains(t, errw, "control")
		_, ok := onlySocket(t)
		assert.False(t, ok)
	})

	t.Run("unrecorded_session_serves_nothing", func(t *testing.T) {
		// sessions exists as a file, so the store cannot open a transcript
		home := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(home, "sessions"), nil, 0o644))
		t.Setenv(config.EnvHome, home)
		t.Setenv("AJENT_CONTROL_ONESHOT", "true")

		code, out, errw := headlessHarness(t, HeadlessOptions{Prompt: "hi", Output: OutputText}, "",
			[]llm.ScriptedTurn{{Events: textTurn("all done")}})
		assert.Equal(t, ExitOK, code) // the bind refusal degrades to no socket
		assert.Equal(t, "all done\n", out)
		assert.Contains(t, errw, "control: one-shot serving needs a recorded session")
		_, ok := onlySocket(t)
		assert.False(t, ok)
	})
}
