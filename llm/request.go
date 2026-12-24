package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/go-analyze/bulk"
)

// Request is one model call.
type Request struct {
	Model Model
	// System is the system prompt. A RoleSystem message inside Messages is a
	// different slot: Prepare lifts a leading one into System on a dialect that
	// carries the prompt as a top level field (anthropic), while both openai
	// dialects send it as a system/developer message.
	System     BlockList
	Messages   []Message
	Tools      []ToolSchema
	ToolChoice ToolChoice
	// MaxTokens caps output tokens. Zero omits the field where the dialect
	// allows it and falls back to Model.MaxOutput, so a model declaration is
	// the default. Anthropic requires the field: declare maxTokens there.
	MaxTokens   int
	Temperature *float64 // nil uses the provider default
	Reasoning   ReasoningConfig
	Cache       CachePolicy
	SessionID   string // session-affinity headers when supported, prompt_cache_key on openai
	// Headers are per-request additions over the model's headers, merged at send
	// time. Provider headers < model headers < session headers < these, and an
	// adapter-computed header can be overridden too. The map is caller-owned and
	// never mutated.
	Headers map[string]string
	// ExtraBody is a wire escape merged over the model's extra body at build
	// time. It is not prompt content: the estimator and CountTokens leave it out,
	// so counted fields belong in System, Messages or Tools. The map is
	// caller-owned and never mutated.
	ExtraBody map[string]json.RawMessage
	// Retry overrides the transport retry policy for this call. Nil keeps the
	// provider's configured policy. llm/loop pins one attempt on every request it
	// sends, so under the kernel its own Retries is the only ladder.
	Retry *RetryPolicy
}

// ToolSchema is a tool as the model sees it.
type ToolSchema struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Parameters  json.RawMessage `json:"parameters"` // JSON Schema object
	// Deferred marks a load-on-demand tool: its definition is offered with
	// defer_loading and it only takes effect once a result's AddedToolNames
	// loads it. Providers without deferred-tool support ignore the flag.
	Deferred bool `json:"-"`
	// Grammar requests grammar-constrained sampling for this tool's parameters,
	// see ToolGrammar. Nil when unconstrained.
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
//
// Implementations must be safe for concurrent use: Stream may be called from
// multiple goroutines at once.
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
}

// Level is the requested reasoning depth. The standard seven levels let any
// thinkingLevelMap written against them map every entry; the zero is no choice.
type Level uint8

const (
	// LevelUnset is the zero value: the caller chose no depth, so no reasoning
	// directive is sent and the provider's own default applies. Budget is unused
	// under it, as under LevelOff.
	LevelUnset Level = iota
	LevelOff
	LevelMinimal
	LevelLow
	LevelMedium
	LevelHigh
	LevelXHigh
	LevelMax
)

var levelNames = enumNames[Level]{
	LevelUnset:   "default",
	LevelOff:     "off",
	LevelMinimal: "minimal",
	LevelLow:     "low",
	LevelMedium:  "medium",
	LevelHigh:    "high",
	LevelXHigh:   "xhigh",
	LevelMax:     "max",
}

// levelAliases maps wire spellings onto their canonical level, consulted after
// the enum lookup fails. "none" is how openai-shaped request fields spell off.
var levelAliases = map[string]Level{
	"none": LevelOff,
}

// String returns the configuration name of the level.
func (l Level) String() string { return levelNames.name(l) }

// MarshalText encodes the level as its configuration name.
func (l Level) MarshalText() ([]byte, error) { return levelNames.marshalText(l) }

// UnmarshalText decodes the configuration name. "unset" is accepted as the zero
// value's other spelling, matching ParseLevel.
func (l *Level) UnmarshalText(data []byte) error {
	if v, ok := ParseLevel(string(data)); ok {
		*l = v
		return nil
	}
	return fmt.Errorf("llm: unknown reasoning level %q, want one of %s",
		data, strings.Join(levelNames.sorted(), ", "))
}

// ParseLevel returns the level named by s: the canonical names, the wire
// aliases such as openai's "none" for off, and "default" or "unset" for the
// zero. An empty or unknown string reports false, so a stored empty value keeps
// reading as "no choice" to an ok-gated caller.
func ParseLevel(s string) (Level, bool) {
	if strings.EqualFold(s, "unset") { // the zero's other spelling, mirroring ParseRetain
		return LevelUnset, true
	}
	if v, ok := levelNames.lookup(s); ok {
		return v, true
	}
	for name, level := range levelAliases {
		if strings.EqualFold(name, s) {
			return level, true
		}
	}
	var zero Level
	return zero, false // unset: a caller ignoring ok sends no directive at all
}

// allLevels is every reasoning depth in ascending order, the base for filtering.
func allLevels() []Level {
	return []Level{LevelOff, LevelMinimal, LevelLow, LevelMedium, LevelHigh, LevelXHigh, LevelMax}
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
// searching up then down and falling back to the first available. Off and unset
// pass through: effectiveLevel decides whether a model that cannot stop honors off.
func clampLevel(caps Capabilities, l Level) Level {
	if l == LevelOff || l == LevelUnset {
		return l // off stays off, raising it is effectiveLevel's call; unset sends nothing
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
// encoder derives from it, so what is sent agrees everywhere.
func effectiveLevel(caps Capabilities, l Level) Level {
	if l == LevelOff && offSuppressed(caps) {
		return lowestLevel(caps)
	}
	return clampLevel(caps, l)
}

// EffectiveLevel is the wire depth a request carries: ClampLevel, except that
// off on a model that cannot stop resolves to its lowest supported depth.
func EffectiveLevel(m Model, l Level) Level { return effectiveLevel(m.Caps, l) }

// AllLevels is every reasoning depth in ascending order, the standard ladder
// callers map onto vendor spellings.
func AllLevels() []Level { return allLevels() }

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
	// RetainUnset follows the model or flavor default: Capabilities.RetainDefault
	// when one is declared, otherwise RetainWholeTurn.
	RetainUnset RetainPolicy = iota
	// RetainNone strips thinking entirely. Providers that require replay are
	// upgraded to RetainWholeTurn, since the request would otherwise be invalid.
	RetainNone
	// RetainLastTurn keeps thinking on the most recent assistant message.
	RetainLastTurn
	// RetainWholeTurn keeps thinking for the current tool calling turn and
	// strips completed turns. This is the module default.
	RetainWholeTurn
	// RetainAll never strips.
	RetainAll
)

var retainNames = enumNames[RetainPolicy]{
	RetainUnset:     "default",
	RetainNone:      valueNone,
	RetainLastTurn:  "lastTurn",
	RetainWholeTurn: "wholeTurn",
	RetainAll:       "all",
}

// String returns the configuration name of the policy.
func (p RetainPolicy) String() string { return retainNames.name(p) }

// MarshalText encodes the policy as its configuration name.
func (p RetainPolicy) MarshalText() ([]byte, error) { return retainNames.marshalText(p) }

// UnmarshalText decodes the configuration name. "unset" is accepted as the zero
// value's other spelling, matching ParseRetain.
func (p *RetainPolicy) UnmarshalText(data []byte) error {
	if strings.EqualFold(string(data), "unset") {
		*p = RetainUnset
		return nil
	}
	return retainNames.unmarshalText(data, p, "retention policy")
}

// ParseRetain returns the retention policy named by s. "unset" is accepted as
// the zero value's other spelling.
func ParseRetain(s string) (RetainPolicy, bool) {
	if strings.EqualFold(s, "unset") {
		return RetainUnset, true
	}
	return retainNames.lookup(s)
}
