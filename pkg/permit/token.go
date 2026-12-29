package permit

import (
	"regexp"
	"slices"
	"strings"

	"github.com/go-analyze/bulk"
)

// lineContinuation reports the byte length of a backslash-newline line
// continuation at i (2, or 3 spanning CRLF), 0 when the backslash quotes an
// ordinary character instead.
func lineContinuation(s string, i int) int {
	if i+1 >= len(s) || s[i] != '\\' {
		return 0
	}
	if s[i+1] == '\n' {
		return 2
	}
	if s[i+1] == '\r' && i+2 < len(s) && s[i+2] == '\n' {
		return 3
	}
	return 0
}

// tokenizeRaw splits a raw segment on unquoted whitespace, stripping quote
// chars and joining adjacent quoted/unquoted pieces (-e's/a/b/' -> -es/a/b/).
// A backslash-newline outside single quotes joins like bash does, both chars
// dropping before tokens form, so tokens carry what the process receives.
func tokenizeRaw(segment string) []string {
	tokens, _ := tokenizeRawQuoted(segment)
	return tokens
}

// tokenizeRawQuoted is tokenizeRaw also reporting, per token, whether a quote
// char shaped it, so a verbatim-word check (headKey) can refuse a quoted head
// or verb instead of keying on what the shell would strip.
func tokenizeRawQuoted(segment string) ([]string, []bool) {
	var tokens []string
	var quoted []bool
	b := strings.Builder{}
	var started, hadQuote bool
	flush := func() {
		if !started {
			return
		}
		tokens = append(tokens, b.String())
		quoted = append(quoted, hadQuote)
		b.Reset()
		started, hadQuote = false, false
	}
	var i int
	n := len(segment)
	for i < n {
		ch := segment[i]
		if ch == ' ' || ch == '\t' {
			flush()
			i++
			continue
		}
		started = true
		if ch == '\\' && i+1 < n {
			if cont := lineContinuation(segment, i); cont > 0 {
				i += cont // line continuation, bash removes the pair
				continue
			}
			b.WriteByte(segment[i+1])
			i += 2
			continue
		}
		if ch == '"' || ch == '\'' {
			quote := ch
			hadQuote = true
			i++
			for i < n && segment[i] != quote {
				if quote == '"' {
					if cont := lineContinuation(segment, i); cont > 0 {
						i += cont // continuation joins inside double quotes too
						continue
					}
					if segment[i] == '\\' && i+1 < n {
						esc := segment[i+1]
						if esc == '"' || esc == '\\' || esc == '$' || esc == '`' {
							b.WriteByte(esc)
						} else {
							// other backslashes stay literal so sed regex escapes survive
							b.WriteString("\\")
							b.WriteByte(esc)
						}
						i += 2
						continue
					}
				}
				b.WriteByte(segment[i])
				i++
			}
			i++ // closing quote, or past end when unterminated
			continue
		}
		b.WriteByte(ch)
		i++
	}
	flush()
	return tokens, quoted
}

// stripPath returns everything after the last / in tok, else trims a .sh suffix.
// Lenient on purpose, and only for matchers that fail safe when they over-match
// (deny entries, checker guards): a basename can name any binary at all, so
// allow-side naming goes through headOf, which refuses such tokens outright.
func stripPath(tok string) string {
	if idx := strings.LastIndexByte(tok, '/'); idx >= 0 {
		return tok[idx+1:]
	}
	return strings.TrimSuffix(tok, ".sh")
}

var (
	timeoutValueOpts   = []string{"-k", "--kill-after", "-s", "--signal"}
	timeoutBoolOpts    = []string{"--preserve-status", "--foreground", "-v", gitFlagVerbose}
	timeoutDurationRe  = regexp.MustCompile(`^\d+(\.\d+)?[smhd]?$`)
	timeoutAttachedVal = regexp.MustCompile(`^--(kill-after|signal)=`)
	timeoutShortAttach = regexp.MustCompile(`^-[ks].+`)

	niceAttachedAdjust = regexp.MustCompile(`^-\d+$`)     // one token carrying the value: -12
	niceAdjustmentVal  = regexp.MustCompile(`^[+-]?\d+$`) // every adjustment nice accepts: 5, +5, -15
)

