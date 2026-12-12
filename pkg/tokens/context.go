package tokens

// defaultCompactFraction is where an automatic compaction fires as a fraction of
// the raw window when no compactThreshold configures it.
const defaultCompactFraction = 0.8

// ContextState describes how full the next request will be, exact after a
// response and estimated while one streams or between responses.
type ContextState struct {
	Used      int // tokens the next request's input occupies
	Window    int // the model's raw context window, 0 when unknown
	Reserve   int // tokens held back from Window for the response
	Compact   int // where an automatic compaction would fire, 0 when unset
	Estimated bool
}

// CompactAt returns where an automatic compaction fires for a window: threshold
// >= 1 is an absolute token count clamped to the window, a value in (0,1) a
// fraction of it, anything else uses defaultCompactFraction. Never triggers on a
// zero or negative window.
func CompactAt(window int, threshold float64) int {
	if window <= 0 {
		return 0
	}
	switch {
	case threshold >= 1: // absolute token count, clamped to the window
		return min(int(threshold), window)
	default:
		fraction := defaultCompactFraction
		if threshold > 0 && threshold < 1 { // fraction of the window
			fraction = threshold
		}
		return int(float64(window) * fraction)
	}
}
