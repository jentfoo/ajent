package tui

import (
	"io"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jentfoo/ajent/pkg/strutil"
)

func TestUIAsk(t *testing.T) {
	t.Parallel()

	t.Run("free_text_collects_typed", func(t *testing.T) {
		u, v, pw := interactionUI(t)

		result := make(chan Answer, 1)
		go func() {
			a, err := u.Ask(t.Context(), Question{Text: "What should I name the branch?"})
			assert.NoError(t, err)
			result <- a
		}()

		waitFor(t, u, v, "What should I name the branch?")
		press(t, pw, "feature/x")
		waitFor(t, u, v, "feature/x")
		press(t, pw, "\r")

		a := <-result
		assert.False(t, a.Declined)
		assert.Equal(t, "feature/x", a.Text)
	})

	t.Run("offered_options_selects", func(t *testing.T) {
		u, v, pw := interactionUI(t)

		result := make(chan Answer, 1)
		go func() {
			a, err := u.Ask(t.Context(), Question{
				Text:    "Which approach?",
				Options: []Option{{Label: "Rewrite"}, {Label: "Patch"}},
			})
			assert.NoError(t, err)
			result <- a
		}()

		waitFor(t, u, v, "Which approach?")
		press(t, pw, "\x1b[B") // down to Patch
		waitFor(t, u, v, "> Patch")
		press(t, pw, "\r")

		a := <-result
		assert.False(t, a.Declined)
		assert.Equal(t, 1, a.Index)
	})

	t.Run("number_key_selects_directly", func(t *testing.T) {
		u, v, pw := interactionUI(t)

		result := make(chan Answer, 1)
		go func() {
			a, _ := u.Ask(t.Context(), Question{
				Text:    "Pick a plan",
				Options: []Option{{Label: "A"}, {Label: "B"}},
			})
			result <- a
		}()

		waitFor(t, u, v, "Pick a plan")
		press(t, pw, "2")

		a := <-result
		assert.Equal(t, 1, a.Index)
	})

	t.Run("multi_line_prompt_renders", func(t *testing.T) {
		u, v, pw := interactionUI(t)

		go func() { _, _ = u.Ask(t.Context(), Question{Text: "Line one\nLine two"}) }()

		waitFor(t, u, v, "Line one")
		waitFor(t, u, v, "Line two")
		press(t, pw, "\r")
	})

	t.Run("long_prompt_elides_within_cap", func(t *testing.T) {
		u, v, pw := interactionUI(t)

		var many strings.Builder
		for i := 0; i < 12; i++ {
			many.WriteString("question line " + strconv.Itoa(i) + "\n")
		}
		go func() { _, _ = u.Ask(t.Context(), Question{Text: many.String()}) }()

		waitFor(t, u, v, "… +") // the marker names the hidden lines, its count follows the cap
		// the live block stays inside its share of a 12 row screen, divider included
		require.Eventually(t, func() bool {
			return liveRowCount(u.snapshot(v)) <= 8
		}, time.Second, testPoll)
		press(t, pw, "\r")
	})

	t.Run("escape_declines_with_no_error", func(t *testing.T) {
		u, v, pw := interactionUI(t)

		result := make(chan Answer, 1)
		errCh := make(chan error, 1)
		go func() {
			a, err := u.Ask(t.Context(), Question{Text: "Proceed?"})
			result <- a
			errCh <- err
		}()

		waitFor(t, u, v, "Proceed?")
		press(t, pw, "\x1b")

		require.NoError(t, <-errCh)
		a := <-result
		assert.True(t, a.Declined)
	})

	t.Run("chat_row_takes_a_typed_reply", func(t *testing.T) {
		u, v, pw := interactionUI(t)

		result := make(chan Answer, 1)
		go func() {
			a, err := u.Ask(t.Context(), Question{
				Text:    "Which approach?",
				Options: []Option{{Label: "Rewrite"}, {Label: "Patch"}},
			})
			assert.NoError(t, err)
			result <- a
		}()

		waitFor(t, u, v, chatOptionLabel)
		press(t, pw, "3") // the chat row sits below the offered options
		waitFor(t, u, v, chatPlaceholder)
		press(t, pw, "neither, split it in two\r")

		a := <-result
		assert.True(t, a.Chat)
		assert.False(t, a.Declined)
		assert.Equal(t, "neither, split it in two", a.Text)
	})

	t.Run("chat_escape_returns_to_options", func(t *testing.T) {
		u, v, pw := interactionUI(t)

		result := make(chan Answer, 1)
		go func() {
			a, _ := u.Ask(t.Context(), Question{
				Text:    "Which approach?",
				Options: []Option{{Label: "Rewrite"}, {Label: "Patch"}},
			})
			result <- a
		}()

		waitFor(t, u, v, chatOptionLabel)
		press(t, pw, "3")
		waitFor(t, u, v, chatPlaceholder)
		press(t, pw, "half typed\x1b") // Esc abandons the reply, not the question
		waitFor(t, u, v, "Rewrite")
		press(t, pw, "2")

		a := <-result
		assert.False(t, a.Chat)
		assert.False(t, a.Declined)
		assert.Equal(t, 1, a.Index)
	})

	t.Run("commits_one_summary_line", func(t *testing.T) {
		u, v, pw := interactionUI(t)

		go func() {
			_, _ = u.Ask(t.Context(), Question{Text: "Color?", Options: []Option{{Label: "Red"}}})
		}()

		waitFor(t, u, v, "Color?")
		press(t, pw, "\r")

		// an answered question echoes no summary line (the caller logs its outcome)
		assert.NotContains(t, strutil.StripANSI(u.snapshot(v)), "answer:")
		// the live block reverted to the input prompt
		waitFor(t, u, v, userMarker)
	})

	t.Run("queues_behind_a_select", func(t *testing.T) {
		u, v, pw := interactionUI(t)

		go func() { _, _ = u.SelectContext(t.Context(), "First:", []Option{{Label: "A"}}) }()
		waitFor(t, u, v, "First:")

		result := make(chan Answer, 1)
		go func() {
			a, _ := u.Ask(t.Context(), Question{Text: "Second?"})
			result <- a
		}()

		assert.NotContains(t, u.snapshot(v), "Second?")
		waitFor(t, u, v, "+1 waiting")

		press(t, pw, "\r") // resolve the select, promoting the question
		waitFor(t, u, v, "Second?")

		press(t, pw, "yes\r")
		assert.Equal(t, "yes", (<-result).Text)
	})

	t.Run("free_text_arrow_keys_edit", func(t *testing.T) {
		u, v, pw := interactionUI(t)

		result := make(chan Answer, 1)
		go func() {
			a, err := u.Ask(t.Context(), Question{Text: "Note:"})
			assert.NoError(t, err)
			result <- a
		}()

		waitFor(t, u, v, "Note:")
		press(t, pw, "abcdef")
		waitFor(t, u, v, "abcdef")
		press(t, pw, "\x1b[D\x1b[D") // left twice: caret after 'd'
		press(t, pw, "XY")
		waitFor(t, u, v, "abcdXYef")
		// home then type to confirm the caret truly moves
		press(t, pw, "\x1b[H")
		press(t, pw, "!")
		waitFor(t, u, v, "!abcdXYef")
		press(t, pw, "\r")

		a := <-result
		assert.False(t, a.Declined)
		assert.Equal(t, "!abcdXYef", a.Text)
	})

	t.Run("free_text_backspace_mid_buffer", func(t *testing.T) {
		u, v, pw := interactionUI(t)

		result := make(chan Answer, 1)
		go func() {
			a, err := u.Ask(t.Context(), Question{Text: "Note:"})
			assert.NoError(t, err)
			result <- a
		}()

		waitFor(t, u, v, "Note:")
		press(t, pw, "abcdef")
		press(t, pw, "\x1b[D\x1b[D") // caret after 'd'
		press(t, pw, "\x7f")         // backspace removes the char before it
		waitFor(t, u, v, "abcef")
		press(t, pw, "\r")

		a := <-result
		assert.Equal(t, "abcef", a.Text)
	})
}

