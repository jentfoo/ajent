package tui

import (
	"context"
	"slices"
	"strconv"
	"strings"

	"github.com/go-analyze/bulk"
	"github.com/rivo/uniseg"
)

const (
	selectMarker   = "> "
	selectIndent   = "  "
	interactionCap = 9 // number keys select directly up to this many options
	pickerChrome   = 2 // rows a Pick renders above its list: header and filter echo
)

// Option is one choice in a Select.
type Option struct {
	Label  string
	Detail string
}

// ItemMark colors an optional leading Tag on a picker row so roles read at a
// glance. Zero means no colored tag.
type ItemMark int

const (
	MarkNone      ItemMark = iota
	MarkUser               // "user" tag (rewind tree)
	MarkAssistant          // "agent" tag (rewind tree)
	MarkTool               // "tool" / "compact" tag (rewind tree)
)

// PickItem is one row of a filterable list.
type PickItem struct {
	Label    string   // primary text
	Detail   string   // dim trailing text
	Terms    []string // extra strings the filter matches, not displayed
	Group    string   // source label, a dim header is emitted when it changes
	Tag      string   // optional short role word rendered colored before Label
	Mark     ItemMark // colors Tag, MarkNone leaves Tag uncolored and opts out of shading
	Off      bool     // off the active branch (rewind tree): the whole row renders faint
	Disabled bool     // cannot be chosen now: the whole row stays gray, even under the cursor
	Copy     string   // clipboard payload for ctrl+x, empty opts the row out
}

// PickOptions tunes a Pick.
type PickOptions struct {
	Placeholder string
	Initial     int    // index selected when the list opens
	Filter      string // initial filter text
	Silent      bool   // skip committing the one-line selection summary to history
}

// MultiPickOptions tunes a MultiPick.
type MultiPickOptions struct {
	Placeholder string
	Initial     []int  // indexes selected when the list opens
	Filter      string // initial filter text
	Pinned      []int  // indexes kept on top, never filtered and outside the item count
}

// SelectContext is Select, abandoned when ctx ends.
func (u *UI) SelectContext(ctx context.Context, prompt string, options []Option) (int, error) {
	if len(options) == 0 {
		return 0, ErrCancelled
	}
	s := &selectState{prompt: prompt, options: options}
	if err := u.run(ctx, s); err != nil {
		return 0, err
	}
	return s.cursor, nil
}

// ConfirmContext is Confirm, abandoned when ctx ends.
func (u *UI) ConfirmContext(ctx context.Context, prompt string) (bool, error) {
	i, err := u.SelectContext(ctx, prompt, []Option{{Label: "Yes"}, {Label: "No"}})
	return i == 0, err
}

// InputContext is Input, abandoned when ctx ends.
func (u *UI) InputContext(ctx context.Context, label, placeholder string) (string, error) {
	return u.input(ctx, &inputState{label: label, placeholder: placeholder})
}

// InputSecretContext is Input for credentials, abandoned when ctx ends: bullets
// stand in for the typed text on screen and in the summary line.
func (u *UI) InputSecretContext(ctx context.Context, label, placeholder string) (string, error) {
	return u.input(ctx, &inputState{label: label, placeholder: placeholder, secret: true})
}

// input runs one text prompt to completion and returns its value.
func (u *UI) input(ctx context.Context, s *inputState) (string, error) {
	if err := u.run(ctx, s); err != nil {
		return "", err
	}
	return s.value, nil
}

// PickContext is Pick, abandoned when ctx ends.
func (u *UI) PickContext(ctx context.Context, prompt string, items []PickItem, opts PickOptions) (int, error) {
	if len(items) == 0 {
		return 0, ErrCancelled
	}
	s := &pickState{prompt: prompt, items: items, filter: opts.Filter, placeholder: opts.Placeholder, silent: opts.Silent}
	s.refilter()
	if i := slices.Index(s.matches, opts.Initial); i >= 0 {
		s.cursor = i
	}
	if err := u.run(ctx, s); err != nil {
		return 0, err
	}
	return s.chosen, nil
}

