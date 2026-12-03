package tokens

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCalibrator(t *testing.T) {
	t.Parallel()

	t.Run("converges", func(t *testing.T) {
		c := NewCalibrator()
		const key = "p/m"

		// feed a steady 2x undercount, the factor settles at exactly that ratio
		for i := 0; i < 20; i++ {
			c.Feed(key, 1000, 2000)
		}
		assert.InDelta(t, 2.0, c.Factor(key), 1e-6)

		// a single outlier cannot swing a settled factor to its own ratio: EWMA
		// damps the jump well below it.
		settled := c.Factor(key)
		c.Feed(key, 5000, 25000) // one 5x sample (ratio five)
		outlierRatio := float64(25000) / float64(5000)
		after := c.Factor(key)
		assert.Less(t, after, outlierRatio) // pulled toward but far short of the ratio
		assert.Greater(t, after, settled)   // and it did register a move
	})

	t.Run("first_sample_seeds_directly", func(t *testing.T) {
		c := NewCalibrator()
		const key = "p/m"

		identity := c.Factor(key) // unsampled: the identity factor (one)
		assert.InDelta(t, 1.0, identity, 1e-9)

		// a single sample with ratio three moves the factor to it immediately
		c.Feed(key, 100, 300)
		assert.InDelta(t, 3.0, c.Factor(key), 1e-9) // first sample seeds directly
	})

	t.Run("ignores_zero_prediction", func(t *testing.T) {
		c := NewCalibrator()
		const key = "p/m"
		before := c.Factor(key)
		c.Feed(key, 200, 400) // a real sample first so the pair is usable
		mid := c.Factor(key)
		assert.Greater(t, mid, before) // it did move off identity

		// zero predicted: nothing to ratio against, factor unchanged
		afterSample := c.Factor(key)
		c.Feed(key, 0, 900000)
		assert.InDelta(t, afterSample, c.Factor(key), 1e-9)
	})

	t.Run("ignores_unreported_turns", func(t *testing.T) {
		c := NewCalibrator()
		c.Feed("k", 1000, 1100)
		settled := c.Factor("k")
		require.InDelta(t, 1.1, settled, 0.001)

		// a provider that reported nothing is not evidence the estimate ran high, and before
		// this guard each such turn decayed the factor (1.1, 0.77, 0.539, ...) until every
		// estimate for the model came out far too small.
		c.Feed("k", 1000, 0)
		c.Feed("k", 1000, 0)
		assert.InDelta(t, settled, c.Factor("k"), 1e-9)
	})

	t.Run("unclamped_by_default", func(t *testing.T) {
		c := NewCalibrator()

		// zero bounds leave the factor free to settle anywhere
		c.Feed("k", 100, 400)
		assert.InDelta(t, 4.0, c.Factor("k"), 1e-9)
	})

	t.Run("clamped_to_bounds", func(t *testing.T) {
		c := &Calibrator{Min: 0.5, Max: 3.0}

		// a sample beyond either bound seeds at the clamp instead of the ratio
		c.Feed("k", 100, 400) // ratio four clamps to Max
		assert.InDelta(t, 3.0, c.Factor("k"), 1e-9)

		low := &Calibrator{Min: 0.5, Max: 3.0}
		low.Feed("k", 100, 25) // ratio 0.25 clamps to Min
		assert.InDelta(t, 0.5, low.Factor("k"), 1e-9)

		// a settled factor clamps the same way after each further feed
		low.Feed("k", 100, 10) // EWMA would land at 0.425
		assert.InDelta(t, 0.5, low.Factor("k"), 1e-9)
	})

	t.Run("snapshot_is_a_copy", func(t *testing.T) {
		c := NewCalibrator()
		c.Feed("p/m", 100, 250)

		snap := c.Snapshot()
		require.InDelta(t, 2.5, snap["p/m"], 1e-9)

		// later feeds change the calibrator, never the returned map
		c.Feed("p/m", 100, 100)
		c.Feed("q/r", 100, 100)
		assert.Len(t, snap, 1)
		assert.InDelta(t, 2.5, snap["p/m"], 1e-9)
	})

	t.Run("restore_round_trip", func(t *testing.T) {
		c := NewCalibrator()
		c.Feed("p/m", 100, 250)
		snap := c.Snapshot()

		// a fresh calibrator picks up the persisted factor as-is
		restored := NewCalibrator()
		restored.Restore(snap)
		assert.InDelta(t, 2.5, restored.Factor("p/m"), 1e-9)

		// and continues the EWMA from there rather than reseeding
		restored.Feed("p/m", 100, 350)
		assert.InDelta(t, 0.3*3.5+0.7*2.5, restored.Factor("p/m"), 1e-9)

		// restore replaces rather than merges
		restored.Restore(map[string]float64{"other": 1.5})
		assert.InDelta(t, 1.0, restored.Factor("p/m"), 1e-9)
		assert.InDelta(t, 1.5, restored.Factor("other"), 1e-9)
	})
}
