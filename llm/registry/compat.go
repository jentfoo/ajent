package registry

import (
	"fmt"
	"reflect"
	"slices"
	"strings"

	"github.com/go-analyze/bulk"

	"github.com/jentfoo/ajent/llm"
	"github.com/jentfoo/ajent/llm/config"
)

// compatWarnings reports configuration that will not behave as authored for
// the dialect d: an unknown thinkingFormat or promptCacheKeyMode value, a
// fallback list over the API cap or holding an entry without a model, any
// set field whose dialect tag excludes d, a maxTokensField other than
// max_completion_tokens under responses and, on completions, a
// chatTemplateArgs map no baseten format will read. think is the thinking
// format resolved as far as configuration decides it. It returns nil when
// nothing is wrong with o. Alias spellings never reach it: canonicalFile
// rewrites them at the registry edge.
func compatWarnings(o *config.Compat, d llm.Dialect, think llm.ThinkingFormat) []string {
	if o == nil {
		return nil
	}
	t := reflect.TypeOf(*o)
	v := reflect.ValueOf(*o)
	var out []string
	if o.ThinkingFormat != nil {
		if _, ok := llm.ParseThinkingFormat(*o.ThinkingFormat); !ok {
			out = append(out, fmt.Sprintf("compat thinkingFormat %q is not supported, the provider default is used", *o.ThinkingFormat))
		}
	}
	if o.PromptCacheKeyMode != nil {
		if _, ok := llm.ParsePromptCacheKeyMode(*o.PromptCacheKeyMode); !ok {
			out = append(out, fmt.Sprintf("compat promptCacheKeyMode %q is not supported, auto is used", *o.PromptCacheKeyMode))
		}
	}
	// only named targets reach the wire, so the cap counts those
	named := bulk.SliceFilter(func(f config.FallbackModel) bool { return f.Model != "" }, o.AllowedFallbackModels)
	if len(named) > llm.MaxFallbackModels {
		out = append(out, fmt.Sprintf("compat allowedFallbackModels lists %d models, anthropic accepts %d and the rest are not sent",
			len(named), llm.MaxFallbackModels))
	}
	if len(named) < len(o.AllowedFallbackModels) {
		out = append(out, "compat allowedFallbackModels has an entry without a model, which is skipped")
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

// midConvoNeedsWarnings names the knobs o turns on that need
// supportsMidConvoSystemMessages. Call it on a model's merged block, so a
// provider-level setting satisfies a model-level knob.
func midConvoNeedsWarnings(o *config.Compat) []string {
	if o == nil || orBool(false, o.SupportsMidConvoSystemMessages) {
		return nil
	}
	var out []string
	for _, knob := range []struct {
		name string
		set  *bool
	}{
		{"supportsMidConvoEffort", o.SupportsMidConvoEffort},
		{"supportsMidConvoToolChanges", o.SupportsMidConvoToolChanges},
	} {
		if orBool(false, knob.set) {
			out = append(out, fmt.Sprintf("compat %s needs supportsMidConvoSystemMessages, which the model does not set", knob.name))
		}
	}
	return out
}

// mergeCompat layers every set field of over onto base into a new block. A nil
// argument on either side returns the other unchanged. Blocks reach it
// canonical: canonicalFile collapsed the alias spellings at the registry edge,
// so the merge is a plain field-by-field overlay.
func mergeCompat(base, over *config.Compat) *config.Compat {
	if over == nil {
		return base
	} else if base == nil {
		return over
	}
	out := *base
	dst := reflect.ValueOf(&out).Elem()
	src := reflect.ValueOf(*over)
	for i := range src.NumField() {
		if compatFieldSet(src, i) {
			dst.Field(i).Set(src.Field(i))
		}
	}
	return &out
}

// canonicalFile returns a deep copy of f with every compat alias spelling
// rewritten onto its canonical field, beside a warning per block that set
// both. It runs where a models file enters the registry, so no later layer
// ever sees an alias. The caller's file is never written through: harnesses
// marshal it back to disk and a silent rewrite would change their file.
func canonicalFile(f config.File) (config.File, []Warning) {
	out := f
	out.Providers = make(map[string]config.ProviderConfig, len(f.Providers))
	var warnings []Warning
	names := bulk.MapKeysSlice(f.Providers)
	slices.Sort(names) // deterministic warning order regardless of map iteration
	for _, name := range names {
		cfg := f.Providers[name].Clone()
		cfg.Compat = canonicalScope(cfg.Compat, name, "", &warnings)
		for i := range cfg.Models {
			cfg.Models[i].Compat = canonicalScope(cfg.Models[i].Compat, name, cfg.Models[i].ID, &warnings)
		}
		ids := bulk.MapKeysSlice(cfg.ModelOverrides)
		slices.Sort(ids) // deterministic warning order regardless of map iteration
		for _, id := range ids {
			ov := cfg.ModelOverrides[id]
			ov.Compat = canonicalScope(ov.Compat, name, id, &warnings)
			cfg.ModelOverrides[id] = ov
		}
		out.Providers[name] = cfg
	}
	return out, warnings
}

// canonicalCache applies the same canonicalisation to cached discovery
// entries, which enter beside the file and merge into its declared blocks.
func canonicalCache(cache map[string]config.CacheEntry) (map[string]config.CacheEntry, []Warning) {
	if cache == nil {
		return nil, nil
	}
	out := make(map[string]config.CacheEntry, len(cache))
	var warnings []Warning
	names := bulk.MapKeysSlice(cache)
	slices.Sort(names) // deterministic warning order regardless of map iteration
	for _, name := range names {
		e := cache[name]
		models := make([]config.ModelConfig, len(e.Models))
		for i, m := range e.Models {
			models[i] = m.Clone()
			models[i].Compat = canonicalScope(models[i].Compat, name, models[i].ID, &warnings)
		}
		e.Models = models
		out[name] = e
	}
	return out, warnings
}

// canonicalScope canonicalises one compat block in place, which the caller
// cloned, scoping every conflict warning to the provider and model the block
// configures.
func canonicalScope(c *config.Compat, provider, model string, warnings *[]Warning) *config.Compat {
	if c == nil {
		return nil
	}
	canonicalizeCompat(c, func(msg string) {
		scope := "provider " + provider
		if model != "" {
			scope = "provider " + provider + " model " + model
		}
		*warnings = append(*warnings, Warning{Kind: WarningCompat, Provider: provider, Model: model,
			Message: scope + ": " + msg})
	})
	return c
}

// canonicalizeCompat rewrites every alias spelling onto its canonical field,
// warning when a block set both. A new alias pair is one block here. c is a
// copy: the caller's compat block is never written through.
func canonicalizeCompat(c *config.Compat, warn func(msg string)) {
	if c.SupportsStreamUsage != nil && c.SupportsUsageInStreaming != nil {
		warn("compat sets both supportsUsageInStreaming and supportsStreamUsage; supportsUsageInStreaming wins")
	}
	if c.SupportsStreamUsage != nil && c.SupportsUsageInStreaming == nil {
		c.SupportsUsageInStreaming = c.SupportsStreamUsage
	}
	c.SupportsStreamUsage = nil

	if c.SupportsThinkingTokenBudget != nil && c.ThinkingTokenBudgetField != nil {
		warn("compat sets both thinkingTokenBudgetField and supportsThinkingTokenBudget; thinkingTokenBudgetField wins")
	}
	if c.SupportsThinkingTokenBudget != nil && c.ThinkingTokenBudgetField == nil {
		// the boolean alias maps to the vLLM field name, false clears it
		var field string
		if *c.SupportsThinkingTokenBudget {
			field = llm.FieldThinkingTokenBudget
		}
		c.ThinkingTokenBudgetField = &field
	}
	c.SupportsThinkingTokenBudget = nil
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
