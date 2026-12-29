package command

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/jentfoo/ajent/llm"
	"github.com/jentfoo/ajent/pkg/config"
	"github.com/jentfoo/ajent/pkg/tui"
)

// settingsRow is one /settings menu entry: its display, and the editor that
// changes it. edit returns the config keys/values a change persists so the save
// prompt can copy them to a file layer.
//
// unavailable reports why the row cannot be edited right now, or "" when it can.
// An unavailable row renders grayed out and its editor explains itself if entered.
type settingsRow struct {
	name   string
	render func(c Console) (label, detail string)
	edit   func(ctx context.Context, c Console) ([]settingChange, error)

	unavailable func(c Console) string
}

// settingChange is one config key/value an editor produced for persistence.
type settingChange struct {
	key   string
	value any
}

// settingsCommand shows or edits configuration. No section opens the full menu.
// A section name jumps straight to that row's editor.
func settingsCommand(ctx context.Context, arg string, c Console) error {
	return runSettings(ctx, c, strings.TrimSpace(arg))
}

// settingsCompletion offers section names for /settings <section>.
func settingsCompletion(c Console) func(prefix string) []string {
	return func(prefix string) []string {
		out := make([]string, 0, len(allRows()))
		for _, r := range allRows() {
			out = append(out, r.name)
		}
		return filterPrefix(out, prefix)
	}
}

// runSettings drives the menu loop. A section jumps to one row then returns.
// An empty section reopens after every edit until cancelled.
func runSettings(ctx context.Context, c Console, section string) error {
	if section != "" {
		rows := allRows()
		for i := range rows {
			r := &rows[i]
			if strings.EqualFold(r.name, section) || (section == "reasoning" && r.name == "Reasoning") {
				return editRow(ctx, c, r)
			}
		}
		c.Notify("no settings section "+section+"; try /settings", levelWarn)
		return nil
	}

	var last int
	for {
		rows := allRows()
		items := make([]tui.PickItem, len(rows))
		for i := range rows {
			label, detail := rows[i].render(c)
			it := tui.PickItem{Label: label, Detail: detail}
			if reason := rows[i].disabledReason(c); reason != "" {
				it.Disabled = true
				it.Detail += " (" + reason + ")"
			}
			items[i] = it
		}
		picked, err := c.Pick(ctx, "Settings", items,
			tui.PickOptions{Initial: last})
		if err != nil {
			return nil // cancelled
		}
		err = editRow(ctx, c, &rows[picked])
		if errorsIsCancelled(err) {
			continue // Esc leaves the row, reopening the menu on it
		} else if err != nil {
			c.Notify("settings: "+err.Error(), levelWarn)
		}
		last = picked
	}
}

// editRow runs one editor and offers to persist its change.
func editRow(ctx context.Context, c Console, r *settingsRow) error {
	changes, err := r.edit(ctx, c)
	if err != nil || len(changes) == 0 {
		return err // nothing changed or a row with no persistent key
	}
	savePrompt(ctx, c, changes...)
	return nil
}

// disabledReason reports why a row cannot be edited right now, "" when it can.
func (r *settingsRow) disabledReason(c Console) string {
	if r.unavailable == nil {
		return ""
	}
	return r.unavailable(c)
}

// savePrompt asks where a just-applied session override should persist. The
// editor already SetSession. This only copies to a file layer when chosen.
func savePrompt(ctx context.Context, c Console, changes ...settingChange) {
	idx, err := c.Select(ctx, "Save change",
		[]tui.Option{
			{Label: "this session only"},
			{Label: "save to user config"},
			{Label: "save to project config"},
		})
	if err != nil || idx == 0 {
		return // Esc or Enter on the default keeps it for this session
	}
	var layer string
	switch idx {
	case 1:
		layer = "user"
	case 2:
		layer = "project"
	default:
		return
	}
	keys := make([]string, len(changes))
	for i, ch := range changes {
		if serr := c.SaveSetting(layer, ch.key, ch.value); serr != nil {
			c.Notify("could not save "+ch.key+": "+serr.Error(), levelWarn)
			return
		}
		keys[i] = ch.key
	}
	c.Notify(fmt.Sprintf("%s saved to %s config", strings.Join(keys, ", "), layer), levelInfo)
}

