package llm

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func ptr[T any](v T) *T { return &v }

func TestModelShortName(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		m    Model
		want string
	}{
		{"provider_and_id", Model{Provider: "openai", ID: "gpt-4o"}, "gpt-4o"},
		{"id_with_slash", Model{Provider: "anthropic", ID: "claude/sonnet"}, "sonnet"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, tc.m.ShortName())
		})
	}
}

func TestReserve(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		m    Model
		want int
	}{
		{"default_fraction", Model{ContextWindow: 200000}, 40000},
		{"absolute_count_unclamped", Model{ContextWindow: 50000, ContextReserve: 30000}, 30000},
		{"fraction_override", Model{ContextWindow: 60000, ContextReserve: 0.25}, 15000},
		{"out_of_range_clamps_to_ninety", Model{ContextWindow: 40000, ContextReserve: 99999}, 36000},
		{"tiny_window_default_min_one", Model{ContextWindow: 3}, 1}, // fraction rounds to zero -> floor of one
		{"tiny_window_fraction_min_one", Model{ContextWindow: 5, ContextReserve: 0.2}, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, tc.m.Reserve())
		})
	}

	t.Run("zero_window_no_reserve", func(t *testing.T) {
		assert.Zero(t, Model{}.Reserve())
	})
}

func TestModelFeatures(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		caps Capabilities
		want Features
	}{
		{"images_parallel_tools", Capabilities{Images: true, ParallelTools: true},
			Features{Images: true, ParallelTools: true, Levels: []Level{LevelOff}}},
		{"tool_choice_temperature", Capabilities{ToolChoice: true, Temperature: true},
			Features{ToolChoice: true, Temperature: true, Levels: []Level{LevelOff}}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			m := Model{Caps: tc.caps}
			assert.Equal(t, tc.want, m.Features())
		})
	}
}

// fullModel carries a value in every map, slice and pointer Clone must copy.
func fullModel() Model {
	return Model{
		Provider: "p", ID: "m1", Name: "M1",
		Aliases:       []string{"one", "two"},
		Input:         []Modality{ModalityText, ModalityImage},
		ContextWindow: 200000,
		Headers:       map[string]string{"X-Model": "m1"},
		Caps: Capabilities{
			Budgets:              map[Level]int{LevelHigh: 16384},
			LevelMap:             map[Level]*string{LevelHigh: ptr("high")},
			ExtraBody:            map[string]json.RawMessage{"k": json.RawMessage(`1`)},
			ChatTemplateKwargs:   map[string]json.RawMessage{"enable_thinking": json.RawMessage(`true`)},
			ChatTemplateArgs:     map[string]json.RawMessage{"arg": json.RawMessage(`"x"`)},
			OpenRouterRouting:    json.RawMessage(`{"only":["a"]}`),
			VercelGatewayRouting: json.RawMessage(`{"order":["b"]}`),
			FallbackModels:       []string{"m2"},
		},
	}
}

