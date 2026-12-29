package tools

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jentfoo/ajent/pkg/agent"
)

func TestRead(t *testing.T) {
	t.Parallel()

	// a happy path reads line-numbered content with a display header
	t.Run("happy_path", func(t *testing.T) {
		e := newToolEnv(t.TempDir())
		e.writeFile("a.txt", "line one\nline two\n")
		res := e.readExec(t.Context(), `{"path":"a.txt"}`)
		assert.False(t, res.IsError)
		require.Len(t, res.Content, 1)
		out := textOf(res)
		assert.Contains(t, out, "     1\tline one") // line-numbered output
		assert.Contains(t, out, "     2\tline two")
		// Display adds a section header naming the file and range, while content stays bare.
		assert.Equal(t, res.Display, "a.txt:1-2\n"+textOf(res))
	})

	t.Run("display_counts_honor_offset_and_limit", func(t *testing.T) {
		e := newToolEnv(t.TempDir())
		var b strings.Builder
		for i := 1; i <= 10; i++ {
			_, _ = fmt.Fprintf(&b, "line %d\n", i)
		}
		e.writeFile("big.txt", b.String()) // each line: "line N" = 6 runes + newline

		res := e.readExec(t.Context(), `{"path":"big.txt","offset":2,"limit":3}`) // lines 2-4
		assert.False(t, res.IsError)
		out := textOf(res)
		assert.Contains(t, out, "     2\tline 2")
		assert.NotContains(t, out, "line 5") // limit respected
		// Display mirrors the line-numbered block (no truncation marker), with paging honored
		// via a header naming the exact range read.
		assert.Contains(t, res.Display, "big.txt:2-4\n")
		assert.Contains(t, res.Display, "     2\tline 2")
		assert.NotContains(t, res.Display, "... truncated at line 5")
	})

	t.Run("missing_file_is_error_result", func(t *testing.T) {
		e := newToolEnv(t.TempDir())
		res := e.readExec(t.Context(), `{"path":"nope.txt"}`)
		assert.True(t, res.IsError)
		assert.Contains(t, textOf(res), "no such file")
	})

	t.Run("malformed_args_is_error_result", func(t *testing.T) {
		e := newToolEnv(t.TempDir())
		res := e.readExec(t.Context(), `not json`)
		assert.True(t, res.IsError) // a bad accumulator must degrade, not panic
	})

	t.Run("binary_refused", func(t *testing.T) {
		e := newToolEnv(t.TempDir())
		require.NoError(t, os.WriteFile(filepath.Join(e.cwd, "bin.dat"), []byte{1, 0, 2, 3}, 0o644))
		res := e.readExec(t.Context(), `{"path":"bin.dat"}`)
		assert.True(t, res.IsError)
		assert.Contains(t, textOf(res), "binary")
	})

	t.Run("unbounded_read_marks_next_offset", func(t *testing.T) {
		e := newToolEnv(t.TempDir())
		var b strings.Builder
		for i := 1; i <= 3000; i++ {
			_, _ = fmt.Fprintf(&b, "line %d\n", i)
		}
		e.writeFile("big.txt", b.String())

		res := e.readExec(t.Context(), `{"path":"big.txt"}`) // no limit: tool cuts at its bound
		assert.False(t, res.IsError)
		out := textOf(res)
		// the Display header names exactly what was shown, even when cut short
		assert.Contains(t, res.Display, fmt.Sprintf("big.txt:1-%d\n", ReadFileLimit().Lines))
		assert.Contains(t, out, fmt.Sprintf("... truncated at line %d of 3000 (%d more); read again with offset=%d",
			ReadFileLimit().Lines, 3000-ReadFileLimit().Lines, ReadFileLimit().Lines+1))
	})

	// a read cut at the tool's own bound marks its result, so a caller treating
	// it as a whole file can refuse
	t.Run("truncated_result_marks_detail", func(t *testing.T) {
		e := newToolEnv(t.TempDir())
		var b strings.Builder
		for i := 1; i <= 3000; i++ {
			_, _ = fmt.Fprintf(&b, "line %d\n", i)
		}
		e.writeFile("big.txt", b.String())

		res := e.readExec(t.Context(), `{"path":"big.txt"}`)
		assert.False(t, res.IsError)
		d, ok := res.Details.(map[string]string)
		require.True(t, ok)
		assert.Equal(t, "true", d[ReadTruncatedDetail])
	})

	// neither a complete read nor a caller-requested window was cut unasked, so
	// neither carries the mark
	t.Run("complete_result_has_no_detail", func(t *testing.T) {
		e := newToolEnv(t.TempDir())
		e.writeFile("a.txt", "line one\nline two\n")

		res := e.readExec(t.Context(), `{"path":"a.txt"}`)
		assert.False(t, res.IsError)
		assert.Nil(t, res.Details)

		res = e.readExec(t.Context(), `{"path":"a.txt","limit":1}`)
		assert.Nil(t, res.Details)
	})

	// an explicitly scoped window that is fully delivered is not truncation: the
	// tool handed over exactly what was asked, so no offset nudge is needed
	t.Run("scoped_read_has_no_marker", func(t *testing.T) {
		e := newToolEnv(t.TempDir())
		var b strings.Builder
		for i := 1; i <= 3000; i++ {
			_, _ = fmt.Fprintf(&b, "line %d\n", i)
		}
		e.writeFile("big.txt", b.String())

		res := e.readExec(t.Context(), `{"path":"big.txt","limit":200}`)
		assert.False(t, res.IsError)
		out := textOf(res)
		assert.Contains(t, out, "line 1")
		assert.NotContains(t, out, "truncated at line") // full window, no paging hint
	})

	// a range wider than the limit is refused rather than silently paged
	t.Run("range_over_limit_is_error", func(t *testing.T) {
		e := newToolEnv(t.TempDir())
		var b strings.Builder
		for i := 1; i <= 3000; i++ {
			_, _ = fmt.Fprintf(&b, "line %d\n", i)
		}
		e.writeFile("big.txt", b.String())

		for _, args := range []string{`{"path":"big.txt","limit":1500}`, `{"path":"big.txt","offset":500,"limit":1500}`} {
			res := e.readExec(t.Context(), args)
			assert.True(t, res.IsError)
			assert.Contains(t, textOf(res), "exceeds the maximum of 1000 lines")
			assert.Contains(t, textOf(res), "page with offset")
		}
		assert.Empty(t, e.tracker.Records()) // a refused range observes nothing
	})

	// an explicitly scoped window that reaches EOF is complete, so the limit itself
	// is not truncation and carries no marker
	t.Run("range_at_limit_ok", func(t *testing.T) {
		e := newToolEnv(t.TempDir())
		var b strings.Builder
		for i := 1; i <= 1200; i++ {
			_, _ = fmt.Fprintf(&b, "line %d\n", i)
		}
		e.writeFile("big.txt", b.String())

		res := e.readExec(t.Context(), `{"path":"big.txt","limit":1000}`)
		assert.False(t, res.IsError)
		assert.NotContains(t, textOf(res), "truncated at line")
	})

	t.Run("observes_tracker_for_ref_dedupe", func(t *testing.T) {
		e := newToolEnv(t.TempDir())
		e.writeFile("a.txt", "hello\nworld\n")
		assert.False(t, e.readExec(t.Context(), `{"path":"a.txt"}`).IsError)
		path := filepath.Join(e.cwd, "a.txt")
		_, ok := e.tracker.Records()[path]
		assert.True(t, ok) // read records the file so @ref expansion can dedupe
		assert.True(t, e.tracker.Unchanged(path))
	})

	// an empty read shows everything there is, so it dedupes like any whole file
	t.Run("empty_file_observes_complete", func(t *testing.T) {
		e := newToolEnv(t.TempDir())
		e.writeFile("empty.txt", "")
		path := filepath.Join(e.cwd, "empty.txt")

		res := e.readExec(t.Context(), `{"path":"empty.txt"}`)
		assert.False(t, res.IsError)
		assert.True(t, e.tracker.Unchanged(path))
	})

	// a windowed read shows only part of the file: @refs must re-inject rather
	// than dedupe against it
	t.Run("windowed_read_never_dedupes", func(t *testing.T) {
		e := newToolEnv(t.TempDir())
		e.writeFile("a.txt", "one\ntwo\nthree\nfour\n")
		path := filepath.Join(e.cwd, "a.txt")

		res := e.readExec(t.Context(), `{"path":"a.txt","limit":2}`)
		assert.False(t, res.IsError)
		assert.Contains(t, textOf(res), "     1\tone")
		assert.NotContains(t, textOf(res), "three") // the window held
		assert.False(t, e.tracker.Unchanged(path))

		// paging to EOF does not make it whole either: lines before the offset
		// never arrived
		res = e.readExec(t.Context(), `{"path":"a.txt","offset":3,"limit":2}`)
		assert.False(t, res.IsError)
		assert.False(t, e.tracker.Unchanged(path))

		// the plain full read is what makes the file dedupeable again
		res = e.readExec(t.Context(), `{"path":"a.txt"}`)
		assert.False(t, res.IsError)
		assert.True(t, e.tracker.Unchanged(path))

		// a later peek keeps it dedupeable: the whole text is still in context from
		// the full read, and the window streamed the same hash the tracker holds
		res = e.readExec(t.Context(), `{"path":"a.txt","offset":4,"limit":1}`)
		assert.False(t, res.IsError)
		assert.True(t, e.tracker.Unchanged(path))
	})

	// completeness follows the true line count the streaming pass counted to EOF,
	// not what the window happened to show
	t.Run("tracker_completeness_follows_window", func(t *testing.T) {
		e := newToolEnv(t.TempDir())
		e.writeFile("a.txt", "one\ntwo\nthree\nfour\n")
		path := filepath.Join(e.cwd, "a.txt")

		// an offset past EOF shows nothing, so it vouches for nothing
		assert.False(t, e.readExec(t.Context(), `{"path":"a.txt","offset":10}`).IsError)
		assert.False(t, e.tracker.Unchanged(path))

		// a window that happens to cover the whole file is a whole read
		assert.False(t, e.readExec(t.Context(), `{"path":"a.txt","limit":10}`).IsError)
		assert.True(t, e.tracker.Unchanged(path))
	})

	// a window stopping one line short is a fragment; one ending exactly at EOF
	// from the first line is whole (checked second: a whole read keeps vouching
	// through later peeks)
	t.Run("window_to_last_line_is_whole", func(t *testing.T) {
		e := newToolEnv(t.TempDir())
		var b strings.Builder
		for i := 1; i <= ReadFileLimit().Lines; i++ {
			_, _ = fmt.Fprintf(&b, "line %d\n", i)
		}
		e.writeFile("mid.txt", b.String())
		mid := filepath.Join(e.cwd, "mid.txt")
		limit := ReadFileLimit().Lines

		assert.False(t, e.readExec(t.Context(), fmt.Sprintf(`{"path":"mid.txt","limit":%d}`, limit-1)).IsError)
		assert.False(t, e.tracker.Unchanged(mid))
		assert.False(t, e.readExec(t.Context(), fmt.Sprintf(`{"path":"mid.txt","limit":%d}`, limit)).IsError)
		assert.True(t, e.tracker.Unchanged(mid))
	})

	// the streaming pass replaced a whole-file split: a window deep in a large
	// file must render exactly what that split did, footer and all
	t.Run("large_file_window_matches_reference", func(t *testing.T) {
		e := newToolEnv(t.TempDir())
		const lines = 200_000
		var b strings.Builder
		for i := 1; i <= lines; i++ {
			_, _ = fmt.Fprintf(&b, "line %06d\n", i)
		}
		body := b.String()
		require.NoError(t, os.WriteFile(filepath.Join(e.cwd, "big.log"), []byte(body), 0o644))

		for _, tc := range []struct {
			name, args string
			start, n   int
			explicit   bool
		}{
			{"middle_page", `{"path":"big.log","offset":150000,"limit":50}`, 150000, 50, true},
			{"near_eof_page", `{"path":"big.log","offset":199980,"limit":50}`, 199980, 50, true},
			{"default_window", `{"path":"big.log"}`, 1, ReadFileLimit().Lines, false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				res := e.readExec(t.Context(), tc.args)
				require.False(t, res.IsError)
				want, last, cut, total := refNumberLines([]byte(body), tc.start, tc.n, ReadFileLimit().Bytes, tc.explicit)
				assert.Equal(t, lines, total)
				if cut > 0 {
					want += fmt.Sprintf("\n... truncated at line %d of %d (%d more); read again with offset=%d\n", cut, total, total-cut, cut+1)
				}
				assert.Equal(t, want, textOf(res))
				assert.True(t, strings.HasPrefix(res.Display, fmt.Sprintf("big.log:%d-%d\n", tc.start, last)))
			})
		}
	})

	// a line far past the rune cap inside the window is cut with its marker, and
	// the lines around it still read whole
	t.Run("overlong_line_in_window_capped", func(t *testing.T) {
		e := newToolEnv(t.TempDir())
		cjk := strings.Repeat("\u6f22\u5b57", MaxLineRunes) // 4096 runes of 3 bytes: half dropped past the cap
		e.writeFile("mini.txt", "before\n"+cjk+"\nafter\n")

		res := e.readExec(t.Context(), `{"path":"mini.txt","offset":1,"limit":3}`)
		assert.False(t, res.IsError)
		out := textOf(res)
		assert.Contains(t, out, "     1\tbefore\n")
		assert.Contains(t, out, "     2\t"+strings.Repeat("\u6f22\u5b57", MaxLineRunes/2)+" ... [line truncated, +6.0 KB]\n")
		assert.Contains(t, out, "     3\tafter\n")
		assert.Equal(t, "mini.txt:1-3\n"+out, res.Display)
	})

	// a rejected image lands nothing in context, so it must not let @refs dedupe
	t.Run("failed_image_fit_records_nothing", func(t *testing.T) {
		e := newToolEnv(t.TempDir())
		// the bare jpeg marker makes openProbed classify as image; the body is undecodable
		require.NoError(t, os.WriteFile(filepath.Join(e.cwd, "pic.jpg"), []byte{0xff, 0xd8, 'j', 'u', 'n', 'k'}, 0o644))
		c := agent.ToolCall{ID: "c", Name: "read", Input: json.RawMessage(`{"path":"pic.jpg"}`)}
		tool := &readTool{policy: e.policy, tracker: e.tracker, vision: func() bool { return true }}
		res, _ := tool.Execute(t.Context(), c, agent.NewOutput(agent.NopSink{}, "c"))

		assert.True(t, res.IsError)
		assert.Empty(t, e.tracker.Records())
	})

	// a fitted image is unpaged, so its observation is whole and dedupes like text
	t.Run("image_read_observes_complete", func(t *testing.T) {
		e := newToolEnv(t.TempDir())
		require.NoError(t, os.WriteFile(filepath.Join(e.cwd, "pic.png"), imagePNG(t), 0o644))
		c := agent.ToolCall{ID: "c", Name: "read", Input: json.RawMessage(`{"path":"pic.png"}`)}
		tool := &readTool{policy: e.policy, tracker: e.tracker, vision: func() bool { return true }}
		res, _ := tool.Execute(t.Context(), c, agent.NewOutput(agent.NopSink{}, "c"))

		require.False(t, res.IsError)
		assert.True(t, e.tracker.Unchanged(filepath.Join(e.cwd, "pic.png")))
	})

	// a CRLF file reads as LF: the model never sees a \r
	t.Run("crlf_reads_as_lf", func(t *testing.T) {
		e := newToolEnv(t.TempDir())
		require.NoError(t, os.WriteFile(filepath.Join(e.cwd, "crlf.txt"), []byte("alpha\r\nbeta\r\n"), 0o644))

		res := e.readExec(t.Context(), `{"path":"crlf.txt"}`)
		assert.False(t, res.IsError)
		out := textOf(res)
		assert.NotContains(t, out, "\r")
		assert.Contains(t, out, "     1\talpha") // LF-only model-visible output
	})

	// a lone mid-line \r is preserved
	t.Run("lone_carriage_return_survives", func(t *testing.T) {
		e := newToolEnv(t.TempDir())
		require.NoError(t, os.WriteFile(filepath.Join(e.cwd, "cr.txt"), []byte("a\rb\n"), 0o644))

		res := e.readExec(t.Context(), `{"path":"cr.txt"}`)
		assert.False(t, res.IsError)
		out := textOf(res)
		assert.Contains(t, out, "\r") // a lone \r is preserved, unlike CRLF
	})
}

