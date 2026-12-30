package command

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/go-analyze/bulk"

	"github.com/jentfoo/ajent/llm"
	"github.com/jentfoo/ajent/pkg/config"
	"github.com/jentfoo/ajent/pkg/strutil"
	"github.com/jentfoo/ajent/pkg/tui"
)

// modelCommand resolves arg by name, or opens the picker when empty, and
// persists the choice to the user layer so a fresh start keeps it. The registry
// stays the single source of truth. Console.SetModel reflects the selection in
// the status line, agent state and session record, queued behind a running turn.
func modelCommand(ctx context.Context, arg string, c Console) error {
	m, changed, err := applyModel(ctx, arg, c)
	if err != nil || !changed {
		return err
	}
	if serr := c.SaveSetting("user", keyModel, m.Key()); serr != nil {
		c.Notify("could not save model: "+serr.Error(), levelWarn)
	}
	return nil
}

// errNoModels reports an empty registry to a picker caller.
var errNoModels = errors.New("no models configured; add some to ~/.ajent/" + config.ModelsFileName)

// applyModel resolves arg by name, or opens the picker when empty, and applies
// it via Console.SetModel. It returns the picked model and whether it differs
// from the previously active one, so callers persist what the user chose even
// when the switch is queued behind a running turn.
func applyModel(ctx context.Context, arg string, c Console) (llm.Model, bool, error) {
	if len(c.Models().Models()) == 0 {
		c.Notify(errNoModels.Error(), levelWarn)
		return llm.Model{}, false, nil
	}
	var m llm.Model
	var err error
	prev := c.Models().Active().Key()
	if arg != "" {
		target, rerr := c.Models().Resolve(arg)
		if rerr != nil {
			// explain why the name did not select a model
			var ambiguous *llm.ErrAmbiguousModel
			if errors.As(rerr, &ambiguous) {
				c.Notify(arg+" matches "+strings.Join(ambiguous.Candidates, ", "), levelWarn)
			} else {
				c.Notify("no model matches "+arg, levelWarn)
			}
			return llm.Model{}, false, nil
		}
		m = target
	} else {
		// pre-select the active model so an empty /model shows where it sits.
		// SetModel announces the change below, so skip the picker's own summary line.
		m, err = PickModel(ctx, c, labelModel, prev,
			tui.PickOptions{Silent: true})
		if err != nil {
			return llm.Model{}, false, err // cancelled or failed
		}
	}
	c.SetModel(m)
	return m, m.Key() != prev, nil
}

// modelItems renders registry models as picker rows.
func modelItems(models []llm.Model) []tui.PickItem {
	items := make([]tui.PickItem, len(models))
	for i, mod := range models {
		items[i] = tui.PickItem{
			Label:  mod.Key(),
			Detail: modelDetail(mod),
			Terms:  bulk.SlicePrepend(mod.Name, mod.Aliases),
		}
	}
	return items
}

// PickModel opens the model picker under title and returns the chosen model
// without touching the session. Callers apply it. current pre-selects a row by
// key (empty for none). opts tune the pick, e.g. Silent when the caller will
// announce the change itself. It reports tui.ErrCancelled when dismissed.
func PickModel(ctx context.Context, c Console, title, current string, opts tui.PickOptions) (llm.Model, error) {
	models := c.Models().Models()
	var m llm.Model
	if len(models) == 0 {
		return m, errNoModels
	}
	var initial int
	if current != "" { // pre-select the current model so the picker shows where it sits
		initial = max(slices.IndexFunc(models, func(mod llm.Model) bool { return mod.Key() == current }), 0)
	}
	opts.Placeholder = filterPlaceholder // keep the default filter hint unless overridden
	if opts.Initial == 0 {
		opts.Initial = initial
	}
	picked, err := c.Pick(ctx, title, modelItems(models), opts)
	if err != nil {
		return m, err
	}
	return models[picked], nil
}

// inheritModelLabel labels the picker row that resets a role model to the
// session model.
const inheritModelLabel = "Session model (default)"