// MultiPickContext is MultiPick, abandoned when ctx ends.
func (u *UI) MultiPickContext(ctx context.Context, prompt string, items []PickItem, opts MultiPickOptions) ([]int, error) {
	if len(items) == 0 {
		return nil, ErrCancelled
	}
	s := &multiPickState{prompt: prompt, items: items, filter: opts.Filter, placeholder: opts.Placeholder, selected: make(map[int]struct{}, len(items)), pinned: bulk.SliceToSet(opts.Pinned)}
	for _, i := range opts.Initial {
		s.selected[i] = struct{}{}
	}
	s.refilter()
	if err := u.run(ctx, s); err != nil {
		return nil, err
	}
	return s.chosen, nil
}

// selectState is a fixed list of options with a moving cursor.
type selectState struct {
	prompt  string
	options []Option
	cursor  int
}

func (s *selectState) rows(t Theme, width, maxRows int) ([]string, int, int) {
	list := listSection(t, s.cursor, len(s.options), maxRows-1, func(i int) string {
		return listRow(t, i == s.cursor, "", s.options[i].Label, s.options[i].Detail, width)
	})
	rows := make([]string, 0, len(list)+1)
	rows = append(rows, t.Accent.Wrap(s.prompt))
	return append(rows, list...), 0, 0
}

func (s *selectState) key(k key) (bool, error) {
	switch k.typ {
	case keyUp:
		s.cursor = wrapIndex(s.cursor-1, len(s.options))
	case keyDown:
		s.cursor = wrapIndex(s.cursor+1, len(s.options))
	case keyEnter:
		return true, nil
	case keyEscape, keyInterrupt:
		return true, ErrCancelled
	case keyRune:
		if n, err := strconv.Atoi(k.text); err == nil && n >= 1 && n <= min(len(s.options), interactionCap) {
			s.cursor = n - 1
			return true, nil
		}
	}
	return false, nil
}

func (s *selectState) summary(t Theme) string {
	return t.Dim.Wrap(noticeMarker + " " + s.prompt + " " + s.options[s.cursor].Label)
}

// inputState is a single line text prompt.
type inputState struct {
	label       string
	placeholder string
	value       string
	secret      bool // bullets replace the typed text everywhere it echoes
}

// secretMask stands in for one grapheme cluster of a secret, matching
// backspace's granularity so deletion never desyncs the echo.
const secretMask = "•"

// echo returns what the user sees of the current value.
func (s *inputState) echo() string {
	if !s.secret {
		return s.value
	}
	return strings.Repeat(secretMask, uniseg.GraphemeClusterCount(s.value))
}

func (s *inputState) rows(t Theme, width, _ int) ([]string, int, int) {
	echo := s.echo()
	line := t.Accent.Wrap(s.label+" ") + filterEcho(t, echo, s.placeholder)
	return []string{truncateDisplay(line, width)}, 0,
		displayWidth(t.Accent.Wrap(s.label+" ")) + displayWidth(echo)
}

func (s *inputState) key(k key) (bool, error) {
	switch k.typ {
	case keyRune, keyPaste:
		s.value += flatInput(k.text)
	case keyBackspace:
		s.value = trimLastCluster(s.value)
	case keyKillLine:
		s.value = ""
	case keyEnter:
		return true, nil
	case keyEscape, keyInterrupt:
		return true, ErrCancelled
	}
	return false, nil
}

func (s *inputState) summary(t Theme) string {
	return t.Dim.Wrap(noticeMarker + " " + s.label + " " + s.echo())
}

// pickState is a list narrowed by a live filter.
type pickState struct {
	prompt      string
	placeholder string
	items       []PickItem
	filter      string
	matches     []int // indexes into items, best first
	cursor      int   // index into matches
	chosen      int   // index into items
	silent      bool  // do not commit the selection summary to history
}

// refilter recomputes the match set, keeping the order stable for equal scores.
func (s *pickState) refilter() {
	s.matches = refilterMatches(s.items, s.filter)
	s.cursor = 0
}

// refilterMatches returns item indexes matching filter, best first, listing
// fuzzy hits only when nothing carries filter verbatim. The order is kept stable
// for equal scores so a list does not jump around.
func refilterMatches(items []PickItem, filter string) (matches []int) {
	type scored struct {
		index int
		score int
	}
	var verbatim, fuzzy []scored
	for i, it := range items {
		if score, ok := bestScore(it, filter, verbatimScore); ok {
			verbatim = append(verbatim, scored{index: i, score: score})
		} else if score, ok := bestScore(it, filter, matchScore); ok {
			fuzzy = append(fuzzy, scored{index: i, score: score})
		}
	}
	hits := verbatim
	if len(hits) == 0 {
		hits = fuzzy
	}
	slices.SortStableFunc(hits, func(a, b scored) int { return b.score - a.score })

	matches = make([]int, len(hits))
	for i, h := range hits {
		matches[i] = h.index
	}
	return matches
}