// enumRow builds a row editing a string key from a fixed set of values.
func enumRow(name, key string, values []string) settingsRow {
	edit := func(ctx context.Context, c Console) ([]settingChange, error) {
		opts := make([]tui.Option, len(values))
		current, _, _ := c.Settings().Explain(key)
		var cur string
		_ = json.Unmarshal(current, &cur)
		for i, v := range values {
			marker := "  "
			if v == cur {
				marker = "* "
			}
			opts[i] = tui.Option{Label: marker + v}
		}
		idx, err := c.Select(ctx, name, opts)
		if err != nil {
			return nil, err
		}
		sel := values[idx]
		_ = c.SetSessionSetting(key, sel)
		return []settingChange{{key: key, value: sel}}, nil
	}
	return settingsRow{name: name,
		render: func(c Console) (string, string) { return name, detailOrDefault(c, key) },
		edit:   edit}
}

// intRow builds a row editing an integer key within [min,max]. The edit reads
// the current value, prompts for a replacement and validates before persisting,
// so it fits numeric fields that enumRow's string storage cannot unmarshal into.
func intRow(name, key string, min, max int) settingsRow {
	edit := func(ctx context.Context, c Console) ([]settingChange, error) {
		current, _, _ := c.Settings().Explain(key)
		var cur int
		_ = json.Unmarshal(current, &cur)
		in, err := c.Input(ctx, name, strconv.Itoa(cur))
		if err != nil {
			return nil, err
		}
		n, perr := strconv.Atoi(strings.TrimSpace(in))
		if perr != nil || n < min || n > max {
			c.Notify(fmt.Sprintf("%s must be between %d and %d", name, min, max), levelWarn)
			return nil, nil
		}
		_ = c.SetSessionSetting(key, n)
		return []settingChange{{key: key, value: n}}, nil
	}
	return settingsRow{name: name,
		render: func(c Console) (string, string) { return name, detailOrDefault(c, key) },
		edit:   edit}
}

// floatRow builds a row editing a fractional key within [min,max], the numeric
// counterpart of intRow for settings stored as a fraction.
func floatRow(name, key string, min, max float64) settingsRow {
	edit := func(ctx context.Context, c Console) ([]settingChange, error) {
		current, _, _ := c.Settings().Explain(key)
		var cur float64
		_ = json.Unmarshal(current, &cur)
		in, err := c.Input(ctx, name, strconv.FormatFloat(cur, 'g', -1, 64))
		if err != nil {
			return nil, err
		}
		f, perr := strconv.ParseFloat(strings.TrimSpace(in), 64)
		if perr != nil || math.IsNaN(f) || math.IsInf(f, 0) || f < min || f > max {
			c.Notify(fmt.Sprintf("%s must be between %g and %g", name, min, max), levelWarn)
			return nil, nil
		}
		_ = c.SetSessionSetting(key, f)
		return []settingChange{{key: key, value: f}}, nil
	}
	return settingsRow{name: name,
		render: func(c Console) (string, string) { return name, detailOrDefault(c, key) },
		edit:   edit}
}

// roleModelRow builds a row editing a role model key (sub-agent, classifier)
// through the picker, whose leading row returns the role to the session model.
func roleModelRow(name, key string) settingsRow {
	edit := func(ctx context.Context, c Console) ([]settingChange, error) {
		raw, _, _ := c.Settings().Explain(key)
		var cur string
		_ = json.Unmarshal(raw, &cur)
		pick, err := pickRoleModel(ctx, c, name, cur)
		if err != nil {
			return nil, err
		}
		_ = c.SetSessionSetting(key, pick)
		return []settingChange{{key: key, value: pick}}, nil
	}
	return settingsRow{name: name,
		render: func(c Console) (string, string) { return name, roleModelDetail(c, key) },
		edit:   edit}
}

// roleModelDetail renders a role model row: the configured key, or the session
// model an empty or "default" key resolves to.
func roleModelDetail(c Console, key string) string {
	raw, src, ok := c.Settings().Explain(key)
	var cur string
	_ = json.Unmarshal(raw, &cur)
	if ok && !config.ModelInherits(cur) {
		return fmt.Sprintf("%s  (%s)", cur, orDefault(src))
	}
	return "session: " + c.Models().Active().Key() + "  (" + orDefault(src) + ")"
}

