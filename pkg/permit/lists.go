package permit

import (
	"slices"

	"github.com/go-analyze/bulk"
	"github.com/jentfoo/ajent/pkg/tools"
)

// shared long-flag literals repeated across command grammars.
const (
	gitFlagVerbose   = "--verbose"
	gitFlagColor     = "--color"
	gitFlagContains  = "--contains"
	gitFlagMerged    = "--merged"
	gitFlagFormat    = "--format"
	gitFlagColumn    = "--column"
	gitFlagNoContain = "--no-contains"
	gitFlagNoMerged  = "--no-merged"
	gitFlagPointsAt  = "--points-at"
	gitFlagSort      = "--sort"
)

// readOnlyCommands are verifiably side-effect-free: a matching head is auto-allowed
// with any argv, find's actions gated separately by findUnsafeAction. Commands with
// an exec or write form (sed, git, awk, rg, sort, date, file) are not here: they
// are verified per invocation in their own checkers instead. Each head added here
// is auto-allowed with any flag, so its full option table must be read first.
var readOnlyCommands = bulk.SliceToSet([]string{
	"ls", tools.ToolFind, tools.ToolGrep, "diff", "which", "ps", "jq",
	"cat", "cut", "echo", "head", "tail", "wc", "cd", "pwd", "du",
	"od",
	// shell no-ops and tests, the `|| true` idiom
	"true", "false", "test", "[",
	// stdout filters with no output-file option
	"tr", "uniq", "nl", "tac", "rev", "fold", "expr", "seq", "comm", "cmp",
	// path and name queries
	"basename", "dirname", "realpath", "readlink",
	// digests and binary readers, --check only reading
	"md5sum", "sha1sum", "sha256sum", "cksum",
	"strings", "size", "hexdump", "hd",
	// system facts
	"nproc", "whoami", "id", "uname", "df",
})

// expansionTolerant reports whether head is auto-allowed with any argv, so an
// operand the shell expands ($VAR, a glob, a brace) cannot arm a write or exec
// form and the text need not resolve. find is the one listed reader whose argv
// decides, so it keeps requiring a resolvable text.
func expansionTolerant(head string) bool {
	if head == tools.ToolFind {
		return false
	}
	_, ok := readOnlyCommands[head]
	return ok
}

// workspaceWriteCommand is the flag grammar of one bounded directory command,
// keeping the kinds separate lets an unknown flag fail closed.
type workspaceWriteCommand struct {
	boolFlags     []string // take no value
	valueFlags    []string // consume the next token, or a joined --flag=value
	ancestorFlags []string // also act on the operand's ancestors, so those need checking too
}

// workspaceWriteCommands are the bounded directory changes auto+write runs
// without the model when every path argument lands inside the scope: both are
// recoverable (mkdir only creates, rmdir only removes empty directories).
var workspaceWriteCommands = map[string]workspaceWriteCommand{
	"mkdir": {
		boolFlags:  []string{"-p", "--parents", "-v", gitFlagVerbose, "-Z"},
		valueFlags: []string{"-m", "--mode", "--context"},
	},
	"rmdir": {
		boolFlags:     []string{"-p", "--parents", "-v", gitFlagVerbose, "--ignore-fail-on-non-empty"},
		ancestorFlags: []string{"-p", "--parents"},
	},
}

// findUnsafeActions are the find(1) actions that delete, execute or write.
var findUnsafeActions = bulk.SliceToSet([]string{
	"-exec", "-execdir", "-ok", "-okdir", "-delete",
	"-fprint", "-fprint0", "-fprintf", "-fls",
})

// findUnsafeAction reports whether any argv word of raw is a find action that
// deletes, executes or writes. Words compare whole, so an argument merely
// ending in one never trips it. Checked on every segment, not just find's.
func findUnsafeAction(raw string) bool {
	return slices.ContainsFunc(tokenizeRaw(stripDollarQuotes(raw)), func(tok string) bool {
		_, ok := findUnsafeActions[tok]
		return ok
	})
}