// pickRoleModel opens the picker over the session model and every registry
// model, returning the chosen key, "" for the session model. current
// pre-selects a row by key, empty or "default" the session row.
func pickRoleModel(ctx context.Context, c Console, title, current string) (string, error) {
	models := c.Models().Models()
	if len(models) == 0 {
		return "", errNoModels
	}
	inherit := tui.PickItem{Label: inheritModelLabel, Terms: []string{"default", "inherit"}}
	items := bulk.SlicePrepend(inherit, modelItems(models))
	var initial int
	if !config.ModelInherits(current) { // a key the registry no longer lists lands on the session row
		initial = slices.IndexFunc(models, func(mod llm.Model) bool { return mod.Key() == current }) + 1
	}
	picked, err := c.Pick(ctx, title, items, tui.PickOptions{Initial: initial, Placeholder: filterPlaceholder})
	if err != nil {
		return "", err
	}
	if picked == 0 {
		return "", nil
	}
	return models[picked-1].Key(), nil
}

// modelCompletion returns model keys and aliases for /model argument completion.
func modelCompletion(c Console) func(prefix string) []string {
	return func(prefix string) []string {
		models := c.Models().Models()
		out := make([]string, 0, len(models)*2)
		for _, m := range models {
			out = append(out, m.Key())
			out = append(out, m.Aliases...)
		}
		return filterPrefix(out, prefix)
	}
}

// modelDetail is the dim trailing text on a picker row.
func modelDetail(m llm.Model) string {
	parts := []string{m.Display()}
	if m.ContextWindow > 0 {
		parts = append(parts, strutil.FormatTokens(m.ContextWindow))
	}
	if m.Caps.Reasoning {
		parts = append(parts, "reasoning")
	}
	return strings.Join(parts, " · ")
}

// reasoningCommand sets the session reasoning level. With no argument it reports
// the current choice. With a level it sets it and persists through the console.
func reasoningCommand(ctx context.Context, arg string, c Console) error {
	active := c.Models().Active()
	supported := active.Features().Levels
	var lvl llm.Level

	if strings.TrimSpace(arg) == "" {
		// no picker when there is nothing to choose: report instead of opening an
		// empty or one-option list, so the setting reads as locked.
		if len(supported) == 0 {
			c.Notify("no reasoning options available", levelWarn)
			return nil
		}
		if len(supported) == 1 {
			c.Notify("only "+levelsList(supported)+" available for this model", levelWarn)
			return nil
		}
		items := make([]tui.PickItem, len(supported))
		current := c.Reasoning().Level
		for i, l := range supported {
			name := l.String()
			marker := "  "
			if current == l {
				marker = "* "
			}
			items[i] = tui.PickItem{Label: marker + name, Terms: []string{name}}
		}
		picked, err := c.Pick(ctx, "Reasoning", items,
			tui.PickOptions{Placeholder: filterPlaceholder})
		if err != nil {
			return nil // cancelled
		}
		lvl = supported[picked]
	} else {
		var ok bool
		lvl, ok = llm.ParseLevel(arg)
		// "default" parses OK to the llm zero, not an ajent level.
		// Without this guard it would fall into the clamp below
		// and store LevelUnset verbatim
		if !ok || lvl == llm.LevelUnset {
			c.Notify("unknown reasoning level "+arg+"; use "+levelsList(supported), levelWarn)
			return nil
		}
		// never store a level the encoder will silently drop: snap to what is sent
		if !slices.Contains(supported, lvl) {
			c.Notify(lvl.String()+" unsupported for this model; using "+llm.ClampLevel(active, lvl).String(),
				levelWarn)
			lvl = llm.ClampLevel(active, lvl)
		}
	}

	before := c.Reasoning().Level
	setReasoningField(c, func(rc *llm.ReasoningConfig) { rc.Level = lvl })
	if lvl != before {
		// the pick owns the leaf, the sink persists nothing
		_ = c.SetSessionSetting("reasoning.level", lvl.String())
	}
	return nil
}

// levelsList joins level names for a supported-level notice.
func levelsList(levels []llm.Level) string {
	var sb strings.Builder
	for i, l := range levels {
		if i > 0 {
			sb.WriteRune('|')
		}
		sb.WriteString(l.String())
	}
	return sb.String()
}