// allRows returns the settings menu in display order.
func allRows() []settingsRow {
	rows := []settingsRow{
		{name: labelModel, render: rowModel, edit: editModel},
		{name: "Reasoning", render: detailRow("Reasoning", "reasoning.level"), edit: editReasoning,
			unavailable: reasoningUnavailable},
		{name: "Reasoning retention", render: rowRetention, edit: editRetention},
		{name: "Show thinking", render: detailRow("Show thinking", "reasoning.hide"), edit: editThinking},
		{name: "Tools", render: rowTools, edit: editTools},
		{name: "Auto-compaction", render: rowCompaction, edit: editCompaction},
		intRow("Compaction verbatim steps", "compaction.minSteps", 1, 8),
		floatRow("Compaction verbatim size", "compaction.verbatimFraction", 0.01, 0.5),
		enumRow("Permissions mode", "permissions.mode", permissionModes),
		roleModelRow("Permission classifier model", "permissions.classifierModel"),
		roleModelRow("Sub-agent model", "subagent.model"),
		intRow("Sub-agent concurrency", "subagent.maxConcurrent", 1, 64),
		intRow("Sub-agent step limit", "subagent.maxSteps", 0, 10000),
		{name: "Block images", render: detailRow("Block images", "images.block"), edit: editImagesBlock},
		themeRow(),
		{name: "Tool limits",
			render: func(_ Console) (string, string) { return "Tool limits", "edit per-tool output bounds" },
			edit:   func(ctx context.Context, c Console) ([]settingChange, error) { return editLimits(ctx, c) }},
		{name: "Reset overrides", render: rowOverrides, edit: editOverrides,
			unavailable: noOverrides},
	}
	return rows
}

// rowOverrides summarizes how many keys the session layer holds.
func rowOverrides(c Console) (string, string) {
	keys := c.Settings().SessionOverrides()
	return "Reset overrides", fmt.Sprintf("%d this session", len(keys))
}

// noOverrides reports why nothing can be reset right now.
func noOverrides(c Console) string {
	if len(c.Settings().SessionOverrides()) == 0 {
		return "no session overrides"
	}
	return ""
}

// editOverrides offers every key the session layer holds, one pick per reset,
// plus an all-keys entry. A removal has nothing to persist, so no change is
// returned and the save prompt never opens; the menu loop reopens on return.
func editOverrides(ctx context.Context, c Console) ([]settingChange, error) {
	keys := c.Settings().SessionOverrides()
	items := make([]tui.PickItem, 0, len(keys)+1)
	items = append(items, tui.PickItem{Label: "all overrides", Detail: fmt.Sprintf("%d keys", len(keys))})
	for _, k := range keys {
		items = append(items, tui.PickItem{Label: k})
	}
	picked, err := c.Pick(ctx, "Reset which override?", items, tui.PickOptions{})
	if err != nil {
		return nil, err
	}
	reset := func(k string) {
		if err := c.ResetSessionSetting(k); err != nil {
			c.Notify("could not reset "+k+": "+err.Error(), levelWarn)
			return
		}
		c.Notify("reset "+k, levelInfo)
	}
	if picked == 0 {
		for _, k := range keys {
			reset(k)
		}
		return nil, nil
	}
	reset(keys[picked-1])
	return nil, nil
}

// detail renders a key's stored value and its source layer. The bool reports
// whether the key had a value to show.
func detail(c Console, key string) (string, bool) {
	v, src, ok := c.Settings().Explain(key)
	if !ok || len(v) == 0 {
		return "", false
	}
	var out any
	_ = json.Unmarshal(v, &out)
	s := fmt.Sprintf("%v", out)
	switch s {
	case "true":
		s = "on"
	case "false":
		s = "off"
	}
	return fmt.Sprintf("%s  (%s)", s, orDefault(src)), true
}

func rowModel(c Console) (string, string) {
	d, ok := detail(c, keyModel)
	if !ok {
		return labelModel, c.Models().Active().Key() + "  (session)"
	}
	return labelModel, d
}

// detailRow renders the setting's stored value under a fixed label.
func detailRow(label, key string) func(Console) (string, string) {
	return func(c Console) (string, string) { return label, detailOrDefault(c, key) }
}

// rowRetention renders the resolved policy, since the flavor default lives in
// caps and never surfaces in a config layer.
func rowRetention(c Console) (string, string) {
	return "Reasoning retention", c.Reasoning().Retain.String()
}

// reasoningUnavailable reports why the Reasoning level cannot be edited: a model
// that offers fewer than two levels has no choice to make, so the row is grayed.
func reasoningUnavailable(c Console) string {
	switch n := len(c.Models().Active().Features().Levels); n {
	case 0:
		return "no options available"
	case 1:
		return "only one level for this model"
	}
	return ""
}

