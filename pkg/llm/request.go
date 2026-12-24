package llm

import (
	"context"
	"encoding/json"
	"slices"

	"github.com/go-analyze/bulk"
	"github.com/jentfoo/ajent/pkg/config"
)

// Request is one model call.
type Request struct {
	Model       Model
	System      BlockList
	Messages    []Message
	Tools       []ToolSchema
	ToolChoice  ToolChoice
	MaxTokens   int
	Temperature *float64 // nil uses the provider default
	Reasoning   ReasoningConfig
	Cache       CachePolicy
	SessionID   string // session-affinity headers when supported, prompt_cache_key on openai
}

// ToolSchema is a tool as the model sees it.
type ToolSchema struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Parameters  json.RawMessage `json:"parameters"` // JSON Schema object
	// Deferred marks a load-on-demand tool, declared by the tool's own Schema.
	// Its definition is offered with defer_loading and it only takes effect once
	// a result's AddedToolNames loads it. Providers without deferred-tool
	// support ignore the flag.
	Deferred bool `json:"-"`
	// Grammar requests grammar-constrained output on openai responses, declared
	// by the tool's own Schema. Empty when unused.
	Grammar *ToolGrammar `json:"-"`
}

// ToolGrammar is a custom grammar for one tool's constrained sampling. Only the
// openai responses dialect emits it, as a type "custom" tool format.
type ToolGrammar struct {
	Syntax     string // lark or regex
	Definition string
}

// ToolChoice constrains which tool the model may call.
type ToolChoice struct {
	Mode ToolChoiceMode
	Name string // ToolChoiceSpecific only
}

// ToolChoiceMode is how tool selection is constrained.
type ToolChoiceMode uint8

const (
	ToolChoiceAuto ToolChoiceMode = iota
	ToolChoiceNone
	ToolChoiceRequired
	ToolChoiceSpecific
)

// CachePolicy asks the adapter to apply provider prompt caching: cache_control
// breakpoints where the dialect supports them (anthropic), prompt_cache_key
// routing affinity where it does not (openai, with SessionID set). Providers
// without caching support ignore it.
type CachePolicy struct {
	Enabled bool
	// KeepLast is how many trailing message boundaries get a breakpoint beyond
	// the system prompt and tool definitions. Anthropic allows four breakpoints
	// in total, so the useful range is 0 to 2.
	KeepLast int
}

// Provider is one vendor endpoint. Capabilities are carried per model on
// Model.Caps rather than per provider, since quirks vary by model.
type Provider interface {
	Name() string
	Stream(ctx context.Context, req Request) (Stream, error)
}

// Counter is implemented by providers with a token counting endpoint. Callers
// type assert for it rather than switching on Capabilities.Tokenizer.
type Counter interface {
	CountTokens(ctx context.Context, req Request) (int, error)
}

// ReasoningConfig is what the user chose, before provider translation. It also
// round-trips through JSON as a session setting_change value.
type ReasoningConfig struct {
	Level  Level        `json:"level"`
	Budget int          `json:"budget,omitempty"` // explicit token budget, overrides Level when positive
	Retain RetainPolicy `json:"retain,omitempty"`
	Hide   bool         `json:"hide,omitzero"` // true hides thinking from the UI, shown by default
}

// Level is the requested reasoning depth. The standard seven levels let any
// thinkingLevelMap written against them map every entry.
type Level uint8

const (
	LevelOff Level = iota
	LevelMinimal
	LevelLow
	LevelMedium
	LevelHigh
	LevelXHigh
	LevelMax
)

var levelNames = enumNames[Level]{
	LevelOff:     "off",
	LevelMinimal: "minimal",
	LevelLow:     "low",
	LevelMedium:  "medium",
	LevelHigh:    "high",
	LevelXHigh:   "xhigh",
	LevelMax:     "max",
}

// String returns the configuration name of the level.
func (l Level) String() string { return levelNames.name(l) }

// MarshalText encodes the level as its configuration name.
func (l Level) MarshalText() ([]byte, error) { return levelNames.marshalText(l) }

// UnmarshalText decodes the configuration name.
func (l *Level) UnmarshalText(data []byte) error {
	return levelNames.unmarshalText(data, l, "reasoning level")
}

// ParseLevel returns the level named by s.
func ParseLevel(s string) (Level, bool) { return levelNames.lookup(s) }

// allLevels is every reasoning depth in ascending order, the base for filtering.
func allLevels() []Level {
	return []Level{LevelOff, LevelMinimal, LevelLow, LevelMedium, LevelHigh, LevelXHigh, LevelMax}
}

// levelValue maps a non-off level onto the provider's effort value. An absent map
// key sends the level name itself, and an explicit null reports unsupported.
func levelValue(caps Capabilities, l Level) (string, bool) {
	if v, ok := caps.LevelMap[l]; ok {
		if v == nil {
			return "", false
		}
		return *v, true
	}
	return l.String(), true
}

// offValue maps the off level onto a provider value. An absent key uses def,
// while an explicit null reports that thinking cannot be turned off.
func offValue(caps Capabilities, def string) (string, bool) {
	if v, ok := caps.LevelMap[LevelOff]; ok {
		if v == nil {
			return "", false
		}
		return *v, true
	}
	return def, def != ""
}

// offSuppressed reports a model that declares it cannot stop thinking. The compat
// provider's runtime latch writes the same declaration after an endpoint refuses
// a disabled request, so one predicate serves both sources.
func offSuppressed(caps Capabilities) bool {
	v, ok := caps.LevelMap[LevelOff]
	return ok && v == nil
}