func TestQuestionStateRows(t *testing.T) {
	t.Parallel()

	th := NewTheme(ColorNone, DefaultPalette())

	// widest returns the widest rendered row
	widest := func(rows []string) int {
		var w int
		for _, r := range rows {
			w = max(w, displayWidth(r))
		}
		return w
	}

	t.Run("prompt_wraps_to_width", func(t *testing.T) {
		s := &questionState{text: "should the retry budget be shared across providers", chatIndex: -1}

		rows, _, _ := s.rows(th, 20, 8)

		require.Greater(t, len(rows), 2)
		assert.LessOrEqual(t, widest(rows), 20)
		assert.Contains(t, strings.Join(rows, " "), "providers")
	})

	t.Run("options_wrap_under_the_label", func(t *testing.T) {
		s := &questionState{
			text:      "Which?",
			options:   []Option{{Label: "share one budget across every provider"}, {Label: "Patch"}},
			chatIndex: -1,
		}

		rows, _, _ := s.rows(th, 24, 10)

		assert.LessOrEqual(t, widest(rows), 24)
		joined := strings.Join(rows, "\n")
		assert.Contains(t, joined, "provider")
		assert.Contains(t, joined, "Patch")
		// the continuation of the first option is indented under its label
		assert.Contains(t, joined, "\n"+selectIndent)
	})

	t.Run("wrapped_options_stay_within_budget", func(t *testing.T) {
		var opts []Option
		for i := 0; i < 6; i++ {
			opts = append(opts, Option{Label: "a fairly long option label " + strconv.Itoa(i)})
		}
		s := &questionState{text: "Which?", options: opts, cursor: 5, chatIndex: -1}

		rows, _, _ := s.rows(th, 24, 6)

		assert.LessOrEqual(t, len(rows), 6)
		assert.Contains(t, strings.Join(rows, "\n"), "more") // the hidden options are named
		assert.Contains(t, strings.Join(rows, "\n"), "label 5")
	})

	t.Run("typed_reply_wraps", func(t *testing.T) {
		s := &questionState{
			text:      "Which?",
			options:   []Option{{Label: "A"}},
			chatIndex: 1,
			chatting:  true,
		}
		s.answer.SetValue("split it in two so the retry budget stays per provider")

		rows, caret, col := s.rows(th, 20, 8)

		require.Greater(t, len(rows), 2)
		assert.LessOrEqual(t, widest(rows), 20)
		assert.Equal(t, len(rows)-1, caret) // the caret sits at the end of the last row
		assert.Equal(t, displayWidth(rows[len(rows)-1]), col)
		assert.NotContains(t, strings.Join(rows, "\n"), "A") // the option list gave way to the reply
	})

	t.Run("holds_the_cap_at_every_height", func(t *testing.T) {
		list := &questionState{text: strings.Repeat("question line\n", 20), options: optionsOf(8)}
		reply := &questionState{text: strings.Repeat("question line\n", 20), chatIndex: -1}

		for maxRows := range 13 {
			lrows, _, _ := list.rows(th, 40, maxRows)
			assert.LessOrEqual(t, len(lrows), max(2, maxRows)) // prompt plus one row is the floor
			rrows, _, _ := reply.rows(th, 40, maxRows)
			assert.LessOrEqual(t, len(rrows), max(2, maxRows))

			if maxRows >= 6 { // options or answer plus their marker fill the cap exactly
				require.Len(t, lrows, maxRows)
				require.Len(t, rrows, maxRows)
			}
		}
	})

	t.Run("bang_leading_reply_wraps_with_marker", func(t *testing.T) {
		// a reply's `!` is content: the marker stays and the wrap matches the rows
		// the movement keys walk
		s := &questionState{text: "reason:", chatIndex: -1}
		s.answer.SetValue("!cd pkg && make test")

		rows, caret, col := s.rows(th, 20, 8)

		require.Len(t, rows, 3) // prompt plus two wrapped reply rows
		assert.Equal(t, userMarker+"!cd pkg && make", rows[1])
		assert.Equal(t, userContinue+"test", rows[2])
		assert.Equal(t, 2, caret)
		assert.Equal(t, displayWidth(rows[2]), col)
	})

	t.Run("newlines_break_reply_rows", func(t *testing.T) {
		s := &questionState{text: "reason:", chatIndex: -1}
		s.answer.SetValue("first line\nsecond line")

		rows, caret, _ := s.rows(th, 40, 8)

		require.GreaterOrEqual(t, len(rows), 3) // prompt plus one row per reply line
		assert.Contains(t, rows[0], "reason:")
		assert.Contains(t, rows[1], "first line")
		assert.Equal(t, len(rows)-1, caret) // the caret sits on the last row
	})
}

