package permit

import (
	"slices"
	"strings"
	"testing"

	"github.com/jentfoo/ajent/pkg/agent"
	"github.com/jentfoo/ajent/pkg/tools"
	"github.com/stretchr/testify/assert"
)

func TestBuildOptions(t *testing.T) {
	t.Parallel()

	cases := []struct {
		in      string
		wantLen int    // four options when session memory exists, three otherwise
		expect  string // expected session-option text, "" when memory is not offered
	}{
		{"ls -la", 4, "Allow `ls` for session"},
		// a path-qualified head names no command at all (the file it points at need
		// not be the binary its basename suggests), so no grant can cover the line
		{"/usr/bin/ifconfig eth0", 3, ""},
		{"./deploy.sh --dry-run", 3, ""},
		// a quoted path-qualified head names no command, so no grant covers the line
		{"echo hi && './cat' x", 3, ""},
		// subcommand heads narrow the grant: git status never covers git push
		{"git status", 4, "Allow `git status` for session"},
		// the known pre-verb flags are walked past, so the label names the verb
		{"git -C repo log", 4, "Allow `git log` for session"},
		{"npm --prefix x test", 4, "Allow `npm test` for session"},
		{"git -C repo add x && git commit -m y", 4, "Allow `git add` and `git commit` for session"},
		// a config flag or a quoted verb names no key, so no session memory is offered
		{"git -c core.pager=cat log", 3, ""},
		{"git 'log'", 3, ""},
		// a launcher prefix names what executes, not the wrapper
		{"time go test ./...", 4, "Allow `go test` for session"},
		{"nice -n 5 ifconfig eth0", 4, "Allow `ifconfig` for session"},
		// a prefixed write still names the writer itself
		{"time rm x", 4, "Allow `rm` for session"},
		// a compound with one non-readonly head names it, read-only segments not counting
		{"ifconfig | head -n 10", 4, "Allow `ifconfig` for session"},
		{"rm build && ls", 4, "Allow `rm` for session"}, // ls is read-only, so only rm governs
		// distinct subcommands of one head name both halves of the grant
		{"git add x && git commit -m y", 4, "Allow `git add` and `git commit` for session"},
		// two distinct non-readonly heads name both in the option
		{"rm build && mkdir dir", 4, "Allow `rm` and `mkdir` for session"},
		// three or more heads still grant per name, past three eliding into "and N more"
		{"rm a && mkdir b && touch c", 4, "Allow `rm`, `mkdir` and `touch` for session"},
		{"rm a && mkdir b && touch c && chmod +x d", 4, "Allow `rm`, `mkdir` and `touch` (+1 more) for session"},
		// a resolved redirect target still names its heads; the gates verify where
		{"echo hi > out.txt", 4, "Allow `echo` for session"},
		// an expanding target defeats naming: no grant could cover what the shell
		// resolves at run time
		{"echo hi > $OUT", 3, ""},
		{"echo hi > ~/x", 3, ""},
		{`echo hi > "out.txt"`, 3, ""}, // quoted targets are never trusted literals
		// a leading redirect strips from the segment, the head still naming the
		// command that actually runs
		{"> out git status", 4, "Allow `git status` for session"},
		// substitution offers no session memory: it could never cover a future line
		{"echo hi $(cat f)", 3, ""},
		// a here-document body is data: only the reading command is named, the python
		// inside never read as commands
		{"python - <<'EOF'\nimport importlib.metadata as md\nprint(\"mcp\", md.version(\"mcp\"))\nEOF\n", 4, "Allow `python` for session"},
		// an unquoted delimiter keeps expansion alive, so no grant can cover the line
		{"python - <<EOF\nprint($(x))\nEOF", 3, ""},
		// control keywords are not command names, so such a line has no head to grant
		{"if [ -f x ]; then rm y; fi", 3, ""},
		{"for f in *.md; do head -20 \"$f\"; done", 3, ""},
	}
	for _, c := range cases {
		opts := buildOptions(ModeAuto, tools.ToolBash, c.in)
		assert.Len(t, opts, c.wantLen, c.in)
		actions := optionActions(ModeAuto, tools.ToolBash, c.in) // labels and actions stay aligned
		assert.Len(t, actions, c.wantLen, c.in)
		if c.expect != "" {
			assert.Equal(t, c.expect, opts[slices.Index(actions, int(optAllowSession))], c.in)
		} else {
			assert.Equal(t, "Deny", opts[len(opts)-1], c.in)
		}
	}

	// non-shell tools remember under their own name, in bash's backtick style;
	// block-all offers no jump, so the session option sits at its shorter-list spot
	for _, name := range []string{"edit", "write"} {
		opts := buildOptions(ModeBlockAll, name, "")
		actions := optionActions(ModeBlockAll, name, "") // labels and actions stay aligned
		assert.Len(t, opts, 4)
		assert.Len(t, actions, 4)
		assert.Equal(t, "Allow `"+name+"` for session", opts[slices.Index(actions, int(optAllowSession))])
	}

	// write/edit prompts under allow-read or auto offer the auto+write jump
	// above session memory, both shapes staying index-aligned
	for _, m := range []Mode{ModeAllowRead, ModeAuto} {
		for _, name := range []string{"edit", "write"} {
			opts := buildOptions(m, name, "")
			actions := optionActions(m, name, "") // labels and actions stay aligned
			assert.Len(t, opts, 5)
			assert.Len(t, actions, 5)
			assert.Equal(t, modeSwitchLabel, opts[int(optModeSwitch)], name)
			assert.Equal(t, "Allow `"+name+"` for session", opts[slices.Index(actions, int(optAllowSession))], name)
			assert.Equal(t, "Deny", opts[len(opts)-1], name)
		}
	}

	// bash and extension tools never offer the jump
	for _, name := range []string{tools.ToolBash, "srv__tool"} {
		opts := buildOptions(ModeAuto, name, "ls")
		assert.NotContains(t, opts, modeSwitchLabel)
	}
}

