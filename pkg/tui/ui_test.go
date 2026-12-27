package tui

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jentfoo/ajent/pkg/strutil"
)

const testPoll = time.Millisecond

// testWords is filler prose long enough to wrap at every width the tests use.
const testWords = "alpha bravo charlie delta echo foxtrot golf hotel india juliet kilo "

// newTestUI drives a UI in inline mode against the emulator, with no real terminal behind it.
func newTestUI(tb testing.TB, v *vt, in io.Reader) *UI {
	tb.Helper()
	return newTestUIWith(tb, v, in, NewTheme(ColorNone, DefaultPalette()))
}

// withTimer completes a bare UI literal with the timer func New wires, so
// afterSafe arms real timers like production.
func withTimer(u *UI) *UI {
	u.afterDelay = time.AfterFunc
	return u
}

// newTestUIWith is newTestUI with an explicit theme, so shade and colour
// paths are reachable from tests.
func newTestUIWith(tb testing.TB, v *vt, in io.Reader, theme Theme) *UI {
	tb.Helper()

	u := withTimer(&UI{
		theme:    theme,
		render:   newTestInline(v),
		mode:     ModeInline,
		editor:   editor{shell: true},
		status:   Status{Model: "test", MaxTokens: 1000},
		in:       in,
		inFd:     -1,
		msgs:     make(chan string),
		controls: make(chan Control, 4),
		done:     make(chan struct{}),
		// afterDelay is the probe-timeout seam. Tests override it per case.
		afterDelay: time.AfterFunc,
	})
	if inl, ok := u.render.(*inlineRenderer); ok {
		inl.sigGen, inl.drawGen = u.sigGen.Load, u.drawGen.Load // as New wires them
		u.settledW, u.settledH = u.render.size()
	}
	u.reader = newInputReader(in)
	go u.reader.run()
	go u.readKeys()
	go u.watchStatus()
	u.mu.Lock() // a key may already be decoding, serialize with readKeys
	u.repaint()
	u.mu.Unlock()
	tb.Cleanup(u.Close)
	return u
}

// newRecordingUI drives a UI whose input carries pre-loaded terminal replies and
// whose renderer writes into the returned buffer.
func newRecordingUI(tb testing.TB, in io.Reader) (*UI, *strings.Builder) {
	tb.Helper()

	var out strings.Builder
	u := withTimer(&UI{
		theme:      NewTheme(ColorNone, DefaultPalette()),
		render:     newTestInlineAt(&out, 80, 24),
		mode:       ModeInline,
		editor:     editor{shell: true},
		in:         in,
		inFd:       -1,
		env:        osEnv,
		msgs:       make(chan string),
		controls:   make(chan Control, 4),
		done:       make(chan struct{}),
		afterDelay: time.AfterFunc,
	})
	u.reader = newInputReader(in)
	go u.reader.run()
	return u, &out
}

// startPlainInput wires the plain-mode input loop: pumpLines reads the source
// and readLines turns lines into submissions. The returned channel closes when
// the pump ends.
func startPlainInput(u *UI) <-chan string {
	lines := make(chan string)
	go u.pumpLines(lines)
	go u.readLines(lines)
	return lines
}

// isClosed reports whether ch is closed, draining at most one buffered value.
func isClosed[T any](ch <-chan T) bool {
	select {
	case _, ok := <-ch:
		return !ok
	default:
		return false
	}
}

// snapshot reads the emulator screen while holding the UI lock.
func (u *UI) snapshot(v *vt) string {
	u.mu.Lock()
	defer u.mu.Unlock()

	return v.Screen()
}

// line reads one emulator row while holding the UI lock.
func (u *UI) line(v *vt, row int) string {
	u.mu.Lock()
	defer u.mu.Unlock()

	return v.Line(row)
}

// cursor reads the emulator's caret while holding the UI lock, for park
// assertions: after any settled draw it sits on the live block's first row.
func (u *UI) cursor(v *vt) (int, int) {
	u.mu.Lock()
	defer u.mu.Unlock()

	return v.row, v.col
}

func TestUIInput(t *testing.T) {
	t.Parallel()

	v := newVT(40, 10)
	pr, pw := io.Pipe()
	u := newTestUI(t, v, pr)

	waitLine := func(row int, want string) {
		require.Eventually(t, func() bool {
			return u.line(v, row) == want
		}, time.Second, testPoll, "waiting for row %d to be %q", row, want)
	}

	t.Run("block_starts_at_the_top", func(t *testing.T) {
		// the divider rule leads, then input and status beneath it
		assert.Equal(t, strings.Repeat(ruleChar, 39), v.Line(0)) // one column reserved, see repaint
		assert.Equal(t, promptFirst+inputHint, v.Line(1))
		// the leftmost working glyph always leads the status line
		assert.Equal(t, spinnerFrames[0]+" · ░░░░░░░░░░ 0/1k · test", v.Line(2))
	})

	t.Run("typed_text_replaces_hint", func(t *testing.T) {
		_, err := io.WriteString(pw, "hi")
		require.NoError(t, err)
		waitLine(1, promptFirst+"hi")
	})

	t.Run("enter_submits", func(t *testing.T) {
		_, err := io.WriteString(pw, "\r")
		require.NoError(t, err)
		assert.Equal(t, "hi", <-u.Messages())
		waitLine(1, promptFirst+inputHint)
	})

	t.Run("status_follows_the_input", func(t *testing.T) {
		u.SetStatus(Status{Model: "opus-5"})
		// the working glyph always leads, then the model
		assert.Equal(t, spinnerFrames[0]+" · opus-5", v.Line(2))
	})
	require.NoError(t, pw.Close())
}

func TestUIInputEditing(t *testing.T) {
	t.Parallel()

	v := newVT(40, 10)
	pr, pw := io.Pipe()
	u := newTestUI(t, v, pr)

	waitLine := func(row int, want string) {
		require.Eventually(t, func() bool {
			return u.line(v, row) == want
		}, time.Second, testPoll, "waiting for row %d to be %q", row, want)
	}

	t.Run("backspace_and_word_kill", func(t *testing.T) {
		_, err := io.WriteString(pw, "one two\x7f")
		require.NoError(t, err)
		waitLine(1, promptFirst+"one tw")

		_, err = io.WriteString(pw, "\x17")
		require.NoError(t, err)
		waitLine(1, promptFirst+"one")
	})

	t.Run("alt_enter_grows_the_block", func(t *testing.T) {
		_, err := io.WriteString(pw, "\x1b\rsecond")
		require.NoError(t, err)
		waitLine(2, promptCont+"second")
		waitLine(3, spinnerFrames[0]+" · ░░░░░░░░░░ 0/1k · test")
	})

	t.Run("ctrl_c_clears_buffer", func(t *testing.T) {
		_, err := io.WriteString(pw, "\x03")
		require.NoError(t, err)
		waitLine(1, promptFirst+inputHint)
		assert.Empty(t, u.line(v, 3))
	})

	t.Run("ctrl_c_on_empty_emits_interrupt", func(t *testing.T) {
		_, err := io.WriteString(pw, "\x03")
		require.NoError(t, err)
		assert.Equal(t, ControlInterrupt, <-u.Controls())
	})

	t.Run("ctrl_d_on_empty_emits_eof", func(t *testing.T) {
		_, err := io.WriteString(pw, "\x04")
		require.NoError(t, err)
		assert.Equal(t, ControlEOF, <-u.Controls())
	})

	t.Run("ctrl_d_deletes_forward", func(t *testing.T) {
		_, err := io.WriteString(pw, "abc")
		require.NoError(t, err)
		waitLine(1, promptFirst+"abc")

		// move the caret before 'c', then Ctrl+D deletes forward, not EOF.
		_, err = io.WriteString(pw, "\x1b[D\x04")
		require.NoError(t, err)
		waitLine(1, promptFirst+"ab")
	})

	t.Run("ctrl_u_kills_line_then_ctrl_y_restores", func(t *testing.T) {
		// buffer "ab", caret at the end: one left, then Ctrl+U kills to line start
		_, err := io.WriteString(pw, "\x1b[D\x15")
		require.NoError(t, err)
		waitLine(1, promptFirst+"b")

		_, err = io.WriteString(pw, "\x19") // Ctrl+Y restores the killed text
		require.NoError(t, err)
		waitLine(1, promptFirst+"ab")
	})
	require.NoError(t, pw.Close())
}

func TestUIUndo(t *testing.T) {
	t.Parallel()

	v := newVT(40, 10)
	u := newTestUI(t, v, strings.NewReader(""))

	t.Run("esc_clear_then_undo", func(t *testing.T) {
		u.SetInput("hello world")
		u.editor.pos = 5
		pressKey(u, key{typ: keyEscape})
		assert.Empty(t, u.editor.Value())
		pressKey(u, key{typ: keyUndo})
		assert.Equal(t, "hello world", u.editor.Value())
		assert.Equal(t, 5, u.editor.pos)
	})

	t.Run("ctrl_c_clear_then_undo", func(t *testing.T) {
		u.SetInput("draft text")
		pressKey(u, key{typ: keyInterrupt})
		assert.Empty(t, u.editor.Value())
		pressKey(u, key{typ: keyUndo})
		assert.Equal(t, "draft text", u.editor.Value())
	})

	t.Run("kill_to_end_then_undo", func(t *testing.T) {
		u.SetInput("one two")
		u.editor.pos = 4
		pressKey(u, key{typ: keyKillToEnd})
		assert.Equal(t, "one ", u.editor.Value())
		pressKey(u, key{typ: keyUndo})
		assert.Equal(t, "one two", u.editor.Value())
		assert.Equal(t, 4, u.editor.pos)
	})

	t.Run("undo_without_removal_is_inert", func(t *testing.T) {
		u.SetInput("")
		pressKey(u, key{typ: keyUndo})
		assert.Empty(t, u.editor.Value())
	})

	t.Run("edit_after_clear_drops_undo", func(t *testing.T) {
		u.SetInput("hi")
		pressKey(u, key{typ: keyEscape})
		pressKey(u, key{typ: keyRune, text: "x"})
		pressKey(u, key{typ: keyUndo})
		assert.Equal(t, "x", u.editor.Value())
	})
}

func TestUIModeCycle(t *testing.T) {
	t.Parallel()

	u, v, pw := interactionUI(t)

	t.Run("idle_emits_mode_cycle", func(t *testing.T) {
		press(t, pw, "\x1b[Z")
		assert.Equal(t, ControlModeCycle, <-u.Controls())
	})

	t.Run("shift_right_emits_mode_cycle", func(t *testing.T) {
		press(t, pw, "\x1b[1;2C")
		assert.Equal(t, ControlModeCycle, <-u.Controls())
	})

	t.Run("shift_left_emits_mode_back", func(t *testing.T) {
		press(t, pw, "\x1b[1;2D")
		assert.Equal(t, ControlModeCycleBack, <-u.Controls())
	})

	t.Run("while_dialog_open_reaches_controls", func(t *testing.T) {
		d := u.OpenDecision(DecisionRequest{
			Prompt:  "Approve:",
			Context: "run rm -rf /tmp/x",
			Options: []Option{{Label: "Allow"}, {Label: "Deny"}},
		})
		t.Cleanup(d.Close)

		waitFor(t, u, v, "Approve:")
		press(t, pw, "\x1b[Z")
		assert.Equal(t, ControlModeCycle, <-u.Controls())
		press(t, pw, "\x1b[1;2D")
		assert.Equal(t, ControlModeCycleBack, <-u.Controls())
	})
}

func TestUIHistory(t *testing.T) {
	t.Parallel()

	v := newVT(60, 20)
	u := newTestUI(t, v, strings.NewReader(""))

	t.Run("user_echo", func(t *testing.T) {
		u.UserEcho("fix the retry logic")
		assert.Equal(t, "❯ fix the retry logic", v.Line(0))
	})

	t.Run("thinking_streams_lines", func(t *testing.T) {
		u.Thinking("the retry helper loops\nwith no backoff")
		assert.Equal(t, "✻ thinking", v.Line(2))
		assert.Equal(t, "the retry helper loops", v.Line(3))

		u.EndThinking()
		assert.Equal(t, "with no backoff", v.Line(4))
	})

	t.Run("markdown_commits_complete_blocks", func(t *testing.T) {
		u.Text("## Retry\n\nfirst para")
		assert.Equal(t, "## Retry", v.Line(6))

		u.Text(" continues\n\n")
		assert.Equal(t, "first para continues", v.Line(8))

		u.Text("- one\n- two\n")
		u.EndText()
		assert.Equal(t, "• one", v.Line(10))
		assert.Equal(t, "• two", v.Line(11))
	})

	t.Run("partial_text_streams_live_then_commits", func(t *testing.T) {
		v2 := newVT(60, 20)
		u2 := newTestUI(t, v2, strings.NewReader(""))

		// a single paragraph not yet closed stays as a live preview above input,
		// so the reply reads word by word instead of only at block boundaries.
		u2.Text("first para ")
		assert.Equal(t, "first para", v2.Line(0))

		u2.EndText()
		assert.Equal(t, "first para", v2.Line(0))
		assert.Contains(t, v2.Line(2), promptFirst)
	})

	t.Run("block_follows_the_last_line", func(t *testing.T) {
		// the committed transcript ends at row 11, divider on 12, input then status
		assert.Contains(t, v.Line(13), promptFirst)
		assert.Contains(t, v.Line(14), "0/1k · test")
	})
}

func TestThinkingStreamsLive(t *testing.T) {
	t.Parallel()

	v := newVT(60, 20)
	u := newTestUI(t, v, strings.NewReader(""))

	// first delta: the marker commits, and the partial stays as a live preview above input
	u.Thinking("reasoning so f")
	assert.Equal(t, "✻ thinking", v.Line(0))
	screen := u.snapshot(v)
	assert.Contains(t, screen, "reasoning so f")
	promptAt := strings.Index(screen, promptFirst)
	previewAt := strings.Index(screen, "reasoning so f")
	require.NotEqual(t, -1, previewAt)
	assert.Less(t, previewAt, promptAt)

	// a newline commits the completed line, so only the pending tail stays in the preview
	u.Thinking("ar\nnext partial")
	screen = u.snapshot(v)
	assert.Contains(t, screen, "reasoning so far")
	promptAt = strings.Index(screen, promptFirst)
	tail := strings.Index(screen, "next partial")
	require.NotEqual(t, -1, tail)
	assert.Less(t, tail, promptAt)

	// EndThinking commits the remainder and drops the preview
	u.EndThinking()
	screen = u.snapshot(v)
	promptAt = strings.Index(screen, promptFirst)
	assert.Contains(t, screen, "next partial")
	require.NotEqual(t, -1, promptAt)

	// a second EndThinking is idempotent: the frame does not change
	before := u.snapshot(v)
	u.EndThinking()
	assert.Equal(t, before, u.snapshot(v))
}

