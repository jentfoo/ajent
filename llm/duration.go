package llm

import (
	"encoding/json"
	"math"
	"strconv"
	"time"
)

// Duration is a time.Duration that reads from configuration as a Go duration
// string such as "5m" or "0s", or as a bare number of seconds.
type Duration time.Duration

// MarshalText encodes the duration as a Go duration string.
func (d Duration) MarshalText() ([]byte, error) {
	return []byte(time.Duration(d).String()), nil
}

// UnmarshalText decodes a Go duration string or a number of seconds.
func (d *Duration) UnmarshalText(data []byte) error {
	s := string(data)
	// inf, nan and values past the int64 range fall through to the ParseDuration
	// error rather than converting out of range
	if secs, err := strconv.ParseFloat(s, 64); err == nil {
		if ns := secs * float64(time.Second); math.Abs(ns) < maxDurationNs {
			*d = Duration(ns)
			return nil
		}
	}
	v, err := time.ParseDuration(s)
	if err != nil {
		return err
	}
	*d = Duration(v)
	return nil
}

// UnmarshalJSON decodes a quoted duration string or a bare JSON number of
// seconds. null is a no-op, the encoding/json Unmarshaler convention.
func (d *Duration) UnmarshalJSON(data []byte) error {
	if string(data) == "null" {
		return nil
	}
	if len(data) > 0 && data[0] == '"' {
		var s string
		if err := json.Unmarshal(data, &s); err != nil {
			return err
		}
		data = []byte(s)
	}
	return d.UnmarshalText(data)
}

// maxDurationNs is 2^63 in float form. The exclusive comparison keeps every
// accepted value inside the int64 conversion.
const maxDurationNs = float64(math.MaxInt64)

// stdDur returns the stdlib form of an optional duration. nil stays nil, so the
// unset and explicit zero distinction survives into the transport.
func stdDur(d *Duration) *time.Duration {
	if d == nil {
		return nil
	}
	v := time.Duration(*d)
	return &v
}