func TestAllowSessionKey(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		in   string
		want string
	}{
		// subcommand heads narrow the key, so a git status grant never covers push
		{"bash", `git status`, "bash:git status"},
		// the known pre-verb flags are walked past, so the verb still narrows the key
		{"bash", `git -C repo log --oneline`, "bash:git log"},
		{"bash", `go -C dir test ./...`, "bash:go test"},
		{"bash", `npm --prefix x test`, "bash:npm test"},
		{"bash", `docker --context remote ps -a`, "bash:docker ps"},
		// a flag the table does not know keeps the bare head rather than guessing
		{"bash", `git --no-pager log`, "bash:git"},
		// a config flag naming a command git runs refuses the key, so the line re-prompts
		{"bash", `git -c core.pager=cat log`, "bash:"},
		{"bash", `git --config-env=a=b log`, "bash:"},
		// a quoted head or verb is no verbatim word: no key
		{"bash", `git 'log'`, "bash:"},
		{"bash", `'git' log`, "bash:"},
		{"bash", `ec'ho' hi`, "bash:"},
		// a path-qualified head names no command, so it can never match a grant
		{"bash", `/usr/bin/git status`, "bash:"},
		{"bash", `go test ./...`, "bash:go test"},
		// a prefixed line keys under what actually runs, matching the dialog's label
		{"bash", `time go test ./...`, "bash:go test"},
		{"bash", `timeout 300 make test`, "bash:make test"},
		// operand commands stay head-granular: their second word names a file
		{"bash", `rm -rf build`, "bash:rm"},
		{"bash", `ifconfig eth0`, "bash:ifconfig"},
		// a leading redirect strips from the segment, so the key names the command
		{"bash", `> out git status`, "bash:git status"},
		{"bash", `> out`, "bash"}, // a bare redirect falls to the bash grant
		// an env prefix never unwraps, so the key cannot collide with a real grant:
		// PATH/LD_PRELOAD hijack what `cmd` executes and must re-prompt
		{"bash", `PATH=/tmp/evil git status`, "bash:"},
		{"write", `{}`, "write"}, // tool name for non-bash
		// a double-quoted head is no verbatim word either, naming nothing any grant
		// could match
		{"bash", `"git" status`, "bash:"},
	}
	for _, c := range cases {
		var tc agent.ToolCall
		if c.name == "bash" {
			tc = bashCall(c.in)
		} else {
			tc = call(c.name, c.in)
		}
		assert.Equal(t, c.want, allowSessionKey(tc), c.in)
	}
}

