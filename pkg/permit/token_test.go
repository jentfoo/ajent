package permit

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestLineContinuation(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		in   string
		want int
	}{
		{"lf", "a\\\nb", 2},
		{"crlf", "a\\\r\nb", 3},
		{"escaped backslash", "a\\\\\nb", 0},
		{"ordinary escape", "a\\nb", 0},
		{"trailing backslash", "a\\", 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			assert.Equal(t, c.want, lineContinuation(c.in, 1))
		})
	}
}

func TestTokenizeRaw(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		in   string
		want []string
	}{
		{"simple", "ls -la foo", []string{"ls", "-la", "foo"}},
		// adjacent quoted/unquoted pieces join into one token
		{`joined`, `-e's/a/b/'`, []string{"-es/a/b/"}},
		{`double joined`, `sed "s/x/y/" f`, []string{"sed", "s/x/y/", "f"}},
		// backslash escape outside quotes yields the escaped char
		{`backslash`, `a\ b c`, []string{"a b", "c"}},
		{`empty single quote`, `echo '' x`, []string{"echo", "", "x"}},
		// backslash survives inside single quotes so regexes hold
		{`quoted regex survives`, `grep 'a\.b' f`, []string{"grep", "a\\.b", "f"}},
		// bash removes a backslash-newline before tokens form, argv arriving joined
		{"unquoted joins", "rg --\\\npre=id f", []string{"rg", "--pre=id", "f"}},
		{"crlf joins", "rg --\\\r\npre f", []string{"rg", "--pre", "f"}},
		{"double quoted joins", "awk \"BEGIN{print \\\n\\\"hi\\\"}\"", []string{"awk", `BEGIN{print "hi"}`}},
		// single quotes keep the pair literal, no continuation inside them
		{"single quoted keeps", "sed 'a\\\nb' f", []string{"sed", "a\\\nb", "f"}},
		// an escaped backslash then a newline is no continuation: both survive
		{"escaped backslash keeps", "a\\\\\nb", []string{"a\\\nb"}},
		// inside double quotes only \" \\ \$ \` are escapes, others staying literal
		{`escaped dollar`, `echo "a\$b"`, []string{"echo", "a$b"}},
		// \. and \/ before non-escape chars survive verbatim so sed regexes hold
		{`literal backslash kept`, `sed "s/\./\//g"`,
			[]string{"sed", `s/\./\//g`}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			assert.Equal(t, c.want, tokenizeRaw(c.in))
		})
	}
}

func TestTokenizeRawQuoted(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name   string
		in     string
		want   []string
		quoted []bool
	}{
		{"plain", "ls -la foo", []string{"ls", "-la", "foo"}, []bool{false, false, false}},
		// quoting marks the token it shaped, so a verbatim check can refuse it
		{"quoted head", `'git' log`, []string{"git", "log"}, []bool{true, false}},
		{"quoted verb", `git 'log'`, []string{"git", "log"}, []bool{false, true}},
		{"joined quoting", `ec'ho' hi`, []string{"echo", "hi"}, []bool{true, false}},
		{"quoted value", `git -C "my repo" log`, []string{"git", "-C", "my repo", "log"}, []bool{false, false, true, false}},
		{"empty quotes", `echo '' x`, []string{"echo", "", "x"}, []bool{false, true, false}},
		// an escape or a line continuation shapes a token without quoting it
		{"escaped space", `a\ b c`, []string{"a b", "c"}, []bool{false, false}},
		{"continuation joins", "rg --\\\npre f", []string{"rg", "--pre", "f"}, []bool{false, false, false}},
		{"empty", "", nil, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			tokens, quoted := tokenizeRawQuoted(c.in)
			assert.Equal(t, c.want, tokens)
			assert.Equal(t, c.quoted, quoted)
		})
	}
}

func TestStripPath(t *testing.T) {
	t.Parallel()

	cases := []struct{ in, want string }{
		{"ls", "ls"},
		{"/usr/bin/ls", "ls"},
		// path strip wins over .sh trim: a slash means the suffix survives
		{"./foo.sh", "foo.sh"},
		{"/x/y/z.sh", "z.sh"},
		// no slash, so only the .sh suffix is trimmed
		{"myscript.sh", "myscript"},
	}
	for _, c := range cases {
		assert.Equal(t, c.want, stripPath(c.in), "%q", c.in)
	}
}

