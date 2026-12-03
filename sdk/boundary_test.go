// Package sdk holds the boundary test for the module itself; the module root
// ships no code.
package sdk

import (
	"encoding/json"
	"os/exec"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	// rootModule is the repository's root module, which this module must never
	// depend on; sdkModule is this module itself.
	rootModule = "github.com/jentfoo/ajent"
	sdkModule  = "github.com/jentfoo/ajent/sdk"
)

// TestModuleBoundary keeps the sdk standalone: nothing it builds or tests may
// come from the root module, and the direct requires stay the deliberate
// three, so a new third-party dependency is an edit to this test.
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
		own := p == sdkModule || strings.HasPrefix(p, sdkModule+"/")
		if !own {
			bad = append(bad, p) // the root module or one of its packages
		}
	}
	assert.Empty(t, bad, "the sdk must not depend on the root module: %s", strings.Join(bad, " "))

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