func TestUIDiff(t *testing.T) {
	t.Parallel()

	v := newVT(60, 12)
	u := newTestUI(t, v, strings.NewReader(""))

	u.Diff("pkg/client/retry.go", "a\nb\n", "a\nB\n")

	assert.Equal(t, "pkg/client/retry.go +1 -1", v.Line(0))
	assert.Equal(t, "@@ -1,2 +1,2 @@", v.Line(1))
	assert.Equal(t, " 1   a", v.Line(2))
	assert.Equal(t, " 2 - b", v.Line(3))
	assert.Equal(t, " 2 + B", v.Line(4))

	t.Run("unchanged_writes_nothing", func(t *testing.T) {
		before := u.snapshot(v)
		u.Diff("x.go", "same\n", "same\n")
		assert.Equal(t, before, u.snapshot(v))
	})
}

func TestUIToolStart(t *testing.T) {
	t.Parallel()

	v := newVT(40, 10)
	u := newTestUI(t, v, strings.NewReader(""))

	done := u.ToolStart("c1", "bash", "bash: go test ./...")
	assert.Equal(t, "⏺ bash: go test ./...", v.Line(0))
	// no separate spinner row above the input. A running tool keeps the glyph animated.
	statusRow := u.line(v, 3) // committed header on row 0, live block starts at row 1: divider, then input and status
	assert.True(t, strings.HasPrefix(strutil.StripANSI(statusRow), spinnerFrames[0]))
	// the running tool name and command stay out of the status bar, only the header carries them
	assert.NotContains(t, strutil.StripANSI(statusRow), "bash")
	assert.NotContains(t, strutil.StripANSI(statusRow), "go test ./...")

	done("ok  0.4s")

	// the result is a short Display, it commits as-is (no indent) under its header
	assert.Equal(t, "ok  0.4s", v.Line(1))
	assert.Contains(t, v.Line(3), promptFirst)
}

func TestUIBusy(t *testing.T) {
	t.Parallel()

	v := newVT(40, 10)
	u := newTestUI(t, v, strings.NewReader(""))

	// a bare glyph sits at the left of the status line even when idle, with no label.
	assert.NotContains(t, u.snapshot(v), "working")
	assert.Contains(t, u.snapshot(v), spinnerFrames[0])

	stop := u.Busy()
	// advancing the frame while busy repaints a different glyph: it animates.
	u.mu.Lock()
	u.spinner++
	u.repaint()
	u.mu.Unlock()
	assert.Contains(t, u.snapshot(v), spinnerFrames[1%len(spinnerFrames)])

	// a running tool keeps the busy glyph animated but adds no label to the line
	doneTool := u.ToolStart("c1", "bash", "bash: go test ./...")
	assert.Equal(t, "⏺ bash: go test ./...", v.Line(0))
	statusRow := u.line(v, 3) // committed header on row 0, live block starts at row 1: divider, then input and status
	assert.NotContains(t, strutil.StripANSI(statusRow), "bash")
	doneTool("ok  0.4s")

	stop()
}

func TestUISpinnerPhaseColor(t *testing.T) {
	t.Parallel()

	var out strings.Builder
	u := withTimer(&UI{
		theme:      NewTheme(Color256, DefaultPalette()),
		render:     newTestInlineAt(&out, 80, 24),
		mode:       ModeInline,
		status:     Status{Model: "test", MaxTokens: 1000},
		in:         strings.NewReader(""),
		inFd:       -1,
		msgs:       make(chan string),
		controls:   make(chan Control, 4),
		done:       make(chan struct{}),
		afterDelay: time.AfterFunc,
	})
	u.reader = newInputReader(u.in)
	go u.reader.run()
	th := u.theme
	frame := func() {
		u.mu.Lock()
		u.repaint()
		u.mu.Unlock()
	}

	// idle: the static resting frame renders dim
	frame()

	// waiting on the API: busy but nothing streaming yet
	stop := u.Busy()
	frame()

	// a running tool takes priority over any streamed output
	doneTool := u.ToolStart("c1", "bash", "bash: go test ./...")
	u.Text("hello")
	frame()

	// streaming model output colors the glyph while a turn is in flight
	doneTool("ok  0.4s")
	frame()

	stop()

	// each spinner style appears at some point across the accumulated frames (the
	// renderer diffs, so only changed rows are re-emitted).
	for _, s := range []Style{th.Spinner, th.SpinnerWait, th.SpinnerTool, th.SpinnerStream} {
		assert.Contains(t, out.String(), s.Open())
	}
}

func TestUIStatusSpinnerLeftmost(t *testing.T) {
	t.Parallel()

	v := newVT(60, 10)
	u := newTestUI(t, v, strings.NewReader(""))

	// the spinner is the first element of the status line, before model and tokens.
	statusRow := u.line(v, 2) // live block: divider on row 0, input on row 1, status on row 2
	assert.True(t, strings.HasPrefix(strutil.StripANSI(statusRow), spinnerFrames[0]))
}

func TestUIOutput(t *testing.T) {
	t.Parallel()

	v := newVT(40, 12)
	u := newTestUI(t, v, strings.NewReader(""))

	t.Run("streams_under_the_tool_header", func(t *testing.T) {
		done := u.ToolStart("c1", "bash", "bash: go test -v")
		u.Output("c1", "=== RUN   TestRetry\n--- PASS: TestRetry (0.01s)\n")
		u.EndOutput()
		done("")

		assert.Equal(t, "⏺ bash: go test -v", v.Line(0))
		assert.Equal(t, "=== RUN   TestRetry", v.Line(1))
		assert.Equal(t, "--- PASS: TestRetry (0.01s)", v.Line(2))
	})

	t.Run("holds_partial_lines", func(t *testing.T) {
		u.Output("c1", "ok  gith")
		assert.NotContains(t, u.snapshot(v), "ok  gith")
		u.Output("c1", "ub.com/x\n")
		assert.Equal(t, "ok  github.com/x", v.Line(3))
	})

	t.Run("flushes_unterminated_line", func(t *testing.T) {
		u.Output("c1", "no newline")
		u.EndOutput()
		assert.Equal(t, "no newline", v.Line(4))
	})

	t.Run("not_parsed_as_markdown", func(t *testing.T) {
		u.Output("c1", "--- PASS: TestX (0.00s)\n")
		u.EndOutput()
		assert.Equal(t, "--- PASS: TestX (0.00s)", v.Line(5))
	})
}

func TestUIOutputHeadSummary(t *testing.T) {
	t.Parallel()

	v := newVT(50, 24)
	u := newTestUI(t, v, strings.NewReader(""))

	done := u.ToolStart("c1", "bash", "bash: long")
	var b strings.Builder
	for i := 1; i <= 30; i++ {
		b.WriteString("line " + strconv.Itoa(i) + "\n")
	}
	u.Output("c1", b.String())
	// the committed head is four lines under the header.
	assert.Equal(t, "⏺ bash: long", v.Line(0))
	for i := 1; i <= outputHeadLines; i++ {
		assert.Contains(t, u.snapshot(v), "line "+strconv.Itoa(i))
	}
	// the activity row counts lines past the head while it runs.
	u.mu.Lock()
	act := slices.Clone(u.activity)
	u.mu.Unlock()
	require.Len(t, act, 1)
	assert.Equal(t, outputKey+"c1", act[0].key)

	// closing the call commits one summary row and clears the activity row.
	done("")
	assert.Contains(t, u.snapshot(v), "… +20 lines")
	u.mu.Lock()
	act = slices.Clone(u.activity)
	u.mu.Unlock()
	require.Empty(t, act)
}

func TestUIOutputFull(t *testing.T) {
	t.Parallel()

	v := newVT(40, 50)
	u := newTestUI(t, v, strings.NewReader(""))

	done := u.ToolStart("c1", "bash", "! long")
	u.SetOutputFull("c1")
	var b strings.Builder
	for i := 1; i <= 30; i++ {
		b.WriteString("line " + strconv.Itoa(i) + "\n")
	}
	u.Output("c1", b.String())
	assert.Equal(t, "⏺ ! long", v.Line(0))
	screen := u.snapshot(v)
	// every line is shown, none collapsed into the head.
	for i := 1; i <= 30; i++ {
		assert.Contains(t, screen, "line "+strconv.Itoa(i))
	}
	u.mu.Lock()
	act := slices.Clone(u.activity)
	u.mu.Unlock()
	require.Empty(t, act)

	done("")
	assert.NotContains(t, u.snapshot(v), "… +20 lines")
}

func TestUITwoSequentialCallsEachSummarize(t *testing.T) {
	t.Parallel()

	v := newVT(60, 40)
	u := newTestUI(t, v, strings.NewReader(""))

	// first call streams past the head
	doneA := u.ToolStart("a", "bash", "bash: a")
	var b strings.Builder
	for i := 1; i <= 30; i++ {
		b.WriteString("a" + strconv.Itoa(i) + "\n")
	}
	u.Output("a", b.String())
	doneA("")

	// second call in the same turn streams its own output past the head
	doneB := u.ToolStart("b", "bash", "bash: b")
	b.Reset()
	for i := 1; i <= 30; i++ {
		b.WriteString("b" + strconv.Itoa(i) + "\n")
	}
	u.Output("b", b.String())
	doneB("")

	// each call leaves exactly one summary row, so two appear in history
	screen := u.snapshot(v)
	assert.Equal(t, 2, strings.Count(screen, "… +20 lines"))
}

func TestUIInterleavedCallsKeepTheirOwnHead(t *testing.T) {
	t.Parallel()

	v := newVT(50, 40)
	u := newTestUI(t, v, strings.NewReader(""))

	doneA := u.ToolStart("a", "bash", "bash: a")
	u.Output("a", lines("a", 16))

	// a second call starts while the first is still streaming
	doneB := u.ToolStart("b", "grep", "grep: b")
	u.SetOutputFull("b")
	u.Output("b", lines("b", 10))

	// both stream their own rows, each naming its own tool
	u.mu.Lock()
	act := slices.Clone(u.activity)
	u.mu.Unlock()
	require.Len(t, act, 1)
	assert.Contains(t, act[0].text, "bash · 6 lines")

	doneA("") // closing one must not touch the other's stream
	u.Output("b", lines("c", 5))
	doneB("")

	screen := u.snapshot(v)
	assert.Equal(t, 1, strings.Count(screen, "… +6 lines"))
	assert.Contains(t, screen, "c5")
	u.mu.Lock()
	act, open := slices.Clone(u.activity), slices.Clone(u.runs)
	u.mu.Unlock()
	assert.Empty(t, act)
	assert.Empty(t, open)
}

func TestUIEndOutputKeepsStagedRuns(t *testing.T) {
	t.Parallel()

	v := newVT(50, 30)
	u := newTestUI(t, v, strings.NewReader(""))

	u.SetOutputFull("shell") // as ToolStartFull does, ahead of the header
	doneShell := u.ToolStart("shell", "bash", "! sleep")
	doneAgent := u.ToolStart("agent", "grep", "grep: x")
	u.Output("agent", lines("a", 16))
	u.Output("shell", lines("s", 6))

	u.EndOutput() // the turn ends while the staged shell still streams
	u.mu.Lock()
	open, label := slices.Clone(u.runs), u.toolLabel()
	u.mu.Unlock()
	require.Len(t, open, 1)
	assert.Equal(t, "bash", label)

	u.Output("shell", lines("t", 6)) // the tail stays in the same uncapped run
	doneShell("")
	doneAgent("")

	screen := u.snapshot(v)
	assert.Contains(t, screen, "t6")
	assert.Equal(t, 1, strings.Count(screen, "… +6 lines"))
}

// lines returns n numbered output lines prefixed with tag.
func lines(tag string, n int) string {
	var b strings.Builder
	for i := 1; i <= n; i++ {
		b.WriteString(tag + strconv.Itoa(i) + "\n")
	}
	return b.String()
}

func TestUIDisplayGetsHeadAndSummary(t *testing.T) {
	t.Parallel()

	v := newVT(50, 30)
	u := newTestUI(t, v, strings.NewReader(""))

	// a non-streaming tool (read) sets Display, the done hook elides it
	var b strings.Builder
	for i := 1; i <= 30; i++ {
		fmt.Fprintf(&b, "%6d\tline %d\n", i, i)
	}
	done := u.ToolStart("c1", "read", "read big.txt")
	done(b.String())

	screen := u.snapshot(v)
	assert.Equal(t, "⏺ read big.txt", v.Line(0))
	// head shows the numbered lines, and past it a single summary row
	for i := 1; i <= outputHeadLines; i++ {
		assert.Contains(t, screen, fmt.Sprintf("%6d    line %d", i, i)) // tab renders as spaces
	}
	// exactly one collapse row for the whole body (the remaining 26 lines)
	assert.Equal(t, 1, strings.Count(screen, "… +20 lines"))
}

func TestUICommit(t *testing.T) {
	t.Parallel()

	v := newVT(40, 10)
	u := newTestUI(t, v, strings.NewReader(""))

	t.Run("sections_separated_by_one_blank", func(t *testing.T) {
		u.UserEcho("one")
		u.UserEcho("two")
		assert.Equal(t, "❯ one", v.Line(0))
		assert.Empty(t, v.Line(1))
		assert.Equal(t, "❯ two", v.Line(2))
	})

	t.Run("no_leading_blank_line", func(t *testing.T) {
		v2 := newVT(40, 10)
		u2 := newTestUI(t, v2, strings.NewReader(""))
		u2.UserEcho("first")
		assert.Equal(t, "❯ first", v2.Line(0))
	})
}

func TestUIScrollKeys(t *testing.T) {
	t.Parallel()

	v := newVT(40, 10)
	u := newTestUI(t, v, strings.NewReader(""))

	// inline mode leaves scrolling to the terminal, so the keys are inert
	u.mu.Lock()
	defer u.mu.Unlock()
	assert.False(t, u.render.scroll(u.page()))
	assert.Positive(t, u.page())
}

func TestUIInlinePageKeys(t *testing.T) {
	t.Parallel()

	v := newVT(60, 12)
	u := newTestUI(t, v, strings.NewReader(""))
	u.SetInput("one\ntwo\nthree")

	// caret at the end (after "three"): a page up should reach the head
	pressKey(u, key{typ: keyPageUp})
	assert.Equal(t, 0, u.editor.pos)

	// a page down from there reaches the end of text
	pressKey(u, key{typ: keyPageDown})
	assert.Equal(t, len("one\ntwo\nthree"), u.editor.pos)
}

