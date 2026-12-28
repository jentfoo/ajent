package tui

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestDisplayWidth(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		input    string
		expected int
	}{
		{"empty", "", 0},
		{"ascii", "hello", 5},
		{"styled_ignored", "\x1b[1mhello\x1b[0m", 5},
		{"wide_runes", "ＡＢＣ", 6},
		{"emoji_cluster", "👍", 2},
		{"osc_ignored", "\x1b]0;title\x07abc", 3},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.expected, displayWidth(tc.input))
		})
	}
}

func TestTruncateDisplay(t *testing.T) {
	t.Parallel()

	t.Run("under_limit_unchanged", func(t *testing.T) {
		assert.Equal(t, "hello", truncateDisplay("hello", 10))
	})

	t.Run("zero_width_empty", func(t *testing.T) {
		assert.Empty(t, truncateDisplay("hello", 0))
	})

	t.Run("cuts_to_width", func(t *testing.T) {
		assert.Equal(t, "hel", truncateDisplay("hello", 3))
	})

	t.Run("keeps_escapes_and_resets", func(t *testing.T) {
		assert.Equal(t, "\x1b[1mhel\x1b[0m", truncateDisplay("\x1b[1mhello\x1b[0m", 3))
	})

	t.Run("does_not_split_wide_rune", func(t *testing.T) {
		assert.Equal(t, "Ａ", truncateDisplay("ＡＢＣ", 3))
	})

	t.Run("zero_width_clusters_kept", func(t *testing.T) {
		// lone combining marks cost no columns, so the budget is spent on the bases
		assert.Equal(t, 3, displayWidth(truncateDisplay("\u0301abc\u0301def", 3)))
	})
}

func TestTruncateDisplayW(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		in   string
		max  int
		out  string
		w    int
	}{
		{"empty", "", 5, "", 0},
		{"fits_unchanged", "hello", 10, "hello", 5},
		{"zero_max_empty", "hello", 0, "", 0},
		{"cuts_to_width", "hello", 3, "hel", 3},
		{"styled_cut_resets", "\x1b[1mhello\x1b[0m", 3, "\x1b[1mhel\x1b[0m", 3},
		// a fitting string comes back untouched: no spurious reset is appended
		{"styled_fit_untouched", "\x1b[1mhi\x1b[0m", 10, "\x1b[1mhi\x1b[0m", 2},
		// Ａ costs two columns: no whole cluster fits the last one, so the
		// emitted width lands short of max
		{"wide_rune_lands_short", "ＡＢＣ", 3, "Ａ", 2},
		{"escapes_only_fit", "\x1b[1m", 4, "\x1b[1m", 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			out, w := truncateDisplayW(tc.in, tc.max)
			assert.Equal(t, tc.out, out)
			assert.Equal(t, tc.w, w)
		})
	}

	// the width must describe what is emitted at every cut point, not just the
	// ones the table covers
	t.Run("width_matches_output", func(t *testing.T) {
		for _, in := range []string{
			"plain text",
			"\x1b[2;48;5;236mstyled row\x1b[0m tail after a reset",
			"\u0301abc\u0301def", // zero-width clusters keep the budget on the bases
			"\U0001F468\u200d\U0001F469 family \u4e16\u754c",
			"tab\tthere\x1b[2Bboom",
			"\x1b]0;title\x07osc tail",
		} {
			for limit := 0; limit <= displayWidth(in)+2; limit++ {
				out, w := truncateDisplayW(in, limit)
				assert.Equal(t, truncateDisplay(in, limit), out, "input %q at %d", in, limit)
				assert.Equal(t, displayWidth(out), w, "input %q at %d", in, limit)
			}
		}
	})
}

func TestGraphemesOf(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name, in string
		want     []string
	}{
		{name: "empty", in: ""},
		{name: "plain_runes", in: "ab", want: []string{"a", "b"}},
		{name: "combining_mark_kept_together", in: "é", want: []string{"é"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, graphemesOf(tc.in))
		})
	}
}

func TestSplitANSI(t *testing.T) {
	t.Parallel()

	t.Run("plain_text", func(t *testing.T) {
		assert.Equal(t, []ansiSegment{{text: "abc"}}, splitANSI("abc"))
	})

	t.Run("csi_sequence", func(t *testing.T) {
		expected := []ansiSegment{
			{text: "\x1b[1m", escape: true},
			{text: "a"},
			{text: "\x1b[0m", escape: true},
		}
		assert.Equal(t, expected, splitANSI("\x1b[1ma\x1b[0m"))
	})

	t.Run("osc_string_terminator", func(t *testing.T) {
		expected := []ansiSegment{
			{text: "\x1b]8;;http://x\x1b\\", escape: true},
			{text: "link"},
		}
		assert.Equal(t, expected, splitANSI("\x1b]8;;http://x\x1b\\link"))
	})

	t.Run("two_byte_escape", func(t *testing.T) {
		expected := []ansiSegment{{text: "\x1b7", escape: true}, {text: "x"}}
		assert.Equal(t, expected, splitANSI("\x1b7x"))
	})

	t.Run("truncated_escape", func(t *testing.T) {
		assert.Equal(t, []ansiSegment{{text: "\x1b[1", escape: true}}, splitANSI("\x1b[1"))
	})
}

