package llm

import (
	"encoding/json"
	"os/exec"
	"slices"
	"strings"
	"testing"

	"github.com/go-analyze/bulk"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// rootModule is the repository's root module: neither it nor its packages may
// appear among this module's dependencies.
const rootModule = "github.com/jentfoo/ajent"

// modulePath is this module's own path, for the ownership checks below.
const modulePath = "github.com/jentfoo/ajent/llm"

// TestImportBoundary keeps the package free of the root module: the llm module
// is its own module, so an ajent import cannot resolve here.
func TestImportBoundary(t *testing.T) {
	t.Parallel()

	out, err := exec.CommandContext(t.Context(), "go", "list", "-deps", "-test", ".").CombinedOutput()
	require.NoError(t, err)

	for _, p := range strings.Fields(string(out)) {
		if strings.HasSuffix(p, ".test") {
			continue // generated test mains, their packages are listed too
		}
		if p != rootModule && !strings.HasPrefix(p, rootModule+"/") {
			continue // stdlib and third-party paths are llm/go.mod's business
		}
		own := p == modulePath || strings.HasPrefix(p, modulePath+"/")
		assert.True(t, own, "llm depends on %s", p)
	}
}

// TestModuleBoundary keeps the llm module standalone: nothing it builds or
// tests may come from the root module, and the direct requires stay the
// deliberate three, so a new third-party dependency is an edit to this test.
func TestModuleBoundary(t *testing.T) {
	t.Parallel()

	out, err := exec.CommandContext(t.Context(), "go", "list", "-deps", "-test", "./...").CombinedOutput()
	require.NoError(t, err)

	var bad []string
	for _, p := range strings.Fields(string(out)) {
		if strings.HasSuffix(p, ".test") {
			continue // generated test mains, their packages are listed too
		}
		if p != rootModule && !strings.HasPrefix(p, rootModule+"/") {
			continue // stdlib and third-party paths
		}
		own := p == modulePath || strings.HasPrefix(p, modulePath+"/")
		if !own {
			bad = append(bad, p) // the root module or one of its packages
		}
	}
	assert.Empty(t, bad, "the llm module must not depend on the root module: %s", strings.Join(bad, " "))

	out, err = exec.CommandContext(t.Context(), "go", "mod", "edit", "-json").CombinedOutput()
	require.NoError(t, err)

	var mod struct {
		Require []struct {
			Path     string `json:"Path"`
			Indirect bool   `json:"Indirect"`
		} `json:"Require"`
	}
	require.NoError(t, json.Unmarshal(out, &mod))

	direct := make([]string, 0, len(mod.Require))
	for _, r := range mod.Require {
		if !r.Indirect {
			direct = append(direct, r.Path)
		}
	}
	slices.Sort(direct)
	assert.Equal(t, []string{
		"github.com/go-analyze/bulk",
		"github.com/stretchr/testify", // tests only
		"golang.org/x/image",
	}, direct)
}

// TestTokensBoundary pins llm/tokens' one in-module edge: the estimator and
// calibrator may import this package and nothing else here; the deps this
// package itself carries (httputil) ride along.
func TestTokensBoundary(t *testing.T) {
	t.Parallel()

	llmOut, err := exec.CommandContext(t.Context(), "go", "list", "-deps", ".").CombinedOutput()
	require.NoError(t, err)
	allowed := bulk.SliceToSet(strings.Fields(string(llmOut)))

	out, err := exec.CommandContext(t.Context(), "go", "list", "-deps", "-test", "./tokens").CombinedOutput()
	require.NoError(t, err)

	var bad []string
	for _, p := range strings.Fields(string(out)) {
		if p != modulePath && !strings.HasPrefix(p, modulePath+"/") {
			continue // stdlib and third-party paths
		}
		if strings.HasSuffix(p, ".test") {
			continue // generated test mains, their packages are listed too
		}
		if _, ok := allowed[p]; !ok && p != modulePath+"/tokens" {
			bad = append(bad, p)
		}
	}
	assert.Empty(t, bad, "llm/tokens may depend only on the root llm package within the module: %s", strings.Join(bad, " "))
}

// TestConfigBoundary pins the one-way import the config split relies on: config
// reads the root vocabulary, the root package never references config, and
// registry is the package that needs both.
func TestConfigBoundary(t *testing.T) {
	t.Parallel()

	out, err := exec.CommandContext(t.Context(), "go", "list", "-deps", ".").CombinedOutput()
	require.NoError(t, err)
	assert.NotContains(t, strings.Fields(string(out)), modulePath+"/config",
		"the root llm package must not import config")

	out, err = exec.CommandContext(t.Context(), "go", "list", "-deps", "./config").CombinedOutput()
	require.NoError(t, err)
	assert.Contains(t, strings.Fields(string(out)), modulePath, "config imports llm")

	out, err = exec.CommandContext(t.Context(), "go", "list", "-deps", "./registry").CombinedOutput()
	require.NoError(t, err)
	deps := strings.Fields(string(out))
	assert.Contains(t, deps, modulePath, "registry imports llm")
	assert.Contains(t, deps, modulePath+"/config", "registry imports config")
}

// TestWireInternal pins wire as internal: the module's package list carries no
// public llm/wire, so nothing outside the module tree can import it.
func TestWireInternal(t *testing.T) {
	t.Parallel()

	out, err := exec.CommandContext(t.Context(), "go", "list", "./...").CombinedOutput()
	require.NoError(t, err)

	assert.NotContains(t, strings.Fields(string(out)), modulePath+"/wire",
		"llm/wire must stay internal")
}