func TestUnwrapLaunchers(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		in   []string
		want []string
	}{
		{"nohup recurses", []string{"nohup", "ls"}, []string{"ls"}},
		{"timeout basic", []string{"timeout", "30", "ls"}, []string{"ls"}},
		{"timeout value opt", []string{"timeout", "-k", "5", "30", "rm", "-rf", "/"},
			[]string{"rm", "-rf", "/"}},
		{"timeout attached", []string{"timeout", "--signal=TERM", "30s", "git", "status"},
			[]string{"git", "status"}},
		// sudo must not unwrap, it changing privilege
		{"sudo stays", []string{"sudo", "ls"}, []string{"sudo", "ls"}},
		{"env stays", []string{"env", "FOO=1", "cmd"}, []string{"env", "FOO=1", "cmd"}},
		// xargs/stdbuf are not launchers and must never unwrap
		{"xargs preserved", []string{"find", ".", "-print0", "|", "xargs", "rm"},
			[]string{"find", ".", "-print0", "|", "xargs", "rm"}},
		// confused timeout parse returns original tokens
		{"timeout no duration", []string{"timeout", "-k", "5", "ls"},
			[]string{"timeout", "-k", "5", "ls"}},
		// only bare time and -p unwrap, GNU's own flags failing safe to the head
		{"time basic", []string{"time", "go", "test", "./..."}, []string{"go", "test", "./..."}},
		{"time posix flag", []string{"time", "-p", "ls"}, []string{"ls"}},
		{"time gnu flag stays", []string{"time", "-f", "%e", "ls"},
			[]string{"time", "-f", "%e", "ls"}},
		{"time output opt stays", []string{"time", "-o", "log", "ls"},
			[]string{"time", "-o", "log", "ls"}},
		{"time alone stays", []string{"time"}, []string{"time"}},
		// nice unwraps through its adjustment grammar, negatives consuming their value
		{"nice bare", []string{"nice", "make", "test"}, []string{"make", "test"}},
		{"nice separate n", []string{"nice", "-n", "5", "go", "test"}, []string{"go", "test"}},
		{"nice negative n", []string{"nice", "-n", "-15", "ls"}, []string{"ls"}},
		{"nice signed long separate", []string{"nice", "--adjustment", "+5", "ls"}, []string{"ls"}},
		{"nice long attached", []string{"nice", "--adjustment=10", "rm", "x"}, []string{"rm", "x"}},
		{"nice long negative", []string{"nice", "--adjustment=-10", "rm", "x"}, []string{"rm", "x"}},
		// a lone dashed token that is no adjustment fails safe to the prompt path
		{"nice unknown flag stays", []string{"nice", "-p", "ls"}, []string{"nice", "-p", "ls"}},
		{"nice invalid value stays", []string{"nice", "-n", "abc", "ls"},
			[]string{"nice", "-n", "abc", "ls"}},
		// a missing command leaves the launcher heading
		{"nice alone stays", []string{"nice"}, []string{"nice"}},
		{"nice value only stays", []string{"nice", "-n", "5"}, []string{"nice", "-n", "5"}},
		// launchers chain, the innermost command surviving
		{"chained launchers", []string{"nohup", "timeout", "30", "time", "git", "status"},
			[]string{"git", "status"}},
		{"nice wraps timeout", []string{"nice", "-n", "5", "timeout", "10", "ls"}, []string{"ls"}},
		// a path-qualified launcher could be any binary, so it never unwraps
		{"absolute launcher stays", []string{"/usr/bin/nohup", "git", "status"},
			[]string{"/usr/bin/nohup", "git", "status"}},
		{"relative launcher stays", []string{"./timeout", "5", "ls"},
			[]string{"./timeout", "5", "ls"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			assert.Equal(t, c.want, unwrapLaunchers(c.in))
		})
	}
}

func TestSegmentTokens(t *testing.T) {
	t.Parallel()

	assert.Equal(t, []string{"git", "status"}, segmentTokens("timeout 30 git status"))
	// nohup is a launcher and unwraps away entirely
	assert.Equal(t, []string{"ls"}, segmentTokens("nohup ls"))
	// time and nice join the launchers, the wrapped command surviving
	assert.Equal(t, []string{"go", "test", "./..."}, segmentTokens("time go test ./..."))
	assert.Equal(t, []string{"git", "status"}, segmentTokens("nice -n 5 git status"))
	// a path-qualified launcher stays, headOf refusing the head outright
	assert.Equal(t, []string{"/usr/bin/nohup", "ls"}, segmentTokens("/usr/bin/nohup ls"))
}

func TestSkipKeywords(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		in   []string
		want []string
	}{
		{"none", []string{"rm", "x"}, []string{"rm", "x"}},
		{"single", []string{"do", "git", "push"}, []string{"git", "push"}},
		{"stacked", []string{"{", "rm", "x"}, []string{"rm", "x"}},
		{"all_keywords", []string{"if", "then"}, []string{}},
		{"empty", nil, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			assert.Equal(t, c.want, skipKeywords(c.in))
		})
	}
}

func TestSkipQuoted(t *testing.T) {
	t.Parallel()

	// returns the index past the closing quote, unterminated running to the end
	assert.Equal(t, 3, skipQuoted(`'a' x`, 0))
	assert.Equal(t, 8, skipQuoted(`x "a\"b" y`, 2))
	// backslash escapes only inside double quotes, single quotes literal
	assert.Equal(t, 3, skipQuoted(`'\''`, 0))
	assert.Equal(t, 3, skipQuoted("'ab", 0))
}

