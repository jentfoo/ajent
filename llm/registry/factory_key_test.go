package registry

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jentfoo/ajent/llm"
)

func TestResolveKey(t *testing.T) {
	t.Parallel()

	env := func(m map[string]string) func(string) string {
		return func(k string) string { return m[k] }
	}

	t.Run("configured_env_var_wins", func(t *testing.T) {
		got, err := resolveKey("p", "literal", "MY_KEY", "DEFAULT_KEY",
			env(map[string]string{"MY_KEY": "from-env", "DEFAULT_KEY": "wrong"}))
		require.NoError(t, err)
		assert.Equal(t, "from-env", got)
	})

	t.Run("literal_when_env_empty", func(t *testing.T) {
		got, err := resolveKey("p", "literal", "MY_KEY", "DEFAULT_KEY", env(nil))
		require.NoError(t, err)
		assert.Equal(t, "literal", got)
	})

	t.Run("dialect_default_env_last", func(t *testing.T) {
		got, err := resolveKey("p", "", "", "DEFAULT_KEY",
			env(map[string]string{"DEFAULT_KEY": "conventional"}))
		require.NoError(t, err)
		assert.Equal(t, "conventional", got)
	})

	t.Run("missing_names_the_variable", func(t *testing.T) {
		_, err := resolveKey("anthropic", "", "", "ANTHROPIC_API_KEY", env(nil))

		var ne *llm.ErrNoAPIKey
		require.ErrorAs(t, err, &ne)
		assert.Equal(t, "ANTHROPIC_API_KEY", ne.EnvVar)
		assert.Contains(t, err.Error(), "ANTHROPIC_API_KEY")
	})
}
