// Package tokens estimates the token count of llm content and calibrates those
// estimates against the counts providers report.
//
// # What the estimator counts
//
// EstimateFor and EstimateRequest run llm.Prepare before counting, so the
// estimate covers the request shape the provider will receive, after image
// downgrade, thinking retention and orphan repair, not the raw stored bytes.
// The remaining Estimate* helpers size raw text, blocks and messages directly.
//
// # The ratio heuristic
//
// Each Kind carries its own bytes-per-token ratio: ASCII divides by the ratio,
// each non-ASCII rune counts one token. This is a heuristic, not a tokenizer.
// When a provider exposes a counting endpoint its client implements
// llm.Counter; prefer it for an exact count over any estimate here.
//
// # Calibration
//
// Calibrator turns (predicted, reported) prompt pairs into a per-model
// multiplier applied at read time. It is safe for concurrent use and shares
// naturally between parent and child ledgers of a session. Snapshot and
// Restore move its factors across runs; keys are llm Model.Key() strings.
// The SDK does no file I/O.
package tokens