func TestNew(t *testing.T) {
	t.Parallel()

	inR, inW, err := os.Pipe()
	require.NoError(t, err)
	outR, outW, err := os.Pipe()
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = inR.Close()
		_ = inW.Close()
		_ = outR.Close()
		_ = outW.Close()
	})

	u, err := New(Options{In: inR, Out: outW, Model: "test", MaxTokens: 1000})
	require.NoError(t, err)
	t.Cleanup(u.Close)

	assert.Equal(t, ModePlain, u.Mode())
	w, _ := u.render.size()
	assert.Equal(t, defaultWidth, w)

	t.Run("input_reaches_messages", func(t *testing.T) {
		_, err := inW.WriteString("  \nhello\n") // blank lines are skipped
		require.NoError(t, err)

		// drain messages so the pump never blocks, assert on what lands
		var got atomic.Value
		go func() {
			for msg := range u.Messages() {
				got.Store(msg)
			}
		}()
		require.Eventually(t, func() bool { return got.Load() == "hello" }, time.Second, testPoll)
	})

	t.Run("output_reaches_the_writer", func(t *testing.T) {
		u.UserEcho("echoed")

		buf := make([]byte, 64)
		n, err := outR.Read(buf)
		require.NoError(t, err)
		assert.Contains(t, string(buf[:n]), "echoed")
	})

	t.Run("close_is_idempotent", func(t *testing.T) {
		u.Close()
		assert.True(t, u.closed)
		u.Close() // a second close must not deadlock on the lock
	})
}

// gateWriter blocks its first write until released, so a test can hold one
// write mid-flight and observe what a second writer does meanwhile.
type gateWriter struct {
	entered chan struct{}
	release chan struct{}
	mu      sync.Mutex
	buf     strings.Builder
	once    sync.Once
}

func newGateWriter() *gateWriter {
	return &gateWriter{entered: make(chan struct{}), release: make(chan struct{})}
}

func (w *gateWriter) Write(p []byte) (int, error) {
	w.once.Do(func() {
		w.entered <- struct{}{}
		<-w.release
	})
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.Write(p)
}

func (w *gateWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.String()
}

func TestTerminalWriter(t *testing.T) {
	t.Parallel()

	t.Run("writes_serialize_with_frames", func(t *testing.T) {
		g := newGateWriter()
		u := withTimer(&UI{
			theme:    NewTheme(ColorNone, DefaultPalette()),
			render:   newTestInlineAt(g, 80, 24),
			mode:     ModeInline,
			in:       strings.NewReader(""),
			inFd:     -1,
			msgs:     make(chan string),
			controls: make(chan Control, 4),
			done:     make(chan struct{}),
		})
		t.Cleanup(u.Close)

		w := u.TerminalWriter()
		osc := "\x1b]52;c;" + strings.Repeat("a", 64) + "\x07"
		wrote := make(chan error, 1)
		go func() {
			_, err := w.Write([]byte(osc))
			wrote <- err
		}()
		<-g.entered // the escape write now holds u.mu inside the renderer
		if u.mu.TryLock() {
			u.mu.Unlock()
			t.Error("the UI lock was free while a terminal write was in flight")
		}
		close(g.release) // the escape finishes, only then may the frame paint
		var painted sync.WaitGroup
		painted.Add(1)
		go func() {
			defer painted.Done()
			u.UserEcho("frame")
		}()
		require.NoError(t, <-wrote)
		painted.Wait()

		// the escape landed whole ahead of the frame, never interleaved with it
		out := g.String()
		assert.True(t, strings.HasPrefix(out, osc))
		assert.Contains(t, out[len(osc):], "frame")
	})

	t.Run("closed_ui_refuses", func(t *testing.T) {
		u, out := newRecordingUI(t, strings.NewReader(""))
		u.Close()

		n, err := u.TerminalWriter().Write([]byte("\x1b]52;c;aGVsbG8=\x07"))
		require.ErrorIs(t, err, ErrTerminalClosed)
		assert.Zero(t, n)
		assert.NotContains(t, out.String(), "52;c;")
	})
}

func TestUIResume(t *testing.T) {
	t.Parallel()

	v := newVT(40, 10)
	u := newTestUI(t, v, strings.NewReader(""))
	u.UserEcho("kept")
	require.Equal(t, "❯ kept", u.line(v, 0))

	u.mu.Lock()
	u.render.suspend(u.inFd)
	u.mu.Unlock()
	require.Empty(t, u.line(v, 1))

	u.resume()
	assert.Equal(t, "❯ kept", u.line(v, 0))
	assert.Contains(t, u.snapshot(v), "/1k · test")
}

func TestUISafeGo(t *testing.T) {
	if os.Getenv("TUI_PANIC_CHILD") == "1" {
		u := newTestUI(t, newVT(40, 10), strings.NewReader(""))
		u.safeGo(func() {
			u.mu.Lock()
			defer u.mu.Unlock()
			panic("boom")
		})
		select {} // the panic must take the process down
	}
	t.Parallel()

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	t.Cleanup(cancel)

	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=TestUISafeGo", "-test.timeout=20s")
	cmd.Env = append(os.Environ(), "TUI_PANIC_CHILD=1")
	out, err := cmd.CombinedOutput()

	require.Error(t, err)
	assert.Contains(t, string(out), "boom")
	assert.NotContains(t, string(out), "test timed out")
}

func TestAfterSafePanicRestoresTerminal(t *testing.T) {
	t.Parallel()

	u := newTestUI(t, newVT(40, 10), strings.NewReader(""))
	var fire func()
	u.afterDelay = func(_ time.Duration, fn func()) *time.Timer {
		fire = fn // hold the wrapped callback instead of arming a real timer
		return nil
	}
	_ = u.afterSafe(0, func() { panic("boom") })

	require.PanicsWithValue(t, "boom", fire)
	assert.True(t, u.closed) // Close ran before the re-panic unwound
}

// boomCommit forces the commit path to fail, so a panic can be raised inside a
// u.mu-locked region.
type boomCommit struct{ renderer }

func (boomCommit) commit([]histLine) { panic("boom") }

func TestUIToolStartDonePanicRestoresTerminal(t *testing.T) {
	t.Parallel()

	v := newVT(40, 10)
	u := newTestUI(t, v, strings.NewReader(""))
	done := u.ToolStart("c1", "bash", "bash: x")

	u.mu.Lock()
	u.render = boomCommit{u.render}
	u.mu.Unlock()

	// the done hook runs on a caller goroutine: its panic must restore the
	// terminal and not deadlock on a held lock
	require.PanicsWithValue(t, "boom", func() { done("line\n") })
	assert.True(t, u.closed)       // Close ran before the re-panic unwound
	assert.True(t, u.mu.TryLock()) // the deferred unlock released mu, a held lock would fail fast
	u.mu.Unlock()
}

func TestUIReadLines(t *testing.T) {
	t.Parallel()

	// well past bufio.Scanner's 64 KB default, which used to drop the line
	huge := strings.Repeat("x", 200_000)

	pr, pw := io.Pipe()
	u := withTimer(&UI{mode: ModePlain, in: pr, msgs: make(chan string), done: make(chan struct{})})
	startPlainInput(u)
	t.Cleanup(func() { _ = pr.Close() })

	go func() {
		_, _ = pw.Write([]byte(huge + "\n"))
		_ = pw.Close()
	}()

	require.Eventually(t, func() bool {
		select {
		case msg := <-u.Messages():
			return msg == huge
		default:
			return false
		}
	}, time.Second, testPoll)
}

func TestUIClose(t *testing.T) {
	t.Parallel()

	t.Run("plain_mode_open_source", func(t *testing.T) {
		v := newVT(40, 10)
		pr, pw, err := os.Pipe()
		require.NoError(t, err)
		t.Cleanup(func() {
			require.NoError(t, pr.Close())
			require.NoError(t, pw.Close())
		})

		u := withTimer(&UI{
			theme:  NewTheme(ColorNone, DefaultPalette()),
			render: newTestInline(v),
			mode:   ModePlain,
			in:     pr,
			inFd:   -1,
			msgs:   make(chan string),
			done:   make(chan struct{}),
		})
		lines := startPlainInput(u)

		// a submission before Close still lands
		_, err = pw.WriteString("hello\n")
		require.NoError(t, err)
		select {
		case got := <-u.Messages():
			assert.Equal(t, "hello", got)
		case <-time.After(time.Second):
			t.Fatal("the typed line never arrived")
		}

		u.Close()
		require.Eventually(t, func() bool { return isClosed(u.Messages()) }, time.Second, testPoll)
		require.Eventually(t, func() bool { return isClosed(lines) }, time.Second, testPoll)
	})

	t.Run("terminal_input_open_source", func(t *testing.T) {
		v := newVT(40, 10)
		pr, pw, err := os.Pipe()
		require.NoError(t, err)
		t.Cleanup(func() {
			require.NoError(t, pr.Close())
			require.NoError(t, pw.Close())
		})

		u := newTestUI(t, v, pr)

		// a submission before Close still lands
		_, err = pw.WriteString("hi\r")
		require.NoError(t, err)
		select {
		case got := <-u.Messages():
			assert.Equal(t, "hi", got)
		case <-time.After(time.Second):
			t.Fatal("Enter never submitted the typed line")
		}

		u.Close()
		// keys closing proves run ended, reads closing proves its read pump ended
		require.Eventually(t, func() bool { return isClosed(u.Messages()) }, time.Second, testPoll)
		require.Eventually(t, func() bool { return isClosed(u.reader.keys) }, time.Second, testPoll)
		require.Eventually(t, func() bool { return isClosed(u.reader.reads) }, time.Second, testPoll)
	})

	t.Run("stalled_key_stream", func(t *testing.T) {
		// io.Pipe reads cannot be deadline-aborted, so the read pump stays parked
		// on the source and reads never closes. run still ends on abort, so keys
		// and Messages close.
		v := newVT(40, 10)
		pr, pw := io.Pipe() // pw stays open, so the pump parks on the source past Close
		t.Cleanup(func() { _ = pw.Close() })
		u := newTestUI(t, v, pr)

		u.Close()
		require.Eventually(t, func() bool { return isClosed(u.Messages()) }, time.Second, testPoll)
		require.Eventually(t, func() bool { return isClosed(u.reader.keys) }, time.Second, testPoll)
	})
}

func TestUISearchOverlay(t *testing.T) {
	t.Parallel()

	v := newVT(60, 10)
	pr, _ := io.Pipe() // stays open so the key loop never emits a spurious EOF
	u := newTestUI(t, v, pr)
	u.SetHistorySearch(func() []SearchItem {
		return []SearchItem{
			{Text: "fix the retry loop", Detail: "2026-01-02 03:04 UTC"},
			{Text: "add a test\nfor retries"},
		}
	})

	t.Run("ctrl_r_opens_overlay", func(t *testing.T) {
		searchPress(u, key{typ: keyReverseSearch})
		u.waitOpenSearch(t)
		assert.Contains(t, strutil.StripANSI(v.Line(1)), "(reverse-i-search)`':")
	})

	t.Run("typing_narrows", func(t *testing.T) {
		searchPress(u, key{typ: keyRune, text: "retry"})
		// the header shows the query and detail, the full match renders below it
		assert.Contains(t, strutil.StripANSI(v.Line(1)), "(reverse-i-search)`retry':  2026-01-02 03:04 UTC")
		assert.Contains(t, v.Line(2), "fix the retry loop")
	})

	t.Run("enter_fills_editor_without_submitting", func(t *testing.T) {
		submit := searchPress(u, key{typ: keyEnter})
		assert.Nil(t, submit)
		require.Nil(t, u.search)
		assert.Equal(t, "fix the retry loop", u.editor.Value())
		assert.Equal(t, len("fix the "), u.editor.pos)
	})
}

func TestUISearchingReportsOverlayActivity(t *testing.T) {
	t.Parallel()

	v := newVT(60, 10)
	pr, _ := io.Pipe() // stays open so the key loop never emits a spurious EOF
	u := newTestUI(t, v, pr)
	u.SetHistorySearch(func() []SearchItem { return []SearchItem{{Text: "fix the retry loop"}} })

	open, at := u.Searching()
	assert.False(t, open)
	assert.True(t, at.IsZero())

	searchPress(u, key{typ: keyReverseSearch})
	u.waitOpenSearch(t)
	open, at = u.Searching()
	require.True(t, open)
	require.False(t, at.IsZero())

	// every key the overlay consumes re-anchors the activity timestamp
	searchPress(u, key{typ: keyRune, text: "re"})
	open, next := u.Searching()
	require.True(t, open)
	assert.True(t, next.After(at))

	searchPress(u, key{typ: keyEnter}) // accept: the overlay closes, the editor holds the match
	open, _ = u.Searching()
	assert.False(t, open)
	assert.Equal(t, "fix the retry loop", u.editor.Value())
}

func TestUISearchOverlayEscapeLeavesBuffer(t *testing.T) {
	t.Parallel()

	v := newVT(60, 10)
	pr, _ := io.Pipe() // stays open so the key loop never emits a spurious EOF
	u := newTestUI(t, v, pr)
	u.SetHistorySearch(func() []SearchItem { return []SearchItem{{Text: "typed already"}} })

	// a pre-existing buffer must survive Esc from the search overlay
	searchPress(u, key{typ: keyRune, text: "keep me"}) // seed the buffer through the editor
	searchPress(u, key{typ: keyReverseSearch})
	u.waitOpenSearch(t)

	searchPress(u, key{typ: keyEscape})

	assert.Nil(t, u.search)
	assert.Equal(t, "keep me", u.editor.Value())
}

func TestUISearchEscapeSelectsThenClears(t *testing.T) {
	t.Parallel()

	v := newVT(60, 10)
	pr, _ := io.Pipe() // stays open so the key loop never emits a spurious EOF
	u := newTestUI(t, v, pr)
	u.SetHistorySearch(func() []SearchItem {
		return []SearchItem{{Text: "found prompt"}}
	})

	searchPress(u, key{typ: keyReverseSearch})
	u.waitOpenSearch(t)
	searchPress(u, key{typ: keyRune, text: "foun"}) // narrow to the match so current() holds

	t.Run("first_selects_second_clears", func(t *testing.T) {
		// first Escape selects the highlighted prompt and closes the overlay
		searchPress(u, key{typ: keyEscape})
		require.Nil(t, u.search)
		assert.Equal(t, "found prompt", u.editor.Value())
		assert.Equal(t, 0, u.editor.pos)

		// second Escape clears the now-selected prompt
		searchPress(u, key{typ: keyEscape})
		assert.Empty(t, u.editor.Value())
	})
}

