package registry

import (
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/jentfoo/ajent/llm"
	"github.com/jentfoo/ajent/llm/config"
)

// compatPassThrough lists the Compat fields that ride into Capabilities
// verbatim rather than mapping onto a quirk gate. Each still has to be copied
// by applyCompat, but it names no single capability field.
var compatPassThrough = []string{
	"ExtraBody", "ChatTemplateKwargs", "ChatTemplateArgs",
	"OpenRouterRouting", "VercelGatewayRouting",
}

// compatValidValues gives the parse-gated string fields a value the enum lookup
// accepts. Every other string field takes any spelling.
var compatValidValues = map[string]string{
	"ThinkingFormat":     "think-tags",
	"Tokenizer":          "local_estimate",
	"PromptCacheKeyMode": "enabled",
}

// compatAliases lists the Compat fields that are alias spellings of another
// field. canonicalizeCompat consumes them at the registry edge, so applyCompat
// reads only canonical fields and has no within-block precedence to decide.
var compatAliases = []string{
	"SupportsStreamUsage",         // canonical: SupportsUsageInStreaming
	"SupportsThinkingTokenBudget", // canonical: ThinkingTokenBudgetField
}

// TestCompatCoverage walks every Compat field and fails unless applyCompat reads
// it or it is on the explicit pass-through list, so the next field added without
// wiring fails here instead of silently doing nothing.
func TestCompatCoverage(t *testing.T) {
	t.Parallel()

	typ := reflect.TypeOf(config.Compat{})
	for i := range typ.NumField() {
		field := typ.Field(i)
		t.Run(strings.ToLower(field.Name), func(t *testing.T) {
			if slices.Contains(compatPassThrough, field.Name) {
				return // verbatim by design
			}
			var c config.Compat
			setCompatField(&c, field)
			if slices.Contains(compatAliases, field.Name) {
				canonicalizeCompat(&c, func(string) {})
				// the alias must land on a canonical field, so the merged result
				// differs from the bare base once applyCompat runs
				base := llm.Capabilities{Dialect: llm.DialectOpenAICompletions}
				got := applyCompat(base, &c)
				assert.NotEqual(t, base, got, "compat alias %s canonicalises to nothing", field.Name)
				return
			}
			base := llm.Capabilities{Dialect: llm.DialectOpenAICompletions}
			got := applyCompat(base, &c)
			assert.NotEqual(t, base, got, "compat field %s is not consumed by applyCompat", field.Name)
		})
	}

	t.Run("pass_through_fields_exist", func(t *testing.T) {
		for _, name := range compatPassThrough {
			_, ok := typ.FieldByName(name)
			assert.True(t, ok, "stale pass-through entry %q", name)
		}
	})

	t.Run("alias_fields_exist", func(t *testing.T) {
		for _, name := range compatAliases {
			_, ok := typ.FieldByName(name)
			assert.True(t, ok, "stale alias entry %q", name)
		}
	})
}

// setCompatField sets the field named by f to a value applyCompat can observe.
func setCompatField(c *config.Compat, f reflect.StructField) {
	v := reflect.ValueOf(c).Elem().FieldByName(f.Name)
	switch v.Kind() {
	case reflect.Pointer:
		switch v.Type().Elem().Kind() {
		case reflect.Bool:
			b := true
			v.Set(reflect.ValueOf(&b))
		case reflect.String:
			s := compatValidValues[f.Name]
			if s == "" {
				s = "test-value"
			}
			v.Set(reflect.ValueOf(&s))
		case reflect.Float64:
			n := 0.5
			v.Set(reflect.ValueOf(&n))
		default: // *llm.RetainPolicy
			p := llm.RetainAll
			v.Set(reflect.ValueOf(&p))
		}
	case reflect.Slice:
		if v.Type().Elem() == reflect.TypeFor[config.FallbackModel]() {
			v.Set(reflect.ValueOf([]config.FallbackModel{{Model: "fallback-model"}}))
			return
		}
		v.Set(reflect.ValueOf([]string{llm.ThinkOpenTag, llm.ThinkCloseTag}))
	case reflect.Map:
		v.Set(reflect.ValueOf(map[string]json.RawMessage{"k": json.RawMessage(`"v"`)}))
	}
}
