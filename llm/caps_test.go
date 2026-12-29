package llm

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParsePromptCacheKeyMode(t *testing.T) {
	t.Parallel()

	tests := map[string]PromptCacheKeyMode{
		"auto":     PromptCacheKeyAuto,
		"enabled":  PromptCacheKeyEnabled,
		"Disabled": PromptCacheKeyDisabled,
	}
	for name, want := range tests {
		t.Run(name, func(t *testing.T) {
			got, ok := ParsePromptCacheKeyMode(name)
			require.True(t, ok)
			assert.Equal(t, want, got)
			var decoded PromptCacheKeyMode
			require.NoError(t, json.Unmarshal([]byte(`"`+name+`"`), &decoded))
			assert.Equal(t, want, decoded)
		})
	}

	t.Run("unknown_reports_false", func(t *testing.T) {
		_, ok := ParsePromptCacheKeyMode("sometimes")
		assert.False(t, ok)
		var decoded PromptCacheKeyMode
		require.ErrorContains(t, json.Unmarshal([]byte(`"sometimes"`), &decoded), "unknown prompt cache key mode")
	})

	t.Run("zero_is_auto", func(t *testing.T) {
		var zero PromptCacheKeyMode
		assert.Equal(t, PromptCacheKeyAuto, zero)
		assert.Equal(t, "auto", zero.String())
	})
}

func TestPromptCacheKeyWanted(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		caps     Capabilities
		expected bool
	}{
		{"auto_follows_the_flavor_default", Capabilities{}, false},
		{"auto_sends_when_capable", Capabilities{SupportsExplicitPromptCache: true}, true},
		// a proxy that accepts caching but rejects the key gets a decisive answer either way
		{"enabled_without_the_flavor_default", Capabilities{PromptCacheKeyMode: PromptCacheKeyEnabled}, true},
		{"disabled_over_the_flavor_default", Capabilities{
			PromptCacheKeyMode: PromptCacheKeyDisabled, SupportsExplicitPromptCache: true,
		}, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.expected, tc.caps.PromptCacheKeyWanted())
		})
	}
}