func TestUISearchArrowCommits(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name        string
		prompt      string // the narrowed prompt label to expect in the field
		older       string // second history entry, recalled after Up scrolls past the newest
		browseOlder bool   // whether subsequent Up presses walk back through older prompts
		k           keyType
		wantPos     int // caret offset after the commit press
	}{
		{"down_commits", "fix the newest prompt", "older prompt", false, keyDown, len("fix the ")},
		{"up_commits_then_browses", "fix the newest recorded", "older recorded", true, keyUp, len("fix the ")},
		{"left_edits_match", "fix the newest recorded", "older recorded", false, keyLeft, 7},
		{"right_edits_match", "fix the newest recorded", "older recorded", false, keyRight, 9},
		{"word_left_edits_match", "fix the newest recorded", "older recorded", false, keyWordLeft, 4},
		{"word_right_edits_match", "fix the newest recorded", "older recorded", false, keyWordRight, 14},
		{"home_edits_match", "fix the newest recorded", "older recorded", false, keyHome, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := newVT(60, 10)
			pr, _ := io.Pipe() // stays open so the key loop never emits a spurious EOF
			u := newTestUI(t, v, pr)
			items := []SearchItem{{Text: tc.prompt}, {Text: tc.older}}
			u.SetHistorySearch(func() []SearchItem { return items })

			// type a filter so there is something to select, with an empty query nothing shows
			searchPress(u, key{typ: keyReverseSearch})
			u.waitOpenSearch(t)
			searchPress(u, key{typ: keyRune, text: "ne"}) // narrows to the newest prompt

			submit := searchPress(u, key{typ: tc.k})
			assert.Nil(t, submit)
			require.Nil(t, u.search)
			assert.Equal(t, tc.prompt, u.editor.Value())
			assert.Equal(t, tc.wantPos, u.editor.pos) // caret moves off the match it landed on

			if !tc.browseOlder {
				return // Down stops once the prompt is committed
			}

			// subsequent presses are cursor-first: the caret must reach the prompt's start
			// before history can scroll, so stepping older takes two presses.
			submit = searchPress(u, key{typ: keyUp})
			assert.Nil(t, submit)
			assert.Equal(t, tc.prompt, u.editor.Value())
			assert.Equal(t, 0, u.editor.pos)         // first up moves the caret to the prompt's start
			submit = searchPress(u, key{typ: keyUp}) // at the edge: arms the async list load
			assert.Nil(t, submit)
			u.waitPromptNav(t)
			submit = searchPress(u, key{typ: keyUp}) // the load landed: recall the newest (same text)
			assert.Nil(t, submit)
			assert.Equal(t, tc.prompt, u.editor.Value())
			submit = searchPress(u, key{typ: keyUp})
			assert.Nil(t, submit)
			assert.Equal(t, 0, u.editor.pos) // recalled text again ends at its caret, Up reaches the start first
			submit = searchPress(u, key{typ: keyUp})
			assert.Nil(t, submit)
			assert.Equal(t, tc.older, u.editor.Value())
		})
	}
}

func TestUIPromptHistory(t *testing.T) {
	t.Parallel()

	// newNavUI wires both recall sources: items feed Ctrl+R, arrow feeds plain
	// ↑/↓. A nil arrow leaves the search texts as the arrow scope, matching the
	// fresh-session fallback.
	newNavUI := func(items []SearchItem, arrow []string) *UI {
		v := newVT(40, 10)
		pr, _ := io.Pipe() // stays open so the key loop never emits a spurious EOF
		u := newTestUI(t, v, pr)
		u.SetHistorySearch(func() []SearchItem { return items })
		if arrow != nil {
			u.SetPromptHistory(func() []string { return arrow })
		}
		return u
	}
	// Every armBrowse case starts recorded-prompt browsing from a typed draft (↑
	// to the buffer's start, then once more onto the newest entry), then replaces
	// the buffer some other way and requires an edge ↓ to keep the new content
	// instead of restoring the held draft over it.
	armBrowse := func(u *UI) {
		u.SetInput("draft")
		pressKey(u, key{typ: keyUp}) // caret to the buffer's start
		require.Equal(t, 0, u.editor.pos)
		pressKey(u, key{typ: keyUp}) // at the edge: arms the async list load
		u.waitPromptNav(t)
		pressKey(u, key{typ: keyUp}) // recall the newest recorded prompt
		require.True(t, u.browsingPrompts())
	}

	t.Run("plain_arrows_scroll_fallback", func(t *testing.T) {
		u := newNavUI([]SearchItem{
			{Text: "third"}, // newest first, as the provider returns them
			{Text: "second"},
			{Text: "first"}, // oldest
		}, nil)

		// plain ↑ is cursor-first: each recall fills the field with its caret at the
		// end, so stepping older takes two presses. The first edge ↑ arms the async
		// list load and falls back; once it lands the original rhythm resumes. One
		// Up reaches the start of the recalled line (moving nothing else), a second
		// recalls the next entry.
		submit := searchPress(u, key{typ: keyUp}) // arms the list load, falls back
		assert.Nil(t, submit)
		u.waitPromptNav(t)
		searchPress(u, key{typ: keyUp})
		assert.Equal(t, "third", u.editor.Value())

		searchPress(u, key{typ: keyUp}) // caret to start of "third"
		assert.Equal(t, "third", u.editor.Value())
		assert.Equal(t, 0, u.editor.pos)
		searchPress(u, key{typ: keyUp})
		assert.Equal(t, "second", u.editor.Value())

		searchPress(u, key{typ: keyUp}) // caret to start of "second"
		searchPress(u, key{typ: keyUp})
		assert.Equal(t, "first", u.editor.Value())

		// at the oldest there is nothing more to recall. Up just moves within it.
		searchPress(u, key{typ: keyUp}) // caret to start of "first"
		assert.Equal(t, "first", u.editor.Value())
		assert.Equal(t, 0, u.editor.pos)
		searchPress(u, key{typ: keyUp})
		assert.Equal(t, "first", u.editor.Value())

		// ↓ is cursor-first too: the caret sits at the start of "first". One Down moves
		// it back to the end before further Downs return newer toward the live draft.
		searchPress(u, key{typ: keyDown})
		assert.Equal(t, "first", u.editor.Value())
		assert.Equal(t, len("first"), u.editor.pos)
		searchPress(u, key{typ: keyDown})
		assert.Equal(t, "second", u.editor.Value())
		searchPress(u, key{typ: keyDown})
		assert.Equal(t, "third", u.editor.Value())
		searchPress(u, key{typ: keyDown})
		assert.Empty(t, u.editor.Value())
	})

	t.Run("empty_list_falls_back_to_search", func(t *testing.T) {
		// a fresh session has no prompts of its own: an empty arrow list must not
		// strand arrows on editor history when the search scope has entries
		u := newNavUI([]SearchItem{{Text: "cross session"}}, []string{})

		searchPress(u, key{typ: keyUp}) // arms the list load, falls back
		u.waitPromptNav(t)
		searchPress(u, key{typ: keyUp})
		assert.Equal(t, "cross session", u.editor.Value())
	})

	t.Run("own_list_shadows_search", func(t *testing.T) {
		// a non-empty arrow list is the whole recall set: search entries stay out
		// of plain ↑/↓ so each gesture keeps its own scope
		u := newNavUI([]SearchItem{{Text: "cross session"}}, []string{"session own"})

		searchPress(u, key{typ: keyUp}) // arms the list load, falls back
		u.waitPromptNav(t)
		searchPress(u, key{typ: keyUp})
		assert.Equal(t, "session own", u.editor.Value())
		searchPress(u, key{typ: keyUp}) // caret to start, already at the oldest
		searchPress(u, key{typ: keyUp})
		assert.Equal(t, "session own", u.editor.Value()) // nothing older: the list holds
	})

	t.Run("search_accept_disarms_browse", func(t *testing.T) {
		u := newNavUI([]SearchItem{{Text: "alpha"}, {Text: "beta older"}}, nil)
		armBrowse(u)

		searchPress(u, key{typ: keyReverseSearch})
		u.waitOpenSearch(t)
		searchPress(u, key{typ: keyRune, text: "a"}) // narrows to both entries
		submit := searchPress(u, key{typ: keyEnter}) // accepts "alpha", caret on the match
		assert.Nil(t, submit)
		require.False(t, u.browsingPrompts())

		searchPress(u, key{typ: keyDown}) // cursor-first: this one moves past the match
		searchPress(u, key{typ: keyDown})
		assert.Equal(t, "alpha", u.editor.Value())
	})

	t.Run("search_nomatch_keeps_browse", func(t *testing.T) {
		u := newNavUI([]SearchItem{{Text: "alpha"}}, nil)
		armBrowse(u)

		// closing without a match replaces nothing, so the browse must stay armed:
		// disarming here would strand the held draft with no way back to it
		searchPress(u, key{typ: keyReverseSearch})
		u.waitOpenSearch(t)
		searchPress(u, key{typ: keyRune, text: "z"}) // matches nothing
		searchPress(u, key{typ: keyDown})            // select-close, editor untouched
		require.True(t, u.browsingPrompts())
		assert.Equal(t, "alpha", u.editor.Value())

		searchPress(u, key{typ: keyDown}) // the browse continues toward the live buffer
		assert.Equal(t, "draft", u.editor.Value())
	})

	t.Run("set_input_disarms_browse", func(t *testing.T) {
		u := newNavUI([]SearchItem{{Text: "alpha"}}, nil)
		armBrowse(u)

		u.SetInput("host text")
		require.False(t, u.browsingPrompts())
		searchPress(u, key{typ: keyDown})
		assert.Equal(t, "host text", u.editor.Value())
	})

	t.Run("prepend_input_disarms_browse", func(t *testing.T) {
		u := newNavUI([]SearchItem{{Text: "alpha"}}, nil)
		armBrowse(u)

		u.PrependInput("queued line")
		require.False(t, u.browsingPrompts())
		searchPress(u, key{typ: keyDown})
		assert.Equal(t, "queued line\nalpha", u.editor.Value())
	})

	t.Run("esc_clear_disarms_browse", func(t *testing.T) {
		u := newNavUI([]SearchItem{{Text: "alpha"}}, nil)
		armBrowse(u)

		pressKey(u, key{typ: keyEscape})
		assert.Empty(t, u.editor.Value())
		searchPress(u, key{typ: keyDown})
		assert.Empty(t, u.editor.Value()) // the cleared draft must not come back
	})

	t.Run("ctrl_c_clear_disarms_browse", func(t *testing.T) {
		u := newNavUI([]SearchItem{{Text: "alpha"}}, nil)
		armBrowse(u)

		pressKey(u, key{typ: keyInterrupt})
		assert.Empty(t, u.editor.Value())
		searchPress(u, key{typ: keyDown})
		assert.Empty(t, u.editor.Value()) // the cleared draft must not come back
	})

	t.Run("undo_restore_disarms_browse", func(t *testing.T) {
		u := newNavUI([]SearchItem{{Text: "alpha"}, {Text: "beta older"}}, nil)
		armBrowse(u)

		pressKey(u, key{typ: keyKillLine}) // kill the recalled entry, snapshotting it
		assert.Empty(t, u.editor.Value())
		pressKey(u, key{typ: keyUndo}) // restore it
		assert.Equal(t, "alpha", u.editor.Value())
		require.False(t, u.browsingPrompts())

		searchPress(u, key{typ: keyDown}) // cursor-first: an edge arrow must hold the restore
		assert.Equal(t, "alpha", u.editor.Value())
		searchPress(u, key{typ: keyUp}) // caret to the restored buffer's start
		searchPress(u, key{typ: keyUp}) // at the edge: no stale older entry either
		assert.Equal(t, "alpha", u.editor.Value())
	})

	t.Run("whitespace_enter_disarms_browse", func(t *testing.T) {
		u := newNavUI([]SearchItem{{Text: "alpha"}}, nil)
		armBrowse(u)

		for range "alpha" { // edit the recalled entry down to a lone space
			pressKey(u, key{typ: keyBackspace})
		}
		searchPress(u, key{typ: keyRune, text: " "})
		submit := searchPress(u, key{typ: keyEnter}) // nothing sent, buffer still cleared
		assert.Nil(t, submit)
		searchPress(u, key{typ: keyDown})
		assert.Empty(t, u.editor.Value())
	})

	t.Run("set_input_disarms_fallback", func(t *testing.T) {
		u := newNavUI(nil, nil) // no recorded prompts: arrows fall back to editor history
		u.SetInput("sent line")
		searchPress(u, key{typ: keyEnter}) // records it in the editor's own history
		require.Len(t, u.editor.history, 1)

		u.SetInput("draft")
		pressKey(u, key{typ: keyUp}) // caret to the buffer's start
		pressKey(u, key{typ: keyUp}) // HistoryPrev recalls "sent line"
		assert.Equal(t, "sent line", u.editor.Value())

		u.SetInput("host text") // a host replacement disarms the fallback too
		searchPress(u, key{typ: keyDown})
		assert.Equal(t, "host text", u.editor.Value())
	})

	t.Run("undo_restore_disarms_fallback", func(t *testing.T) {
		u := newNavUI(nil, nil) // no recorded prompts: arrows fall back to editor history
		u.SetInput("sent line")
		searchPress(u, key{typ: keyEnter}) // records it in the editor's own history
		require.Len(t, u.editor.history, 1)

		u.SetInput("draft")
		pressKey(u, key{typ: keyUp}) // caret to the buffer's start
		pressKey(u, key{typ: keyUp}) // HistoryPrev recalls "sent line", stashing the draft

		pressKey(u, key{typ: keyKillLine})
		pressKey(u, key{typ: keyUndo}) // restore: must disarm the fallback browse too
		assert.Equal(t, "sent line", u.editor.Value())
		searchPress(u, key{typ: keyDown})
		assert.Equal(t, "sent line", u.editor.Value()) // the stashed draft must not come back
	})
}

