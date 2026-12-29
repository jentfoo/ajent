package config

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEnvLayer(t *testing.T) {
	t.Parallel()

	t.Run("binds_scalar_kinds", func(t *testing.T) {
		cases := []struct {
			name    string
			varName string
			value   string
			want    any
			get     func(Settings) any
		}{
			{"string", "AJENT_MODEL", "anthropic/claude", "anthropic/claude", func(s Settings) any { return s.Model }},
			{"bool", "AJENT_COMPACTION_AUTO", "true", true, func(s Settings) any { return s.Compaction.Auto }},
			{"float", "AJENT_COMPACTION_THRESHOLD", "0.5", float64(0.5), func(s Settings) any { return s.Compaction.Threshold }},
			{"int", "AJENT_SUBAGENT_MAXCONCURRENT", "2", 2, func(s Settings) any { return s.Subagent.MaxConcurrent }},
			{"nested_string", "AJENT_UI_THEME", "dark-cool", "dark-cool", func(s Settings) any { return s.UI.Theme }},
			{"verbatim_fraction", "AJENT_COMPACTION_VERBATIMFRACTION", "0.2", float64(0.2), func(s Settings) any { return s.Compaction.VerbatimFraction }},
			{"disable_update_check", "AJENT_DISABLEUPDATECHECK", "true", true, func(s Settings) any { return s.DisableUpdateCheck }},
			{"images_block", "AJENT_IMAGES_BLOCK", "true", true, func(s Settings) any { return s.Images.Block }},
			{"control_enabled", "AJENT_CONTROL_ENABLED", "true", true, func(s Settings) any { return s.Control.Enabled }},
			{"control_oneshot", "AJENT_CONTROL_ONESHOT", "true", true, func(s Settings) any { return s.Control.Oneshot }},
			{"classifier_model_alias", "AJENT_PERMISSIONS_CLASSIFIER_MODEL", "p/m", "p/m", func(s Settings) any { return s.Permissions.ClassifierModel }},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				l, warns := EnvLayer(func(k string) string {
					if k == tc.varName {
						return tc.value
					}
					return ""
				})
				assert.Empty(t, warns)

				var st Settings
				require.NoError(t, json.Unmarshal(l.Data, &st))
				assert.Equal(t, tc.want, tc.get(st))
			})
		}
	})

	t.Run("unparseable_warns", func(t *testing.T) {
		cases := []struct {
			name    string
			varName string
			value   string
			wantSub string
			skipKey string // leaf json key that must be absent after the skip
		}{
			{"bad_bool", "AJENT_COMPACTION_AUTO", "maybe", "want true or false", "auto"},
			{"bad_int", "AJENT_SUBAGENT_MAXCONCURRENT", "two", "want an integer", "maxConcurrent"},
			{"bad_float", "AJENT_COMPACTION_THRESHOLD", "notanumber", "want a number", "threshold"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				l, warns := EnvLayer(func(k string) string {
					if k == tc.varName {
						return tc.value
					}
					return ""
				})
				assert.Len(t, warns, 1)
				assert.Contains(t, strings.Join(warns, "\n"), tc.wantSub)
				// the bad value is skipped, the layer stays valid
				assert.NotContains(t, string(l.Data), tc.skipKey)
			})
		}
	})

	t.Run("home_cannot_collide", func(t *testing.T) {
		vars := map[string]string{"AJENT_HOME": "/tmp/whatever"}
		l, warns := EnvLayer(func(k string) string { return vars[k] })
		assert.Empty(t, warns)
		// no `home` key exists, the var is ignored entirely
		assert.NotContains(t, string(l.Data), "home")
	})

	t.Run("keeps_original_case_keys", func(t *testing.T) {
		vars := map[string]string{
			"AJENT_AGENT_MAXSTEPS":               "50",
			"AJENT_COMPACTION_MINSTEPS":          "3",
			"AJENT_TOOLS_LIMITS_REFINJECT_LINES": "1000",
		}
		l, warns := EnvLayer(func(k string) string { return vars[k] })
		assert.Empty(t, warns)

		// camelCase leaves bind at their exact-case path, no lowercased twin appears
		var merged map[string]any
		require.NoError(t, json.Unmarshal(l.Data, &merged))
		agent := merged["agent"].(map[string]any)
		assert.InDelta(t, float64(50), agent["maxSteps"], 0)
		assert.NotContains(t, agent, "maxsteps")
		compaction := merged["compaction"].(map[string]any)
		assert.InDelta(t, float64(3), compaction["minSteps"], 0)
		assert.NotContains(t, compaction, "minsteps")
		tools := merged["tools"].(map[string]any)["limits"].(map[string]any)
		refInject := tools["refInject"].(map[string]any)
		assert.InDelta(t, float64(1000), refInject["lines"], 0)
	})

	t.Run("aliases", func(t *testing.T) {
		t.Run("documented_spelling_binds", func(t *testing.T) {
			l, warns := EnvLayer(loadEnv(map[string]string{"AJENT_AGENT_SYSTEM_PROMPT": "doc text"}))
			assert.Empty(t, warns)

			var st Settings
			require.NoError(t, json.Unmarshal(l.Data, &st))
			assert.Equal(t, "doc text", st.Agent.SystemPrompt)
		})

		t.Run("mechanical_spelling_still_binds", func(t *testing.T) {
			l, warns := EnvLayer(loadEnv(map[string]string{"AJENT_AGENT_SYSTEMPROMPT": "mech text"}))
			assert.Empty(t, warns)

			var st Settings
			require.NoError(t, json.Unmarshal(l.Data, &st))
			assert.Equal(t, "mech text", st.Agent.SystemPrompt)
		})

		t.Run("mechanical_spelling_wins", func(t *testing.T) {
			l, warns := EnvLayer(loadEnv(map[string]string{
				"AJENT_AGENT_SYSTEMPROMPT":  "mech text",
				"AJENT_AGENT_SYSTEM_PROMPT": "doc text",
			}))
			assert.Empty(t, warns)

			var st Settings
			require.NoError(t, json.Unmarshal(l.Data, &st))
			assert.Equal(t, "mech text", st.Agent.SystemPrompt)
		})
	})

	t.Run("overrides_default_with_provenance", func(t *testing.T) {
		env := Layer{Name: "env", Data: []byte(`{"compaction":{"minSteps":3,"verbatimFraction":0.2}}`)}
		r, err := Merge(Defaults(), env)
		require.NoError(t, err)

		// the camelCase key overrides in place and keeps its exact-case spelling
		v, src, ok := r.Explain("compaction.minSteps")
		require.True(t, ok)
		assert.Equal(t, `3`, string(v))
		assert.Equal(t, "env", src)

		// no lowercased sibling survives in the merged bytes
		_, _, ok = r.Explain("compaction.minsteps")
		assert.False(t, ok)
		assert.NotContains(t, string(r.Bytes()), "minsteps")
	})
}
