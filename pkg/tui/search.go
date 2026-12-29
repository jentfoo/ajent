package tui

import (
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/go-analyze/bulk"
)

// SearchItem is one candidate line for the Ctrl+R history search.
type SearchItem struct {
	Text   string // full text placed in the editor on accept
	Detail string // dim trailing context, e.g. when it was sent
}

// searchAction is what the UI does after the overlay saw a key.
type searchAction uint8

const (
	searchStay       searchAction = iota // consumed, overlay stays open
	searchClose                          // close, buffer untouched
	searchAccept                         // close and fill the editor with current()
	searchAcceptMove                     // accept, then the editor applies this caret key
	searchPass                           // close, editor handles the key
)

// caretMotionKeys select the match and move within it in one press.
var caretMotionKeys = map[keyType]bool{
	keyLeft: true, keyRight: true, keyWordLeft: true, keyWordRight: true,
	keyHome: true, keyEnd: true,
}

// searchOverlay is an incremental reverse history search over recorded prompts.
type searchOverlay struct {
	query   string
	items   []SearchItem
	matches []SearchItem // substring hits, newest first
	cursor  int          // index into matches
	pending bool         // provider still running
	at      time.Time    // last open, key or delivery, the anchor a typing hold counts down from
}

// refilter recomputes the match set on a case-insensitive substring. An empty
// query matches nothing: Ctrl+R stays blank until the user types content to match.
func (s *searchOverlay) refilter() {
	q := strings.ToLower(s.query)
	s.matches = nil
	if q != "" {
		s.matches = bulk.SliceFilter(func(it SearchItem) bool {
			return strings.Contains(strings.ToLower(it.Text), q)
		}, s.items)
	}
	s.cursor = 0
}

// key applies one overlay key and reports what the UI should do with it.
func (s *searchOverlay) key(k key) searchAction {
	switch k.typ {
	case keyReverseSearch:
		s.cursor = wrapIndex(s.cursor+1, len(s.matches)) // older match
		return searchStay
	// Enter and the first Escape both select the highlighted match. A second
	// Escape (now that the overlay is closed) clears via the editor's own handler.
	case keyEnter, keyEscape:
		if _, ok := s.current(); ok {
			return searchAccept
		}
		return searchClose
	case keyInterrupt:
		return searchClose
	default:
		if applyFilterKey(k, &s.query, s.refilter) {
			return searchStay
		}
		// a caret key takes the match so the prompt is editable on the same press
		if caretMotionKeys[k.typ] {
			if _, ok := s.current(); ok {
				return searchAcceptMove
			}
		}
		return searchPass
	}
}

// matchSpans returns byte ranges of every case-insensitive occurrence of q in
// text, always indexing the original text. An empty query yields none.
func matchSpans(text, q string) [][2]int {
	rq := []rune(q)
	if len(rq) == 0 {
		return nil
	}
	var spans [][2]int
	for i := 0; i < len(text); {
		if n := foldLen(text[i:], rq); n > 0 {
			spans = append(spans, [2]int{i, i + n})
			i += n // non-overlapping occurrences
			continue
		}
		_, size := utf8.DecodeRuneInString(text[i:])
		i += size
	}
	return spans
}

// foldLen returns the byte length of the case-insensitive match of rq at the
// start of text, or 0 when there is none.
func foldLen(text string, rq []rune) int {
	var n int
	for _, qr := range rq {
		r, size := utf8.DecodeRuneInString(text[n:])
		if size == 0 || !foldEqual(r, qr) {
			return 0
		}
		n += size
	}
	return n
}

// foldEqual reports whether two runes are case-variant forms of one letter.
func foldEqual(a, b rune) bool {
	if a == b {
		return true
	}
	for f := unicode.SimpleFold(a); f != a; f = unicode.SimpleFold(f) {
		if f == b {
			return true
		}
	}
	return false
}