func TestOneLine(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name, in, want string
	}{
		{name: "already_plain", in: "plain", want: "plain"},
		{name: "newline_folds_to_space", in: "a\nb", want: "a b"},
		// CRLF folds to one blank, not two
		{name: "crlf_single_blank", in: "a\r\nb", want: "a b"},
		{name: "tabs_and_vtab_fold", in: "a\tb\vc", want: "a b c"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, oneLine(tc.in))
		})
	}
}

func TestSanitizeRow(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct{ name, in, want string }{
		{name: "plain_unchanged", in: "plain text", want: "plain text"},
		{name: "sgr_kept", in: "\x1b[1mbold\x1b[0m tail", want: "\x1b[1mbold\x1b[0m tail"},
		{name: "sgr_colon_params_kept", in: "\x1b[38:5:196mred\x1b[0m", want: "\x1b[38:5:196mred\x1b[0m"},
		{name: "empty_sgr_kept", in: "\x1b[m", want: "\x1b[m"},
		{name: "cursor_motion_dropped", in: "sub-1 \x1b[2B boom", want: "sub-1  boom"},
		{name: "screen_escapes_dropped", in: "a\x1b[2Jb\x1b[5Ac", want: "abc"},
		{name: "private_mode_dropped", in: "\x1b[?25lx", want: "x"},
		{name: "private_sgr_params_dropped", in: "\x1b[>4;2mx", want: "x"},
		{name: "vpa_cha_dropped", in: "a\x1b[3db\x1b[4Gc", want: "abc"},
		{name: "osc_bel_dropped", in: "\x1b]0;title\x07x", want: "x"},
		{name: "osc_st_dropped", in: "\x1b]8;;url\x1b\\link", want: "link"},
		{name: "decsc_decrc_dropped", in: "\x1b7\x1b8x", want: "x"},
		{name: "ind_nel_ri_dropped", in: "\x1bD\x1bE\x1bMx", want: "x"},
		// splitANSI models two-byte escapes, so a charset designator's final
		// byte survives as text. Harmless, no escape reaches the terminal.
		{name: "charset_dropped", in: "\x1b(Bx", want: "Bx"},
		{name: "truncated_csi_dropped", in: "sub \x1b[12", want: "sub "},
		{name: "truncated_osc_dropped", in: "sub \x1b]0;tit", want: "sub "},
		{name: "lone_esc_dropped", in: "sub \x1b", want: "sub "},
		{name: "crlf_folds_one", in: "a\r\nb", want: "a b"},
		{name: "tab_folds", in: "a\tb", want: "a b"},
		{name: "c0_dropped", in: "a\x00\x01\x02b", want: "ab"},
		{name: "del_dropped", in: "a\x7fb", want: "ab"},
		{name: "c1_dropped", in: "a\u009bb\u0090c", want: "abc"},
		// raw C1 bytes are invalid UTF-8, so they re-encode rather than drop,
		// and can no longer ride the fast path to the terminal
		{name: "raw_c1_reencoded", in: "a\x9bb\x90c", want: "a\uFFFDb\uFFFDc"},
		{name: "raw_invalid_reencoded", in: "a\xffb", want: "a\uFFFDb"},
		// a properly encoded C1 drops like any control
		{name: "encoded_c1_dropped", in: "a\u0085b\u009dc", want: "abc"},
		// valid Unicode text is never touched, replacement chars included
		{name: "replacement_char_kept", in: "a\uFFFDb", want: "a\uFFFDb"},
		// re-encoding around a dropped escape keeps the second pass from
		// combining the leftovers into a C1 it would treat differently
		{name: "invalid_bytes_around_escape", in: "a\xc2\x1b[2B\x9bb", want: "a\uFFFD\uFFFDb"},
		{name: "wide_kept", in: "\u4e16\u754c \x1b[2B", want: "\u4e16\u754c "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := sanitizeRow(tc.in)
			assert.Equal(t, tc.want, out)
			assert.Equal(t, out, sanitizeRow(out))
		})
	}
}

func TestIsSGR(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		in   string
		want bool
	}{
		{name: "empty_params", in: "\x1b[m", want: true},
		{name: "reset", in: "\x1b[0m", want: true},
		{name: "semicolons", in: "\x1b[1;32m", want: true},
		{name: "colons", in: "\x1b[38:2:0;0;255m", want: true},
		{name: "private_marker", in: "\x1b[>4;2m", want: false},
		{name: "question_marker", in: "\x1b[?25m", want: false},
		{name: "cursor_up", in: "\x1b[2A", want: false},
		{name: "erase_display", in: "\x1b[2J", want: false},
		{name: "truncated", in: "\x1b[1", want: false},
		{name: "not_csi", in: "\x1b7", want: false},
		{name: "osc", in: "\x1b]0;t\x07", want: false},
		{name: "intermediate_space", in: "\x1b[0 m", want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, isSGR(tc.in))
		})
	}
}