func TestUIPromptHistoryEchoRetires(t *testing.T) {
	t.Parallel()

	// newEchoUI wires the arrows onto a list the test retargets, the way a
	// transcript-derived index grows when the shared session records a prompt.
	newEchoUI := func(t *testing.T) (*UI, func([]string)) {
		t.Helper()

		var mu sync.Mutex
		var list []string
		pr, _ := io.Pipe() // stays open so the key loop never emits a spurious EOF
		u := newTestUI(t, newVT(40, 10), pr)
		u.SetPromptHistory(func() []string {
			mu.Lock()
			defer mu.Unlock()
			return list
		})
		set := func(next []string) {
			mu.Lock()
			list = next
			mu.Unlock()
		}
		return u, set
	}
	// recallNewest arms the async list load at the buffer's edge, waits for it,
	// then recalls the newest entry.
	recallNewest := func(u *UI) {
		t.Helper()
		pressKey(u, key{typ: keyUp}) // caret to the buffer's start
		pressKey(u, key{typ: keyUp}) // at the edge: arms the list load
		u.waitPromptNav(t)
		pressKey(u, key{typ: keyUp}) // recall the newest recorded prompt
	}

	t.Run("cached list retires", func(t *testing.T) {
		u, set := newEchoUI(t)
		set([]string{"old newest", "old older"})
		u.SetInput("draft")

		recallNewest(u)
		require.Equal(t, "old newest", u.editor.Value())
		pressKey(u, key{typ: keyDown}) // back to the live draft

		set([]string{"fresh prompt", "old newest", "old older"})
		u.UserEcho("fresh prompt") // the other surface's submission paints here

		recallNewest(u)
		assert.Equal(t, "fresh prompt", u.editor.Value())
	})

	t.Run("empty scope reloads", func(t *testing.T) {
		u, set := newEchoUI(t)
		u.SetInput("draft")

		pressKey(u, key{typ: keyUp}) // arms a load over an empty scope
		pressKey(u, key{typ: keyUp})
		u.waitPromptNav(t)
		pressKey(u, key{typ: keyUp}) // empty: falls back to editor history

		set([]string{"late prompt"})
		u.UserEcho("late prompt")

		recallNewest(u)
		assert.Equal(t, "late prompt", u.editor.Value())
	})

	t.Run("mid browse keeps its list", func(t *testing.T) {
		u, set := newEchoUI(t)
		set([]string{"old newest", "old older"})
		u.SetInput("draft")

		recallNewest(u)
		u.UserEcho("fresh prompt") // arrives while the old list is under thumbs

		pressKey(u, key{typ: keyUp}) // caret to the recalled prompt's start
		pressKey(u, key{typ: keyUp}) // still the cached list: the older entry
		assert.Equal(t, "old older", u.editor.Value())
		pressKey(u, key{typ: keyDown}) // back toward the live buffer: the older entry first
		pressKey(u, key{typ: keyDown}) // the episode ends at the live draft

		set([]string{"fresh prompt", "old newest", "old older"})
		recallNewest(u) // the retired scope reloads for the next episode
		assert.Equal(t, "fresh prompt", u.editor.Value())
	})

	t.Run("load in flight retires", func(t *testing.T) {
		var mu sync.Mutex
		list := []string{"old newest"}
		var calls int
		parked, release := make(chan struct{}), make(chan struct{})
		pr, _ := io.Pipe() // stays open so the key loop never emits a spurious EOF
		u := newTestUI(t, newVT(40, 10), pr)
		u.SetPromptHistory(func() []string {
			mu.Lock()
			calls++
			n, l := calls, list
			mu.Unlock()
			if n == 1 {
				close(parked)
				<-release                     // park the first load so the echo lands mid-flight
				return []string{"old newest"} // what the source held when the load started
			}
			return l
		})
		u.SetInput("draft")

		pressKey(u, key{typ: keyUp})
		pressKey(u, key{typ: keyUp}) // arms the load; the provider parks
		<-parked
		u.UserEcho("fresh prompt") // lands before the list delivers
		mu.Lock()
		list = []string{"fresh prompt", "old newest"}
		mu.Unlock()
		close(release)
		u.waitPromptNav(t) // the parked delivery lands and retires its own stale list

		recallNewest(u)
		assert.Equal(t, "fresh prompt", u.editor.Value())
	})
}

func TestUIUpArrowFillsLastSentMessage(t *testing.T) {
	t.Parallel()

	v := newVT(40, 10)
	pr, pw := io.Pipe()
	u := newTestUI(t, v, pr)
	go func() {
		for range u.Messages() {
		}
	}() // drain submissions so the loop keeps running

	// type and submit a message, it is recorded into editor history live.
	_, err := io.WriteString(pw, "last sent")
	require.NoError(t, err)
	_, err = io.WriteString(pw, "\r") // enter submits
	require.NoError(t, err)
	require.Eventually(t, func() bool { // submit lands via readKeys in the key loop
		u.mu.Lock()
		defer u.mu.Unlock()
		return len(u.editor.history) == 1
	}, time.Second, testPoll)

	_, err = io.WriteString(pw, "\x1b[A") // up arrow: recall the last sent message
	require.NoError(t, err)

	assert.Eventually(t, func() bool {
		u.mu.Lock()
		defer u.mu.Unlock()
		return u.editor.Value() == "last sent"
	}, time.Second, testPoll)
}

// pressKey runs one key through applyKey and repaints if it dirtied state.
func pressKey(u *UI, k key) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if _, dirty, _ := u.applyKey(k); dirty {
		u.repaint()
	}
}

// searchPress runs one key through applyKey and repaints if it dirtied state,
// returning any submitted line (search arrows select without submitting).
func searchPress(u *UI, k key) *string {
	u.mu.Lock()
	defer u.mu.Unlock()
	submit, dirty, _ := u.applyKey(k)
	if dirty {
		u.repaint()
	}
	return submit
}

// waitOpenSearch waits until the Ctrl+R overlay is up and its provider delivered.
func (u *UI) waitOpenSearch(t *testing.T) {
	t.Helper()

	require.Eventually(t, func() bool {
		u.mu.Lock()
		defer u.mu.Unlock()
		return u.search != nil && !u.search.pending
	}, time.Second, testPoll)
}

// waitPromptNav waits until an armed ↑/↓ list load settles, delivered or dropped.
func (u *UI) waitPromptNav(t *testing.T) {
	t.Helper()

	require.Eventually(t, func() bool {
		u.mu.Lock()
		defer u.mu.Unlock()
		return u.promptLoad == 0
	}, time.Second, testPoll)
}

func TestUIMultiLineArrowsAreCursorFirst(t *testing.T) {
	t.Parallel()

	const wide = 40 // no wrapping, each logical line is its own visual row

	press := func(u *UI, k key) { pressKey(u, k) }
	// point editorWidth at the emulator so arrow movement sees a stable width
	pinSize := func(v *vt, u *UI) {
		u.render.(*inlineRenderer).t.sizeFn = func() (int, int, error) { return v.w, v.h, nil }
	}
	// editor access goes through the lock: the key loop owns the same fields
	setEditor := func(u *UI, s string, pos int) {
		u.mu.Lock()
		defer u.mu.Unlock()
		u.editor.SetValue(s)
		u.editor.pos = pos
	}
	editorPos := func(u *UI) int {
		u.mu.Lock()
		defer u.mu.Unlock()
		return u.editor.pos
	}
	editorVal := func(u *UI) string {
		u.mu.Lock()
		defer u.mu.Unlock()
		return u.editor.Value()
	}

	t.Run("up_mid_first_line_goes_to_start_then_history", func(t *testing.T) {
		v := newVT(wide, 10)
		u := newTestUI(t, v, strings.NewReader(""))
		pinSize(v, u)
		setEditor(u, "hello world", 5)

		press(u, key{typ: keyUp})
		assert.Equal(t, 0, editorPos(u)) // mid-first-line up jumps to the prompt's start
		// second press at the very first character recalls history (none here -> noop)
		press(u, key{typ: keyUp})
		assert.Equal(t, 0, editorPos(u))

		u.SetHistorySearch(func() []SearchItem {
			return []SearchItem{{Text: "prior prompt"}}
		})
		press(u, key{typ: keyUp}) // still at pos 0: arms the async list load, falls back
		u.waitPromptNav(t)
		press(u, key{typ: keyUp}) // now the recall list exists
		assert.Equal(t, "prior prompt", editorVal(u))
	})

	t.Run("up_later_line_moves_to_row_above", func(t *testing.T) {
		v := newVT(wide, 10)
		u := newTestUI(t, v, strings.NewReader(""))
		pinSize(v, u)
		setEditor(u, "abcd\nefgh", 7) // 'g' on the second line
		press(u, key{typ: keyUp})
		assert.Equal(t, 2, editorPos(u)) // moves up to the same column on the first line
	})

	t.Run("down_mid_last_line_goes_to_end_then_history", func(t *testing.T) {
		v := newVT(wide, 10)
		u := newTestUI(t, v, strings.NewReader(""))
		pinSize(v, u)
		setEditor(u, "hello world", 5)

		press(u, key{typ: keyDown})
		assert.Equal(t, len("hello world"), editorPos(u)) // mid-last-line down jumps to the prompt's end
		// second press at the very end walks toward newer history (none -> noop)
		press(u, key{typ: keyDown})
		assert.Equal(t, len("hello world"), editorPos(u))

		// with a recall list installed, an Up at the start recalls newer. A Down then
		// returns toward (and finally restores) the held live draft.
		u.SetHistorySearch(func() []SearchItem {
			return []SearchItem{{Text: "next prompt"}}
		})
		press(u, key{typ: keyUp}) // move to the start of the current line
		assert.Equal(t, 0, editorPos(u))
		press(u, key{typ: keyUp}) // at the start: arms the async list load, falls back
		u.waitPromptNav(t)
		press(u, key{typ: keyUp}) // recall the newest prompt
		assert.Equal(t, "next prompt", editorVal(u))
		press(u, key{typ: keyDown})
		assert.Equal(t, "hello world", editorVal(u)) // restores the held draft on returning to it
	})

	t.Run("down_line_before_last_moves_to_row_below", func(t *testing.T) {
		v := newVT(wide, 10)
		u := newTestUI(t, v, strings.NewReader(""))
		pinSize(v, u)
		setEditor(u, "abcd\nefgh", 2) // 'c' on the first line
		press(u, key{typ: keyDown})
		assert.Equal(t, 7, editorPos(u)) // moves down to the same column on the second line
	})
}

func TestStyleLines(t *testing.T) {
	t.Parallel()

	s := Style{open: sgr(attrDim)}

	t.Run("plain_theme_passthrough", func(t *testing.T) {
		var none Style
		assert.Equal(t, "a\nb\n", styleLines(none, "a\nb\n"))
	})

	t.Run("each_line_wrapped", func(t *testing.T) {
		assert.Equal(t, "\x1b[2ma\x1b[0m\n\x1b[2mb\x1b[0m\n", styleLines(s, "a\nb\n"))
	})

	t.Run("blank_lines_untouched", func(t *testing.T) {
		assert.Equal(t, "\x1b[2ma\x1b[0m\n\n", styleLines(s, "a\n\n"))
	})

	t.Run("empty_input", func(t *testing.T) {
		assert.Empty(t, styleLines(s, ""))
	})
}

func TestUIOnEditFiresAsyncAndExpandsPastes(t *testing.T) {
	t.Parallel()

	v := newVT(40, 10)
	pr, pw := io.Pipe()
	u := newTestUI(t, v, pr)

	var mu sync.Mutex
	var got []string
	u.SetOnEdit(func(text string) {
		mu.Lock()
		defer mu.Unlock()
		got = append(got, text)
	})

	// a large paste is stored under a placeholder, the editor holds the tiny marker
	big := strings.Repeat("a", 3000)
	u.mu.Lock()
	ph := "[pasted 1 lines #1]" // the marker a one-line paste gets
	u.pastes = []pasteEntry{{placeholder: ph, content: big}}
	u.editor.Insert(ph) // what the buffer actually contains
	u.notifyEditorEditLocked()
	u.repaint()
	u.mu.Unlock()

	// OnEdit receives the expanded paste, not the placeholder
	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return slices.Contains(got, big)
	}, time.Second, testPoll)

	_ = pw.Close()
}

func TestUIOnEditDeliversLatestValue(t *testing.T) {
	t.Parallel()

	// parkedEdit installs an OnEdit that records deliveries and parks the drain
	// inside the first one until release closes, so edits land mid-delivery.
	parkedEdit := func(u *UI, mu *sync.Mutex, got *[]string, release chan struct{}) chan struct{} {
		started := make(chan struct{})
		var once sync.Once
		u.SetOnEdit(func(text string) {
			mu.Lock()
			*got = append(*got, text)
			mu.Unlock()
			once.Do(func() {
				close(started)
				<-release
			})
		})
		return started
	}
	notify := func(u *UI, texts ...string) {
		u.mu.Lock()
		for _, text := range texts {
			u.notifyEditLocked(text)
		}
		u.mu.Unlock()
	}

	t.Run("burst_coalesces_to_latest", func(t *testing.T) {
		v := newVT(40, 10)
		pr, pw := io.Pipe()
		u := newTestUI(t, v, pr)
		var mu sync.Mutex
		var got []string
		release := make(chan struct{})
		started := parkedEdit(u, &mu, &got, release)

		notify(u, "first")
		<-started                    // the drain is parked inside the callback, the kick channel is empty
		notify(u, "second", "third") // lands mid-delivery: third must win, not second

		close(release)
		require.Eventually(t, func() bool {
			mu.Lock()
			defer mu.Unlock()
			return len(got) == 2
		}, time.Second, testPoll)
		mu.Lock()
		assert.Equal(t, []string{"first", "third"}, got)
		mu.Unlock()

		_ = pw.Close()
	})

	t.Run("changed_back_delivers_final", func(t *testing.T) {
		v := newVT(40, 10)
		pr, pw := io.Pipe()
		u := newTestUI(t, v, pr)
		var mu sync.Mutex
		var got []string
		release := make(chan struct{})
		started := parkedEdit(u, &mu, &got, release)

		notify(u, "first")
		<-started
		notify(u, "second", "first") // the editor returns to the earlier text

		close(release)
		require.Eventually(t, func() bool {
			mu.Lock()
			defer mu.Unlock()
			return len(got) == 2
		}, time.Second, testPoll)
		mu.Lock()
		assert.Equal(t, []string{"first", "first"}, got)
		mu.Unlock()

		_ = pw.Close()
	})
}

func TestUIOnEditTracksEditorChanges(t *testing.T) {
	t.Parallel()

	v := newVT(40, 10)
	pr, pw := io.Pipe()
	u := newTestUI(t, v, pr)

	var mu sync.Mutex
	var got []string
	u.SetOnEdit(func(text string) {
		mu.Lock()
		got = append(got, text)
		mu.Unlock()
	})

	u.handleKey(key{typ: keyRune, text: "a"})
	u.handleKey(key{typ: keyLeft}) // caret move, same text: no second delivery
	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(got) == 1
	}, time.Second, testPoll)
	mu.Lock()
	assert.Equal(t, []string{"a"}, got)
	mu.Unlock()

	u.SetInput("recalled")
	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(got) == 2
	}, time.Second, testPoll)

	u.PrependInput("!! ")
	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(got) == 3
	}, time.Second, testPoll)
	mu.Lock()
	assert.Equal(t, []string{"a", "recalled", "!! \nrecalled"}, got)
	mu.Unlock()

	_ = pw.Close()
}