// levelsFor returns the reasoning depths a model offers: only LevelOff when it
// cannot reason, otherwise every level without a null entry where xhigh and max
// are opt-in via an explicit non-null map entry.
func levelsFor(caps Capabilities) []Level {
	if !caps.Reasoning {
		return []Level{LevelOff}
	}
	return bulk.SliceFilterInPlace(func(l Level) bool {
		v, ok := caps.LevelMap[l]
		switch {
		case ok && v == nil:
			return false // an explicit null removes the level
		case (l == LevelXHigh || l == LevelMax) && !ok:
			return false // xhigh and max are opt-in
		default:
			return true
		}
	}, allLevels())
}

// clampLevel snaps a requested reasoning depth to the nearest supported one,
// searching up then down and falling back to the first available. Off stays off
// here, and effectiveLevel decides whether a model that cannot stop honors it.
func clampLevel(caps Capabilities, l Level) Level {
	if l == LevelOff {
		return LevelOff // requesting off stays off, raising it is effectiveLevel's call
	}
	supported := levelsFor(caps)
	idx, found := slices.BinarySearch(supported, l)
	if found {
		return supported[idx]
	}
	if idx < len(supported) { // next higher level
		return supported[idx]
	}
	// highest below the request. Off is always in levelsFor when reasoning,
	// so this only fires for a non-reasoning model clamped by mistake.
	for i := len(supported) - 1; i >= 0; i-- {
		if supported[i] != LevelOff {
			return supported[i]
		}
	}
	return LevelOff
}

// LevelsFor returns the reasoning depths m offers, for menus and completion.
func LevelsFor(m Model) []Level { return levelsFor(m.Caps) }

// lowestLevel returns the shallowest depth above off a model supports, or off
// when it offers none.
func lowestLevel(caps Capabilities) Level {
	supported := levelsFor(caps)
	if i := slices.IndexFunc(supported, func(l Level) bool { return l != LevelOff }); i >= 0 {
		return supported[i]
	}
	return LevelOff
}

// effectiveLevel is the depth a request carries: clampLevel, except that off on a
// model that cannot disable reasoning resolves to its lowest supported depth, so
// the wire never claims thinking is off where the endpoint mandates it. Every
// encoder and reasoningOn derive from it, so what is sent agrees everywhere.
func effectiveLevel(caps Capabilities, l Level) Level {
	if l == LevelOff && offSuppressed(caps) {
		return lowestLevel(caps)
	}
	return clampLevel(caps, l)
}

// reasoningOn reports whether a requested level resolves to reasoning enabled on
// the wire, so off counts as on for a model that cannot disable it.
func reasoningOn(caps Capabilities, l Level) bool {
	return caps.Reasoning && effectiveLevel(caps, l) != LevelOff
}

// ClampLevel snaps a requested level onto one m actually supports. Off stays off:
// the request carries what the user chose, and the provider translates it.
func ClampLevel(m Model, l Level) Level { return clampLevel(m.Caps, l) }

// MaxOutputFor clamps an output cap to the tokens left in the window after input
// and reserve. The model's own cap stands when the window is unknown. Otherwise a
// missing cap uses the available window, and the result is at least one token.
func MaxOutputFor(m Model, inputTokens int) int {
	if m.ContextWindow <= 0 {
		return m.MaxOutput // window unknown: the model cap stands
	}
	out := m.MaxOutput
	if out <= 0 {
		out = max(1, m.ContextWindow-inputTokens)
	}
	available := m.ContextWindow - inputTokens - m.Reserve()
	return max(1, min(out, available))
}

// RetainPolicy is how much thinking survives into later requests. It applies at
// request build time only, and the transcript always keeps everything.
type RetainPolicy uint8

const (
	// RetainNone strips thinking entirely. Providers that require replay are
	// upgraded to RetainWholeTurn, since the request would otherwise be invalid.
	RetainNone RetainPolicy = iota
	// RetainLastTurn keeps thinking on the most recent assistant message.
	RetainLastTurn
	// RetainWholeTurn keeps thinking for the current tool calling turn and
	// strips completed turns. This is the configured default.
	RetainWholeTurn
	// RetainAll never strips.
	RetainAll
)

var retainNames = enumNames[RetainPolicy]{
	RetainNone:      valueNone,
	RetainLastTurn:  "lastTurn",
	RetainWholeTurn: "wholeTurn",
	RetainAll:       "all",
}

// String returns the configuration name of the policy.
func (p RetainPolicy) String() string { return retainNames.name(p) }

// MarshalText encodes the policy as its configuration name.
func (p RetainPolicy) MarshalText() ([]byte, error) { return retainNames.marshalText(p) }

// UnmarshalText decodes the configuration name.
func (p *RetainPolicy) UnmarshalText(data []byte) error {
	return retainNames.unmarshalText(data, p, "retention policy")
}

// ParseRetain returns the retention policy named by s.
func ParseRetain(s string) (RetainPolicy, bool) { return retainNames.lookup(s) }

// ReasoningFrom resolves a config reasoning block against m, falling back to
// the compiled-in defaults when a name is absent or unparsable. An absent
// retention policy takes the flavor's RetainDefault when one is declared.
func ReasoningFrom(r config.Reasoning, m Model) ReasoningConfig {
	lvl := LevelMedium
	if l, ok := ParseLevel(r.Level); ok && r.Level != "" {
		lvl = ClampLevel(m, l)
	}
	retain := RetainWholeTurn
	if p, ok := ParseRetain(r.Retain); ok && r.Retain != "" {
		retain = p
	} else if m.Caps.RetainDefault != RetainNone {
		retain = m.Caps.RetainDefault
	}
	return ReasoningConfig{Level: lvl, Retain: retain, Hide: r.Hide, Budget: r.Budget}
}