func TestQuestionStateArrowKeys(t *testing.T) {
	t.Parallel()

	// key presses a single decoded key into s, failing the test on error
	press := func(s *questionState, k key) {
		t.Helper()

		_, err := s.key(k)
		require.NoError(t, err)
	}

	t.Run("up_down_move_across_wrapped_rows", func(t *testing.T) {
		s := &questionState{text: "Note:", width: 8}
		s.answer.SetValue("abcdefghij")
		s.answer.pos = len(s.answer.cells) // caret at the very end

		// Up climbs from the second row to the first, keeping roughly the same column
		press(s, key{typ: keyUp})
		assert.Less(t, s.answer.pos, 6)

		// Down drops back onto the last visual row.
		press(s, key{typ: keyDown})
		require.GreaterOrEqual(t, s.answer.pos, 4) // column preserved from the up move
	})

	t.Run("bang_leading_up_down_walk_painted_rows", func(t *testing.T) {
		// the reply's `!` is content, so arrows walk rows that still pay for the
		// marker: "!cd pkg && make test" wraps at width 20
		s := &questionState{text: "Note:", width: 20}
		s.answer.SetValue("!cd pkg && make test")
		s.answer.pos = len(s.answer.cells)

		press(s, key{typ: keyUp})
		assert.Equal(t, 4, s.answer.pos) // column four of row zero, beside the marker

		press(s, key{typ: keyDown})
		assert.Equal(t, len(s.answer.cells), s.answer.pos)
	})

	t.Run("up_on_first_row_jumps_to_start", func(t *testing.T) {
		s := &questionState{text: "Note:", width: 8}
		s.answer.SetValue("abcdef")
		s.answer.pos = 3

		press(s, key{typ: keyUp})
		assert.Equal(t, 0, s.answer.pos)
	})

	t.Run("down_on_last_row_jumps_to_end", func(t *testing.T) {
		s := &questionState{text: "Note:", width: 8}
		s.answer.SetValue("abcdef")
		s.answer.pos = 2

		press(s, key{typ: keyDown})
		assert.Equal(t, len(s.answer.cells), s.answer.pos)
	})
}