// current returns the highlighted candidate.
func (s *searchOverlay) current() (SearchItem, bool) {
	if len(s.matches) == 0 || s.cursor >= len(s.matches) {
		return SearchItem{}, false
	}
	return s.matches[s.cursor], true
}

// matchOffset returns the byte offset of the first query occurrence in text, or
// -1 when it cannot be located.
func (s *searchOverlay) matchOffset(text string) int {
	if spans := matchSpans(text, s.query); len(spans) > 0 {
		return spans[0][0]
	}
	return -1
}

// rows renders the overlay above the editor: a query-echo header followed by
// the current match with matched spans emphasized. The view scrolls so the
// match's first occurrence stays visible, eliding lines and line heads it
// moves past.
func (s *searchOverlay) rows(t Theme, width, maxRows int) []string {
	header := t.Accent.Wrap("(reverse-i-search)`" + s.query + "':")
	out := make([]string, 0, max(2, min(maxRows+1, len(s.matches)+1)))

	switch {
	case s.pending:
		return append(out, header, t.Dim.Wrap(selectIndent+"searching…"))
	case s.query == "":
		// nothing typed yet: keep the field blank rather than implying a result
		out = append(out, header)
		return out
	case len(s.matches) == 0:
		return append(out, header, t.Dim.Wrap(selectIndent+"no match"))
	}

	it := s.matches[s.cursor]
	if it.Detail != "" {
		header += t.Dim.Wrap("  " + it.Detail)
	}
	out = append(out, header)

	lines := strings.Split(it.Text, "\n")
	// scroll the match into view, where accept parks the caret. The marker costs
	// one row, so the match takes the last row left.
	start := 0
	if off := s.matchOffset(it.Text); off >= 0 && maxRows > 0 {
		if m := strings.Count(it.Text[:off], "\n"); m >= maxRows {
			start = m - maxRows + 2
		}
	}
	if start > 0 {
		out = append(out, t.Dim.Wrap(selectIndent+moreLabel(start)))
		maxRows--
	}
	for i := start; i < len(lines); i++ {
		if maxRows <= 0 {
			out = append(out, t.Dim.Wrap(selectIndent+moreLabel(len(lines)-i)))
			break
		}
		maxRows--
		out = append(out, searchLine(t, lines[i], s.query, width))
	}
	return out
}

// searchLine renders one match line, trimming the head when truncation would
// cut the match away.
func searchLine(t Theme, ln, q string, width int) string {
	spans := matchSpans(ln, q)
	if len(spans) == 0 {
		return truncateDisplay(" "+highlightLine(t, ln, q), width)
	}
	cut, elided := headCut(ln, spans[0][0], spans[0][1], width-1) // one column for the indent
	row := ln[cut:]
	if elided {
		row = "…" + row
	}
	return truncateDisplay(" "+highlightLine(t, row, q), width)
}

// headCut returns the byte offset to cut a line's head at so the match span
// [start,end) stays within keep columns, plus whether to mark the cut with an
// ellipsis. The ellipsis counts against keep.
func headCut(text string, start, end, keep int) (int, bool) {
	startCol, matchCol := displayWidth(text[:start]), displayWidth(text[start:end])
	if startCol+matchCol <= keep {
		return 0, false
	}
	drop := startCol + matchCol - keep + 1 // width to drop, reserving a column for the ellipsis
	var w int
	for cut := range text {
		if w >= drop || cut >= start { // a match wider than the row starts at itself
			return min(cut, start), min(cut, start) > 0
		}
		_, size := utf8.DecodeRuneInString(text[cut:])
		w += displayWidth(text[cut : cut+size])
	}
	return start, start > 0
}

// highlightLine emphasizes every query occurrence in one text line. A no-op on plain.
func highlightLine(t Theme, text, q string) string {
	if q == "" {
		return text
	}
	return applySpans("", text, matchSpans(text, q), Style{}, t.Accent)
}
