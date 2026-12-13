package llm

import "github.com/jentfoo/ajent/llm/httputil"

// Timeouts bound one request. An unset field takes the dialect default, and an
// explicit "0s" disables that bound, which is what a lm-studio endpoint needs
// while it loads a model just in time.
type Timeouts struct {
	Connect *Duration `json:"connect,omitempty"`
	TLS     *Duration `json:"tls,omitempty"`
	Header  *Duration `json:"header,omitempty"` // connect to the first response header
	Idle    *Duration `json:"idle,omitempty"`   // gap between response body reads
	Total   *Duration `json:"total,omitempty"`  // whole call including the stream
}

// Bounds returns the transport form of the configured timeouts.
func (t Timeouts) Bounds() httputil.Timeouts {
	return httputil.Timeouts{
		Connect: stdDur(t.Connect),
		TLS:     stdDur(t.TLS),
		Header:  stdDur(t.Header),
		Idle:    stdDur(t.Idle),
		Total:   stdDur(t.Total),
	}
}

// HTTPLogEvent is one request attempt, with credentials already removed.
type HTTPLogEvent = httputil.LogEvent
