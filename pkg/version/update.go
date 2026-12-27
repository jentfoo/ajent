package version

import (
	"context"
	"fmt"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
)

// modulePath is the ajent module, updated to one exact resolved release.
const modulePath = "github.com/jentfoo/ajent"

// UpdateResult describes one completed self-update attempt. Check Err first for
// failure, then Installed to tell an update from an already-current result.
type UpdateResult struct {
	Current   string // build version before the attempt (Version)
	Latest    string // resolved release, "" when resolution failed
	Installed bool   // true only after go install succeeded with a newer version
	Err       error  // non-nil on any resolve or install failure
}

// SelfUpdate resolves the latest published ajent release and, when it is
// newer than the running build (Version), installs exactly that release via
// go install. Dev builds always update. Failures land in Err.
// The context cancels the go commands.
func SelfUpdate(ctx context.Context) UpdateResult {
	return selfUpdateWith(ctx, Version, updateCmds{})
}

// updateCmds are the two external commands a self-update runs, and zero values
// use the real `go` invocations. install receives the exact resolved release to
// build. Tests swap them for fakes to avoid network and PATH.
type updateCmds struct {
	resolve func(context.Context) (string, error)
	install func(context.Context, string) error
}

func (u updateCmds) resolveLatest(ctx context.Context) (string, error) {
	if u.resolve != nil {
		return u.resolve(ctx)
	}
	out, err := exec.CommandContext(ctx, "go", "list", "-m",
		"-f={{.Version}}", modulePath+"@latest").Output()
	if err != nil {
		return "", fmt.Errorf("resolve latest: %w", err)
	}
	return strings.TrimSpace(string(out)), nil
}

// installLatest builds one exact release. Pinning the resolved tag keeps the
// installed binary identical to the version Latest reports, even when another
// release lands between resolution and installation.
func (u updateCmds) installLatest(ctx context.Context, version string) error {
	if u.install != nil {
		return u.install(ctx, version)
	}
	out, err := exec.CommandContext(ctx, "go", "install", modulePath+"@"+version).CombinedOutput()
	if err != nil {
		suffix := ""
		if s := strings.TrimSpace(string(out)); s != "" {
			suffix = ": " + s
		}
		return fmt.Errorf("go install: %w%s", err, suffix)
	}
	return nil
}

// updateDecision names what a self-update does with one resolved release.
type updateDecision int

const (
	installUpdate  updateDecision = iota // resolved release is newer, install it
	alreadyCurrent                       // running build equals the release
	newerLocal                           // running build is ahead of the release
	uncomparable                         // running build cannot be ordered against a release
)

// releasePrefix matches the clean release a build string starts with, so a
// pre-release or dirty build compares as the release it was cut from.
var releasePrefix = regexp.MustCompile(`^v(\d+)\.(\d+)\.(\d+)`)

// parseRelease parses the clean release s starts with. exact is false when a
// suffix follows, as in v1.2.3-rc1 or v1.2.3-dirty.
func parseRelease(s string) (v semver, ok, exact bool) {
	trimmed := strings.TrimSpace(s)
	m := releasePrefix.FindStringSubmatch(trimmed)
	if m == nil {
		return semver{}, false, false
	}
	major, _ := strconv.Atoi(m[1])
	minor, _ := strconv.Atoi(m[2])
	patch, _ := strconv.Atoi(m[3])
	return semver{major: major, minor: minor, patch: patch}, true, m[0] == trimmed
}

// decideUpdate compares the running build against one resolved release and
// names the action to take. Install unless the running build is provably
// newer: a newer release, a dev or empty build, or a pre-release or dirty
// build of the same release all install. Only a build that is no release at
// all cannot be ordered and never installs.
func decideUpdate(current, latest string) updateDecision {
	remote, ok := parseVersion(latest)
	if !ok {
		return uncomparable
	}
	cur, ok, exact := parseRelease(current)
	if !ok {
		if current == "" || current == "dev" {
			return installUpdate
		}
		return uncomparable
	}
	switch {
	case remote.less(cur):
		return newerLocal
	case cur.less(remote) || !exact:
		return installUpdate
	default:
		return alreadyCurrent
	}
}

// selfUpdateWith is SelfUpdate with the current version and go commands
// injected, so tests exercise every outcome without a toolchain.
func selfUpdateWith(ctx context.Context, current string, cmds updateCmds) UpdateResult {
	if current == "" {
		current = Version
	}
	latest, err := cmds.resolveLatest(ctx)
	if err != nil {
		return UpdateResult{Current: current, Err: err}
	}
	remote, ok := parseVersion(latest)
	if !ok {
		return UpdateResult{Current: current, Latest: latest,
			Err: fmt.Errorf("resolved unexpected version %q", latest)}
	}
	latest = remote.String() // report and install the canonical tag
	if decideUpdate(current, latest) != installUpdate {
		return UpdateResult{Current: current, Latest: latest}
	}
	if err := cmds.installLatest(ctx, latest); err != nil {
		return UpdateResult{Current: current, Latest: latest, Err: err}
	}
	return UpdateResult{Current: current, Latest: latest, Installed: true}
}

// Notice renders one self-update result as a human line for the UI.
func (r UpdateResult) Notice() string {
	switch {
	case r.Err != nil:
		return "update failed: " + r.Err.Error()
	case r.Installed:
		return "updated ajent from " + versionLabel(r.Current) +
			" to " + versionLabel(r.Latest)
	}
	switch decideUpdate(r.Current, r.Latest) {
	case newerLocal:
		return "update skipped: local build " + r.Current +
			" is newer than the latest published " + r.Latest
	case uncomparable:
		return "update skipped: cannot compare local build " + r.Current +
			" with the latest published " + r.Latest
	default:
		return "ajent is already up to date (" + versionLabel(r.Current) + ")"
	}
}

// versionLabel keeps a bare "dev" readable while leaving real versions as-is.
func versionLabel(v string) string {
	if v == "" || v == "dev" {
		return "v0.0.0-dev"
	}
	return v
}
