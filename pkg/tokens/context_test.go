package tokens

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestCompactAt(t *testing.T) {
	t.Parallel()

	const win = 100000

	cases := []struct {
		name      string
		window    int
		threshold float64
		want      int
	}{
		// no threshold: default fraction (0.8) of the window.
		{"default_fraction", win, 0, 80000},
		// an absolute count below the window passes through unchanged.
		{"absolute_count_below_window", win, 64000, 64000},
		// a fractional threshold scales the window directly.
		{"fraction_override", win, 0.5, 50000},
		// an absolute count above the window clamps to it.
		{"absolute_count_clamped_to_window", win, 1e6, 100000},
		// a negative threshold falls back to the default fraction.
		{"invalid_negative_uses_default", win, -1, 80000},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, CompactAt(tc.window, tc.threshold))
		})
	}

	t.Run("zero_window_never_triggers", func(t *testing.T) {
		assert.Zero(t, CompactAt(0, 0.8))
	})
}