// Serial: flips the package-wide images toggle.
func TestReadImageGate(t *testing.T) {
	SetImagesEnabled(false)
	t.Cleanup(func() { SetImagesEnabled(true) })

	e := newToolEnv(t.TempDir())
	require.NoError(t, os.WriteFile(filepath.Join(e.cwd, "pic.png"), imagePNG(t), 0o644))
	c := agent.ToolCall{ID: "c", Name: "read", Input: json.RawMessage(`{"path":"pic.png"}`)}
	tool := &readTool{policy: e.policy, tracker: e.tracker, vision: func() bool { return true }}
	res, _ := tool.Execute(t.Context(), c, agent.NewOutput(agent.NopSink{}, "c"))

	// the note landed and vouches while images stay disabled
	require.False(t, res.IsError)
	assert.Equal(t, imagesDisabledText, textOf(res))
	assert.True(t, e.tracker.Unchanged(filepath.Join(e.cwd, "pic.png")))

	// gate on: the note no longer vouches, the next @img re-injects the picture
	SetImagesEnabled(true)
	assert.False(t, e.tracker.Unchanged(filepath.Join(e.cwd, "pic.png")))
}

// Runs serially, since it narrows the shared read limit.
func TestReadByteBoundNoDedupe(t *testing.T) {
	applyTestLimits(t, Limits{Read: Limit{Bytes: 24}})

	// a byte-bound cut is partial even at the default window: what landed stops
	// short of the file's end
	e := newToolEnv(t.TempDir())
	e.writeFile("a.txt", "1111111111\n2222222222\n3333333333\n4444444444\n")
	path := filepath.Join(e.cwd, "a.txt")

	res := e.readExec(t.Context(), `{"path":"a.txt"}`)
	assert.False(t, res.IsError)
	assert.Contains(t, textOf(res), "... truncated at line") // the window was cut
	d, ok := res.Details.(map[string]string)
	require.True(t, ok)
	assert.Equal(t, "true", d[ReadTruncatedDetail]) // the byte axis marks too
	assert.False(t, e.tracker.Unchanged(path))
}
