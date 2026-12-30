package permit

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestGitReadOnly(t *testing.T) {
	t.Parallel()

	// the checker verifies verbatim argv tokens, matching how segmentIsReadOnly feeds it
	run := func(line string) bool { return gitReadOnly(unwrapLaunchers(stringsFields(line))) }
	cases := []struct {
		name string
		in   string
		want bool
	}{
		{"status", "git status", true},
		{"log", "git log --oneline", true},
		{"diff", "git diff HEAD~1", true},
		{"show", "git show abc123", true},
		{`no subcommand`, `git -c pager.log=cat`, false},
		// branch: read vs create
		{"branch bare lists", "git branch", true},
		{"branch list flag", "git branch --list foo", true},
		{"branch short l", "git branch -l foo", true},
		{"branch verbose", "git branch -avv", true},
		{`branch name creates`, `git branch foo`, false},
		// tag: read vs create
		{"tag bare lists", "git tag", true},
		{"tag list flag", "git tag --list v*", true},
		{"tag num lines", "git tag -n5", true},
		// signature verification hands the object to gpg.program: never read-only
		{"tag verify runs gpg", "git tag -v v1.0", false},
		{"tag verify long runs gpg", "git tag --verify v1.0", false},
		{"verify tag runs gpg", "git verify-tag v1.0", false},
		{"verify commit runs gpg", "git verify-commit HEAD", false},
		{"show signature runs gpg", "git log --show-signature", false},
		{"show signature abbrev", "git show --show-s HEAD", false},
		{"tag name creates", "git tag foo", false},
		// config: read vs write
		{"config get flag", "git config --get user.name", true},
		{"config list", "git config --list", true},
		{"config old key reads", "git config user.name", true},
		{`config edit writes`, `git config --edit`, false},
		{`config set writes`, `git config user.name Foo`, false},
		{"config subcommand get", "git config get user.name", true},
		{`config action word rejected`, `git config edit`, false},
		// remote / reflog / worktree actions
		{"remote bare lists", "git remote", true},
		{"remote show contacts remote", "git remote show origin", false},
		{"remote get url", "git remote get-url origin", true},
		{`remote add writes`, `git remote add origin git@x`, false},
		{"reflog show", "git reflog show HEAD", true},
		{"worktree list", "git worktree list", true},
		{`stash bare is push`, `git stash`, false},
		// attribute and ignore queries, facts, blame's alias and patch-id read only
		{"check ignore", "git check-ignore -v --no-index x", true},
		{"check attr", "git check-attr -a x", true},
		{"check mailmap", "git check-mailmap a@b", true},
		{"var lists", "git var -l", true},
		{"var one", "git var GIT_AUTHOR_IDENT", true},
		{"version", "git version --build-options", true},
		{"annotate", "git annotate -b f", true},
		{"patch id", "git patch-id --stable", true},
		// exec / write flags rejected globally and per subcommand
		{`output flag`, `git diff --output out.patch`, false},
		{`ext diff`, `git log --ext-diff`, false},
		// abbreviated spellings resolve to the guarded flags too
		{`ext diff abbrev`, `git log --ext-dif HEAD`, false},
		{`output abbrev eq`, `git diff --outp=/tmp/x HEAD`, false},
		{`textconv abbrev`, `git show --textc HEAD`, false},
		{`filters abbrev cat-file`, `git cat-file --fil HEAD:a.bin`, false},
		{`ext diff bool value`, `git log '--ext-diff=true' HEAD`, false},
		{"grep open pager abbrev", "git grep --open-f vim foo", false},
		{"ls remote upload pack prefix", "git ls-remote --up=sh origin", false},
		{"grep open pager", "git grep -O vim foo", false},
		{"ls remote upload pack", "git ls-remote --upload-pack=sh origin", false},
		{"ls remote ext url", "git ls-remote 'ext::sh -c cat% .'", false},
		// quoting must not hide a write/exec flag from the verbatim tokens
		{`quoted output flag`, `git diff "--output=out.patch"`, false},
		{`single quoted ext diff`, `git log '--ext-diff'`, false},
		{`joined quoted output`, `git diff "--o"utput=out.patch`, false},
		{`quoted abbreviation`, `git log '--ext-di'`, false},
		{"quoted grep pager", `git grep "-O" vim foo`, false},
		// pre-subcommand pager flag
		{`pager config executes`, `git -c pager.log=less status`, false},
		// benign quoting still verifies and allows, including formatting long
		// options that merely share a prefix with --output
		{"quoted benign flag", `git log "--oneline"`, true},
		{"output indicator is read only", "git log --output-indicator-new=- HEAD", true},
		// allow-side checks reject abbreviated spellings they cannot verify
		{`benign branch abbrev rejected`, `git branch --al foo`, false},
		// -C <path> relocates the repo, consuming its path token
		{"worktree path long", "git -C /tmp status", true},
		{"worktree path branch", "git -C /tmp branch foo", false},
		{`attached form rejected`, `git -C/tmp status`, false},
		{`missing path token`, `git -C status`, false},
		{"path then pager flag", "git -C /tmp -c pager.log=cat status", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			assert.Equal(t, c.want, run(c.in))
		})
	}
}

