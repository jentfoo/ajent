package command

import (
	"testing"

	"github.com/jentfoo/ajent/llm"
	llmconfig "github.com/jentfoo/ajent/llm/config"
	"github.com/jentfoo/ajent/llm/registry"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestModelCommand(t *testing.T) {
	t.Parallel()

	// a named model resolves
	t.Run("resolves_by_name", func(t *testing.T) {
		c := newFakeConsole(t)
		r := NewRegistry()
		c.commands = r
		RegisterBuiltins(r, c)

		cmd, _ := r.Get("model")
		require.NoError(t, cmd.Handler(t.Context(), "beta", c))
		assert.Equal(t, "beta", c.setModel.ID)
	})

	// an unknown name notifies
	t.Run("unknown_name_notifies", func(t *testing.T) {
		c := newFakeConsole(t)
		r := NewRegistry()
		c.commands = r
		RegisterBuiltins(r, c)

		cmd, _ := r.Get("model")
		require.NoError(t, cmd.Handler(t.Context(), "nope", c))
		assert.Equal(t, llm.Model{}, c.setModel)
		assert.True(t, c.noticeContains("no model matches nope"))
	})

	// the picker pre-selects the active offset
	t.Run("picker_selects_active_offset", func(t *testing.T) {
		c := newFakeConsole(t)
		r := NewRegistry()
		c.commands = r
		RegisterBuiltins(r, c)

		// pick index 1, the default active (alpha at index 0) pre-selecting that row
		c.picks = []fakePick{{result: 1}}
		cmd, _ := r.Get("model")
		require.NoError(t, cmd.Handler(t.Context(), "", c))
		assert.Equal(t, "beta", c.setModel.ID)
	})

	// a real change persists to the user layer so the next start keeps it
	t.Run("change_persists_user_layer", func(t *testing.T) {
		c := newFakeConsole(t)
		r := NewRegistry()
		c.commands = r
		RegisterBuiltins(r, c)

		cmd, _ := r.Get("model")
		require.NoError(t, cmd.Handler(t.Context(), "beta", c))
		require.Len(t, c.saveCalls, 1)
		assert.Equal(t, "user", c.saveCalls[0].layer)
		assert.Equal(t, "model", c.saveCalls[0].key)
	})

	// re-selecting the already-active model writes nothing
	t.Run("same_model_writes_nothing", func(t *testing.T) {
		c := newFakeConsole(t)
		r := NewRegistry()
		c.commands = r
		RegisterBuiltins(r, c)

		cmd, _ := r.Get("model")
		require.NoError(t, cmd.Handler(t.Context(), "test/alpha", c))
		assert.Empty(t, c.saveCalls)
	})
}

func TestReasoningCommand(t *testing.T) {
	t.Parallel()

	// a single-option model (only off) reports instead of opening the picker
	t.Run("single_option_reports_not_picker", func(t *testing.T) {
		c := newFakeConsole(t)
		reg, _ := registry.NewRegistry(llmconfig.File{Providers: map[string]llmconfig.ProviderConfig{
			"test": {APIKeyEnv: "TEST_API_KEY", Models: []llmconfig.ModelConfig{{ID: "alpha"}}},
		}}, nil, registry.RegistryOptions{Env: func(string) string { return "" }})
		c.models = reg
		c.state.Model = reg.Active()
		r := NewRegistry()
		c.commands = r
		RegisterBuiltins(r, c)

		cmd, _ := r.Get("reasoning")
		require.NoError(t, cmd.Handler(t.Context(), "", c))
		assert.True(t, c.noticeContains("only off available for this model"))
	})

	// a named level is set
	t.Run("sets_level", func(t *testing.T) {
		c := newFakeConsole(t)
		r := NewRegistry()
		c.commands = r
		RegisterBuiltins(r, c)

		cmd, _ := r.Get("reasoning")
		require.NoError(t, cmd.Handler(t.Context(), "high", c))
		assert.Equal(t, llm.LevelHigh, c.state.Reasoning.Level)
	})

	// an unknown level notifies
	t.Run("unknown_level_notifies", func(t *testing.T) {
		c := newFakeConsole(t)
		r := NewRegistry()
		c.commands = r
		RegisterBuiltins(r, c)

		cmd, _ := r.Get("reasoning")
		require.NoError(t, cmd.Handler(t.Context(), "bogus", c))
		assert.Equal(t, llm.LevelMedium, c.state.Reasoning.Level) // unchanged
		assert.True(t, c.noticeContains("unknown reasoning level"))
	})

	// the module's no-directive zero parses, but ajent always sends a level
	t.Run("default_level_notifies", func(t *testing.T) {
		c := newFakeConsole(t)
		r := NewRegistry()
		c.commands = r
		RegisterBuiltins(r, c)

		cmd, _ := r.Get("reasoning")
		require.NoError(t, cmd.Handler(t.Context(), "default", c))
		assert.Equal(t, llm.LevelMedium, c.state.Reasoning.Level) // unchanged
		assert.True(t, c.noticeContains("unknown reasoning level"))
		_, src, ok := c.settings.Explain("reasoning.level")
		require.True(t, ok)
		assert.NotEqual(t, "session", src) // nothing recorded
	})

	// a level change leaves the show/hide flag alone in either starting state
	t.Run("level_change_preserves_hide", func(t *testing.T) {
		for _, hide := range []bool{false, true} {
			c := newFakeConsole(t)
			r := NewRegistry()
			c.commands = r
			RegisterBuiltins(r, c)

			c.state.HideThinking = hide // the /settings off choice when set
			cmd, _ := r.Get("reasoning")
			require.NoError(t, cmd.Handler(t.Context(), "high", c))
			assert.Equal(t, llm.LevelHigh, c.state.Reasoning.Level)
			assert.Equal(t, hide, c.state.HideThinking)
		}
	})

	// the level pick owns its leaf: no retain or hide override appears
	t.Run("level_pick_writes_only_the_level_leaf", func(t *testing.T) {
		c := newFakeConsole(t)
		r := NewRegistry()
		c.commands = r
		RegisterBuiltins(r, c)

		c.state.Reasoning.Retain = llm.RetainAll // a resolved flavor default
		cmd, _ := r.Get("reasoning")
		require.NoError(t, cmd.Handler(t.Context(), "high", c))
		assert.Equal(t, llm.LevelHigh, c.state.Reasoning.Level)

		v, src, ok := c.settings.Explain("reasoning.level")
		require.True(t, ok)
		assert.Equal(t, "session", src)
		assert.JSONEq(t, `"high"`, string(v))
		_, _, hasRetain := c.settings.Explain("reasoning.retain")
		assert.False(t, hasRetain)
	})
}
