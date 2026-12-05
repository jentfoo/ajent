package llm

import (
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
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

// TestRegistryIsolation pins the instance boundary: registries built from
// separate Files share no state, so a harness can hold one per config source.
// Credentials resolve through each registry's own Env and a discovery pass
// lands only in the registry that ran it.
func TestRegistryIsolation(t *testing.T) {
	t.Parallel()

	data, err := os.ReadFile(filepath.Join("testdata", "openaimodels", "models.json"))
	require.NoError(t, err)
	var gotAuth atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth.Store(r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(data)
	}))
	t.Cleanup(srv.Close)

	file := func(baseURL string, discover *bool) File {
		return File{Providers: map[string]ProviderConfig{
			"local": {API: DialectOpenAICompletions, BaseURL: baseURL, APIKeyEnv: "TEST_KEY",
				Discover: discover, Models: []ModelConfig{{ID: "m1"}}},
		}}
	}
	regA, _ := NewRegistry(file("http://registry-a.invalid", nil), nil,
		RegistryOptions{Env: func(string) string { return "key-a" }})
	// regB opts into discovery and warns about the empty catalogue first
	optIn := true
	regB, _ := NewRegistry(file(srv.URL, &optIn), nil,
		RegistryOptions{Env: func(string) string { return "key-b" }})

	// the same provider key resolves to each registry's own endpoint
	mA, err := regA.Resolve("local/m1")
	require.NoError(t, err)
	assert.Equal(t, "http://registry-a.invalid", mA.BaseURL)
	mB, err := regB.Resolve("local/m1")
	require.NoError(t, err)
	assert.Equal(t, srv.URL, mB.BaseURL)

	// regB's discovery used regB's env for the credential
	cache, _ := regB.Refresh(t.Context(), DiscoverOptions{})
	assert.NotEmpty(t, cache["local"].Models)
	assert.Equal(t, "Bearer key-b", gotAuth.Load())

	// and none of it reached regA
	_, err = regA.Resolve("local/unsloth/GLM-5.2-GGUF:IQ3_XXS")
	assert.Error(t, err)
}