func TestIsGitBranchReadOnly(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		in   string
		want bool
	}{
		{"list short", "-l foo", true},
		{"list long glob", "--list 'foo*'", true},
		{"verbose all", "-avv", true},
		// creation flags write
		{"track creates", "--track foo", false},
		{"set upstream writes", "--set-upstream-to=origin/main", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			assert.Equal(t, c.want, isGitBranchReadOnly(stringsFields(c.in)))
		})
	}
}

func TestIsGitTagReadOnly(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		in   string
		want bool
	}{
		{"num lines", "-n5 v*", true},
		{"list glob", "--list 'v1.*'", true},
		// -v/--verify runs gpg.program over the named tags
		{"verify runs gpg", "--verify v1.0", false},
		{"verify short runs gpg", "-v v1.0", false},
		// annotated / delete write
		{"annotated creates", "-a -m msg v1.0", false},
		{"delete writes", "-d v1.0", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			assert.Equal(t, c.want, isGitTagReadOnly(stringsFields(c.in)))
		})
	}
}

func TestIsGitConfigReadOnly(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		in   string
		want bool
	}{
		{"get flag", "--get user.name", true},
		{"list short", "-l", true},
		{"lone dotted key reads", "user.name", true},
		// two positionals write a value
		{"key and value writes", "user.name Foo", false},
		{"action word rejected", "edit", false}, // action word without a dot is rejected
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			assert.Equal(t, c.want, isGitConfigReadOnly(stringsFields(c.in)))
		})
	}
}

func TestGitActionReadOnly(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		in   string
		want bool
	}{
		{"show contacts remote", "show origin", false},
		{"get url", "get-url origin", true},
		// mutating actions fail
		{"add writes", "add origin git@x", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			assert.Equal(t, c.want, gitActionReadOnly("remote", stringsFields(c.in)))
		})
	}
}

func TestIsGitExecOrWriteToken(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		in   string
		want bool
	}{
		{"output flag", "--output=out.patch", true},
		{"ext diff", "--ext-diff", true},
		{"textconv", "--textconv", true},
		{"filters", "--filters", true},
		// signature display hands the commit to gpg.program
		{"show signature", "--show-signature", true},
		{"show signature prefix", "--show-s", true},
		{"short stays unrelated", "--short", false},
		// every prefix of a guarded flag counts as the flag itself
		{"output minimal prefix", "--o", true},
		{"output eq prefix", "--outp=/tmp/x", true},
		{"ext diff prefix", "--ext-dif", true},
		{"textconv prefix", "--tex", true},
		{"filters prefix", "--fil", true},
		{`bool with value`, "--ext-diff=true", true},
		{"stat is read only", "--stat", false},
		// negated forms disable the feature instead of enabling it
		{"negated form", "--no-ext-diff", false},
		// not prefixes: formatting options and misspellings stay unmatched
		{"output indicator flag", "--output-indicator-old=x", false},
		{`bare terminator`, "--", false},
		{`not a prefix`, "--filterx", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			assert.Equal(t, c.want, isGitExecOrWriteToken(c.in))
		})
	}
}

func TestIsGitGrepExec(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		in   string
		want bool
	}{
		{"open pager exact", "--open-files-in-pager", true},
		{"open pager value", "--open-files-in-pager=less", true},
		{"open pager prefix", "--open-f", true},
		{"short open pager", "-O", true},
		{"cluster with O", "-iO", true},
		{"only matching read only", "--only-matching", false},
		{"plain short flag", "-i", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			assert.Equal(t, c.want, isGitGrepExec(c.in))
		})
	}
}

func TestIsGitLsRemoteExec(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		in   string
		want bool
	}{
		{"upload pack value", "--upload-pack=sh", true},
		{"upload pack bare", "--upload-pack", true},
		{"upload pack prefix", "--up=sh", true},
		{"short upload", "-u", true},
		{"cluster short upload", "-hu", true},
		{"ext url", "ext::sh -c id", true},
		{"retained double quote", `x"y`, true},
		{"symref read only", "--symref", false},
		{`plain ref`, "origin", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			assert.Equal(t, c.want, isGitLsRemoteExec(c.in))
		})
	}
}

// stringsFields splits a line into tokens for the verification helpers.
func stringsFields(s string) []string {
	return tokenizeRaw(s)
}
