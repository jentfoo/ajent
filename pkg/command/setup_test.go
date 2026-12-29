package command

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"

	llmconfig "github.com/jentfoo/ajent/llm/config"
	"github.com/jentfoo/ajent/llm/registry"
	"github.com/jentfoo/ajent/pkg/config"
	"github.com/jentfoo/ajent/pkg/tui"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// testProbes serializes the subtests that reassign the probe stubs, so a
// future parallel parent cannot interleave a stub's window with real probing.
var testProbes sync.Mutex

// stubProbe replaces the wizard's discovery step, returning canned results and
// recording the provider names it was asked about.
func stubProbe(t *testing.T, entry llmconfig.CacheEntry, err error) *[]string {
	t.Helper()

	testProbes.Lock()
	t.Cleanup(testProbes.Unlock) // unlock runs after the restore below

	probed := &[]string{}
	probeProvider = func(_ *registry.Registry, _ context.Context, name string, _ llmconfig.ProviderConfig, _ registry.DiscoverOptions) (llmconfig.CacheEntry, error) {
		*probed = append(*probed, name)
		return entry, err
	}
	t.Cleanup(func() { probeProvider = (*registry.Registry).Probe })
	return probed
}

// stubProbeAll replaces the custom-URL discovery step.
func stubProbeAll(t *testing.T, entry llmconfig.CacheEntry, err error) *[]llmconfig.ProviderConfig {
	t.Helper()

	testProbes.Lock()
	t.Cleanup(testProbes.Unlock) // unlock runs after the restore below

	probed := &[]llmconfig.ProviderConfig{}
	probeAll = func(_ *registry.Registry, _ context.Context, cfg llmconfig.ProviderConfig, _ registry.DiscoverOptions) (llmconfig.CacheEntry, error) {
		*probed = append(*probed, cfg)
		return entry, err
	}
	t.Cleanup(func() { probeAll = (*registry.Registry).ProbeAll })
	return probed
}

// pickName finds a provider choice's index by its models.json key.
func pickName(name string) int {
	return slices.IndexFunc(providerSetupChoices, func(ch setupChoice) bool { return ch.name == name })
}

// fileStub records what the wizard wrote through the file seams.
type fileStub struct {
	saved     config.ModelsFile               // the last SaveUserFile payload
	cache     map[string]llmconfig.CacheEntry // what the cache seams hold
	saveWarns []string                        // what SaveUserFile reports on success
	saveErr   error                           // what SaveUserFile fails with
}

// stubFiles replaces the file plumbing pkg/app wires at startup with an
// in-memory file seeded from existing. Call after stubProbe, which holds
// testProbes for the subtest, since both reassign package vars.
func stubFiles(t *testing.T, existing config.ModelsFile) *fileStub {
	t.Helper()

	st := &fileStub{cache: make(map[string]llmconfig.CacheEntry)}
	LoadUserFile = func() (config.ModelsFile, []string, error) { return existing, nil, nil }
	SaveUserFile = func(f config.ModelsFile) ([]string, error) {
		st.saved = f
		return st.saveWarns, st.saveErr
	}
	LoadUserCache = func() map[string]llmconfig.CacheEntry { return st.cache }
	SaveUserCache = func(entries map[string]llmconfig.CacheEntry) error {
		st.cache = entries
		return nil
	}
	t.Cleanup(func() { LoadUserFile, SaveUserFile, LoadUserCache, SaveUserCache = nil, nil, nil, nil })
	return st
}