// unwrapLaunchers strips side-effect-free launcher prefixes (nohup, timeout,
// time, nice) so classification sees the wrapped command. Only a bare launcher
// name unwraps: a path-qualified one could be any binary, and headOf refuses
// such heads anyway, so leaving it in place fails safe toward prompting. Each
// grammar matches its binary's options exactly, an unknown flag or a missing
// command returning the original tokens to fail safe. sudo/env/xargs/stdbuf
// change privilege or environment and are never unwrapped. The result is always
// a suffix of tokens, so per-token companions stay aligned once shifted by the
// dropped count.
func unwrapLaunchers(tokens []string) []string {
	cmd := firstToken(tokens)
	switch cmd {
	case "nohup":
		return unwrapLaunchers(tokens[1:])
	case "timeout":
		j := 1
		for j < len(tokens) && strings.HasPrefix(tokens[j], "-") {
			tok := tokens[j]
			switch {
			case slices.Contains(timeoutBoolOpts, tok):
				j++
			case slices.Contains(timeoutValueOpts, tok):
				j += 2 // separate value form: -k 5, --signal TERM
			case timeoutAttachedVal.MatchString(tok) || timeoutShortAttach.MatchString(tok):
				j++ // attached value form: --signal=TERM, -sTERM, -k5
			default:
				return tokens
			}
		}
		if j+1 < len(tokens) && timeoutDurationRe.MatchString(tokens[j]) {
			return unwrapLaunchers(tokens[j+1:]) // a duration and the command it bounds
		}
	case "time": // bash's keyword or GNU's binary; only bare and -p are unambiguous
		switch {
		case len(tokens) > 2 && tokens[1] == "-p":
			return unwrapLaunchers(tokens[2:])
		case len(tokens) > 1 && !strings.HasPrefix(tokens[1], "-"):
			return unwrapLaunchers(tokens[1:])
		}
	case "nice":
		j := 1
		for j < len(tokens) && strings.HasPrefix(tokens[j], "-") {
			tok := tokens[j]
			switch {
			case tok == "-n" || tok == "--adjustment": // separate value: -n 5, --adjustment -15
				if !niceAdjustmentVal.MatchString(firstToken(tokens[j+1:])) {
					return tokens // an adjustment the binary would reject runs nothing
				}
				j += 2
			case strings.HasPrefix(tok, "--adjustment="): // attached long form: --adjustment=-10
				if !niceAdjustmentVal.MatchString(tok[len("--adjustment="):]) {
					return tokens
				}
				j++
			case niceAttachedAdjust.MatchString(tok):
				j++ // attached digit form: -12
			default:
				return tokens // an unknown dashed token fails safe to the prompt path
			}
		}
		if j < len(tokens) {
			return unwrapLaunchers(tokens[j:])
		}
	}
	return tokens
}

// firstToken returns the empty string when tokens is nil or empty.
func firstToken(tokens []string) string {
	for _, tok := range tokens {
		return tok
	}
	return ""
}