// bestScore returns the best score across an item's matchable strings.
func bestScore(it PickItem, filter string, score func(text, query string) (int, bool)) (int, bool) {
	var best int
	var found bool
	for _, field := range append([]string{it.Label, it.Detail, it.Tag}, it.Terms...) {
		if s, ok := score(field, filter); ok && (!found || s > best) {
			best, found = s, true
		}
	}
	return best, found
}

func (s *pickState) rows(t Theme, width, maxRows int) ([]string, int, int) {
	header := t.Accent.Wrap(s.prompt) + t.Dim.Wrap("  "+strconv.Itoa(len(s.matches))+
		" of "+strconv.Itoa(len(s.items)))
	filterRow := t.User.Wrap(userMarker) + filterEcho(t, s.filter, s.placeholder)
	lay := pickLayout{tagCol: tagColumn(s.items), marked: hasMarks(s.items)}
	list := listSection(t, s.cursor, len(s.matches), maxRows-pickerChrome, func(i int) string {
		return pickItemRow(t, s.items[s.matches[i]], i == s.cursor, width, lay)
	})
	return append([]string{header, filterRow}, list...), 1,
		displayWidth(t.User.Wrap(userMarker)) + displayWidth(s.filter)
}

func (s *pickState) key(k key) (bool, error) {
	switch k.typ {
	case keyUp:
		s.cursor = wrapIndex(s.cursor-1, len(s.matches))
	case keyDown:
		s.cursor = wrapIndex(s.cursor+1, len(s.matches))
	case keyPageUp:
		s.cursor = max(0, s.cursor-pickPage)
	case keyPageDown:
		s.cursor = min(max(len(s.matches)-1, 0), s.cursor+pickPage)
	case keyEnter:
		if len(s.matches) == 0 {
			return false, nil
		}
		s.chosen = s.matches[s.cursor]
		return true, nil
	case keyEscape, keyInterrupt:
		return true, ErrCancelled
	default:
		applyFilterKey(k, &s.filter, s.refilter)
	}
	return false, nil
}

func (s *pickState) summary(t Theme) string {
	if len(s.items) == 0 || s.silent {
		return ""
	}
	return t.Dim.Wrap(noticeMarker + " " + s.prompt + " " + s.items[s.chosen].Label)
}

const pickPage = 5

// filterEcho returns the text an editable field shows: its value, or the dim
// placeholder while the value is empty.
func filterEcho(t Theme, value, placeholder string) string {
	if value == "" && placeholder != "" {
		return t.Dim.Wrap(placeholder)
	}
	return value
}

// cursorStyle returns the leading marker of a list row with its style: the
// cursor's arrow in accent, the plain indent dimmed.
func cursorStyle(t Theme, selected bool) (string, Style) {
	if selected {
		return selectMarker, t.Accent
	}
	return selectIndent, t.Dim
}

// listRow renders one list row: marker, infix (a checkbox or option number)
// and label share the selection style, an optional dim detail trails, all
// elided to width.
func listRow(t Theme, selected bool, infix, label, detail string, width int) string {
	marker, style := cursorStyle(t, selected)
	line := style.Wrap(marker + infix + label)
	if detail != "" {
		line += t.Dim.Wrap("  " + detail)
	}
	return truncateDisplay(line, width)
}

// optionRows renders one list row wrapped to width rather than clipped, with
// continuations aligned under the label.
func optionRows(t Theme, o Option, selected bool, width int) []string {
	marker, style := cursorStyle(t, selected)
	body := style.Wrap(o.Label)
	if o.Detail != "" {
		body += t.Dim.Wrap("  " + o.Detail)
	}
	rows := wrapLine(body, max(1, width-displayWidth(marker)))
	for i := range rows {
		if i == 0 {
			rows[i] = style.Wrap(marker) + rows[i]
		} else {
			rows[i] = selectIndent + rows[i]
		}
	}
	return rows
}

