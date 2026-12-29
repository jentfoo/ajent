package tokens

import (
	"maps"
	"sync"
)

// calibrateAlpha is the EWMA smoothing applied to each reported/predicted ratio.
const calibrateAlpha = 0.3

// Calibrator maintains a per-model correction factor that scales raw estimates
// toward the provider's own counts. Each response feeds it (predicted, reported)
// prompt sizes. The smoothed ratio then multiplies future estimates at read time,
// so a late correction fixes numbers already accumulated.
type Calibrator struct {
	// Min and Max clamp the factor after each Feed. Zero leaves that bound off.
	Min, Max float64

	mu      sync.Mutex
	factors map[string]float64 // model key -> multiplier applied to raw estimates
}

// NewCalibrator returns an empty calibrator. It is safe for concurrent use and
// shared by parent and child ledgers of a session.
func NewCalibrator() *Calibrator { return &Calibrator{} }

// Feed records one (predicted, reported) prompt pair for key and updates the
// smoothed factor. The first sample seeds the factor directly, and later ones are an
// EWMA so no single outlier can swing a settled value. A pair with a
// non-positive side is ignored.
func (c *Calibrator) Feed(key string, predicted, reported int) {
	// a provider that reported nothing is not evidence the estimate was too high:
	// feeding its zero would decay a settled factor toward zero one turn at a time
	if predicted <= 0 || reported <= 0 {
		return
	}
	ratio := float64(reported) / float64(predicted)

	c.mu.Lock()
	defer c.mu.Unlock()
	if c.factors == nil {
		c.factors = make(map[string]float64)
	}
	prev, ok := c.factors[key]
	var factor float64
	switch {
	case !ok || prev <= 0:
		factor = ratio // first sample seeds directly
	default:
		factor = calibrateAlpha*ratio + (1-calibrateAlpha)*prev
	}
	if c.Min > 0 {
		factor = max(factor, c.Min)
	}
	if c.Max > 0 {
		factor = min(factor, c.Max)
	}
	c.factors[key] = factor
}

// Factor returns the multiplier to apply to a model's raw estimates, or 1 before
// any sample has settled.
func (c *Calibrator) Factor(key string) float64 {
	c.mu.Lock()
	defer c.mu.Unlock()

	if f, ok := c.factors[key]; ok && f > 0 {
		return f
	}
	return 1
}

// Snapshot returns a copy of the per-model factors for a harness to persist
// however it wants. Keys are llm Model.Key() strings. The SDK does no file I/O.
func (c *Calibrator) Snapshot() map[string]float64 {
	c.mu.Lock()
	defer c.mu.Unlock()

	return maps.Clone(c.factors)
}

// Restore reinstates factors from a Snapshot, replacing any factors it holds.
func (c *Calibrator) Restore(m map[string]float64) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.factors = maps.Clone(m)
}