func TestHeadOfTokens(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		in   []string
		want string
		ok   bool
	}{
		{"plain", []string{"git", "log"}, "git", true},
		{"empty", nil, "", false},
		// the same refusals headOf applies to a segment's text
		{"env assign", []string{"PATH=/x", "git"}, "", false},
		{"keyword", []string{"do", "git"}, "", false},
		{"nested interpreter", []string{"sh", "-c", "rm"}, "", false},
		{"retained double quote", []string{"g\"it"}, "", false},
		// only an escape yields inner whitespace: a word no list could match
		{"escape joined word", []string{"git status", "push"}, "", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h, ok := headOfTokens(c.in)
			assert.Equal(t, c.want, h)
			assert.Equal(t, c.ok, ok)
		})
	}
}

func TestHeadKey(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		in   string
		want string
		ok   bool
	}{
		// subcommand heads narrow by the verb, operand heads stay bare
		{"git status", "git status", "git status", true},
		{"operand head", "rm -rf build", "rm", true},
		// the known pre-verb flags are walked past, their values never read
		{"git -C", "git -C repo log --oneline", "git log", true},
		{"go -C", "go -C dir test ./...", "go test", true},
		{"npm prefix", "npm --prefix x test", "npm test", true},
		{"docker host", "docker -H host ps -a", "docker ps", true},
		{"docker context", "docker --context remote ps", "docker ps", true},
		{"repeated flags", "docker -H a -H b ps", "docker ps", true},
		{"quoted value", `git -C "my repo" log`, "git log", true},
		{"launcher then flag", "time git -C repo log", "git log", true},
		// a flag the table does not know keeps the bare head
		{"unknown flag", "git --no-pager log", "git", true},
		{"flag after known flag", "git -C repo --no-pager log", "git", true},
		// no verb left to read still keys the bare head
		{"no verb", "git -C repo", "git", true},
		{"missing value", "git -C", "git", true},
		{"non word verb", "git -C repo ./log", "git", true},
		// quoting after the verb never matters
		{"quoted argument", `git commit -m "fix \"quotes\""`, "git commit", true},
		// an exec flag naming a command the head runs refuses the whole key
		{"git -c", "git -c core.pager=cat log", "", false},
		{"git --config-env", "git --config-env=a=b log", "", false},
		{"git --exec-path", "git --exec-path log", "", false},
		{"git --exec-path attached", "git --exec-path=/x log", "", false},
		// a quoted head, flag or verb is no verbatim word
		{"quoted verb", "git 'log'", "", false},
		{"quoted head", "'git' log", "", false},
		{"joined quoted head", "ec'ho' hi", "", false},
		{"double quoted head", `"git" status`, "", false},
		{"quoted flag", "git '-C' repo log", "", false},
		// an escape-joined head is one word to the shell, never the git status grant
		{"escape joined head", `git\ status push`, "", false},
		// headOf's refusals carry over
		{"path qualified head", "/usr/bin/git status", "", false},
		{"env assign head", "PATH=/x git status", "", false},
		{"keyword head", "do git push", "", false},
		{"empty", "", "", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h, ok := headKey(c.in)
			assert.Equal(t, c.want, h)
			assert.Equal(t, c.ok, ok)
		})
	}
}

func TestHeadOf(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		in   string
		want string
		ok   bool
	}{
		// a script-suffixed head keeps its literal name, never renamed to the bare word
		{"script suffix", "deploy.sh --dry-run", "deploy.sh", true},
		// a launcher chain unwraps to what actually runs, so a timed write names rm
		{"launcher chain", "timeout 5 time rm x", "rm", true},
		// a path-qualified head names no command: no basename verdict, no grant match
		{"relative path", "./bin/cat x", "", false},
		{"parent path", "../tooling/jq f", "", false},
		{"absolute path", "/tmp/x/git status", "", false},
		// a quoted spelling keeps the path in the token
		{"quoted path", `'./cat' x`, "", false},
		// a double quote overlaps a quoted region: no faithful word
		{"double quoted head", `"git" log`, "", false},
		// a path-qualified launcher could be any binary, never unwrapped
		{"absolute launcher", "/usr/bin/nohup git log", "", false},
		{"relative launcher", "./time ls", "", false},
		// control keywords head shell syntax, never a nameable command
		{"if", "if", "", false},
		{"then", "then rm y", "", false},
		{"for", "for", "", false},
		{"do", "do head -20 x", "", false},
		{"brace", "{", "", false},
		{"negation", "! true", "", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h, ok := headOf(c.in)
			assert.Equal(t, c.want, h)
			assert.Equal(t, c.ok, ok)
		})
	}
}