// pickItemRow renders one Pick row: a cursor marker, an optional role tag colored
// independently of selection so the row kind reads at a glance, then the label
// and detail. lay holds the per-list facts every row shares; its tag column keeps
// labels that draw a tree lined up whatever their tag.
func pickItemRow(t Theme, it PickItem, selected bool, width int, lay pickLayout) string {
	marker := selectIndent
	if selected {
		marker = selectMarker
	}
	line := marker + offMarker(t, it) + markStyle(t, it).Wrap(it.Tag) + padTag(it.Tag, lay.tagCol) +
		bodyStyle(t, it, selected, lay.marked).Wrap(it.Label)
	if it.Detail != "" {
		line += t.Dim.Wrap("  " + it.Detail)
	}
	return truncateDisplay(line, width)
}

// tagColumn is the width a list reserves for role tags: the widest tag present,
// or zero when no row carries one.
func tagColumn(items []PickItem) int {
	var col int
	for _, it := range items {
		col = max(col, displayWidth(it.Tag))
	}
	return col
}

// padTag pads a tag out to the column width plus one separating space. The
// padding sits outside the tag style so no color bleeds across the gap.
func padTag(tag string, col int) string {
	if col == 0 {
		return ""
	}
	return strings.Repeat(" ", col-displayWidth(tag)+1)
}

// pickLayout is the per-list render context every row of one picker shares.
type pickLayout struct {
	tagCol int  // width tags pad to, zero when no row carries a tag
	marked bool // some row carries a mark, so untagged rows dim
}

// hasMarks reports whether any item carries a role mark. Only lists that mix
// marked rows in shade their untagged ones; a list without marks renders every
// body plain so dim there reads as locked (Disabled) rather than default.
func hasMarks(items []PickItem) bool {
	return slices.ContainsFunc(items, func(it PickItem) bool { return it.Mark != MarkNone })
}

// offMarker marks the active chain with "*" only when color is unavailable. With
// color the saturated/faint split carries it, and no glyph is spent on it.
func offMarker(t Theme, it PickItem) string {
	if t.Profile != ColorNone || it.Mark == MarkNone {
		return ""
	} else if it.Off {
		return selectIndent
	}
	return "* "
}

// markStyle returns the palette style for a role tag, faint when the row is off
// the active branch. MarkNone is a no-op.
func markStyle(t Theme, it PickItem) Style {
	switch it.Mark {
	case MarkUser:
		if it.Off {
			return t.UserTagOff
		}
		return t.UserTag
	case MarkAssistant:
		if it.Off {
			return t.AssistOff
		}
		return t.Assist
	case MarkTool:
		if it.Off {
			return t.ToolTagOff
		}
		return t.ToolTag
	default:
		return Style{}
	}
}

// bodyStyle shades a row's label: the cursor row accents unless it is disabled,
// rows off the active branch recede to dim, and untagged ones dim when the list
// mixes tagged rows in. A list with no marked rows keeps editable bodies plain,
// so gray there reads as locked rather than default.
func bodyStyle(t Theme, it PickItem, selected, anyMarked bool) Style {
	switch {
	case it.Disabled:
		return t.Dim // a disabled row stays gray even under the cursor
	case selected:
		return t.Accent
	case it.Off || (anyMarked && it.Mark == MarkNone):
		return t.Dim
	default:
		return Style{}
	}
}

// windowFor returns the visible slice bounds keeping cursor in view.
func windowFor(cursor, total, rows int) (start, end int) {
	if rows <= 0 || total == 0 {
		return 0, 0
	} else if total <= rows {
		return 0, total
	}
	start = max(0, cursor-rows/2)
	if start+rows > total {
		start = total - rows
	}
	return start, start + rows
}

// listSection renders items 0..total-1 into at most room rows with row(), scrolling
// to keep cursor visible. Rows that do not fit end in a dim footer naming them,
// which takes one of those same rows. An empty list renders no matches.
func listSection(t Theme, cursor, total, room int, row func(i int) string) []string {
	switch {
	case room <= 0:
		return nil
	case total == 0:
		return []string{t.Dim.Wrap(selectIndent + "no matches")}
	}
	listRows := min(room, total)
	if room > 1 && room < total {
		listRows-- // the footer takes a row of this budget
	}
	start, end := windowFor(cursor, total, listRows)
	out := make([]string, 0, room)
	for i := start; i < end; i++ {
		out = append(out, row(i))
	}
	if hidden := total - (end - start); hidden > 0 && len(out) < room {
		out = append(out, t.Dim.Wrap(selectIndent+moreLabel(hidden)))
	}
	return out
}

