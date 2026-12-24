package loop

import (
	"os/exec"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	rootModule = "github.com/jentfoo/ajent"
	modulePath = "github.com/jentfoo/ajent/llm"
)

func TestImportBoundary(t *testing.T) {
	t.Parallel()

	out, err := exec.CommandContext(t.Context(), "go", "list", "-deps", "-test", ".").CombinedOutput()
	require.NoError(t, err)

	var internal []string
	for _, p := range strings.Fields(string(out)) {
		if strings.HasSuffix(p, ".test") {
			continue // generated test mains, their packages are listed too
		}
		if p != rootModule && !strings.HasPrefix(p, rootModule+"/") {
			continue // stdlib and third-party paths are llm/go.mod's business
		}
		if p == modulePath+"/loop" {
			continue // the package itself
		}
		own := p == modulePath || strings.HasPrefix(p, modulePath+"/")
		assert.True(t, own, "llm/loop depends on %s", p)
		if own {
			internal = append(internal, p)
		}
	}
	slices.Sort(internal)
	assert.Equal(t, []string{modulePath, modulePath + "/httputil", modulePath + "/tokens"}, internal)
}
