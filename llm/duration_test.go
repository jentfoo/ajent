package llm

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDurationUnmarshalText(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		raw      string
		expected time.Duration
		invalid  bool
	}{
		{"go_duration_string", "5m", 5 * time.Minute, false},
		{"explicit_zero", "0s", 0, false},
		{"negative_go_duration", "-90s", -90 * time.Second, false},
		{"bare_number_is_seconds", "30", 30 * time.Second, false},
		{"decimal_seconds", "1.5", 1500 * time.Millisecond, false},
		{"sub_millisecond", "0.0005", 500 * time.Microsecond, false},
		{"negative_bare_number", "-2.5", -2500 * time.Millisecond, false},
		{"large_finite_seconds", "9000000", 9000000 * time.Second, false},
		{"inf_is_invalid", "Inf", 0, true},
		{"signed_inf_is_invalid", "-inf", 0, true},
		{"nan_is_invalid", "NaN", 0, true},
		{"max_int64_seconds_errors", "9223372036854775808", 0, true}, // 2^63 seconds
		{"overflowing_bare_number_errors", "99999999999", 0, true},   // past int64 nanoseconds
		{"unit_overflow_errors", "9999999999h", 0, true},
		{"go_duration_combo", "1h30m", 90 * time.Minute, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var d Duration
			err := d.UnmarshalText([]byte(tc.raw))
			if tc.invalid {
				assert.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.expected, time.Duration(d))
		})
	}
}

func TestDurationJSON(t *testing.T) {
	t.Parallel()

	t.Run("idle_setting", func(t *testing.T) {
		tests := []struct {
			name     string
			raw      string
			expected time.Duration
			invalid  bool
		}{
			{"bare_number_is_seconds", `{"idle": 30}`, 30 * time.Second, false},
			{"decimal_number", `{"idle": 1.5}`, 1500 * time.Millisecond, false},
			{"negative_number", `{"idle": -5}`, -5 * time.Second, false},
			{"quoted_go_duration", `{"idle": "90s"}`, 90 * time.Second, false},
			{"quoted_seconds", `{"idle": "45"}`, 45 * time.Second, false},
			{"negative_quoted_duration", `{"idle": "-5s"}`, -5 * time.Second, false},
			{"malformed_string", `{"idle": "later"}`, 0, true},
			{"inf_string", `{"idle": "inf"}`, 0, true},
			{"nan_string", `{"idle": "NaN"}`, 0, true},
			{"overflowing_number", `{"idle": 99999999999}`, 0, true},
			{"wrong_type", `{"idle": true}`, 0, true},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				var timeouts Timeouts
				err := json.Unmarshal([]byte(tc.raw), &timeouts)
				if tc.invalid {
					assert.Error(t, err)
					return
				}
				require.NoError(t, err)
				require.NotNil(t, timeouts.Idle)
				assert.Equal(t, tc.expected, time.Duration(*timeouts.Idle))
			})
		}
	})

	t.Run("retry_setting", func(t *testing.T) {
		tests := []struct {
			name     string
			raw      string
			expected RetryPolicy
			invalid  bool
		}{
			{"bare_base_is_seconds", `{"base": 2}`, RetryPolicy{Base: Duration(2 * time.Second)}, false},
			{"quoted_base_duration", `{"base": "2m"}`, RetryPolicy{Base: Duration(2 * time.Minute)}, false},
			{"bare_max_is_seconds", `{"max": 60}`, RetryPolicy{Max: Duration(time.Minute)}, false},
			{"negative_quoted_base", `{"base": "-90s"}`, RetryPolicy{Base: Duration(-90 * time.Second)}, false},
			{"malformed_base", `{"base": "soon"}`, RetryPolicy{}, true},
			{"wrong_type", `{"base": [30]}`, RetryPolicy{}, true},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				var policy RetryPolicy
				err := json.Unmarshal([]byte(tc.raw), &policy)
				if tc.invalid {
					assert.Error(t, err)
					return
				}
				require.NoError(t, err)
				assert.Equal(t, tc.expected, policy)
			})
		}
	})

	t.Run("null_keeps_pointer_unset", func(t *testing.T) {
		var timeouts Timeouts
		require.NoError(t, json.Unmarshal([]byte(`{"idle": null}`), &timeouts))
		assert.Nil(t, timeouts.Idle)
	})

	t.Run("marshal_writes_go_duration", func(t *testing.T) {
		out, err := json.Marshal(Duration(90 * time.Second))
		require.NoError(t, err)
		assert.JSONEq(t, `"1m30s"`, string(out))
	})

	t.Run("marshal_round_trip", func(t *testing.T) {
		var timeouts Timeouts
		require.NoError(t, json.Unmarshal([]byte(`{"idle": 30}`), &timeouts))
		out, err := json.Marshal(timeouts)
		require.NoError(t, err)
		var back Timeouts
		require.NoError(t, json.Unmarshal(out, &back))
		require.NotNil(t, back.Idle)
		assert.Equal(t, 30*time.Second, time.Duration(*back.Idle))
	})
}