func TestQuestionStatePaste(t *testing.T) {
	t.Parallel()

	// key presses a single decoded key into s, failing the test on error
	press := func(s *questionState, k key) {
		t.Helper()

		_, err := s.key(k)
		require.NoError(t, err)
	}

	t.Run("paste_flattens_breaks_in_answer", func(t *testing.T) {
		s := &questionState{} // no options: the free text answer takes every key

		press(s, key{typ: keyRune, text: "a"})
		press(s, key{typ: keyPaste, text: "b\r\nc"})
		assert.Equal(t, "ab c", s.answer.Value())
	})
}

func TestUIPlainAsk(t *testing.T) {
	t.Parallel()

	newPlainUI := func(t *testing.T, in io.Reader) (*UI, *vt) {
		t.Helper()

		v := newVT(80, 12)
		u := withTimer(&UI{
			theme:  NewTheme(ColorNone, DefaultPalette()),
			render: newTestInline(v),
			mode:   ModePlain,
			in:     in,
			inFd:   -1,
			msgs:   make(chan string, 4),
			done:   make(chan struct{}),
		})
		startPlainInput(u)
		t.Cleanup(u.Close)
		return u, v
	}

	t.Run("free_text_takes_the_line", func(t *testing.T) {
		u, _ := newPlainUI(t, strings.NewReader("feature/x\n"))

		a, err := u.Ask(t.Context(), Question{Text: "Name?"})
		require.NoError(t, err)
		assert.Equal(t, "feature/x", a.Text)
	})

	t.Run("number_selects_an_option", func(t *testing.T) {
		u, _ := newPlainUI(t, strings.NewReader("2\n"))

		a, err := u.Ask(t.Context(), Question{
			Text:    "Approach?",
			Options: []Option{{Label: "Rewrite"}, {Label: "Patch"}},
		})
		require.NoError(t, err)
		assert.Equal(t, 1, a.Index)
	})

	t.Run("non_numeric_line_is_a_chat_reply", func(t *testing.T) {
		u, _ := newPlainUI(t, strings.NewReader("neither, split it in two\n"))

		a, err := u.Ask(t.Context(), Question{
			Text:    "Approach?",
			Options: []Option{{Label: "Rewrite"}, {Label: "Patch"}},
		})
		require.NoError(t, err)
		assert.True(t, a.Chat)
		assert.Equal(t, "neither, split it in two", a.Text)
	})

	t.Run("out_of_range_number_cancels", func(t *testing.T) {
		u, _ := newPlainUI(t, strings.NewReader("9\n"))

		a, err := u.Ask(t.Context(), Question{
			Text:    "Approach?",
			Options: []Option{{Label: "Rewrite"}},
		})
		require.ErrorIs(t, err, ErrCancelled)
		assert.False(t, a.Declined)
	})
}