func TestElideSubject(t *testing.T) {
	t.Parallel()

	// line and character budgets bound the elided subject.
	t.Run("bounds_lines_and_chars", func(t *testing.T) {
		long := strings.Repeat("line\n", decisionContextRows+5)
		out := elideSubject(long)
		if got := strings.Count(out, "\n") + 1; got > decisionContextRows {
			assert.Failf(t, "too many lines kept", "kept %d want <= %d", got, decisionContextRows)
		}

		// a long first line is kept whole for the dialog to wrap
		wide := strings.Repeat("x", decisionContextChars+50)
		assert.Equal(t, wide, elideSubject(wide))
		// past the first line the character budget still applies
		assert.Equal(t, "head", elideSubject("head\n"+wide+"\ntail"))
	})

	t.Run("empty_and_single_line", func(t *testing.T) {
		assert.Empty(t, elideSubject(""))
		assert.Equal(t, "one line", elideSubject("one line"))
	})
}

func TestClassifierSystemVerbatim(t *testing.T) {
	t.Parallel()
	assert.Contains(t, ClassifierSystem, "You decide whether a single shell command may run unattended")
	assert.Contains(t, ClassifierSystem, `"allow": only reads or inspects data with no side effects`)
	assert.Contains(t, ClassifierSystem, `downloads, installs or runs software, redirects output`)
	assert.NotContains(t, ClassifierSystem, "with lasting effects")
	assert.Contains(t, ClassifierSystem, `Reserve "unsure" for unrecognized commands. Respond with ONLY the one word.`)
}

func TestMCPClassifierSystemVerbatim(t *testing.T) {
	t.Parallel()
	p := MCPClassifierSystem("mcp_tool", "  does a thing  ", `{"type":"object"}`)

	assert.Contains(t, p, "You decide whether a single tool invocation may run unattended")
	assert.Contains(t, p, "An allow verdict requires NO observable change to anything.")
	assert.Contains(t, p, "sends commands with lasting effects")

	// name/description/params embedded (description trimmed)
	assert.Contains(t, p, "Name: mcp_tool")
	assert.Contains(t, p, "Description: does a thing")
	assert.Contains(t, p, `Parameters (JSON Schema):
{"type":"object"}`)
}

func TestWorkspaceClassifierSystemVerbatim(t *testing.T) {
	t.Parallel()
	p := WorkspaceClassifierSystem("/work/proj", "/tmp")

	assert.Contains(t, p, "You decide whether a single shell command may run unattended")
	assert.Contains(t, p, `"allow": the command only reads or inspects anywhere, or it changes things inside the workspace`)

	// reading never needs approval, except credentials, only writes being confined
	assert.Contains(t, p, "Reading never needs approval")
	assert.Contains(t, p, `inspecting a file, directory, process or path anywhere`)
	assert.Contains(t, p, "security-sensitive credentials and secrets")
	assert.Contains(t, p, "Only mutations are confined to the two roots above.")

	// network reads need discretion rather than blanket denial
	assert.Contains(t, p, "Always deny, whatever else the command does:")
	assert.Contains(t, p, "Network requests need discretion")
	assert.Contains(t, p, `answer "unsure" rather than "allow"`)

	// both roots named, and cwd repeated as the base for relative paths
	assert.Contains(t, p, "- /work/proj\n- /tmp")
	assert.Contains(t, p, "within the current working directory or /tmp")
	assert.Contains(t, p, "assume it resolves inside /work/proj")

	// every prompt answers allow/deny, the read-only vocabulary gone
	for _, sys := range []string{p, ClassifierSystem, MCPClassifierSystem("t", "d", "{}")} {
		assert.NotContains(t, sys, "readonly")
	}
}
