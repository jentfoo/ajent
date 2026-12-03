package llm

import (
	"os/exec"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// rootModule is the repository's root module: neither it nor its packages may
// appear among this module's dependencies.
const rootModule = "github.com/jentfoo/ajent"

// TestImportBoundary keeps the package free of the root module: the sdk is its
// own module, so an ajent import cannot resolve here. The module-wide sweep
// and the direct-require list live in sdk/boundary_test.go.
func TestImportBoundary(t *testing.T) {
	t.Parallel()

	out, err := exec.CommandContext(t.Context(), "go", "list", "-deps", "-test", ".").CombinedOutput()
	require.NoError(t, err)

	for _, p := range strings.Fields(string(out)) {
		if p != rootModule && !strings.HasPrefix(p, rootModule+"/") {
			continue // stdlib and third-party paths are sdk/go.mod's business
		}
		own := p == modulePath || strings.HasPrefix(p, modulePath+"/")
		assert.True(t, own, "sdk/llm depends on %s", p)
	}
}
