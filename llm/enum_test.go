package llm

import (
	"encoding"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLevelUnmarshalJSON(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		input    string
		expected Level
	}{
		{"off", `"off"`, LevelOff},
		{"minimal", `"minimal"`, LevelMinimal},
		{"low", `"low"`, LevelLow},
		{"medium", `"medium"`, LevelMedium},
		{"high", `"high"`, LevelHigh},
		{"xhigh", `"xhigh"`, LevelXHigh},
		{"max", `"max"`, LevelMax},
		{"case_insensitive", `"MEDIUM"`, LevelMedium},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var got Level
			require.NoError(t, json.Unmarshal([]byte(tc.input), &got))
			assert.Equal(t, tc.expected, got)
		})
	}

	t.Run("unknown_names_the_options", func(t *testing.T) {
		var got Level
		err := json.Unmarshal([]byte(`"enormous"`), &got)
		require.ErrorContains(t, err, "unknown reasoning level")
		assert.Contains(t, err.Error(), "default, off, minimal, low, medium, high, xhigh, max")
	})

	t.Run("alias_never_serialized", func(t *testing.T) {
		data, err := LevelOff.MarshalText()
		require.NoError(t, err)
		assert.Equal(t, "off", string(data))
	})

	t.Run("unmarshal_unknown_reports_names", func(t *testing.T) {
		var l Level
		err := l.UnmarshalText([]byte("nope"))
		require.ErrorContains(t, err, `unknown reasoning level "nope"`)
	})
}

func TestRetainPolicyUnmarshalJSON(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		input    string
		expected RetainPolicy
	}{
		{"default", `"default"`, RetainUnset},
		{"none", `"none"`, RetainNone},
		{"last_turn", `"lastTurn"`, RetainLastTurn},
		{"whole_turn", `"wholeTurn"`, RetainWholeTurn},
		{"all", `"all"`, RetainAll},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var got RetainPolicy
			require.NoError(t, json.Unmarshal([]byte(tc.input), &got))
			assert.Equal(t, tc.expected, got)
		})
	}

	t.Run("parse_retain_lookup", func(t *testing.T) {
		got, ok := ParseRetain("wholeTurn")
		require.True(t, ok)
		assert.Equal(t, RetainWholeTurn, got)

		_, ok = ParseRetain("nope")
		assert.False(t, ok)
	})

	t.Run("unmarshal_unset_spelling", func(t *testing.T) {
		var got RetainPolicy
		require.NoError(t, json.Unmarshal([]byte(`"unset"`), &got))
		assert.Equal(t, RetainUnset, got)
	})

	t.Run("parse_retain_unset_spellings", func(t *testing.T) {
		for _, s := range []string{"default", "unset"} {
			got, ok := ParseRetain(s)
			require.True(t, ok)
			assert.Equal(t, RetainUnset, got)
		}
		assert.Equal(t, "default", RetainUnset.String())
	})
}

// enumRoundTrip asserts every value encodes to its name and decodes back.
func enumRoundTrip[T interface {
	~uint8
	encoding.TextMarshaler
	fmt.Stringer
}, P interface {
	*T
	encoding.TextUnmarshaler
}](t *testing.T, values []T) {
	t.Helper()

	for _, v := range values {
		data, err := v.MarshalText()
		require.NoError(t, err)
		assert.Equal(t, v.String(), string(data))

		var got T
		require.NoError(t, P(&got).UnmarshalText(data))
		assert.Equal(t, v, got)
	}
}

func TestEnumTextRoundTrip(t *testing.T) {
	t.Parallel()

	t.Run("level", func(t *testing.T) {
		enumRoundTrip[Level, *Level](t, allLevels())
	})

	t.Run("retain_policy", func(t *testing.T) {
		enumRoundTrip[RetainPolicy, *RetainPolicy](t,
			[]RetainPolicy{RetainUnset, RetainNone, RetainLastTurn, RetainWholeTurn, RetainAll})
	})

	t.Run("thinking_format", func(t *testing.T) {
		enumRoundTrip[ThinkingFormat, *ThinkingFormat](t, []ThinkingFormat{
			ThinkingNone, ThinkingOpenAI, ThinkingOpenRouter, ThinkingDeepSeek,
			ThinkingTogether, ThinkingBaseten, ThinkingZAI, ThinkingQwen,
			ThinkingChatTemplate, ThinkingQwenChatTemplate, ThinkingStringThinking,
			ThinkingAntLing, ThinkingAnthropic, ThinkingThinkTags, ThinkingMistral,
		})
	})

	t.Run("tokenizer_kind", func(t *testing.T) {
		enumRoundTrip[TokenizerKind, *TokenizerKind](t, []TokenizerKind{
			TokenizerNone, TokenizerRemoteCount, TokenizerRemoteTokenize, TokenizerLocalEstimate,
		})
	})

	t.Run("unencodable_value_errors", func(t *testing.T) {
		_, err := Level(200).MarshalText()
		assert.ErrorContains(t, err, "cannot encode enum value 200")
	})

	t.Run("unknown_value_names_unknown", func(t *testing.T) {
		assert.Equal(t, "unknown", Level(200).String())
	})
}
