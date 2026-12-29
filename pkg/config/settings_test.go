package config

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDefaultsLiteralValid(t *testing.T) {
	t.Parallel()

	t.Run("no_unknown_keys", func(t *testing.T) {
		unknown, err := UnknownKeys(Defaults().Data, Settings{})
		require.NoError(t, err)
		assert.Empty(t, unknown)
	})

	t.Run("no_type_errors", func(t *testing.T) {
		te, err := TypeErrors(Defaults().Data, Settings{})
		require.NoError(t, err)
		assert.Empty(t, te)
	})

	// the shipped default render mode, pinned so a literal typo cannot silently
	// downgrade every terminal to no color
	t.Run("ui_color_defaults_to_auto", func(t *testing.T) {
		var st Settings
		require.NoError(t, json.Unmarshal(Defaults().Data, &st))
		assert.Equal(t, "auto", st.UI.Color)
	})
}

func TestSettingsDecodesMergedConfig(t *testing.T) {
	t.Parallel()

	r, err := Merge(
		Layer{Name: "default", Data: []byte(defaultsJSON)},
		Layer{Name: "user", Data: []byte(`{
			"model":"claude",
			"reasoning":{"level":"low"},
			"compaction":{"auto":false,"threshold":0.4}
		}`)},
	)
	require.NoError(t, err)

	var st Settings
	require.NoError(t, json.Unmarshal(r.Bytes(), &st))
	assert.Equal(t, "claude", st.Model)        // user sets a field absent from defaults
	assert.Equal(t, "low", st.Reasoning.Level) // overrides the default level
	assert.False(t, st.Compaction.Auto)        // overrides the default true
	assert.InDelta(t, 0.4, st.Compaction.Threshold, 1e-9)
	// fields the user layer leaves alone keep their defaults
	assert.Empty(t, st.Reasoning.Retain) // unset resolves against the model caps
	assert.Equal(t, "auto", st.UI.Render)
}

func TestAgentMaxStepsLayers(t *testing.T) {
	t.Parallel()

	// no compiled-in cap, zero means unlimited
	var base Settings
	require.NoError(t, json.Unmarshal(Defaults().Data, &base))
	assert.Zero(t, base.Agent.MaxSteps)
	baseResolved, err := Merge(Defaults())
	require.NoError(t, err)
	_, _, ok := baseResolved.Explain("agent.maxSteps")
	assert.False(t, ok) // reports "(default)" in /settings terms

	r, err := Merge(
		Defaults(),
		Layer{Name: "user", Data: []byte(`{"agent":{"maxSteps":50}}`)},
	)
	require.NoError(t, err)

	var st Settings
	require.NoError(t, json.Unmarshal(r.Bytes(), &st))
	assert.Equal(t, 50, st.Agent.MaxSteps) // the user layer caps it
}

// ui.color through the free env binding and a user-layer override
func TestUIColorLayers(t *testing.T) {
	t.Parallel()

	t.Run("env_binds_without_wiring", func(t *testing.T) {
		env, warns := EnvLayer(func(k string) string {
			if k == "AJENT_UI_COLOR" {
				return "256"
			}
			return ""
		})
		assert.Empty(t, warns)
		r, err := Merge(Defaults(), env)
		require.NoError(t, err)

		var st Settings
		require.NoError(t, json.Unmarshal(r.Bytes(), &st))
		assert.Equal(t, "256", st.UI.Color)
		assert.Equal(t, "dark", st.UI.Theme) // siblings untouched
	})

	t.Run("user_layer_overrides", func(t *testing.T) {
		r, err := Merge(Defaults(), Layer{Name: "user", Data: []byte(`{"ui":{"color":"none"}}`)})
		require.NoError(t, err)

		var st Settings
		require.NoError(t, json.Unmarshal(r.Bytes(), &st))
		assert.Equal(t, "none", st.UI.Color)

		_, src, ok := r.Explain("ui.color")
		require.True(t, ok)
		assert.Equal(t, "user", src)
	})
}

func TestModelInherits(t *testing.T) {
	t.Parallel()

	for _, key := range []string{"", "default"} {
		assert.True(t, ModelInherits(key), key)
	}
	for _, key := range []string{"p/m", "Default", "defaults"} {
		assert.False(t, ModelInherits(key), key)
	}
}
