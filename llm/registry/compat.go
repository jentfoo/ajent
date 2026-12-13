package registry

import (
	"fmt"
	"reflect"
	"slices"
	"strings"

	"github.com/jentfoo/ajent/llm"
	"github.com/jentfoo/ajent/llm/config"
)

// compatWarnings reports configuration that will not behave as authored for the
// dialect d: an unknown thinkingFormat value, alias spellings set twice in one
// block, any set field whose dialect tag excludes d, a maxTokensField other
// than the fallback selector under responses and, on completions, a
// chatTemplateArgs map no baseten format will read. think is the thinking
// format resolved as far as configuration decides it. It returns nil when
// nothing is wrong with o.
func compatWarnings(o *config.Compat, d llm.Dialect, think llm.ThinkingFormat) []string {
	if o == nil {
		return nil
	}
	t := reflect.TypeOf(*o)
	v := reflect.ValueOf(*o)
	out := compatAliasWarnings(o)
	if o.ThinkingFormat != nil {
		if _, ok := llm.ParseThinkingFormat(*o.ThinkingFormat); !ok {
			out = append(out, fmt.Sprintf("compat thinkingFormat %q is not supported, the provider default is used", *o.ThinkingFormat))
		}
	}
	// under responses only max_completion_tokens does anything (see usesCompatBody),
	// so any other value warns although the tag allows the dialect
	if o.MaxTokensField != nil && d == llm.DialectOpenAIResponses && *o.MaxTokensField != llm.FieldMaxCompletion {
		out = append(out, fmt.Sprintf(
			`compat field "maxTokensField" is ignored by dialect openai-responses unless set to %q`, llm.FieldMaxCompletion))
	}
	// baseten is the only thinking format that reads chat_template_args, so a map
	// set against any other resolved format drops without effect. Other dialects
	// report the field through its dialect tag above.
	if o.ChatTemplateArgs != nil && d == llm.DialectOpenAICompletions && think != llm.ThinkingBaseten {
		out = append(out, `compat field "chatTemplateArgs" is ignored unless thinkingFormat is baseten`)
	}
	for i := range t.NumField() {
		f := t.Field(i)
		dialects, hasTag := f.Tag.Lookup("dialect")
		if !hasTag || !compatFieldSet(v, i) {
			continue
		}
		allowed := strings.Split(dialects, ",")
		jsonName, _, _ := strings.Cut(f.Tag.Get("json"), ",") // a field's json name for the warning
		if d == llm.DialectUnset || !slices.Contains(allowed, d.String()) {
			out = append(out, fmt.Sprintf("compat field %q is ignored by dialect %s", jsonName, d))
		}
	}
	return out
}

// mergeCompat layers every set field of over onto base into a new block. A nil
// argument on either side returns the other unchanged. Alias pairs are promoted
// then collapsed, so the merged block carries one spelling per quirk and
// applyCompat's within-block precedence never re-decides which layer won.
func mergeCompat(base, over *config.Compat) *config.Compat {
	if over == nil {
		return base
	} else if base == nil {
		return over
	}
	local := *over
	promoteCompatAliases(&local) // a copy, the caller's block stays untouched
	out := *base
	dst := reflect.ValueOf(&out).Elem()
	src := reflect.ValueOf(local)
	for i := range src.NumField() {
		if compatFieldSet(src, i) {
			dst.Field(i).Set(src.Field(i))
		}
	}
	collapseCompatAliases(&out)
	return &out
}

// promoteCompatAliases moves an alias without its canonical partner onto the
// canonical field, so a later layer's write lands whichever spelling it used.
func promoteCompatAliases(c *config.Compat) {
	if c.SupportsStreamUsage != nil && c.SupportsUsageInStreaming == nil {
		c.SupportsUsageInStreaming = c.SupportsStreamUsage
	}
	if c.SupportsThinkingTokenBudget != nil && c.ThinkingTokenBudgetField == nil {
		// the boolean alias maps to the vLLM field name, false clears it
		field := ""
		if *c.SupportsThinkingTokenBudget {
			field = llm.FieldThinkingTokenBudget
		}
		c.ThinkingTokenBudgetField = &field
	}
}

// collapseCompatAliases promotes any remaining alias value, then drops the alias
// fields, leaving one canonical spelling per pair.
func collapseCompatAliases(c *config.Compat) {
	promoteCompatAliases(c)
	c.SupportsStreamUsage = nil
	c.SupportsThinkingTokenBudget = nil
}

// compatAliasWarnings names a block setting both spellings of one aliased
// quirk, which the canonical spelling wins. mergeCompat collapses the pair, so
// blocks it merges are reported by collapsedAliasWarnings instead.
func compatAliasWarnings(o *config.Compat) []string {
	if o == nil {
		return nil
	}
	var out []string
	if o.SupportsStreamUsage != nil && o.SupportsUsageInStreaming != nil {
		out = append(out, "compat sets both supportsUsageInStreaming and supportsStreamUsage; supportsUsageInStreaming wins")
	}
	if o.SupportsThinkingTokenBudget != nil && o.ThinkingTokenBudgetField != nil {
		out = append(out, "compat sets both thinkingTokenBudgetField and supportsThinkingTokenBudget; thinkingTokenBudgetField wins")
	}
	return out
}

// compatFieldSet reports whether the struct field at i was set in configuration.
func compatFieldSet(v reflect.Value, i int) bool {
	switch fv := v.Field(i); fv.Kind() {
	case reflect.Pointer:
		return !fv.IsNil()
	default:
		return !fv.IsZero()
	}
}

// addAdmits reports whether an undeclared discovered entry joins a declared list.
func addAdmits(add config.DiscoverAdd, m config.ModelConfig) bool {
	switch add {
	case config.DiscoverAddAll:
		return true
	case config.DiscoverAddLoaded:
		return m.Loaded
	default:
		return false
	}
}