// wrapIndex moves an index cyclically, so the ends of a list join up.
func wrapIndex(i, n int) int {
	if n == 0 {
		return 0
	}
	return ((i % n) + n) % n
}

func moreLabel(n int) string { return "... " + strconv.Itoa(n) + " more" }

// trimLastCluster returns s without its final grapheme cluster, matching the
// editor's cell-based backspace so an emoji leaves in one keypress.
func trimLastCluster(s string) string {
	var cut int
	for g := uniseg.NewGraphemes(s); g.Next(); {
		cut, _ = g.Positions()
	}
	return s[:cut]
}

// applyFilterKey applies one editing key to a live filter text: runes and
// pastes append normalized, backspace trims one cluster, killLine clears.
// refilter runs only when the text changed, so a backspace on an empty filter
// leaves the cursor alone. It reports whether the key was a filter key.
func applyFilterKey(k key, s *string, refilter func()) bool {
	switch k.typ {
	case keyRune, keyPaste:
		*s += filterInput(k.text)
	case keyBackspace:
		if *s == "" {
			return true // consumed, though nothing changed
		}
		*s = trimLastCluster(*s)
	case keyKillLine:
		*s = ""
	default:
		return false
	}
	refilter()
	return true
}

// pickRow is one navigable MultiPick row: a real item (item >= 0) or a synthetic
// group header (Group set, item < 0). Headers are first-class so a whole group can
// be toggled in one keypress.
type pickRow struct {
	group string // non-empty only for a header row
	item  int    // index into items, negative marks a header
}

// multiPickState is a multi-select list narrowed by a live filter. Space/Tab
// toggle the highlighted row, Enter confirms, Esc cancels. Typed text (other
// than space) narrows the filter. Rows group under a navigable checkbox header
// when PickItem.Group changes between matches. Pinned indexes lead the list and
// never filter out.
type multiPickState struct {
	prompt      string
	placeholder string
	items       []PickItem
	filter      string
	pinned      map[int]struct{}
	picks       []pickRow // visible rows, headers included, best first
	matches     int       // unpinned items the filter matched
	cursor      int       // index into picks
	selected    map[int]struct{}
	chosen      []int // indexes into items, in item order
}

// refilter recomputes the row set, keeping the order stable for equal scores.
func (s *multiPickState) refilter() {
	s.picks, s.matches = buildRows(s.items, s.filter, s.pinned)
	s.cursor = 0
}

// buildRows orders matching items best-first with a synthetic header before each
// group change so the list reads as grouped sections. Pinned indexes lead the
// list in index order and never filter out, so they stay out of the count.
func buildRows(items []PickItem, filter string, pinned map[int]struct{}) ([]pickRow, int) {
	out := make([]pickRow, 0, len(items))
	for i := range items {
		if _, ok := pinned[i]; ok {
			out = append(out, pickRow{item: i})
		}
	}
	matches := bulk.SliceFilterInPlace(func(idx int) bool {
		_, ok := pinned[idx]
		return !ok
	}, refilterMatches(items, filter)) // pinned never filter out, so a pinned miss must not drag the count negative
	var prev string
	for _, idx := range matches {
		g := items[idx].Group
		if g != "" && g != prev {
			out = append(out, pickRow{group: g, item: -1})
			prev = g
		}
		out = append(out, pickRow{item: idx})
	}
	return out, len(matches)
}

func (s *multiPickState) rows(t Theme, width, maxRows int) ([]string, int, int) {
	header := t.Accent.Wrap(s.prompt) + t.Dim.Wrap("  "+strconv.Itoa(len(s.selected))+
		" selected · "+strconv.Itoa(s.matches)+" of "+strconv.Itoa(len(s.items)-len(s.pinned)))
	filterRow := t.User.Wrap(userMarker) + filterEcho(t, s.filter, s.placeholder)
	list := listSection(t, s.cursor, len(s.picks), maxRows-pickerChrome, func(i int) string {
		r := s.picks[i]
		if r.item < 0 { // group header row
			return multiPickHeaderRow(t, r.group, groupTri(s.groupMembers(r.group), s.selected), i == s.cursor, width)
		}
		it := s.items[r.item]
		return multiPickRow(t, it, i == s.cursor, s.isSelected(r.item), width)
	})
	return append([]string{header, filterRow}, list...), 1,
		displayWidth(t.User.Wrap(userMarker)) + displayWidth(s.filter)
}