func TestModelClone(t *testing.T) {
	t.Parallel()

	t.Run("nil_maps_and_slices_stay_nil", func(t *testing.T) {
		c := Model{Provider: "p", ID: "m1"}.Clone()

		assert.Nil(t, c.Aliases)
		assert.Nil(t, c.Input)
		assert.Nil(t, c.Headers)
		assert.Nil(t, c.Caps.Budgets)
		assert.Nil(t, c.Caps.LevelMap)
		assert.Nil(t, c.Caps.ExtraBody)
		assert.Nil(t, c.Caps.ChatTemplateKwargs)
		assert.Nil(t, c.Caps.ChatTemplateArgs)
		assert.Nil(t, c.Caps.OpenRouterRouting)
		assert.Nil(t, c.Caps.VercelGatewayRouting)
		assert.Nil(t, c.Caps.FallbackModels)
	})

	t.Run("maps_and_slices_are_independent", func(t *testing.T) {
		m := fullModel()
		c := m.Clone()

		c.Aliases[0] = "edited"
		c.Input[0] = ModalityImage
		c.Headers["X-Model"] = "edited"
		c.Caps.Budgets[LevelHigh] = 1
		*c.Caps.LevelMap[LevelHigh] = "edited"
		c.Caps.ExtraBody["k"] = json.RawMessage(`2`)
		c.Caps.ChatTemplateKwargs["enable_thinking"] = json.RawMessage(`false`)
		c.Caps.ChatTemplateArgs["arg"] = json.RawMessage(`"y"`)
		c.Caps.OpenRouterRouting[0] = '[' // a byte-level edit stays local too
		c.Caps.VercelGatewayRouting[0] = '['
		c.Caps.FallbackModels[0] = "edited"

		want := fullModel()
		assert.Equal(t, "one", want.Aliases[0])
		assert.Equal(t, ModalityText, want.Input[0])
		assert.Equal(t, "m1", want.Headers["X-Model"])
		assert.Equal(t, 16384, want.Caps.Budgets[LevelHigh])
		assert.Equal(t, "high", *want.Caps.LevelMap[LevelHigh])
		assert.JSONEq(t, `1`, string(want.Caps.ExtraBody["k"]))
		assert.JSONEq(t, `true`, string(want.Caps.ChatTemplateKwargs["enable_thinking"]))
		assert.Equal(t, `"x"`, string(want.Caps.ChatTemplateArgs["arg"]))
		assert.Equal(t, want.Caps.OpenRouterRouting, m.Caps.OpenRouterRouting)
		assert.Equal(t, want.Caps.VercelGatewayRouting, m.Caps.VercelGatewayRouting)
		assert.Equal(t, want.Caps.FallbackModels, m.Caps.FallbackModels)
	})

	t.Run("clone_of_clone_is_stable", func(t *testing.T) {
		assert.Equal(t, fullModel(), fullModel().Clone().Clone())
	})

	t.Run("raw_map_bytes_are_copied", func(t *testing.T) {
		m := Model{Caps: Capabilities{
			ExtraBody:          map[string]json.RawMessage{"eb": json.RawMessage(`[1,2]`)},
			ChatTemplateKwargs: map[string]json.RawMessage{"k": json.RawMessage(`{"a":1}`)},
		}}
		c := m.Clone()
		c.Caps.ExtraBody["eb"][0] = 'x'
		c.Caps.ChatTemplateKwargs["k"][0] = 'x'
		assert.JSONEq(t, `[1,2]`, string(m.Caps.ExtraBody["eb"]))
		assert.JSONEq(t, `{"a":1}`, string(m.Caps.ChatTemplateKwargs["k"]))
	})
}

// TestModelCloneCoversReferenceFields pins Clone against structural drift. A
// new map, slice or pointer field on Model or Capabilities fails here until
// the fixture populates it and Clone copies it.
func TestModelCloneCoversReferenceFields(t *testing.T) {
	t.Parallel()

	src := fullModel()
	dst := src.Clone()

	var check func(path string, a, b reflect.Value)
	check = func(path string, a, b reflect.Value) {
		switch a.Kind() {
		case reflect.Struct:
			for i := 0; i < a.NumField(); i++ {
				check(path+"."+a.Type().Field(i).Name, a.Field(i), b.Field(i))
			}
		case reflect.Pointer:
			require.False(t, a.IsNil(), path+": populate the fixture")
			assert.NotEqual(t, a.Pointer(), b.Pointer(), path)
		case reflect.Map:
			require.Positive(t, a.Len(), path+": populate the fixture")
			assert.NotEqual(t, a.Pointer(), b.Pointer(), path)
			for _, k := range a.MapKeys() { // pointer-valued entries need their own targets
				if v := a.MapIndex(k); v.Kind() == reflect.Pointer {
					check(path, v, b.MapIndex(k))
				}
			}
		case reflect.Slice:
			require.Positive(t, a.Len(), path+": populate the fixture")
			assert.NotEqual(t, a.Pointer(), b.Pointer(), path)
		}
	}
	check("Model", reflect.ValueOf(src), reflect.ValueOf(dst))
}