// envAssignRe matches a leading KEY=VALUE environment assignment.
var envAssignRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*=`)

// skipEnvAssigns drops the leading KEY=VALUE tokens the shell applies as
// environment to the command that follows, stopping at the first
// non-assignment.
func skipEnvAssigns(toks []string) []string {
	for len(toks) > 0 && envAssignRe.MatchString(toks[0]) {
		toks = toks[1:]
	}
	return toks
}

// skipKeywords drops the leading shell control words, so a keyword-headed
// segment (`{ rm`, `do git push`) still exposes the command it runs. Deny-side
// only: grants and read-only verdicts keep refusing keyword heads.
func skipKeywords(toks []string) []string {
	for len(toks) > 0 {
		if _, kw := shellKeywords[toks[0]]; !kw {
			break
		}
		toks = toks[1:]
	}
	return toks
}

// skipQuoted returns the index past the quote region opened at i, closing quote
// included, len(s) when unterminated. Only \" escapes, and only inside ".
func skipQuoted(s string, i int) int {
	q := s[i]
	for j := i + 1; j < len(s); j++ {
		if q == '"' && s[j] == '\\' {
			j++
			continue
		}
		if s[j] == q {
			return j + 1
		}
	}
	return len(s)
}

// shellKeywords are control-flow words, never command names: a segment headed by
// one is shell syntax whose inner commands vary, so it has no nameable head.
// `time` is absent deliberately: its launcher form unwraps away before any
// keyword check, and its reserved-word form only matters before a pipeline,
// which a segment never holds.
var shellKeywords = bulk.SliceToSet([]string{
	"if", "then", "elif", "else", "fi", "do", "done", "while", "until",
	"for", "case", "esac", "in", "select", "function", "{", "}", "!",
})

// nestedInterpreters run their arguments as a fresh shell line, so what actually
// executes never appears in this line's own tokens. Such a head is unnameable:
// never read-only, never grant-matchable, and its -c payload and heredoc body
// are scanned for the deny list instead.
var nestedInterpreters = bulk.SliceToSet([]string{"sh", "bash", "zsh", "dash", "eval"})

// headOf returns the command name a segment runs after unwrapping launchers, or
// ("",false) when none can be named reliably.
func headOf(seg string) (string, bool) {
	return headOfTokens(segmentTokens(seg))
}

// headOfTokens names the head of an argv slice, or ("",false) when none can be
// named reliably. Only a plain first token names anything (PATH lookup is
// the one resolution this analysis trusts), so ./bin/cat or /tmp/x/git name no
// command: an executable written earlier under an allowlisted name must never
// inherit its verdict, and such a line never auto-allows nor matches a grant.
// A double quote is refused with it: the token overlaps a quoted region (at
// worst scanCommand's collapsed placeholder), which would fold every quoted head
// into one untrustworthy name. Inner whitespace too: only an escape yields it,
// and the word would collide with a head-and-verb key. A leading VAR= assignment
// is likewise refused: PATH/LD_PRELOAD/BASH_ENV/ENV, plus any other var a binary
// reads, can hijack what the head actually executes. A shell keyword or nested
// interpreter head names nothing either: the real command lives in its arguments.
func headOfTokens(toks []string) (string, bool) {
	if len(toks) == 0 || envAssignRe.MatchString(firstToken(toks)) {
		return "", false
	}
	h := firstToken(toks)
	if strings.ContainsAny(h, "/\" \t") {
		return "", false // path-qualified, quoted or escape-joined whitespace: no plain word
	}
	if _, kw := shellKeywords[h]; kw {
		return "", false
	}
	if _, ok := nestedInterpreters[h]; ok {
		return "", false
	}
	return h, true
}

// headKey returns the session-grant key a segment's raw text stores under: the
// command name, narrowed by one subcommand word when the head takes
// subcommands, so a `go test` grant never covers `go run`. The verb is read past
// the pre-verb flags subcommandHeads names for the head (git -C repo log keys as
// git log). Any other flag keeps the bare head, so the key widens only for forms
// the analyser cannot read. The head and every word the walk interprets must be
// verbatim: a quoted one, or an exec flag naming a command the head runs, names
// no key at all, so the line offers no session memory. Empty when headOf
// would refuse the head.
func headKey(raw string) (string, bool) {
	toks, quoted := tokenizeRawQuoted(raw)
	unwrapped := unwrapLaunchers(toks)
	toks, quoted = unwrapped, quoted[len(toks)-len(unwrapped):] // launchers drop from the front
	h, ok := headOfTokens(toks)
	if !ok || quoted[0] {
		return "", false
	}
	pv, sub := subcommandHeads[h]
	if !sub {
		return h, true
	}
	i := 1
	for i < len(toks) && !quoted[i] && slices.Contains(pv.valued, toks[i]) {
		i += 2 // the flag and its value, the value never read
	}
	if i >= len(toks) {
		return h, true
	}
	if quoted[i] || slices.ContainsFunc(pv.exec, func(f string) bool { return strings.HasPrefix(toks[i], f) }) {
		return "", false
	}
	if subcommandWordRe.MatchString(toks[i]) {
		h += " " + toks[i]
	}
	return h, true
}

// subcommandHeads are the heads whose first operand is a subcommand verb, the
// only heads a grant narrows on, each carrying the pre-verb flags the key walk
// reads past. Operand commands (rm, ifconfig) stay head-granular: their second
// word names a file, not a capability.
var subcommandHeads = map[string]preVerbFlags{
	"git":    {valued: []string{"-C"}, exec: []string{"-c", "--config-env", "--exec-path"}},
	"go":     {valued: []string{"-C"}},
	"npm":    {valued: []string{"--prefix"}},
	"docker": {valued: []string{"-H", "--context"}},
	// nothing read past: the verb must follow the head directly
	"make":    {},
	"kubectl": {},
	"cargo":   {},
}

// preVerbFlags describes what one subcommand head accepts ahead of its verb.
// A flag absent here keeps the bare head. git's exec flags can name a command
// git runs (-c core.pager=<cmd>, --exec-path), so a line carrying one is never
// keyed.
type preVerbFlags struct {
	valued []string // flags taking their value from the next token, walked past
	exec   []string // prefixes naming a command or config the head executes: no key
}

// subcommandWordRe matches one plain word, the only argument shape allowed to
// narrow a grant: paths, flags and punctuation carry no subcommand meaning.
var subcommandWordRe = regexp.MustCompile(`^[a-z][a-z0-9-]*$`)

// segmentTokens returns the effective head-walkable tokens of a collapsed segment.
func segmentTokens(seg string) []string {
	return unwrapLaunchers(strings.Fields(seg))
}
