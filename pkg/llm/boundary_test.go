package llm

import (
	"os/exec"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestImportBoundary keeps the package free of ajent dependencies: everything
// this package needs must travel with the SDK split, so 04's module move cuts
// no imports. httputil is the one allowed path: a leaf 04 moves into sdk/ beside
// this package.
func TestImportBoundary(t *testing.T) {
	out, err := exec.CommandContext(t.Context(), "go", "list", "-deps", "-test", ".").CombinedOutput()
	require.NoError(t, err)

	for _, p := range strings.Fields(string(out)) {
		if !strings.HasPrefix(p, modulePath+"/pkg/") {
			continue
		}
		allowed := strings.HasPrefix(p, modulePath+"/pkg/llm") || strings.HasPrefix(p, modulePath+"/pkg/httputil")
		assert.True(t, allowed, "pkg/llm depends on %s", p)
	}
}