func TestUIResizeGate(t *testing.T) {
	t.Parallel()

	setResizing := func(u *UI, on bool) {
		u.mu.Lock()
		u.resizing.Store(on)
		u.mu.Unlock()
	}

	t.Run("repaints_hold_until_the_burst_settles", func(t *testing.T) {
		v := newVT(40, 10)
		u := newTestUI(t, v, strings.NewReader(""))
		setResizing(u, true)

		u.SetStatus(Status{Tokens: 7700, MaxTokens: 10000}) // a repaint trigger, held back while resizing
		assert.NotContains(t, u.snapshot(v), "7.7k")

		u.resize()
		assert.Contains(t, u.snapshot(v), "7.7k")
		assert.False(t, u.resizing.Load())
	})

	t.Run("commits_flush_in_order_at_settle", func(t *testing.T) {
		v := newVT(40, 10)
		u := newTestUI(t, v, strings.NewReader(""))
		setResizing(u, true)

		u.UserEcho("first held line")
		u.Print("second held line")
		screen := u.snapshot(v)
		assert.NotContains(t, screen, "first held line")
		assert.NotContains(t, screen, "second held line")

		u.resize()
		screen = u.snapshot(v)
		one := strings.Index(screen, "first held line")
		two := strings.Index(screen, "second held line")
		require.NotEqual(t, -1, one)
		require.NotEqual(t, -1, two)
		assert.Less(t, one, two)
	})

	t.Run("stream_commit_during_burst_leaves_one_divider", func(t *testing.T) {
		v := newVT(40, 10)
		u := newTestUI(t, v, strings.NewReader(""))
		setResizing(u, true)

		u.Text("streamed during the burst\n\nacross two blocks")
		u.EndText()
		u.resize()

		screen := u.snapshot(v)
		assert.Contains(t, screen, "streamed during the burst")
		assert.Contains(t, screen, "across two blocks")
		var dividers int
		for line := range strings.Lines(screen) {
			if strings.TrimRight(line, " \n") == strings.Repeat(ruleChar, 39) {
				dividers++
			}
		}
		assert.Equal(t, 1, dividers)
	})

	t.Run("width_change_repaints_our_rows", func(t *testing.T) {
		v := newVT(40, 10)
		u := newTestUI(t, v, strings.NewReader(""))
		u.render.(*inlineRenderer).t.sizeFn = func() (int, int, error) { return v.w, v.h, nil }
		u.Print("committed before the resize")

		v.setSize(20, 10) // the emulator reflows, then the settled signal arrives
		u.resize()

		screen := u.snapshot(v)
		assert.Contains(t, screen, "committed before")
		assert.Equal(t, 1, strings.Count(screen, "resize"))
		var dividers int
		for line := range strings.Lines(screen) {
			if strings.TrimRight(line, " \n") == strings.Repeat(ruleChar, 19) {
				dividers++
			}
		}
		assert.Equal(t, 1, dividers)
	})

	t.Run("reset_drops_held_commits", func(t *testing.T) {
		v := newVT(40, 10)
		u := newTestUI(t, v, strings.NewReader(""))
		setResizing(u, true)

		u.UserEcho("held then dropped")
		u.Reset()
		u.resize()

		assert.NotContains(t, u.snapshot(v), "held then dropped")
	})

	t.Run("close_flushes_held_commits", func(t *testing.T) {
		v := newVT(40, 10)
		u := newTestUI(t, v, strings.NewReader(""))
		setResizing(u, true)

		u.UserEcho("held at the end of the turn")
		u.Close() // a burst overlapping the end of a turn must not swallow output

		assert.Contains(t, v.Screen(), "held at the end of the turn")
	})
}

func TestThinkingResize(t *testing.T) {
	t.Parallel()

	setResizing := func(u *UI, on bool) {
		u.mu.Lock()
		u.resizing.Store(on)
		u.mu.Unlock()
	}
	countDividers := func(screen string, width int) int {
		var n int
		for line := range strings.Lines(screen) {
			if strings.TrimRight(line, " \n") == strings.Repeat(ruleChar, width-1) {
				n++
			}
		}
		return n
	}

	t.Run("preview_survives_width_change", func(t *testing.T) {
		v := newVT(40, 10)
		u := newTestUI(t, v, strings.NewReader(""))
		u.render.(*inlineRenderer).t.sizeFn = func() (int, int, error) { return v.w, v.h, nil }
		u.Thinking("a long reasoning tail that wraps across the forty column width here")
		screen := u.snapshot(v)
		assert.Contains(t, screen, "reasoning")

		v.setSize(20, 12) // reflows, then the settled signal arrives
		u.resize()
		screen = u.snapshot(v)
		assert.Contains(t, screen, "reasoning")
		assert.Equal(t, 1, countDividers(screen, 20))

		// further deltas still stream against the settled grid
		u.Thinking(" more")
		screen = u.snapshot(v)
		assert.Contains(t, screen, "more")
	})

	t.Run("commits_during_burst_flush_in_order", func(t *testing.T) {
		v := newVT(40, 10)
		u := newTestUI(t, v, strings.NewReader(""))
		setResizing(u, true)

		// thinking deltas complete a line while the burst holds repaints/commits
		u.Thinking("first held reasoning\nsecond")
		screen := u.snapshot(v)
		assert.NotContains(t, screen, "first held reasoning")

		u.resize() // settle flushes deferred commits in order and redraws the preview
		screen = u.snapshot(v)
		one := strings.Index(screen, "first held reasoning")
		two := strings.Index(screen, "second")
		require.NotEqual(t, -1, one)
		require.NotEqual(t, -1, two)
		assert.Less(t, one, two)
		assert.Equal(t, 1, countDividers(screen, 40))
	})
}

func TestCommitSanitizesToolOutput(t *testing.T) {
	t.Parallel()

	v := newVT(40, 10)
	u := newTestUI(t, v, strings.NewReader(""))

	u.Output("c1", "\x1b[2Jwiping\x1b[5A up\r\n\x1b[31mred line\x1b[0m\r\n")
	u.EndOutput()

	screen := u.snapshot(v)
	assert.NotContains(t, screen, "\x1b")
	assert.Contains(t, screen, "wiping up")
	assert.Contains(t, screen, "red line")
	for _, row := range v.scrollback {
		assert.NotContains(t, row, "\x1b[2J")
		assert.NotContains(t, row, "\x1b[5A")
	}
	row, col := u.cursor(v)
	assert.Equal(t, 0, col)
	assert.Equal(t, strings.Repeat(ruleChar, 39), v.Line(row))
}

// countRules counts rows made up entirely of the divider glyph, at any width:
// a reflowed divider can be left spread across several rows.
func countRules(screen string) int {
	var n int
	for line := range strings.Lines(screen) {
		if l := strings.TrimRight(line, " \n"); l != "" && strings.Trim(l, ruleChar) == "" {
			n++
		}
	}
	return n
}

func TestUIResizeStorm(t *testing.T) {
	t.Parallel()

	v := newVT(48, 12)
	u := newTestUI(t, v, strings.NewReader(""))
	u.render.(*inlineRenderer).t.sizeFn = func() (int, int, error) { return v.w, v.h, nil }

	history := []string{"alpha", "bravo", "charlie", "delta"}
	for _, l := range history {
		u.Print(l)
	}
	done := u.ToolStart("c1", "write", "write notes.go")
	t.Cleanup(func() { done("") })

	for _, w := range []int{20, 33, 15, 40, 26} {
		v.setSize(w, 12)
		u.mu.Lock()
		u.resizing.Store(true) // the SIGWINCH arrived, and the burst is in flight
		u.mu.Unlock()
		u.SetActivity("write", "writing \u4e16\u754c notes.go \x1b[2B streaming") // gated: draws nothing
		u.resize()                                                                // the debounce settled

		screen := u.snapshot(v)
		assert.Equal(t, 1, countRules(screen), "width %d", w)
		for _, l := range history {
			// on screen or scrolled into the terminal's scrollback, never twice
			assert.LessOrEqual(t, strings.Count(screen, l), 1, "%q at width %d", l, w)
		}
		// the settled redraw parks on the block's top: the divider row itself
		row, col := u.cursor(v)
		assert.Equal(t, 0, col, "width %d", w)
		assert.Equal(t, strings.Repeat(ruleChar, max(v.w-1, 1)), v.Line(row), "width %d", w)
	}

	screen := u.snapshot(v)
	assert.Contains(t, screen, "write notes.go")
	assert.Contains(t, screen, "writing \u4e16\u754c notes.go")
}

func TestUIHoldsDrawingFromTheSignal(t *testing.T) {
	t.Parallel()

	v := newVT(40, 12)
	u := newTestUI(t, v, strings.NewReader(""))
	u.render.(*inlineRenderer).t.sizeFn = func() (int, int, error) { return v.w, v.h, nil }

	u.Text("alpha bravo charlie delta echo ")
	before := u.snapshot(v)

	u.sigGen.Add(1) // SIGWINCH seen, holdForResize still queued on u.mu
	u.Text("foxtrot golf hotel india juliet ")
	assert.Equal(t, before, u.snapshot(v))

	// a frame beginning after the signal is gated too: the baseline is the
	// settled generation, not whatever sigGen read when this frame started
	u.Text("kilo lima mike november ")
	assert.Equal(t, before, u.snapshot(v))

	u.holdForResize() // the queued hold sequences the bump under the lock
	u.resize()        // the burst settles
	assert.NotEqual(t, before, u.snapshot(v))
	assert.Contains(t, u.snapshot(v), "november")
}

func TestUIActivityNewlineKeepsRowCount(t *testing.T) {
	t.Parallel()

	v := newVT(48, 12)
	u := newTestUI(t, v, strings.NewReader(""))
	u.render.(*inlineRenderer).t.sizeFn = func() (int, int, error) { return v.w, v.h, nil }

	u.Print("committed reply line")
	done := u.ToolStart("c1", "bash", "bash: go test ./...")
	t.Cleanup(func() { done("") })
	u.SetActivity("bash", "running tests\nPASS pkg/tui") // multi line command output

	screen := u.snapshot(v)
	require.Equal(t, 1, countRules(screen))
	assert.Contains(t, screen, "running tests PASS pkg/tui")

	v.setSize(30, 12)
	u.resize()

	screen = u.snapshot(v)
	assert.Equal(t, 1, countRules(screen))
	assert.Contains(t, screen, "committed reply line")
}

func TestUILiveBlockFitsTheScreen(t *testing.T) {
	t.Parallel()

	t.Run("long_reply_never_scrolls_the_block", func(t *testing.T) {
		v := newVT(40, 10)
		u := newTestUI(t, v, strings.NewReader(""))
		u.render.(*inlineRenderer).t.sizeFn = func() (int, int, error) { return v.w, v.h, nil }

		for range 6 {
			u.Text("word " + strings.Repeat("filler ", 6) + "\n")
			require.Empty(t, v.scrollback)
			require.Equal(t, 1, countRules(u.snapshot(v)))
		}
		screen := u.snapshot(v)
		assert.Contains(t, screen, promptFirst)
		assert.Contains(t, screen, "0/1k · test")
	})

	t.Run("narrowing_mid_stream_keeps_it_in", func(t *testing.T) {
		v := newVT(60, 10)
		u := newTestUI(t, v, strings.NewReader(""))
		u.render.(*inlineRenderer).t.sizeFn = func() (int, int, error) { return v.w, v.h, nil }

		// narrowing re-wraps the buffered reply taller, which is how a resize
		// during streaming used to overflow the screen
		u.Text("alpha bravo charlie delta echo foxtrot golf hotel india juliet ")
		for _, w := range []int{40, 26, 18} {
			v.setSize(w, 10)
			u.Text("kilo lima mike november oscar papa quebec romeo sierra ")
			assert.Equal(t, 1, countRules(u.snapshot(v)), "width %d", w)
			assert.Contains(t, u.snapshot(v), promptFirst, "width %d", w)
		}
	})
}

func TestStreamingPreviewMarksDroppedHead(t *testing.T) {
	t.Parallel()

	const sentinel = "sentinel"

	t.Run("preview_that_fits_keeps_head", func(t *testing.T) {
		v := newVT(40, 12)
		u := newTestUI(t, v, strings.NewReader(""))
		u.render.(*inlineRenderer).t.sizeFn = func() (int, int, error) { return v.w, v.h, nil }

		u.Text("## A Blue Header\n\n")
		u.Text(sentinel + " " + strings.Repeat("bravo charlie delta echo ", 2))
		screen := u.snapshot(v)
		assert.Contains(t, screen, sentinel)
		assert.NotContains(t, screen, previewElided)
	})

	t.Run("dropped_head_is_marked", func(t *testing.T) {
		v := newVT(40, 12)
		u := newTestUI(t, v, strings.NewReader(""))
		u.render.(*inlineRenderer).t.sizeFn = func() (int, int, error) { return v.w, v.h, nil }

		u.Text("## A Blue Header\n\n")
		u.Text(sentinel + " " + strings.Repeat("bravo charlie delta echo ", 20))
		screen := u.snapshot(v)
		assert.NotContains(t, screen, sentinel)
		assert.Contains(t, screen, previewElided)
		assert.Equal(t, 1, countRules(screen))
		assert.Contains(t, screen, promptFirst)
	})

	t.Run("marked_block_never_scrolls", func(t *testing.T) {
		v := newVT(40, 12)
		u := newTestUI(t, v, strings.NewReader(""))
		u.render.(*inlineRenderer).t.sizeFn = func() (int, int, error) { return v.w, v.h, nil }

		for range 8 {
			u.Text(strings.Repeat("bravo charlie delta echo ", 4))
			require.Empty(t, v.scrollback)
		}
		assert.Contains(t, u.snapshot(v), previewElided)
	})

	t.Run("closing_commits_the_dropped_head", func(t *testing.T) {
		v := newVT(40, 12)
		u := newTestUI(t, v, strings.NewReader(""))
		u.render.(*inlineRenderer).t.sizeFn = func() (int, int, error) { return v.w, v.h, nil }

		u.Text(sentinel + " " + strings.Repeat("bravo charlie delta echo ", 20))
		require.Contains(t, u.snapshot(v), previewElided)

		u.EndText()
		assert.NotContains(t, u.snapshot(v), previewElided)
		assert.Contains(t, strings.Join(v.scrollback, "\n"), sentinel)
	})
}

