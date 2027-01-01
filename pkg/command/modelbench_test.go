package command

import (
	"errors"
	"testing"

	"github.com/jentfoo/ajent/llm"
	llmconfig "github.com/jentfoo/ajent/llm/config"
	"github.com/jentfoo/ajent/llm/registry"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestModelBenchCommand(t *testing.T) {
	t.Parallel()

	keys := func(models []llm.Model) []string {
		out := make([]string, len(models))
		for i, m := range models {
			out[i] = m.ID
		}
		return out
	}

	t.Run("picker_preselects_active", func(t *testing.T) {
		c := newFakeConsole(t)
		c.multiPicks = []fakeMultiPick{{result: []int{1}}}
		require.NoError(t, modelBenchCommand(t.Context(), "", c))
		require.Len(t, c.benchModels, 1)
		assert.Equal(t, []string{"alpha"}, keys(c.benchModels[0]))
		assert.False(t, c.benchConc[0])
		require.Len(t, c.multiOpts, 1)
		assert.Equal(t, []int{1}, c.multiOpts[0].Initial, "the active model is preselected past the concurrent row")
		assert.Equal(t, []int{0}, c.multiOpts[0].Pinned, "the concurrent row is pinned on top")
		assert.Equal(t, benchConcurrentLabel, c.multiItems[0][0].Label)
		assert.Equal(t, modelItems(c.models.Models()), c.multiItems[0][1:])
		assert.Equal(t, "test/alpha", c.Model().Key(), "the session model never changes")
	})

	t.Run("picker_orders_registry", func(t *testing.T) {
		c := newFakeConsole(t)
		c.multiPicks = []fakeMultiPick{{result: []int{2, 1}}}
		require.NoError(t, modelBenchCommand(t.Context(), "", c))
		assert.Equal(t, []string{"alpha", "beta"}, keys(c.benchModels[0]))
	})

	t.Run("picker_concurrent_row", func(t *testing.T) {
		c := newFakeConsole(t)
		c.multiPicks = []fakeMultiPick{{result: []int{0, 1, 2}}}
		require.NoError(t, modelBenchCommand(t.Context(), "", c))
		assert.True(t, c.benchConc[0])
		assert.Equal(t, []string{"alpha", "beta"}, keys(c.benchModels[0]), "the row itself is never a model")
	})

	t.Run("picker_only_concurrent_row", func(t *testing.T) {
		c := newFakeConsole(t)
		c.multiPicks = []fakeMultiPick{{result: []int{0}}}
		require.NoError(t, modelBenchCommand(t.Context(), "", c))
		assert.Empty(t, c.benchModels)
		assert.True(t, c.noticeContains("no models selected"))
	})

	t.Run("picker_cancelled", func(t *testing.T) {
		c := newFakeConsole(t)
		require.NoError(t, modelBenchCommand(t.Context(), "", c))
		assert.Empty(t, c.benchModels)
		assert.Empty(t, c.noticesSeen())
	})

	t.Run("picker_nothing_selected", func(t *testing.T) {
		c := newFakeConsole(t)
		c.multiPicks = []fakeMultiPick{{result: nil}}
		require.NoError(t, modelBenchCommand(t.Context(), "", c))
		assert.Empty(t, c.benchModels)
		assert.True(t, c.noticeContains("no models selected"))
	})

	t.Run("names_select_models", func(t *testing.T) {
		c := newFakeConsole(t)
		require.NoError(t, modelBenchCommand(t.Context(), "beta a", c))
		require.Len(t, c.benchModels, 1)
		assert.Equal(t, []string{"beta", "alpha"}, keys(c.benchModels[0]))
		assert.Empty(t, c.multiPicks, "no picker for named models")
	})

	t.Run("unknown_name_notifies", func(t *testing.T) {
		c := newFakeConsole(t)
		require.NoError(t, modelBenchCommand(t.Context(), "gamma", c))
		assert.Empty(t, c.benchModels)
		assert.True(t, c.noticeContains("no model matches gamma"))
	})

	t.Run("host_error_notifies", func(t *testing.T) {
		c := newFakeConsole(t)
		c.benchErr = errors.New("a model bench is already running")
		require.NoError(t, modelBenchCommand(t.Context(), "alpha", c))
		assert.False(t, c.benchConc[0], "named models run one after another")
		assert.True(t, c.noticeContains("already running"))
	})

	t.Run("no_models", func(t *testing.T) {
		c := newFakeConsole(t)
		reg, _ := registry.NewRegistry(llmconfig.File{}, nil, registry.RegistryOptions{})
		c.models = reg
		require.NoError(t, modelBenchCommand(t.Context(), "", c))
		assert.Empty(t, c.benchModels)
		assert.True(t, c.noticeContains("no models configured"))
	})
}

func TestModelBenchCompletion(t *testing.T) {
	t.Parallel()

	c := newFakeConsole(t)
	complete := modelBenchCompletion(c)
	assert.Equal(t, []string{"test/alpha", "a", "test/beta"}, complete(""))
	assert.Equal(t, []string{"test/alpha"}, complete("test/al"))
	assert.Equal(t, []string{"test/beta"}, complete("test/alpha test/be"), "the final word completes")
	assert.Nil(t, complete("zzz"))
}

func TestLastWord(t *testing.T) {
	t.Parallel()

	assert.Equal(t, "alpha", lastWord("alpha"))
	assert.Equal(t, "beta", lastWord("alpha beta"))
	assert.Equal(t, "be", lastWord("alpha\tbe"))
	assert.Empty(t, lastWord("alpha "))
}
