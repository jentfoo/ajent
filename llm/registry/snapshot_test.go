package registry

import (
	"encoding/json"
	"slices"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jentfoo/ajent/llm"
	"github.com/jentfoo/ajent/llm/config"
)

// TestRegistrySnapshotConsistency runs readers against a registry whose writer
// alternates SetFile and Refresh-style rebuilds: every observed pair must be
// internally consistent, the active model in the catalogue it was read with.
// Run under -race.
func TestRegistrySnapshotConsistency(t *testing.T) {
	t.Parallel()

	r, _ := NewRegistry(testFile(), nil, RegistryOptions{})
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			models, active := r.Models(), r.Active()
			// the pair must come from one snapshot: an active model is always
			// in the catalogue, or it is the one that left it, never a mix
			found := slices.ContainsFunc(models, func(m llm.Model) bool { return m.Key() == active.Key() })
			if !found && active.Key() != "" {
				assert.Failf(t, "torn view", "active %q not among %d models", active.Key(), len(models))
			}
			_, _ = r.Resolve("opus")
			_ = r.ProviderNames()
		}
	}()

	next := testFile()
	next.Providers["gemini"] = config.ProviderConfig{
		Models: []config.ModelConfig{{ID: "flash", Aliases: []string{"flash"}}},
	}
	for i := 0; i < 50; i++ {
		r.SetFile(next)
		r.SetFile(testFile())
	}
	close(stop)
	wg.Wait()
}

// TestRegistryApplyFrom pins the conditional install a Refresh relies on: a
// snapshot computed against a view that has since moved on is never applied,
// so an edit landing mid-pass is never reverted.
func TestRegistryApplyFrom(t *testing.T) {
	t.Parallel()

	r, _ := NewRegistry(testFile(), nil, RegistryOptions{})
	seen := r.live()

	next := testFile()
	next.Providers["gemini"] = config.ProviderConfig{
		Models: []config.ModelConfig{{ID: "flash"}},
	}
	require.Empty(t, r.SetFile(next)) // the live snapshot moved on
	require.Len(t, r.Models(), 4)

	stale, warnings := r.rebuild(testFile(), nil, seen)
	require.Empty(t, warnings)
	assert.False(t, r.applyFrom(seen, stale), "a stale snapshot must not install")
	assert.Len(t, r.Models(), 4) // the edit stands

	fresh, _ := r.rebuild(testFile(), nil, r.live())
	assert.True(t, r.applyFrom(r.live(), fresh))
	assert.Len(t, r.Models(), 3)
}

// TestRegistryProviderConfigForDeepCopy pins that the returned configuration
// is a deep copy: mutating its nested values cannot reach the registry's file
// view.
func TestRegistryProviderConfigForDeepCopy(t *testing.T) {
	t.Parallel()

	f := config.File{Providers: map[string]config.ProviderConfig{
		"local": {
			API:     llm.DialectOpenAICompletions,
			BaseURL: "http://x/v1",
			Headers: map[string]string{"X-Base": "1"},
			Routing: &config.Routing{Order: []string{"a"}, Sort: json.RawMessage(`"throughput"`)},
			Models: []config.ModelConfig{{
				ID: "m1", Aliases: []string{"writer"},
				Headers:        map[string]string{"X-Model": "1"},
				SamplingParams: map[string]any{"top_k": 40},
				Compat: &config.Compat{
					ExtraBody:          map[string]json.RawMessage{"eb": json.RawMessage(`1`)},
					ChatTemplateKwargs: map[string]json.RawMessage{"depth": json.RawMessage(`2`)},
				},
			}},
		},
	}}
	r, warnings := NewRegistry(f, nil, RegistryOptions{})
	require.Empty(t, warnings)
	m, err := r.Resolve("local/m1")
	require.NoError(t, err)

	cfg, _, ok := r.ProviderConfigFor(m)
	require.True(t, ok)
	cfg.Headers["X-Base"] = "edited"
	cfg.Routing.Order[0] = "edited"
	cfg.Routing.Sort[0] = 'x'
	cfg.Models[0].Headers["X-Model"] = "edited"
	cfg.Models[0].Compat.ExtraBody["eb"] = json.RawMessage(`9`)
	cfg.Models[0].Compat.ChatTemplateKwargs["depth"] = json.RawMessage(`9`)
	cfg.Models[0].SamplingParams["top_k"] = 1

	got, _, ok := r.ProviderConfigFor(m)
	require.True(t, ok)
	assert.Equal(t, "1", got.Headers["X-Base"])
	assert.Equal(t, []string{"a"}, got.Routing.Order)
	assert.JSONEq(t, `"throughput"`, string(got.Routing.Sort))
	assert.Equal(t, "1", got.Models[0].Headers["X-Model"])
	assert.JSONEq(t, `1`, string(got.Models[0].Compat.ExtraBody["eb"]))
	assert.JSONEq(t, `2`, string(got.Models[0].Compat.ChatTemplateKwargs["depth"]))
	assert.Equal(t, 40, got.Models[0].SamplingParams["top_k"])
}

// TestRegistrySetActiveClones pins what SetActive stores: the model itself
// (as a copy, so a later edit of the caller's model cannot reach the catalogue).
func TestRegistrySetActiveClones(t *testing.T) {
	t.Parallel()

	t.Run("stores_the_model", func(t *testing.T) {
		r, _ := NewRegistry(testFile(), nil, RegistryOptions{})
		m, err := r.Resolve("sonnet")
		require.NoError(t, err)

		r.SetActive(m)
		assert.Equal(t, "anthropic/claude-sonnet-4-5", r.Active().Key())
	})

	t.Run("clones_the_model", func(t *testing.T) {
		r, _ := NewRegistry(fullReadPathFile(), nil, RegistryOptions{})
		m, err := r.Resolve("local/m1")
		require.NoError(t, err)

		r.SetActive(m)
		mutateModel(m)
		assert.Equal(t, "m1", r.Active().ID) // the stored model survives the caller's edit
		assert.NotEqual(t, "edited", r.Active().Aliases[0])
	})
}