func TestStreamingPreviewMatchesCommit(t *testing.T) {
	t.Parallel()

	const first = "First paragraph long enough that it wraps onto a second row here.\n\n"
	const second = "Second paragraph, also long enough that it has to wrap across several rows here."
	tests := []struct {
		name  string
		feed  func(u *UI)
		final string
	}{
		// the preview composed after the first block committed
		{"separate_deltas", func(u *UI) { u.Text(first); u.Text(second) }, "\n\n"},
		// the same delta commits one block and opens the next, so the preview is
		// composed before the commit that makes the separator necessary
		{"one_delta", func(u *UI) { u.Text(first + second) }, "\n\n"},
		// the last block never commits through writeMarkdown's separator branch
		{"ends_the_message", func(u *UI) { u.Text(first); u.Text(second) }, ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			v := newVT(40, 16)
			u := newTestUI(t, v, strings.NewReader(""))
			u.render.(*inlineRenderer).t.sizeFn = func() (int, int, error) { return v.w, v.h, nil }
			find := func(prefix string) int {
				for i := range v.h {
					if strings.HasPrefix(u.line(v, i), prefix) {
						return i
					}
				}
				return -1
			}

			tc.feed(u)
			row := find("Second")
			require.GreaterOrEqual(t, row, 0)
			preview := []string{u.line(v, row), u.line(v, row+1)}

			u.Text(tc.final)
			u.EndText()
			assert.Equal(t, row, find("Second"))
			assert.Equal(t, preview[0], u.line(v, row))
			// the block is composed a column short of the terminal, so a continuation
			// may gain the one character that column held back, never re-flow around it
			next := u.line(v, row+1)
			require.True(t, strings.HasPrefix(next, preview[1]), "%q is not the head of %q", preview[1], next)
			assert.LessOrEqual(t, displayWidth(next)-displayWidth(preview[1]), 1)
		})
	}
}

func TestStreamingRowsLaysOutStructuredLines(t *testing.T) {
	t.Parallel()

	t.Run("table", func(t *testing.T) {
		u := withTimer(&UI{theme: NewTheme(ColorNone, DefaultPalette()), streaming: true, textBuf: "| A | B |\n|---|---|\n| 1 | 2 |"})
		rows := u.streamingRows(40)
		require.NotEmpty(t, rows)
		assert.Contains(t, strings.Join(rows, "\n"), "│ A │ B │")
	})

	t.Run("rule", func(t *testing.T) {
		u := withTimer(&UI{theme: NewTheme(ColorNone, DefaultPalette()), streaming: true, textBuf: "---"})
		rows := u.streamingRows(40)
		require.NotEmpty(t, rows)
		assert.Equal(t, strings.Repeat(ruleChar, 40), rows[0])
	})
}

func TestTailRunes(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		s    string
		n    int
		want string
	}{
		{"short_ascii", "hello", 10, "hello"},
		{"ascii_tail", "abcdefgh", 3, "fgh"},
		{"exact_bytes", strings.Repeat("a", 8), 8, strings.Repeat("a", 8)},
		{"multibyte_tail", "\u4e00\u4e8c\u4e09\u56db\u4e94", 2, "\u56db\u4e94"},
		{"multibyte_whole", "\u4e00\u4e8c\u4e09", 10, "\u4e00\u4e8c\u4e09"},
		{"mixed_boundary", "a\u4e00b\u4e8cc", 3, "b\u4e8cc"},
		{"emoji_tail", "\U0001F600\U0001F601x", 2, "\U0001F601x"},
		// more bytes than runes: the whole string is already at most n runes
		{"more_bytes_than_runes", "\u4e00\u4e8c\u4e09", 4, "\u4e00\u4e8c\u4e09"},
		{"long_ascii", strings.Repeat("a", 4*streamPreviewRunes), streamPreviewRunes,
			strings.Repeat("a", streamPreviewRunes)},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, tailRunes(tc.s, tc.n))
		})
	}
}

func TestStreamingRowsMemoizesComposition(t *testing.T) {
	t.Parallel()

	u := withTimer(&UI{theme: NewTheme(ColorNone, DefaultPalette()), streaming: true, textBuf: "---"})
	rows := u.streamingRows(40)
	require.Equal(t, strings.Repeat(ruleChar, 40), rows[0])
	require.True(t, u.streamOK)
	assert.Equal(t, u.textBuf, u.streamKey) // under the cap the whole buffer is the key

	// an unchanged buffer and width reuse the composed rows untouched
	u.streamRows[0] = "mutated"
	assert.Equal(t, []string{"mutated"}, u.streamingRows(40))

	// a delta lands: recompose from the new source
	u.textBuf += "\n\nnext paragraph"
	assert.Equal(t,
		[]string{strings.Repeat(ruleChar, 40), "", "next paragraph"},
		u.streamingRows(40))

	// a width change re-lays the same source
	u.textBuf = "---"
	assert.Equal(t, strings.Repeat(ruleChar, 20), u.streamingRows(20)[0])
}

func TestStreamingRowsCapsTailRunes(t *testing.T) {
	t.Parallel()

	buf := strings.Repeat("x", 8*streamPreviewRunes) + " tail marker"
	u := withTimer(&UI{theme: NewTheme(ColorNone, DefaultPalette()), streaming: true, textBuf: buf})
	rows := u.streamingRows(40)
	require.NotEmpty(t, rows)
	assert.Contains(t, rows[len(rows)-1], "tail marker")
	// only the capped tail is composed, never the whole buffer
	assert.Equal(t, tailRunes(buf, streamPreviewRunes), u.streamKey)
}

func TestUIResizeProbeGatesTheRedraw(t *testing.T) {
	t.Parallel()

	pr, pw := io.Pipe()
	v := newVT(48, 12)
	u := newTestUI(t, v, pr)
	u.render.(*inlineRenderer).t.sizeFn = func() (int, int, error) { return v.w, v.h, nil }
	u.Print("committed reply")

	v.setSize(30, 12)
	u.holdForResize() // the SIGWINCH arrived
	u.probeResize()   // the burst settled, and the redraw waits on the terminal

	assert.Equal(t, 1, v.dsrCount)
	assert.Equal(t, 2, countRules(u.snapshot(v)))

	_, err := pw.Write([]byte("\x1b[0n"))
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		return countRules(u.snapshot(v)) == 1
	}, time.Second, 5*time.Millisecond)
}

func TestUIResizeProbeTimeoutSettles(t *testing.T) {
	t.Parallel()

	v := newVT(48, 12)
	u := newTestUI(t, v, strings.NewReader(""))
	u.render.(*inlineRenderer).t.sizeFn = func() (int, int, error) { return v.w, v.h, nil }
	var fire func()
	u.afterDelay = func(_ time.Duration, fn func()) *time.Timer {
		fire = fn
		return time.NewTimer(time.Hour) // never fires inside the test
	}
	u.Print("committed reply")

	v.setSize(30, 12)
	u.holdForResize()
	u.probeResize()
	require.NotNil(t, fire)
	assert.Equal(t, 2, countRules(u.snapshot(v)))

	fire() // the terminal never answered, so the grace expired
	assert.Equal(t, 2, countRules(u.snapshot(v)))
	fire() // the quiet grace elapsed
	assert.Equal(t, 1, countRules(u.snapshot(v)))
}

func TestUIResizeProbeStaleReplyIgnored(t *testing.T) {
	t.Parallel()

	t.Run("reply_before_newer_probe", func(t *testing.T) {
		v := newVT(48, 12)
		u := newTestUI(t, v, strings.NewReader(""))
		u.render.(*inlineRenderer).t.sizeFn = func() (int, int, error) { return v.w, v.h, nil }
		u.Print("committed reply")

		v.setSize(30, 12)
		u.holdForResize()
		u.probeResize()
		u.holdForResize() // a newer SIGWINCH arrived before the reply
		u.probeAnswered() // the reply covers only the older probe
		assert.Equal(t, 2, countRules(u.snapshot(v)))

		u.probeResize() // the newer burst settles with its own probe
		u.probeAnswered()
		require.Eventually(t, func() bool {
			return countRules(u.snapshot(v)) == 1
		}, time.Second, testPoll)
	})

	t.Run("reply_after_newer_probe", func(t *testing.T) {
		v := newVT(48, 12)
		u := newTestUI(t, v, strings.NewReader(""))
		u.render.(*inlineRenderer).t.sizeFn = func() (int, int, error) { return v.w, v.h, nil }
		var graceArmed bool
		u.afterDelay = func(d time.Duration, _ func()) *time.Timer {
			if d == resizeDrawGrace {
				graceArmed = true
			}
			return time.NewTimer(time.Hour) // never fires inside the test
		}

		u.holdForResize()
		u.probeResize() // probe A, its reply still in flight
		u.holdForResize()
		u.probeResize()   // probe B written while A is still outstanding
		u.probeAnswered() // A's reply, not B's

		assert.False(t, graceArmed)
	})
}

func TestUIResizeDrawGraceCancelledBySignal(t *testing.T) {
	t.Parallel()

	v := newVT(48, 12)
	u := newTestUI(t, v, strings.NewReader(""))
	u.render.(*inlineRenderer).t.sizeFn = func() (int, int, error) { return v.w, v.h, nil }
	var fire func()
	u.afterDelay = func(_ time.Duration, fn func()) *time.Timer {
		fire = fn
		return time.NewTimer(time.Hour) // never fires inside the test
	}
	u.Print("committed reply")

	v.setSize(30, 12)
	u.holdForResize()
	u.probeResize()
	u.probeAnswered() // the terminal caught up, and the quiet grace starts
	u.holdForResize() // but a new resize begins before the draw goes out
	fire()            // the grace elapses

	assert.Equal(t, 2, countRules(u.snapshot(v)))
}

// captureGrace replaces the real timers with a captured draw-grace callback,
// so a test runs the settled redraw on demand.
func captureGrace(u *UI) func() {
	var fire func()
	u.afterDelay = func(d time.Duration, fn func()) *time.Timer {
		if d == resizeDrawGrace {
			fire = fn
		}
		return time.NewTimer(time.Hour) // never fires inside the test
	}
	return func() { fire() }
}

// settleProbe raises the settled redraw for the in-flight burst: the probe
// goes out, the terminal's cursor report (row, 0 for none) and status reply
// arrive, and the draw grace is left armed for the captured fire.
func settleProbe(u *UI, row int) {
	u.probeResize()
	if row > 0 {
		u.reader.reports <- row
	}
	u.probeAnswered()
}

func TestUIRestoreReanchorsTheBlock(t *testing.T) {
	t.Parallel()

	words := testWords

	t.Run("maximize_then_restore", func(t *testing.T) {
		v := newVT(80, 24)
		u := newTestUI(t, v, strings.NewReader(""))
		u.render.(*inlineRenderer).t.sizeFn = func() (int, int, error) { return v.w, v.h, nil }
		fire := captureGrace(u)

		u.Print(strings.Repeat(words, 4))
		u.Text(strings.Repeat(words, 8)) // an unclosed block, so the preview takes the rest of the rows

		// maximize: the block ends above the bottom, but widening never re-anchors.
		// the dead band is cosmetic and the pad would be visible churn
		v.setSize(200, 50)
		u.holdForResize()
		settleProbe(u, 3)
		fire()
		assert.Equal(t, 2, v.row)

		// restore: the reflow overflows the screen and the terminal clamps the
		// park onto the top row. The settled redraw pads the block back.
		v.setSize(80, 24)
		u.holdForResize()
		settleProbe(u, 1)
		fire()

		block := len(u.render.(*inlineRenderer).live)
		assert.Equal(t, v.h-block, v.row)
		assert.Equal(t, 0, v.col)
		assert.Contains(t, v.Line(v.h-1), "test")
		assert.Equal(t, 1, countRules(v.Screen()))
	})

	t.Run("fresh_session_no_reanchor", func(t *testing.T) {
		v := newVT(80, 24)
		u := newTestUI(t, v, strings.NewReader(""))
		u.render.(*inlineRenderer).t.sizeFn = func() (int, int, error) { return v.w, v.h, nil }
		fire := captureGrace(u)

		// a live preview with no committed history: the block correctly sits at
		// the top, so an underfilled answer must not pad it down
		u.Text(strings.Repeat(words, 5)[:300])

		v.setSize(28, 24)
		u.holdForResize()
		settleProbe(u, 1)
		fire()

		assert.Equal(t, 0, v.row)
		assert.NotContains(t, v.Line(v.h-1), "test")
	})
}

func TestUIBlockEndsAtScreenBottom(t *testing.T) {
	t.Parallel()

	words := testWords
	history := strings.Repeat(words, 4)
	preview := strings.Repeat(words, 8)

	for _, width := range []int{60, 48, 36, 28} {
		t.Run("narrow_to_"+strconv.Itoa(width), func(t *testing.T) {
			v := newVT(80, 24)
			u := newTestUI(t, v, strings.NewReader(""))
			u.render.(*inlineRenderer).t.sizeFn = func() (int, int, error) { return v.w, v.h, nil }
			fire := captureGrace(u)

			u.Print(history)
			u.Text(preview)

			v.setSize(width, 24)
			u.holdForResize()
			settleProbe(u, 1) // the reflow overflows the screen, so the park is clamped
			fire()

			block := len(u.render.(*inlineRenderer).live)
			assert.Equal(t, v.h-block, v.row)
			assert.Equal(t, 0, v.col)
			assert.Contains(t, v.Line(v.h-1), "test")
			assert.Equal(t, 1, countRules(v.Screen()))
		})
	}
}

func TestUIReanchorKeepsHistoryOnScreen(t *testing.T) {
	t.Parallel()

	v := newVT(80, 24)
	u, _ := newResponsiveUI(t, v)

	u.Print("history line one")
	u.Print("history line two")
	u.Print("history line three")

	v.setSize(60, 24)
	settleBurst(t, u)

	u.mu.Lock()
	defer u.mu.Unlock()
	assert.Empty(t, v.scrollback)
	assert.Contains(t, v.Screen(), "history line one")
	block := len(u.render.(*inlineRenderer).live)
	assert.Equal(t, v.h-block, v.row)
}

func TestUIReanchorGestures(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name      string
		w, h      int
		reanchors bool
	}{
		{name: "narrow", w: 60, h: 24, reanchors: true},
		{name: "shorter", w: 80, h: 16, reanchors: true},
		{name: "widen_and_shorter", w: 100, h: 16, reanchors: true},
		{name: "same_size", w: 80, h: 24, reanchors: true},
		{name: "widen", w: 100, h: 24},
		{name: "taller", w: 80, h: 40},
		{name: "widen_and_taller", w: 100, h: 40},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := newVT(80, 24)
			u, _ := newResponsiveUI(t, v)
			u.Print("history line one")
			u.Print("history line two")
			u.Print("history line three")

			v.setSize(tc.w, tc.h)
			settleBurst(t, u)

			u.mu.Lock()
			defer u.mu.Unlock()
			block := len(u.render.(*inlineRenderer).live)
			if tc.reanchors {
				assert.Equal(t, v.h-block, v.row)
				assert.Contains(t, v.Line(v.h-1), "test")
			} else {
				assert.Less(t, v.row, v.h-block)
			}
			assert.Empty(t, v.scrollback)
			assert.Contains(t, v.Screen(), "history line one")
		})
	}
}