// editImagesBlock flips the image-reading gate. SetSessionSetting both records
// the override and, through the console's hook, re-applies it live.
func editImagesBlock(ctx context.Context, c Console) ([]settingChange, error) {
	on, err := c.Confirm(ctx, "Prevent image blocks from reaching providers?")
	if err != nil {
		return nil, err
	}
	_ = c.SetSessionSetting("images.block", on)
	return []settingChange{{key: "images.block", value: on}}, nil
}

func rowTools(c Console) (string, string) {
	n := len(c.Settings().Settings().Tools.Enabled)
	var total int
	if tr := c.Tools(); tr != nil {
		total = len(tr.All())
	}
	return "Tools", fmt.Sprintf("%d of %d enabled  (session)", n, total)
}

func rowCompaction(c Console) (string, string) {
	auto, asrc, _ := c.Settings().Explain("compaction.auto")
	pct, _, _ := c.Settings().Explain("compaction.threshold")
	var f float64
	_ = json.Unmarshal(pct, &f)
	thr := fmt.Sprintf("%g tokens", f) // an absolute token count when >= 1
	if f < 1 {
		thr = fmt.Sprintf("%.0f%%", f*100)
	}
	return "Auto-compaction",
		fmt.Sprintf("%s, %s  (%s)", onOffStr(jsonBool(auto)), thr, orDefault(asrc))
}

// editModel applies a pick through the model picker without persisting.
// The save-to-layer choice is offered by editRow's prompt. An unchanged key
// records nothing, matching /model's no-op rule for the already-active model.
func editModel(ctx context.Context, c Console) ([]settingChange, error) {
	m, changed, err := applyModel(ctx, "", c)
	if err != nil || !changed {
		return nil, err
	}
	key := m.Key()
	_ = c.SetSessionSetting(keyModel, key)
	return []settingChange{{key: keyModel, value: key}}, nil
}

// editReasoning delegates to the reasoning picker. A cancelled pick, a model
// with fewer than two levels and re-picking the active level all change
// nothing, so no override is recorded for them. reasoningCommand owns the
// leaf, so nothing is recorded here.
func editReasoning(ctx context.Context, c Console) ([]settingChange, error) {
	before := c.Reasoning().Level
	if err := reasoningCommand(ctx, "", c); err != nil {
		return nil, err
	}
	level := c.Reasoning().Level
	if level == before {
		return nil, nil // nothing picked: no override to record
	}
	return []settingChange{{key: "reasoning.level", value: level.String()}}, nil
}

// setReasoningField rebuilds the live reasoning config with one field
// changed, every other field preserved from the current state. The dialog
// editors and the socket apply share it, so neither can drop a field the
// other kept.
func setReasoningField(c Console, mod func(rc *llm.ReasoningConfig)) {
	rc := c.Reasoning()
	mod(&rc)
	c.SetReasoning(rc)
}

// editRetention lets the user pick a reasoning retention policy.
func editRetention(ctx context.Context, c Console) ([]settingChange, error) {
	current := llm.RetainWholeTurn
	if p, ok := llm.ParseRetain(c.Reasoning().Retain.String()); ok {
		current = p
	}
	opts := make([]tui.Option, len(retainPolicies))
	for i, p := range retainPolicies {
		marker := "  "
		if p == current.String() {
			marker = "* "
		}
		opts[i] = tui.Option{Label: marker + p}
	}
	idx, err := c.Select(ctx, "Reasoning retention", opts)
	if err != nil {
		return nil, err
	}
	retain, ok := llm.ParseRetain(retainPolicies[idx])
	if !ok {
		return nil, fmt.Errorf("unknown policy %q", retainPolicies[idx])
	}
	setReasoningField(c, func(rc *llm.ReasoningConfig) { rc.Retain = retain })
	// a text leaf survives even when the policy is "none" (zero value).
	_ = c.SetSessionSetting("reasoning.retain", retain.String())
	return []settingChange{{key: "reasoning.retain", value: retain.String()}}, nil
}

// editThinking flips whether thinking streams to the UI.
func editThinking(ctx context.Context, c Console) ([]settingChange, error) {
	on, err := c.Confirm(ctx, "Stream thinking to the UI?")
	if err != nil {
		return nil, err
	}
	c.SetThinkingHidden(!on)
	_ = c.SetSessionSetting("reasoning.hide", !on)
	return []settingChange{{key: "reasoning.hide", value: !on}}, nil
}

