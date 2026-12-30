package llm

import (
	"encoding/json"
	"maps"
	"slices"
	"strings"
)

// defaultReserveFraction is the fraction of a model's window held back for a
// response when no contextReserve configures it.
const defaultReserveFraction = 0.2

// Modality is an input kind a model accepts.
type Modality string

const (
	ModalityText  Modality = "text"
	ModalityImage Modality = "image"
)

// Model is one addressable model on one provider. A value returned by a
// registry read path is an independent copy, so a caller may edit its maps
// without affecting the catalogue. Clone makes one explicitly.
type Model struct {
	Provider string
	ID       string
	Name     string
	Aliases  []string
	// BaseURL is the resolved endpoint serving this model, which may differ from
	// its provider's when the model entry overrides it.
	BaseURL string
	// ContextWindow is the full input window in tokens, 0 when unknown.
	ContextWindow int
	MaxOutput     int
	// ContextReserve is the fraction (or absolute count, >= 1) of the window held
	// back for a response. Values < 1 are fractions of ContextWindow.
	ContextReserve float64
	Input          []Modality
	Caps           Capabilities // adapter facing, harnesses read Features()
	// Headers are model-level header additions over the provider's.
	// Request.Headers is the per-request layer above them.
	Headers map[string]string
}

// Key returns the canonical provider/id identifier.
func (m Model) Key() string { return m.Provider + "/" + m.ID }

// Clone returns a deep copy of m, so a caller can edit its maps and slices
// without affecting the source. Nil maps and slices stay nil, and raw-JSON
// values copy their bytes, so an edit of one cannot reach the other.
func (m Model) Clone() Model {
	m.Aliases = slices.Clone(m.Aliases)
	m.Input = slices.Clone(m.Input)
	m.Headers = maps.Clone(m.Headers)
	c := &m.Caps
	c.Budgets = maps.Clone(c.Budgets)
	c.ExtraBody = CloneRawMap(c.ExtraBody)
	c.ChatTemplateKwargs = CloneRawMap(c.ChatTemplateKwargs)
	c.ChatTemplateArgs = CloneRawMap(c.ChatTemplateArgs)
	c.OpenRouterRouting = slices.Clone(c.OpenRouterRouting)
	c.VercelGatewayRouting = slices.Clone(c.VercelGatewayRouting)
	c.FallbackModels = slices.Clone(c.FallbackModels)
	// the LevelMap values are pointers, so copy the targets to keep an in-place
	// edit local, not just a map insertion
	c.LevelMap = maps.Clone(c.LevelMap)
	for k, v := range c.LevelMap {
		if v == nil {
			continue
		}
		s := *v
		c.LevelMap[k] = &s
	}
	return m
}

// CloneRawMap deep copies a map whose values are raw JSON bytes, so an edit of
// one value's bytes cannot reach the other side. Nil stays nil.
func CloneRawMap(m map[string]json.RawMessage) map[string]json.RawMessage {
	if m == nil {
		return nil
	}
	out := make(map[string]json.RawMessage, len(m))
	for k, v := range m {
		out[k] = slices.Clone(v)
	}
	return out
}

// ShortName is the part of Key after the last slash, falling back to Key when it has none.
func (m Model) ShortName() string {
	if i := strings.LastIndexByte(m.Key(), '/'); i >= 0 && i+1 < len(m.Key()) {
		return m.Key()[i+1:]
	}
	return m.Key()
}

// Display returns the name to show, falling back to the id.
func (m Model) Display() string {
	if m.Name != "" {
		return m.Name
	}
	return m.ID
}

// Features is the consumer-facing summary of a Model: the questions a harness
// asks, answered 1:1 from Capabilities. Adapters read Caps, harnesses read this.
type Features struct {
	Reasoning     bool    // whether the model reasons at all
	Levels        []Level // the reasoning depths it offers, off only when it cannot
	Images        bool    // image input accepted
	ParallelTools bool    // several tool calls in one completion
	ToolChoice    bool    // tool choice can be forced
	Temperature   bool    // temperature can be set
}

// Features returns m's consumer-facing capability summary.
func (m Model) Features() Features { return featuresFor(m.Caps) }

// featuresFor maps Capabilities onto the consumer summary. The one mapping
// layer: the registry stores Caps only, so there is no second copy to keep in
// sync.
func featuresFor(caps Capabilities) Features {
	return Features{
		Reasoning:     caps.Reasoning,
		Levels:        levelsFor(caps),
		Images:        caps.Images,
		ParallelTools: caps.ParallelTools,
		ToolChoice:    caps.ToolChoice,
		Temperature:   caps.Temperature,
	}
}

// Reserve returns the tokens held back from m's window for its response, or 0
// when the window is unknown. A value >= 1 is an absolute count, a value in
// (0,1) a fraction of it, anything else the default fraction. Clamped to at
// most 90% of the window and at least one token.
func (m Model) Reserve() int {
	window := m.ContextWindow
	if window <= 0 {
		return 0
	}
	maxReserve := max(1, window*9/10)
	switch {
	case m.ContextReserve >= 1: // absolute token count, clamped to the cap
		r := int(m.ContextReserve)
		if r > maxReserve {
			r = maxReserve
		}
		return r
	default:
		fraction := defaultReserveFraction
		if m.ContextReserve > 0 && m.ContextReserve < 1 { // fraction of the window
			fraction = m.ContextReserve
		}
		r := int(float64(window) * fraction)
		return min(max(r, 1), maxReserve)
	}
}