func TestProviderSetup(t *testing.T) {
	// most cases write the user models file, so each needs its own home
	stub := llmconfig.CacheEntry{Models: []llmconfig.ModelConfig{{ID: "glm-5", Name: "GLM-5", ContextWindow: ptrInt(200000)}}}

	t.Run("dismissed_at_provider_pick", func(t *testing.T) {
		c := newFakeConsole(t)

		err := ProviderSetup(t.Context(), c)
		require.ErrorIs(t, err, tui.ErrCancelled)
		assert.Empty(t, c.prints)
	})

	t.Run("env_key_skips_the_prompt", func(t *testing.T) {
		t.Setenv("ZAI_API_KEY", "envkey")
		c := newFakeConsole(t)
		probed := stubProbe(t, stub, nil)
		st := stubFiles(t, config.ModelsFile{})
		c.picks = []fakePick{{result: pickName("zai")}, {result: 0}} // provider, then model

		require.NoError(t, ProviderSetup(t.Context(), c))

		assert.Equal(t, []string{"zai"}, *probed)
		f := st.saved
		require.Contains(t, f.Providers, "zai")
		assert.Equal(t, "ZAI_API_KEY", f.Providers["zai"].APIKeyEnv)
		assert.Empty(t, f.Providers["zai"].APIKey)
		assert.Equal(t, "glm-5", f.DefaultModel)
	})

	t.Run("pasted_key_is_saved", func(t *testing.T) {
		c := newFakeConsole(t)
		stubProbe(t, stub, nil)
		st := stubFiles(t, config.ModelsFile{})
		c.picks = []fakePick{{result: pickName("zai")}, {result: 0}}
		c.inputs = []string{"sk-secret"}

		require.NoError(t, ProviderSetup(t.Context(), c))

		f := st.saved
		assert.Equal(t, "sk-secret", f.Providers["zai"].APIKey)
		assert.Empty(t, f.Providers["zai"].APIKeyEnv)
	})

	t.Run("key_prompt_is_masked", func(t *testing.T) {
		c := newFakeConsole(t)
		stubProbe(t, stub, nil)
		stubFiles(t, config.ModelsFile{})
		c.picks = []fakePick{{result: pickName("zai")}, {result: 0}}
		c.inputs = []string{"sk-secret"}

		require.NoError(t, ProviderSetup(t.Context(), c))

		require.Len(t, c.secretAsks, 1)
		assert.Contains(t, c.secretAsks[0], "API key") // the hosted key rides InputSecret
	})

	t.Run("empty_key_still_writes_the_entry", func(t *testing.T) {
		c := newFakeConsole(t)
		stubProbe(t, stub, nil)
		st := stubFiles(t, config.ModelsFile{})
		c.picks = []fakePick{{result: pickName("zai")}, {result: 0}}
		c.inputs = []string{"  "}

		require.NoError(t, ProviderSetup(t.Context(), c))

		assert.Empty(t, st.saved.Providers["zai"].APIKey)
	})

	t.Run("probe_failure_asks_for_a_model_id", func(t *testing.T) {
		c := newFakeConsole(t)
		stubProbe(t, llmconfig.CacheEntry{}, errors.New("unreachable"))
		st := stubFiles(t, config.ModelsFile{})
		c.picks = []fakePick{{result: pickName("deepseek")}}
		c.inputs = []string{"", "deepseek-chat"} // key prompt, then model id

		require.NoError(t, ProviderSetup(t.Context(), c))

		f := st.saved
		require.Len(t, f.Providers["deepseek"].Models, 1)
		assert.Equal(t, "deepseek-chat", f.Providers["deepseek"].Models[0].ID)
		assert.Equal(t, "deepseek-chat", f.DefaultModel)
		assert.True(t, c.noticeContains("discovery failed"))
	})

	t.Run("local_server_skips_the_model_prompt", func(t *testing.T) {
		c := newFakeConsole(t)
		stubProbe(t, llmconfig.CacheEntry{}, errors.New("refused"))
		st := stubFiles(t, config.ModelsFile{})
		c.picks = []fakePick{{result: pickName("lmstudio")}}
		c.inputs = []string{"http://192.168.1.100:1234/v1"}

		require.NoError(t, ProviderSetup(t.Context(), c))

		assert.Equal(t, "http://192.168.1.100:1234/v1", st.saved.Providers["lmstudio"].BaseURL)
		assert.Empty(t, st.saved.DefaultModel)
	})

	t.Run("bare_local_url_inherits_the_flavor_path", func(t *testing.T) {
		c := newFakeConsole(t)
		stubProbe(t, llmconfig.CacheEntry{}, errors.New("refused"))
		st := stubFiles(t, config.ModelsFile{})
		c.picks = []fakePick{{result: pickName("lmstudio")}}
		c.inputs = []string{"http://192.168.1.100:1234"}

		require.NoError(t, ProviderSetup(t.Context(), c))

		assert.Equal(t, "http://192.168.1.100:1234/v1", st.saved.Providers["lmstudio"].BaseURL)
	})

	t.Run("scheme_less_local_url_defaults_to_http", func(t *testing.T) {
		c := newFakeConsole(t)
		stubProbe(t, llmconfig.CacheEntry{}, errors.New("refused"))
		st := stubFiles(t, config.ModelsFile{})
		c.picks = []fakePick{{result: pickName("llamacpp")}}
		c.inputs = []string{"192.168.1.100:8080"}

		require.NoError(t, ProviderSetup(t.Context(), c))

		assert.Equal(t, "http://192.168.1.100:8080", st.saved.Providers["llamacpp"].BaseURL)
	})

	t.Run("scheme_less_custom_url_defaults_to_http", func(t *testing.T) {
		c := newFakeConsole(t)
		probed := stubProbeAll(t, stub, nil)
		stubFiles(t, config.ModelsFile{})
		c.picks = []fakePick{{result: pickName(customProviderName)}, {result: 0}}
		c.inputs = []string{"127.0.0.1:9000/v1"}

		require.NoError(t, ProviderSetup(t.Context(), c))

		require.Len(t, *probed, 1)
		assert.Equal(t, "http://127.0.0.1:9000/v1", (*probed)[0].BaseURL)
	})

	t.Run("local_default_url_stays_unset", func(t *testing.T) {
		c := newFakeConsole(t)
		stubProbe(t, stub, nil)
		st := stubFiles(t, config.ModelsFile{})
		c.picks = []fakePick{{result: pickName("lmstudio")}, {result: 0}}
		c.inputs = []string{""} // accept the flavor default

		require.NoError(t, ProviderSetup(t.Context(), c))

		assert.Empty(t, st.saved.Providers["lmstudio"].BaseURL)
		assert.Equal(t, "glm-5", st.saved.DefaultModel)
	})

	t.Run("custom_url_opts_into_discovery", func(t *testing.T) {
		c := newFakeConsole(t)
		probed := stubProbeAll(t, stub, nil)
		st := stubFiles(t, config.ModelsFile{})
		c.picks = []fakePick{{result: pickName(customProviderName)}, {result: 0}}
		c.inputs = []string{"http://127.0.0.1:9000/v1"}

		require.NoError(t, ProviderSetup(t.Context(), c))

		require.Len(t, *probed, 1)
		assert.Equal(t, "http://127.0.0.1:9000/v1", (*probed)[0].BaseURL)
		require.Contains(t, st.saved.Providers, customProviderName)
		assert.NotNil(t, st.saved.Providers[customProviderName].Discover)
		assert.True(t, *st.saved.Providers[customProviderName].Discover)
	})

	t.Run("custom_without_a_url_is_cancelled", func(t *testing.T) {
		c := newFakeConsole(t)
		stubProbe(t, stub, nil)
		c.picks = []fakePick{{result: pickName(customProviderName)}}
		c.inputs = []string{""}

		err := ProviderSetup(t.Context(), c)
		assert.ErrorIs(t, err, tui.ErrCancelled)
	})

	t.Run("opencode_row_probes_and_opts_in", func(t *testing.T) {
		// the flavor's list is opt-in, so the wizard's probe is the opt-in and
		// the written entry keeps discovering on later starts
		c := newFakeConsole(t)
		probed := stubProbe(t, stub, nil)
		st := stubFiles(t, config.ModelsFile{})
		c.picks = []fakePick{{result: pickName("opencode")}, {result: 0}}
		c.inputs = []string{""}

		require.NoError(t, ProviderSetup(t.Context(), c))

		assert.Equal(t, []string{"opencode"}, *probed)
		written := st.saved.Providers["opencode"]
		require.NotNil(t, written.Discover)
		assert.True(t, *written.Discover)
		assert.Equal(t, "glm-5", st.saved.DefaultModel)
	})

	t.Run("no_list_asks_model_id", func(t *testing.T) {
		c := newFakeConsole(t)
		probed := stubProbe(t, stub, nil)
		st := stubFiles(t, config.ModelsFile{})
		c.picks = []fakePick{{result: pickName("kimi")}}
		c.inputs = []string{"", "kimi-k2.5"}

		require.NoError(t, ProviderSetup(t.Context(), c))

		assert.Empty(t, *probed)
		require.Len(t, st.saved.Providers["kimi"].Models, 1)
		assert.Equal(t, "kimi-k2.5", st.saved.Providers["kimi"].Models[0].ID)
		assert.Nil(t, st.saved.Providers["kimi"].Discover)
	})

	t.Run("esc_at_model_pick_keeps_the_entry", func(t *testing.T) {
		c := newFakeConsole(t)
		stubProbe(t, stub, nil)
		st := stubFiles(t, config.ModelsFile{})
		c.picks = []fakePick{{result: pickName("zai")}} // the model pick is dismissed
		c.inputs = []string{""}                         // key prompt: empty accepted

		require.NoError(t, ProviderSetup(t.Context(), c))

		require.Contains(t, st.saved.Providers, "zai")
		assert.Empty(t, st.saved.DefaultModel)
	})

	t.Run("esc_at_model_id_prompt_keeps_the_entry", func(t *testing.T) {
		c := newFakeConsole(t)
		stubProbe(t, llmconfig.CacheEntry{}, errors.New("unreachable"))
		st := stubFiles(t, config.ModelsFile{})
		c.picks = []fakePick{{result: pickName("deepseek")}}
		c.inputs = []string{"sk-key"}

		require.NoError(t, ProviderSetup(t.Context(), c))

		require.Contains(t, st.saved.Providers, "deepseek")
		assert.Empty(t, st.saved.Providers["deepseek"].Models)
	})

	t.Run("merges_into_an_existing_file", func(t *testing.T) {
		existing := config.ModelsFile{Providers: map[string]config.ProviderEntry{
			"anthropic": {ProviderConfig: llmconfig.ProviderConfig{APIKeyEnv: "ANTHROPIC_API_KEY"}},
		}}
		c := newFakeConsole(t)
		stubProbe(t, stub, nil)
		st := stubFiles(t, existing)
		c.picks = []fakePick{{result: pickName("zai")}, {result: 0}}
		c.inputs = []string{""}

		require.NoError(t, ProviderSetup(t.Context(), c))

		require.Contains(t, st.saved.Providers, "anthropic") // the earlier configuration survives
		require.Contains(t, st.saved.Providers, "zai")
		assert.Equal(t, "glm-5", st.saved.DefaultModel)
	})

	t.Run("comment_loss_is_warned", func(t *testing.T) {
		c := newFakeConsole(t)
		stubProbe(t, stub, nil)
		st := stubFiles(t, config.ModelsFile{})
		st.saveWarns = []string{"comments were dropped"}
		c.picks = []fakePick{{result: pickName("zai")}, {result: 0}}
		c.inputs = []string{""}

		require.NoError(t, ProviderSetup(t.Context(), c))
		assert.True(t, c.noticeContains("comments"))
	})

	t.Run("probe_result_is_cached", func(t *testing.T) {
		c := newFakeConsole(t)
		stubProbe(t, stub, nil)
		st := stubFiles(t, config.ModelsFile{})
		c.picks = []fakePick{{result: pickName("zai")}, {result: 0}}
		c.inputs = []string{""}

		require.NoError(t, ProviderSetup(t.Context(), c))

		require.Contains(t, st.cache, "zai")
		require.Len(t, st.cache["zai"].Models, 1)
		assert.Equal(t, "glm-5", st.cache["zai"].Models[0].ID)
	})

	t.Run("registry_loads_the_written_provider", func(t *testing.T) {
		c := newFakeConsole(t)
		stubProbe(t, stub, nil)
		stubFiles(t, config.ModelsFile{})
		c.picks = []fakePick{{result: pickName("zai")}, {result: 0}}
		c.inputs = []string{""}

		require.NoError(t, ProviderSetup(t.Context(), c))

		// the model itself is applied by the driver, and the wizard leaves the
		// registry pointing at the written default
		assert.Equal(t, "zai/glm-5", c.Models().Active().Key())
	})

	t.Run("write_failure_is_reported", func(t *testing.T) {
		c := newFakeConsole(t)
		stubProbe(t, stub, nil)
		c.picks = []fakePick{{result: pickName("zai")}, {result: 0}}
		c.inputs = []string{""}
		st := stubFiles(t, config.ModelsFile{})
		st.saveErr = errors.New("disk on fire")

		err := ProviderSetup(t.Context(), c)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "could not write")
	})
}