// editTools delegates to the tools picker. A cancelled pick, an empty widen-only
// selection and a re-pick of the same set all change nothing, so no override is
// recorded for them.
func editTools(ctx context.Context, c Console) ([]settingChange, error) {
	before := toolNames(c)
	if err := toolsCommand(ctx, "", c); err != nil {
		return nil, err
	}
	names := toolNames(c)
	if slices.Equal(names, before) {
		return nil, nil // nothing picked: no override to record
	}
	_ = c.SetSessionSetting("tools.enabled", names)
	return []settingChange{{key: "tools.enabled", value: names}}, nil
}

// editCompaction toggles auto-compaction and sets its threshold. The input is
// gathered and validated before anything applies: valid values are a fraction in
// (0,1) of the window or an absolute token count >= 1. Anything else aborts the
// whole edit with no session settings recorded.
func editCompaction(ctx context.Context, c Console) ([]settingChange, error) {
	on, err := c.Confirm(ctx, "Enable automatic compaction?")
	if err != nil {
		return nil, err
	}

	threshold := 0.8
	pct, _, _ := c.Settings().Explain("compaction.threshold")
	_ = json.Unmarshal(pct, &threshold)

	if on {
		in, ierr := c.Input(ctx, "Threshold (fraction of window or absolute tokens)", fmt.Sprintf("%g", threshold))
		if ierr != nil {
			return nil, ierr
		}
		// enter on the placeholder keeps the current threshold;
		// anything else must be a positive number
		if in != "" {
			f, perr := strconv.ParseFloat(strings.TrimSpace(in), 64)
			if perr != nil || math.IsNaN(f) || math.IsInf(f, 0) || f <= 0 {
				c.Notify("threshold must be a number greater than zero", levelWarn)
				return nil, nil // abort the whole edit before any setting changes apply
			}
			threshold = f
		}
	}

	_ = c.SetSessionSetting("compaction.auto", on)
	changes := []settingChange{{key: "compaction.auto", value: on}}
	if on {
		// persist the threshold alongside the toggle so a save keeps both.
		_ = c.SetSessionSetting("compaction.threshold", threshold)
		changes = append(changes, settingChange{key: "compaction.threshold", value: threshold})
	}
	return changes, nil
}

// editLimits opens a sub-pick over flattened tool limit dimensions.
func editLimits(ctx context.Context, c Console) ([]settingChange, error) {
	dims := []struct{ key, label string }{
		{"tools.limits.bash.lines", "bash lines"},
		{"tools.limits.bash.bytes", "bash bytes"},
		{"tools.limits.read.lines", "read lines"},
		{"tools.limits.read.bytes", "read bytes"},
	}
	items := make([]tui.PickItem, len(dims))
	for i, d := range dims {
		v, _, _ := c.Settings().Explain(d.key)
		var n int
		_ = json.Unmarshal(v, &n)
		items[i] = tui.PickItem{Label: d.label, Detail: strconv.Itoa(n)}
	}
	picked, err := c.Pick(ctx, "Tool limits", items, tui.PickOptions{})
	if err != nil {
		return nil, err
	}
	in, ierr := c.Input(ctx, dims[picked].label, "")
	if ierr != nil {
		return nil, ierr
	}
	n, perr := strconv.Atoi(strings.TrimSpace(in))
	if perr != nil || n <= 0 {
		c.Notify("limit must be a positive integer", levelWarn)
		return nil, nil
	}
	key := dims[picked].key
	_ = c.SetSessionSetting(key, n)
	return []settingChange{{key: key, value: n}}, nil
}

// toolNames returns the currently enabled tool names in order.
func toolNames(c Console) []string {
	if c.Tools() == nil {
		return nil
	}
	return slices.Clone(c.Tools().Names())
}

// detailOrDefault renders a key's value and source, or "(default)" when unset.
func detailOrDefault(c Console, key string) string {
	d, ok := detail(c, key)
	if !ok {
		return "(default)"
	}
	return d
}

func orDefault(src string) string {
	if src == "" {
		return sourceDefault
	}
	return src
}

// onOffStr renders a boolean the way the settings rows read.
func onOffStr(b bool) string {
	if b {
		return "on"
	}
	return "off"
}

// jsonBool decodes a raw JSON boolean.
func jsonBool(raw json.RawMessage) bool {
	var b bool
	_ = json.Unmarshal(raw, &b)
	return b
}

// errorsIsCancelled reports a cancelled interaction.
func errorsIsCancelled(err error) bool { return errors.Is(err, tui.ErrCancelled) }
