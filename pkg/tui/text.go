package tui

import (
	"strings"
	"unicode/utf8"

	"github.com/rivo/uniseg"
)

// displayWidth returns the terminal column count of s, ignoring ANSI escape sequences.
func displayWidth(s string) int {
	if !strings.ContainsRune(s, 0x1b) {
		return textWidth(s) // unstyled: one run, no split needed
	}
	var w int
	for _, seg := range splitANSI(s) {
		if !seg.escape {
			w += textWidth(seg.text)
		}
	}
	return w
}

// textWidth measures one run that holds no escapes. Printable ASCII is one
// column per byte, which most terminal text is; the rest needs graphemes.
func textWidth(s string) int {
	if asciiRun(s) {
		return len(s)
	}
	return uniseg.StringWidth(s)
}

// asciiRun reports whether s is printable ASCII only, where every byte is one
// width-one grapheme cluster. Control and non-ASCII bytes fail it.
func asciiRun(s string) bool {
	for i := 0; i < len(s); i++ {
		if b := s[i]; b < ' ' || b > '~' {
			return false
		}
	}
	return true
}

// oneLine folds s onto a single terminal row, replacing the line breaks and
// tabs that would otherwise move the cursor. A live row must occupy exactly one
// row: the cursor is parked by counting the rows just drawn, and displayWidth
// measures a newline as zero columns, so a stray one parks the cursor inside
// the block and the next erase starts too low.
func oneLine(s string) string {
	if !strings.ContainsAny(s, "\r\n\v\f\t") {
		return s
	}
	s = strings.ReplaceAll(s, "\r\n", "\n") // one break, not two blanks
	return strings.Map(func(r rune) rune {
		switch r {
		case '\r', '\n', '\v', '\f':
			return ' '
		case '\t':
			return ' '
		}
		return r
	}, s)
}

// sanitizeRow returns s safe to draw as exactly one terminal row: line breaks
// and tabs fold to single spaces, other control bytes drop, invalid UTF-8
// re-encodes, and of the escape sequences only complete non-private SGR
// survives. A cursor-motion or screen escape in caller text moves the cursor
// in ways no row count predicted, so the park lands inside the block and the
// next erase strands its top row. A truncated escape would swallow the park
// sequence as parameters. Runs at the public boundary, in shadeRow and in the
// renderers, so it must be idempotent.
func sanitizeRow(s string) string {
	if !strings.Contains(s, esc) && !strings.ContainsFunc(s, isControl) && utf8.ValidString(s) {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for _, seg := range splitANSI(s) {
		if seg.escape {
			if isSGR(seg.text) {
				b.WriteString(seg.text)
			}
			continue
		}
		b.WriteString(foldControls(seg.text))
	}
	return b.String()
}

// plainRow is sanitizeRow with every escape sequence dropped. The plain
// renderer promises a pipe no terminal escapes at all, so even the SGR
// sanitizeRow keeps for the styled modes cannot survive it.
func plainRow(s string) string {
	return stripANSI(sanitizeRow(s))
}

// isSGR reports whether seq is a complete CSI sequence that only sets graphic
// rendition. Checking the parameter bytes rather than the final byte alone is
// what rejects private-parameter sequences (mode sets, mouse) that happen to
// end in 'm'.
func isSGR(seq string) bool {
	if len(seq) < 3 || seq[0] != esc[0] || seq[1] != '[' || seq[len(seq)-1] != 'm' {
		return false
	}
	for i := 2; i < len(seq)-1; i++ {
		switch c := seq[i]; {
		case c >= '0' && c <= '9', c == ';', c == ':':
		default:
			return false
		}
	}
	return true
}

// foldControls folds line breaks and tabs to single spaces, collapsing CRLF to
// one, and drops the remaining C0, DEL and C1 controls. Invalid UTF-8 is
// re-encoded, so bytes adjoining a dropped escape cannot combine into a valid
// C1 sequence the next pass would treat differently (idempotence).
func foldControls(s string) string {
	s = oneLine(s)
	if utf8.ValidString(s) && !strings.ContainsFunc(s, isControl) {
		return s
	}
	return strings.Map(func(r rune) rune {
		if isControl(r) {
			return -1
		}
		return r
	}, s)
}

// isControl reports the C0, DEL and C1 code points, which a terminal acts on
// rather than prints (xterm decodes U+009B and treats it as CSI, while uniseg calls
// it zero width).
func isControl(r rune) bool {
	return r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f)
}