// FuzzSanitizeRow checks the strong property: a sanitized row truncated to
// the live width never moves the cursor to another row, whatever the input
// contained. That one property covers every stranding mechanism at once.
func FuzzSanitizeRow(f *testing.F) {
	f.Add("plain text")
	f.Add("sub \x1b[2B down")
	f.Add("\x1b[1mbold\x1b[0m")
	f.Add("tab\there\r\nnow")
	f.Add("\x1b]0;title\x07osc")
	f.Add("trunc\x1b[12")
	f.Add("\u009b2Bc1\u0090")
	f.Add("\x1bD\x1bE\x1bM\x7f\x00")
	f.Add("a\xff\x9b\x1b[2Bc\x00d")
	f.Fuzz(func(t *testing.T, s string) {
		san := sanitizeRow(s)
		assert.Equal(t, san, sanitizeRow(san))
		for w := 1; w <= 24; w++ {
			v := newVT(w, 8)
			v.WriteString("x\r\ny\r\nz") // park mid-screen
			row := v.row
			v.WriteString(truncateDisplay(san, w-1))
			assert.Equal(t, row, v.row, "width %d: the row stays on one terminal row", w)
		}
	})
}

func TestPlainRow(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct{ name, in, want string }{
		{name: "plain_unchanged", in: "plain text", want: "plain text"},
		{name: "sgr_dropped", in: "\x1b[1mbold\x1b[0m tail", want: "bold tail"},
		{name: "motion_dropped", in: "sub \x1b[2B boom", want: "sub  boom"},
		{name: "tab_folds", in: "a\tb", want: "a b"},
		{name: "raw_invalid_reencoded", in: "a\xff\x9bb", want: "a\uFFFD\uFFFDb"},
		{name: "wide_rune_kept", in: "\u4e16\u754c", want: "\u4e16\u754c"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := plainRow(tc.in)
			assert.Equal(t, tc.want, out)
			assert.Equal(t, out, plainRow(out))
			assert.NotContains(t, out, "\x1b")
		})
	}
}

func TestStripANSI(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct{ name, in, want string }{
		{name: "plain_unchanged", in: "plain text", want: "plain text"},
		{name: "sgr_removed", in: "\x1b[1mbold\x1b[0m", want: "bold"},
		{name: "sgr_between_text", in: "a\x1b[1mb\x1b[0mc", want: "abc"},
		{name: "osc_removed", in: "\x1b]0;title\x07x", want: "x"},
		{name: "truncated_csi_removed", in: "a\x1b[12", want: "a"},
		{name: "lone_esc_removed", in: "a\x1bb", want: "a"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := stripANSI(tc.in)
			assert.Equal(t, tc.want, out)
			assert.Equal(t, out, stripANSI(out))
			assert.NotContains(t, out, "\x1b")
		})
	}
}

func TestPaintCaret(t *testing.T) {
	t.Parallel()

	// the caret reverses a cell rather than adding one, so widths never move
	t.Run("reverses_in_place_without_growing_width", func(t *testing.T) {
		assert.Equal(t, 3, displayWidth(paintCaret("abc", 1, 10)))
		assert.Contains(t, paintCaret("abc", 1, 10), caretReverse)
	})

	t.Run("past_the_text_pads", func(t *testing.T) {
		out := paintCaret("ab", 4, 10)
		assert.Equal(t, 5, displayWidth(out))
		assert.Contains(t, out, caretReverse)
		// the caret cell is the last one, not the first pad
		assert.True(t, strings.HasSuffix(out, caretReverse+" "+sgrReset))
	})

	t.Run("never_past_the_bound", func(t *testing.T) {
		assert.LessOrEqual(t, displayWidth(paintCaret("ab", 9, 5)), 5)
	})

	t.Run("keeps_the_row_readable", func(t *testing.T) {
		out := paintCaret("\x1b[2mdim\x1b[0m", 0, 10)
		assert.Equal(t, 3, displayWidth(out))
		var b strings.Builder
		for _, seg := range splitANSI(out) {
			if !seg.escape {
				b.WriteString(seg.text)
			}
		}
		text := b.String()
		// styling is re-cut around the caret, text is not
		assert.Equal(t, "dim", text)
	})

	t.Run("empty_row", func(t *testing.T) {
		assert.Equal(t, 1, displayWidth(paintCaret("", 0, 10)))
	})

	t.Run("zero_width_row_terminates", func(t *testing.T) {
		out := paintCaret("\u0301\u0301\u0301", 2, 10)
		assert.Contains(t, out, caretReverse)
		assert.LessOrEqual(t, displayWidth(out), 10)
	})
}