func TestProviderSetupChoices(t *testing.T) {
	t.Parallel()

	t.Run("local_rows_come_first", func(t *testing.T) {
		for i, ch := range providerSetupChoices[:3] {
			assert.True(t, ch.local || ch.name == customProviderName, ch.name)
			assert.Equal(t, i, pickName(ch.name))
		}
		assert.False(t, providerSetupChoices[3].local)
	})

	t.Run("groups_render_local_then_other_then_hosted", func(t *testing.T) {
		var order []string
		for _, ch := range providerSetupChoices {
			if len(order) == 0 || order[len(order)-1] != ch.group() {
				order = append(order, ch.group())
			}
		}
		assert.Equal(t, []string{"Local", "Other", "Hosted"}, order)
	})

	t.Run("hosted_rows_name_a_flavor", func(t *testing.T) {
		// a row without a flavor fails the key prompt, so the menu cannot drift
		// from the catalogue
		for _, ch := range providerSetupChoices {
			if ch.name == customProviderName {
				continue
			}
			_, ok := registry.LookupFlavor(ch.name)
			assert.True(t, ok, ch.name)
		}
	})
}

func TestEnsureScheme(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		entered  string
		expected string
	}{
		{"host_port_gets_http", "192.168.1.5:1234", "http://192.168.1.5:1234"},
		{"localhost_gets_http", "localhost:8080", "http://localhost:8080"},
		{"http_is_kept", "http://h:1", "http://h:1"},
		{"https_is_kept", "https://h:1", "https://h:1"},
		{"empty_unchanged", "", ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.expected, ensureScheme(tc.entered))
		})
	}
}

func TestInheritFlavorPath(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		defaultU string
		entered  string
		expected string
	}{
		{"bare_host_gets_the_path", "http://localhost:1234/v1", "http://192.168.1.5:1234", "http://192.168.1.5:1234/v1"},
		{"trailing_slash_gets_the_path", "http://localhost:1234/v1", "http://192.168.1.5:1234/", "http://192.168.1.5:1234/v1"},
		{"entered_path_is_kept", "http://localhost:1234/v1", "http://192.168.1.5:1234/api", "http://192.168.1.5:1234/api"},
		{"llamacpp_default_has_no_path", "http://localhost:8080", "http://192.168.1.5:8080", "http://192.168.1.5:8080"},
		{"bad_url_is_kept", "http://localhost:1234/v1", "http://192.168.1.5:port", "http://192.168.1.5:port"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.expected, inheritFlavorPath(tc.defaultU, tc.entered))
		})
	}
}