// groupMembers returns the visible item indexes belonging to a header's group.
func (s *multiPickState) groupMembers(group string) []int {
	out := make([]int, 0, len(s.picks))
	for _, r := range s.picks {
		if r.item >= 0 && s.items[r.item].Group == group {
			out = append(out, r.item)
		}
	}
	return out
}

// allSelected reports whether every member of a set is selected.
func (s *multiPickState) allSelected(members []int) bool {
	return len(members) > 0 && !slices.ContainsFunc(members, func(m int) bool { return !s.isSelected(m) })
}

// groupTri reports a header's checkbox state: -1 none, 0 partial, 1 all.
func groupTri(members []int, selected map[int]struct{}) int {
	var sel int
	for _, m := range members {
		if _, ok := selected[m]; ok {
			sel++
		}
	}
	switch {
	case sel == 0:
		return -1
	case sel == len(members):
		return 1
	default:
		return 0
	}
}

func (s *multiPickState) key(k key) (bool, error) {
	if k.typ == keyRune && k.text == " " {
		s.toggleCurrent() // space selects/deselects, it never narrows the filter
		return false, nil
	}
	switch k.typ {
	case keyUp:
		s.cursor = wrapIndex(s.cursor-1, len(s.picks))
	case keyDown:
		s.cursor = wrapIndex(s.cursor+1, len(s.picks))
	case keyPageUp:
		s.cursor = max(0, s.cursor-pickPage)
	case keyPageDown:
		s.cursor = min(max(len(s.picks)-1, 0), s.cursor+pickPage)
	case keyTab:
		s.toggleCurrent()
	case keyEnter:
		if len(s.picks) == 0 {
			return false, nil
		}
		s.chosen = bulk.MapKeysSlice(s.selected)
		slices.Sort(s.chosen)
		return true, nil
	case keyEscape, keyInterrupt:
		return true, ErrCancelled
	default:
		// any other rune joins the filter, normalized like a paste
		applyFilterKey(k, &s.filter, s.refilter)
	}
	return false, nil
}

// toggleCurrent flips the highlighted row. A header toggles its whole group: it
// deselects every member when all are already selected, otherwise selects them.
func (s *multiPickState) toggleCurrent() {
	if len(s.picks) == 0 {
		return
	}
	r := s.picks[s.cursor]
	if r.item < 0 { // header row toggles the entire group at once
		members := s.groupMembers(r.group)
		if s.allSelected(members) {
			for _, m := range members {
				delete(s.selected, m)
			}
		} else {
			for _, m := range members {
				s.selected[m] = struct{}{}
			}
		}
		return
	}
	if s.isSelected(r.item) {
		delete(s.selected, r.item)
	} else {
		s.selected[r.item] = struct{}{}
	}
}

func (s *multiPickState) summary(t Theme) string {
	if len(s.selected) == 0 {
		return t.Dim.Wrap(noticeMarker + " " + s.prompt + " (none)")
	}
	return t.Dim.Wrap(noticeMarker + " " + s.prompt + " " + strconv.Itoa(len(s.selected)) + " selected")
}

func (s *multiPickState) isSelected(idx int) bool {
	_, ok := s.selected[idx]
	return ok
}

// multiPickRow renders one multi-select row with a checkbox and cursor marker.
func multiPickRow(t Theme, it PickItem, selected, checked bool, width int) string {
	box := "[ ] "
	if checked {
		box = "[x] "
	}
	return listRow(t, selected, box, it.Label, it.Detail, width)
}

// multiPickHeaderRow renders a group header as a navigable tri-state checkbox:
// [x] all selected, [ ] none, [~] partial.
func multiPickHeaderRow(t Theme, group string, tri int, cursor bool, width int) string {
	box := "[ ] "
	switch tri {
	case 1:
		box = "[x] "
	case 0:
		box = "[~] " // partial selection within the group
	}
	marker, style := cursorStyle(t, cursor)
	line := style.Wrap(marker+box) + t.Dim.Wrap(group)
	return truncateDisplay(line, width)
}