// paintCaret returns row with the cell at display column col reversed, padding
// with blanks when the caret sits past the end of the text. Drawing the caret
// into the row is what frees the terminal's own cursor to park at the top of the
// live block, so erasing the block never has to work out where the cursor
// drifted to. maxW bounds the result so a caret at the end of a full row cannot
// push it into the last column.
func paintCaret(row string, col, maxW int) string {
	if col < 0 || maxW <= 0 {
		return row
	}
	col = min(col, maxW-1)

	cs := cells(row)
	var i, start int
	for ; i < len(cs) && start < col; i++ {
		start += cs[i].width
	}
	if i == len(cs) { // past the text: pad out to the caret and add its cell
		for start < col {
			cs = append(cs, cell{text: " ", width: 1})
			start++
		}
		cs = append(cs, cell{text: " ", width: 1})
		i = len(cs) - 1 // the appended caret, not the first pad
	}
	cs[i].style += caretReverse
	return renderCells(cs, "")
}

// truncateDisplay returns s limited to max columns, keeping escape sequences intact.
func truncateDisplay(s string, max int) string {
	out, _ := truncateDisplayW(s, max)
	return out
}

// truncateDisplayW is truncateDisplay with the display width of what it emits,
// so a caller that needs both does not re-measure. The width describes out:
// truncation can land short of max when no whole cluster fits.
func truncateDisplayW(s string, max int) (string, int) {
	if max <= 0 {
		return "", 0
	}
	var w, off int // emitted columns; bytes of s before the current segment
	var styled bool
	for _, seg := range splitANSI(s) {
		if seg.escape {
			styled = true
			off += len(seg.text)
			continue
		}
		g := uniseg.NewGraphemes(seg.text)
		for g.Next() {
			cw := uniseg.StringWidth(g.Str())
			if w+cw > max {
				start, _ := g.Positions()
				out := s[:off+start]
				if styled {
					out += sgrReset
				}
				return out, w
			}
			w += cw
		}
		off += len(seg.text)
	}
	return s, w // nothing cut: s fits and w is its width
}

// GraphemeCells splits s into grapheme clusters, one cell per element.
func GraphemeCells(s string) []string {
	return graphemesOf(s)
}

// graphemesOf splits s into grapheme clusters for cursor movement.
func graphemesOf(s string) []string {
	if s == "" {
		return nil
	}
	out := make([]string, 0, len(s))
	g := uniseg.NewGraphemes(s)
	for g.Next() {
		out = append(out, g.Str())
	}
	return out
}

type ansiSegment struct {
	text   string
	escape bool
}

// splitANSI separates escape sequences from printable runs
func splitANSI(s string) []ansiSegment {
	var segs []ansiSegment
	var start int
	for i := 0; i < len(s); {
		if s[i] != 0x1b {
			i++
			continue
		}
		if start < i {
			segs = append(segs, ansiSegment{text: s[start:i]})
		}
		end := escapeEnd(s, i)
		segs = append(segs, ansiSegment{text: s[i:end], escape: true})
		i, start = end, end
	}
	if start < len(s) {
		segs = append(segs, ansiSegment{text: s[start:]})
	}
	return segs
}

// stripANSI returns s with every escape sequence removed, keeping the text
// runs between them, so the result holds no ESC byte.
func stripANSI(s string) string {
	if !strings.Contains(s, esc) {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for _, seg := range splitANSI(s) {
		if !seg.escape {
			b.WriteString(seg.text)
		}
	}
	return b.String()
}

// escapeEnd returns the index just past the escape sequence beginning at i.
func escapeEnd(s string, i int) int {
	j := i + 1
	if j >= len(s) {
		return len(s)
	}
	switch s[j] {
	case '[': // CSI, parameters then a final byte in 0x40-0x7e
		for j++; j < len(s); j++ {
			if s[j] >= 0x40 && s[j] <= 0x7e {
				return j + 1
			}
		}
		return len(s)
	case ']': // OSC, terminated by BEL or ST
		for j++; j < len(s); j++ {
			if s[j] == 0x07 {
				return j + 1
			} else if s[j] == 0x1b && j+1 < len(s) && s[j+1] == '\\' {
				return j + 2
			}
		}
		return len(s)
	default:
		return j + 1
	}
}