func TestUIAskNoUITerminal(t *testing.T) {
	t.Parallel()

	t.Run("closed_ui_returns_no_ui_error", func(t *testing.T) {
		u, _, _ := interactionUI(t)
		u.Close()

		a, err := u.Ask(t.Context(), Question{Text: "Proceed?"})
		require.ErrorIs(t, err, ErrNoUI)
		assert.False(t, a.Declined)
	})
}

func TestQuestionReplyCompletion(t *testing.T) {
	t.Parallel()

	// the same @ source the prompt's path completion uses, anchored past @
	files := []Completion{
		{Text: "main.go", Label: "main.go"},
		{Text: "main_test.go", Label: "main_test.go"},
	}

	t.Run("tab_completes_a_path", func(t *testing.T) {
		u, v, pw := interactionUI(t)

		result := make(chan Answer, 1)
		go func() {
			a, err := u.Ask(t.Context(), Question{
				Text:      "reason for denying",
				Completer: fakeAtCompleter{items: files[:1]},
			})
			assert.NoError(t, err)
			result <- a
		}()

		waitFor(t, u, v, "reason for denying")
		press(t, pw, "@ma\t")
		waitFor(t, u, v, "@main.go")
		press(t, pw, "\r")

		a := <-result
		assert.False(t, a.Declined)
		assert.Equal(t, "@main.go", a.Text)
	})

	t.Run("ambiguous_reply_lists_above_itself", func(t *testing.T) {
		u, v, pw := interactionUI(t)

		result := make(chan Answer, 1)
		go func() {
			a, _ := u.Ask(t.Context(), Question{Text: "reason:", Completer: fakeAtCompleter{items: files}})
			result <- a
		}()

		waitFor(t, u, v, "reason:")
		press(t, pw, "@mai\t") // fills the shared prefix only
		waitFor(t, u, v, "@main")
		assert.NotContains(t, u.snapshot(v), "main_test.go")

		press(t, pw, "\t") // a second Tab lists what is left
		require.Eventually(t, func() bool {
			return strings.Contains(u.snapshot(v), "main_test.go")
		}, time.Second, testPoll)

		// prompt, then the listing, then the typed reply row
		screen := u.snapshot(v)
		promptAt := strings.Index(screen, "reason:")
		listAt := strings.Index(screen, "main_test.go")
		replyAt := strings.LastIndex(screen, "@main")
		require.GreaterOrEqual(t, listAt, 0)
		assert.Less(t, promptAt, listAt)
		assert.Less(t, listAt, replyAt)
		press(t, pw, "\r") // a listing never holds the answer hostage
		assert.Equal(t, "@main", (<-result).Text)
	})

	t.Run("escape_closes_the_listing_first", func(t *testing.T) {
		u, v, pw := interactionUI(t)

		result := make(chan Answer, 1)
		go func() {
			a, _ := u.Ask(t.Context(), Question{Text: "reason:", Completer: fakeAtCompleter{items: files}})
			result <- a
		}()

		waitFor(t, u, v, "reason:")
		press(t, pw, "@mai\t\t")
		require.Eventually(t, func() bool {
			return strings.Contains(u.snapshot(v), "main_test.go")
		}, time.Second, testPoll)

		press(t, pw, "\x1b") // the listing closes; declining takes another Esc
		require.Eventually(t, func() bool {
			return !strings.Contains(u.snapshot(v), "main_test.go")
		}, time.Second, testPoll)
		waitFor(t, u, v, "reason:") // the question itself is still open

		press(t, pw, "\r")
		a := <-result
		assert.False(t, a.Declined)
		assert.Equal(t, "@main", a.Text)
	})

	t.Run("typing_spends_the_listing", func(t *testing.T) {
		u, v, pw := interactionUI(t)

		result := make(chan Answer, 1)
		go func() {
			a, _ := u.Ask(t.Context(), Question{Text: "reason:", Completer: fakeAtCompleter{items: files}})
			result <- a
		}()

		waitFor(t, u, v, "reason:")
		press(t, pw, "@mai\t\t")
		require.Eventually(t, func() bool {
			return strings.Contains(u.snapshot(v), "main_test.go")
		}, time.Second, testPoll)

		press(t, pw, "x") // any key drops a spent listing
		waitFor(t, u, v, "@mainx")
		assert.NotContains(t, u.snapshot(v), "main_test.go")

		press(t, pw, "\r")
		assert.Equal(t, "@mainx", (<-result).Text)
	})

	t.Run("alt_enter_starts_a_new_line", func(t *testing.T) {
		u, v, pw := interactionUI(t)

		result := make(chan Answer, 1)
		go func() {
			a, _ := u.Ask(t.Context(), Question{Text: "reason:"})
			result <- a
		}()

		waitFor(t, u, v, "reason:")
		press(t, pw, "one\x1b\rtwo")
		waitFor(t, u, v, "two")
		press(t, pw, "\r")

		assert.Equal(t, "one\ntwo", (<-result).Text)
	})

	t.Run("no_completer_leaves_tab_inert", func(t *testing.T) {
		u, v, pw := interactionUI(t)

		result := make(chan Answer, 1)
		go func() {
			a, _ := u.Ask(t.Context(), Question{Text: "reason:"})
			result <- a
		}()

		waitFor(t, u, v, "reason:")
		press(t, pw, "@main\t\r") // Tab inserts nothing and answers normally

		assert.Equal(t, "@main", (<-result).Text)
	})
}

func TestQuestionStateKeymap(t *testing.T) {
	t.Parallel()

	km, err := ParseKeymap([]string{"alt+enter"}, []string{"enter"})
	require.NoError(t, err)
	resolved, err := km.resolve()
	require.NoError(t, err)

	s := &questionState{keymap: resolved, text: "Note:"}
	s.answer.SetValue("hi")

	// a remapped Enter inserts a newline, it does not submit
	done, err := s.key(key{typ: keyEnter, phys: "enter"})
	require.NoError(t, err)
	assert.False(t, done)
	assert.Equal(t, "hi\n", s.answer.Value())

	// Alt+Enter submits
	done, err = s.key(key{typ: keyNewline, phys: "alt+enter"})
	require.NoError(t, err)
	assert.True(t, done)
}
