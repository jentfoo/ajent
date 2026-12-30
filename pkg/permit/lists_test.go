package permit

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestReadOnlyCommandsContents(t *testing.T) {
	t.Parallel()

	// the shipped reader heads, exactly: an entry added here is auto-allowed
	// with any flag, so the list size is part of the safety contract
	want := []string{
		"ls", "find", "grep", "diff", "which", "ps", "jq",
		"cat", "cut", "echo", "head", "tail", "wc", "cd", "pwd", "du", "od",
		"true", "false", "test", "[",
		"tr", "uniq", "nl", "tac", "rev", "fold", "expr", "seq", "comm", "cmp",
		"basename", "dirname", "realpath", "readlink",
		"md5sum", "sha1sum", "sha256sum", "cksum",
		"strings", "size", "hexdump", "hd",
		"nproc", "whoami", "id", "uname", "df",
	}
	assert.Len(t, readOnlyCommands, len(want))
	for _, cmd := range want {
		_, ok := readOnlyCommands[cmd]
		assert.True(t, ok, "%q missing", cmd)
	}
}

func TestReadOnlyListExclusions(t *testing.T) {
	t.Parallel()

	// network heads are never auto-allowed, in any spelling
	for _, cmd := range []string{"curl", "wget", "nc"} {
		_, ok := readOnlyCommands[cmd]
		assert.False(t, ok, "%q must not be auto-allowed", cmd)
	}
	// bare heads with a write or exec form stay off the list, gated by their own
	// checkers or by the prompt: xxd takes an outfile operand, tee writes its
	// operands, env and command run the command after them
	for _, cmd := range []string{"sed", "git", "awk", "rg", "sort", "date", "file",
		"xxd", "tee", "env", "command"} {
		_, ok := readOnlyCommands[cmd]
		assert.False(t, ok, "%q must not be bare-allowed", cmd)
	}
}

func TestExpansionTolerant(t *testing.T) {
	t.Parallel()

	cases := []struct {
		in   string
		want bool
	}{
		{"ls", true}, // any argv is safe, so an expanded operand arms nothing
		{"uniq", true},
		{"find", false}, // its actions are argv words an expansion could produce
		{"sed", false},  // flag-form heads need a visible argv
		{"git", false},
		{"", false},
	}
	for _, c := range cases {
		assert.Equal(t, c.want, expansionTolerant(c.in), "%q", c.in)
	}
}

func TestFindUnsafeAction(t *testing.T) {
	t.Parallel()

	cases := []struct {
		in   string
		want bool
	}{
		{"find . -exec rm {} ;", true},
		{"find . -execdir rm {} +", true},
		{"find . -ok rm {} ;", true},
		{"find . -okdir rm {} ;", true},
		{"find . -delete", true},
		// -fprint and -fprintf are distinct actions, neither matching the other
		{"find . -fprint out.txt", true},
		{"find . -fprint0 out.txt", true},
		{"find . -fprintf f %p\\n", true},
		{"find . -fls log", true},
		{"grep -exec foo", true}, // matched on any segment, not just find
		// quoting resolves to the same word the shell hands find
		{`find . "-delete"`, true},
		{`find . $'-delete'`, true},
		{`find . -dele\te`, true},
		// an action is a whole word: arguments merely ending in one never trip it
		{`echo "fmt-ok"`, false},
		{`echo pre-exec`, false},
		{`echo no-delete`, false},
		{`echo "x-fls"`, false},
		{"find . -name '*.go'", false},
		{"find . -printf '%p\\n'", false},
		{"", false},
	}
	for _, c := range cases {
		assert.Equal(t, c.want, findUnsafeAction(c.in), "%q", c.in)
	}
}