func TestUISettleIgnoresUnsolicitedReport(t *testing.T) {
	t.Parallel()

	v := newVT(80, 24)
	u := newTestUI(t, v, strings.NewReader(""))
	u.render.(*inlineRenderer).t.sizeFn = func() (int, int, error) { return v.w, v.h, nil }
	fire := captureGrace(u)

	u.Print("history line one")
	u.Print("history line two")

	u.reader.reports <- 1 // a stale reply, with no probe of ours behind it
	v.setSize(60, 24)
	u.resize()

	block := len(u.render.(*inlineRenderer).live)
	require.Less(t, v.row, v.h-block)

	settleProbe(u, 1) // our own probe, answered
	fire()

	assert.Equal(t, v.h-block, v.row)
}

func TestUISettleClearsPendingPad(t *testing.T) {
	t.Parallel()

	v := newVT(80, 24)
	u := newTestUI(t, v, strings.NewReader(""))
	u.render.(*inlineRenderer).t.sizeFn = func() (int, int, error) { return v.w, v.h, nil }
	fire := captureGrace(u)

	u.Print("history line one")
	u.Print("history line two")
	inl := u.render.(*inlineRenderer)
	inl.reanchor(1, true) // pending from an abandoned frame
	require.True(t, inl.reanchored)

	v.setSize(100, 40) // a grow: it cannot have lost the park, so it never re-anchors
	settleProbe(u, 3)
	fire()

	assert.False(t, inl.reanchored)
	// applied here the stale pad would be measured from row 1 against a park the
	// grow left near the top, dropping the block to the bottom and scrolling
	block := len(inl.live)
	assert.Less(t, v.row, v.h-block)
	assert.Empty(t, v.scrollback)
	assert.Contains(t, v.Screen(), "history line one")
}

// settleBurst drives one resize burst end to end against a terminal that answers
// the probes: the signal raises both gates before the lock, the probe goes out,
// and the reply releases the settled redraw.
func settleBurst(tb testing.TB, u *UI) {
	tb.Helper()
	u.sigGen.Add(1)
	u.resizing.Store(true)
	u.holdForResize()
	u.probeResize()
	require.Eventually(tb, func() bool {
		u.mu.Lock()
		defer u.mu.Unlock()
		return !u.resizing.Load() && u.drawGen.Load() == u.sigGen.Load()
	}, 2*time.Second, testPoll)
}

// respVT is a vt that answers the CPR and DSR queries itself, computing the
// cursor row from its grid, so a resize gesture runs against replies a real
// terminal would send instead of injected ones.
type respVT struct {
	v  *vt
	pw *io.PipeWriter
}

func (r *respVT) Write(p []byte) (int, error) {
	_, _ = r.v.Write(p)
	s := string(p)
	var replies strings.Builder
	for {
		i, j := strings.Index(s, cursorQuery), strings.Index(s, statusQuery)
		if i < 0 && j < 0 {
			break
		}
		if i >= 0 && (j < 0 || i < j) {
			replies.WriteString(cprReply(r.v.row))
			s = s[:i] + s[i+len(cursorQuery):]
		} else {
			replies.WriteString("\x1b[0n")
			s = s[:j] + s[j+len(statusQuery):]
		}
	}
	if replies.Len() > 0 && r.pw != nil {
		_, _ = io.WriteString(r.pw, replies.String())
	}
	return len(p), nil
}

func cprReply(row int) string {
	return "\x1b[" + strconv.Itoa(row+1) + ";1R"
}

// newResponsiveUI drives a UI whose terminal answers the probes from its grid.
func newResponsiveUI(tb testing.TB, v *vt) (*UI, *respVT) {
	tb.Helper()
	pr, pw := io.Pipe()
	term := &respVT{v: v, pw: pw}
	u := withTimer(&UI{
		theme:      NewTheme(ColorNone, DefaultPalette()),
		render:     newTestInlineAt(term, v.w, v.h),
		mode:       ModeInline,
		status:     Status{Model: "test", MaxTokens: 1000},
		in:         pr,
		inFd:       -1,
		msgs:       make(chan string),
		controls:   make(chan Control, 4),
		done:       make(chan struct{}),
		afterDelay: time.AfterFunc,
	})
	inl := u.render.(*inlineRenderer)
	inl.sigGen, inl.drawGen = u.sigGen.Load, u.drawGen.Load
	inl.t.sizeFn = func() (int, int, error) { return v.w, v.h, nil }
	u.settledW, u.settledH = u.render.size() // as New wires them
	u.reader = newInputReader(pr)
	go u.reader.run()
	go u.readKeys()
	go u.watchStatus()
	tb.Cleanup(u.Close)
	tb.Cleanup(func() { _ = pw.Close() })
	return u, term
}

func TestUIResponsiveResize(t *testing.T) {
	t.Parallel()

	words := testWords

	settle := func(u *UI) {
		u.probeResize()
		require.Eventually(t, func() bool {
			u.mu.Lock()
			defer u.mu.Unlock()
			return !u.resizing.Load() && u.drawGen.Load() == u.sigGen.Load()
		}, 2*time.Second, testPoll)
	}
	assertBottomAnchored := func(t *testing.T, u *UI, v *vt) {
		t.Helper()
		// poll: the verify round's settle lands a grace after the first
		require.Eventually(t, func() bool {
			u.mu.Lock()
			defer u.mu.Unlock()
			block := len(u.render.(*inlineRenderer).live)
			return v.row == v.h-block && v.col == 0 && countRules(v.Screen()) == 1
		}, 2*time.Second, testPoll)
		u.mu.Lock()
		defer u.mu.Unlock()
		block := len(u.render.(*inlineRenderer).live)
		assert.Equal(t, v.h-block, v.row)
		assert.Equal(t, 0, v.col)
		assert.Contains(t, v.Line(v.h-1), "test")
		assert.Equal(t, 1, countRules(v.Screen()))
	}

	t.Run("streaming_through_the_gesture", func(t *testing.T) {
		v := newVT(80, 24)
		u, _ := newResponsiveUI(t, v)

		u.Print(strings.Repeat(words, 8))
		u.Text(strings.Repeat(words, 10))

		v.setSize(200, 50)
		u.Text("mid window ") // lands before the signal is processed
		u.sigGen.Add(1)
		u.resizing.Store(true)
		u.holdForResize()
		u.Text("mid burst ") // gated, deferred with any commit
		settle(u)

		v.setSize(80, 24)
		u.Text("mid window two ")
		u.sigGen.Add(1)
		u.resizing.Store(true)
		u.holdForResize()
		u.Text("mid burst two ")
		settle(u)

		assertBottomAnchored(t, u, v)
	})

	t.Run("no_reply_degrades_gracefully", func(t *testing.T) {
		v := newVT(80, 24)
		u, term := newResponsiveUI(t, v)
		term.pw = nil // the terminal went quiet: no CPR, no DSR

		u.Print(strings.Repeat(words, 8))
		u.Text(strings.Repeat(words, 10))

		v.setSize(60, 24)
		u.sigGen.Add(1)
		u.resizing.Store(true)
		u.holdForResize()
		settle(u) // released by the probe timeout instead of a reply

		u.mu.Lock()
		defer u.mu.Unlock()
		assert.False(t, u.resizing.Load())
	})
}

func TestSetTheme(t *testing.T) {
	t.Parallel()

	u, out := newRecordingUI(t, strings.NewReader(""))
	u.theme = NewTheme(Color256, DefaultPalette())
	u.UserEcho("hello")
	u.mu.Lock()
	u.repaint()
	u.mu.Unlock()
	assert.Contains(t, out.String(), u.theme.Prompt.Open())

	light, ok := LookupPalette("light")
	require.True(t, ok)
	out.Reset()
	u.SetTheme(light)

	assert.Equal(t, "light", u.theme.Palette)
	assert.Contains(t, out.String(), NewTheme(Color256, light).Prompt.Open())
	// committed history is not redrawn: it keeps the colors it was written with
	assert.NotContains(t, out.String(), "hello")
}

func TestMarkerWidths(t *testing.T) {
	t.Parallel()

	t.Run("history_markers", func(t *testing.T) {
		assert.Equal(t, 1, displayWidth(thinkingMarker))
		assert.Equal(t, 1, displayWidth(toolMarker))
		assert.Equal(t, 2, displayWidth(userMarker))
		assert.Equal(t, displayWidth(userMarker), displayWidth(userContinue))
	})

	t.Run("tab_expands_to_four", func(t *testing.T) {
		assert.Equal(t, 4, displayWidth(tabSpaces))
	})

	t.Run("preview_elision_is_three_columns", func(t *testing.T) {
		assert.Equal(t, 3, displayWidth(previewElided))
	})

	t.Run("spinner_frames_are_one_column", func(t *testing.T) {
		for _, f := range spinnerFrames {
			assert.Equal(t, 1, displayWidth(f), f)
		}
	})
}

func TestUICommittedTableCellsSanitized(t *testing.T) {
	t.Parallel()

	v := newVT(60, 12)
	u := newTestUI(t, v, strings.NewReader(""))

	u.Print("marker before")
	u.Print("| a\x1b[2Jb\tc |\n|---|\n| d |")

	screen := u.snapshot(v)
	// an executed ESC[2J erases the screen, taking the earlier marker with it;
	// a tab jumps to the next eight-column stop and breaks every border in the row
	assert.Contains(t, screen, "marker before")
	assert.Contains(t, screen, "│ ab    c │")
}

func TestUIClosedDropsWrites(t *testing.T) {
	t.Parallel()

	u, out := newRecordingUI(t, strings.NewReader(""))
	u.Close()
	out.Reset()

	u.UserEcho("echoed")
	u.UserImages([]Image{{Label: "img"}})
	u.Image(Image{Label: "img"})
	u.Thinking("reason")
	u.EndThinking()
	u.Text("reply")
	u.EndText()
	u.Output("c1", "tool output")
	u.SetOutputFull("c1")
	u.Diff("f.txt", "a\n", "b\n")
	u.Notify("noted", LevelWarn)
	u.NotifyKeyed("k", "keyed", LevelInfo)
	done := u.ToolStart("c1", "bash", "bash: ls")
	done("result")

	assert.Empty(t, out.String())
	assert.Nil(t, u.spinnerCh, "a post-close ToolStart must not re-arm the spinner")
}

func TestUIPromptNavLoadsAsync(t *testing.T) {
	t.Parallel()

	// gated provider: the load stays in flight until the test releases it
	newGated := func(u *UI, gate chan struct{}) {
		u.SetHistorySearch(func() []SearchItem {
			<-gate
			return []SearchItem{{Text: "gated prompt"}}
		})
	}
	arm := func(u *UI) {
		u.mu.Lock()
		u.ensurePromptNavLocked()
		u.mu.Unlock()
	}
	segShown := func(u *UI) bool {
		u.mu.Lock()
		defer u.mu.Unlock()
		for _, seg := range u.status.Segments {
			if seg.Key == promptLoadKey {
				return seg.Text != ""
			}
		}
		return false
	}

	t.Run("in_flight_arrow_falls_back", func(t *testing.T) {
		v := newVT(40, 10)
		pr, _ := io.Pipe()
		u := newTestUI(t, v, pr)
		gate := make(chan struct{})
		t.Cleanup(func() { close(gate) }) // release the provider however the case ends
		newGated(u, gate)

		// the editor's own history answers while the prompt list loads
		u.mu.Lock()
		u.editor.SetValue("typed")
		u.editor.history = []string{"typed before"}
		u.editor.histIdx = 1
		u.mu.Unlock()

		pressKey(u, key{typ: keyUp}) // caret to start
		pressKey(u, key{typ: keyUp}) // edge: arms the load, falls back to editor history
		assert.Equal(t, "typed before", func() string {
			u.mu.Lock()
			defer u.mu.Unlock()
			return u.editor.Value()
		}())
		assert.True(t, segShown(u))
	})

	t.Run("delivery_installs_list", func(t *testing.T) {
		v := newVT(40, 10)
		pr, _ := io.Pipe()
		u := newTestUI(t, v, pr)
		gate := make(chan struct{})
		newGated(u, gate)
		arm(u)
		close(gate)
		u.waitPromptNav(t)

		u.mu.Lock()
		prompts := u.prompts
		u.mu.Unlock()
		assert.Equal(t, []string{"gated prompt"}, prompts)
		assert.False(t, segShown(u))
	})

	t.Run("reset_drops_in_flight_load", func(t *testing.T) {
		v := newVT(40, 10)
		pr, _ := io.Pipe()
		u := newTestUI(t, v, pr)
		gate := make(chan struct{})
		newGated(u, gate)
		arm(u)
		u.SetInput("fresh") // a host fill resets nav, cancelling the load

		close(gate)
		u.waitPromptNav(t)

		u.mu.Lock()
		prompts := u.prompts
		u.mu.Unlock()
		assert.Nil(t, prompts) // the stale result never lands
		assert.False(t, segShown(u))
	})

	t.Run("rearm_drops_stale_load", func(t *testing.T) {
		v := newVT(40, 10)
		pr, _ := io.Pipe()
		u := newTestUI(t, v, pr)
		gate := make(chan struct{})
		newGated(u, gate)
		arm(u)

		// a second arm while the first is in flight: only the newest may land
		u.SetHistorySearch(func() []SearchItem { return []SearchItem{{Text: "second"}} })
		arm(u)
		close(gate)
		u.waitPromptNav(t)

		u.mu.Lock()
		prompts := u.prompts
		u.mu.Unlock()
		assert.Equal(t, []string{"second"}, prompts)
	})

	t.Run("closed_ui_ignores_delivery", func(t *testing.T) {
		v := newVT(40, 10)
		pr, _ := io.Pipe()
		u := newTestUI(t, v, pr)
		gate := make(chan struct{})
		newGated(u, gate)
		arm(u)
		u.Close()
		close(gate)
		u.waitPromptNav(t)

		u.mu.Lock()
		prompts := u.prompts
		u.mu.Unlock()
		assert.Nil(t, prompts)
	})

	t.Run("empty_delivery_does_not_rearm", func(t *testing.T) {
		v := newVT(40, 10)
		pr, _ := io.Pipe()
		u := newTestUI(t, v, pr)

		var calls atomic.Int32
		u.SetHistorySearch(func() []SearchItem {
			calls.Add(1)
			return nil // an empty scope resolves empty
		})
		pressKey(u, key{typ: keyUp}) // arms the load, falls back
		u.waitPromptNav(t)

		pressKey(u, key{typ: keyUp}) // the empty outcome is remembered: no re-arm
		assert.Equal(t, int32(1), calls.Load())
		assert.False(t, segShown(u))

		// a reset re-arms, so a swapped source still gets its chance
		u.SetPromptHistory(func() []string { return []string{"after swap"} })
		pressKey(u, key{typ: keyUp})
		u.waitPromptNav(t)
		pressKey(u, key{typ: keyUp})
		assert.Equal(t, int32(1), calls.Load()) // the arrow source answered, not the search one
	})
}
