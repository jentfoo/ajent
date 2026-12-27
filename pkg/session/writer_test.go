package session

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWriterCreateAndOpen(t *testing.T) {
	t.Parallel()

	p := filepath.Join(t.TempDir(), "s.jsonl")
	w, err := Create(p, SessionData{Version: sessionVersion})
	require.NoError(t, err)
	e, err := w.Append(TypeNotice, NoticeData{Message: "hi"})
	require.NoError(t, err)
	assert.NotEmpty(t, e.ID)

	entries, warns, rerr := Read(p)
	require.NoError(t, rerr)
	assert.Empty(t, warns)
	assert.Len(t, entries, 2)
	assert.Equal(t, TypeSession, entries[0].Type)

	w2, err := Open(p)
	require.NoError(t, err)
	assert.Equal(t, Head(entries), w2.Head())
	e2, err := w2.Append(TypeNotice, NoticeData{Message: "again"})
	require.NoError(t, err)
	assert.Equal(t, entries[1].ID, e2.ParentID)
}

func TestWriterOpenEntries(t *testing.T) {
	t.Parallel()

	p := filepath.Join(t.TempDir(), "s.jsonl")
	w, err := Create(p, SessionData{Version: sessionVersion})
	require.NoError(t, err)
	for i := range 3 {
		_, aerr := w.Append(TypeNotice, NoticeData{Message: fmt.Sprintf("note %d", i)})
		require.NoError(t, aerr)
	}
	require.NoError(t, w.Close())

	want, warns, rerr := Read(p)
	require.NoError(t, rerr)
	require.Empty(t, warns)

	w2, got, gwarns, oerr := OpenEntries(p)
	require.NoError(t, oerr)
	t.Cleanup(func() { _ = w2.Close() })
	assert.Empty(t, gwarns)
	assert.Equal(t, want, got) // the caller rebuilds without re-reading
	assert.Equal(t, Head(got), w2.Head())
}

func TestWriterParentChainLinear(t *testing.T) {
	t.Parallel()

	p := filepath.Join(t.TempDir(), "s.jsonl")
	w, err := Create(p, SessionData{Version: sessionVersion})
	require.NoError(t, err)
	for range 5 {
		_, err = w.Append(TypeCustom, CustomData{CustomType: "c"})
		require.NoError(t, err)
	}
	entries, _, rerr := Read(p)
	require.NoError(t, rerr)

	branch := Branch(entries, Head(entries))
	assert.Len(t, branch, 6) // session + five custom
	for i := range len(branch) - 1 {
		assert.Equal(t, branch[i].ID, branch[i+1].ParentID)
	}
}

func TestWriterConcurrentAppendAtomic(t *testing.T) {
	t.Parallel()

	p := filepath.Join(t.TempDir(), "s.jsonl")
	w, err := Create(p, SessionData{Version: sessionVersion})
	require.NoError(t, err)

	var wg sync.WaitGroup
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 500 {
				_, aerr := w.Append(TypeNotice, NoticeData{Message: "m"})
				assert.NoError(t, aerr)
			}
		}()
	}
	wg.Wait()

	entries, warns, rerr := Read(p)
	require.NoError(t, rerr)
	assert.Empty(t, warns)
	assert.Len(t, entries, 1001) // session + 2*500 notices, every line intact
}

func TestWriterAppendAfterCloseErrors(t *testing.T) {
	t.Parallel()

	p := filepath.Join(t.TempDir(), "s.jsonl")
	w, err := Create(p, SessionData{Version: sessionVersion})
	require.NoError(t, err)
	require.NoError(t, w.Close())

	_, err = w.Append(TypeNotice, NoticeData{Message: "x"})
	assert.ErrorContains(t, err, "closed")
}

func TestWriterDeletedUnderWriterStopsRecording(t *testing.T) {
	t.Parallel()

	p := filepath.Join(t.TempDir(), "s.jsonl")
	w, err := Create(p, SessionData{Version: sessionVersion})
	require.NoError(t, err)
	t.Cleanup(func() { _ = w.Close() })
	_, aerr := w.Append(TypeMessage, MessageData{Message: llmText("one")})
	require.NoError(t, aerr)

	require.NoError(t, os.Remove(p))
	_, err = w.Append(TypeMessage, MessageData{Message: llmText("two")})
	require.ErrorIs(t, err, ErrTranscriptGone)

	require.NoError(t, w.Sync()) // a gone transcript skips its bookkeeping
	_, err = w.Append(TypeNotice, NoticeData{Message: "x"})
	require.ErrorIs(t, err, ErrTranscriptGone) // latched: no path re-check needed
	require.NoError(t, w.Close())
}

func TestWriterSetHeadCursor(t *testing.T) {
	t.Parallel()

	// a fork to a new root carries an empty parent
	t.Run("new_root_cursor", func(t *testing.T) {
		p := filepath.Join(t.TempDir(), "s.jsonl")
		w, err := Create(p, SessionData{Version: sessionVersion})
		require.NoError(t, err)
		t.Cleanup(func() { _ = w.Close() })
		e1, err := w.Append(TypeMessage, MessageData{Message: llmText("one")})
		require.NoError(t, err)
		w.SetHead(e1.ID)

		w.SetHead("")

		entries, _, rerr := Read(p)
		require.NoError(t, rerr)
		last := entries[len(entries)-1]
		require.Equal(t, TypeHead, last.Type)
		assert.Empty(t, last.ParentID)
	})

	// appends after the last Sync must not be skipped by a reopen
	t.Run("crash_mid_turn_resumes_tail", func(t *testing.T) {
		p := filepath.Join(t.TempDir(), "s.jsonl")
		w, err := Create(p, SessionData{Version: sessionVersion})
		require.NoError(t, err)
		e1, aerr := w.Append(TypeMessage, MessageData{Message: llmText("one")})
		require.NoError(t, aerr)
		require.NoError(t, w.Sync())

		e2, aerr := w.Append(TypeMessage, MessageData{Message: llmText("two")})
		require.NoError(t, aerr)
		e3, aerr := w.Append(TypeMessage, MessageData{Message: llmText("three")})
		require.NoError(t, aerr)
		// a crash: no Sync, the cursor still names e1
		require.NoError(t, w.Close())

		entries, _, rerr := Read(p)
		require.NoError(t, rerr)
		assert.Equal(t, []string{e1.ID, e2.ID, e3.ID}, ids(entries)[1:]) // skip the session entry

		w2, oerr := Open(p)
		require.NoError(t, oerr)
		t.Cleanup(func() { _ = w2.Close() })
		assert.Equal(t, e3.ID, w2.Head()) // the unsynced turn survives
		e4, aerr := w2.Append(TypeMessage, MessageData{Message: llmText("four")})
		require.NoError(t, aerr)
		assert.Equal(t, e3.ID, e4.ParentID)
	})

	// a fork followed by unsynced appends still resumes the fork's tip
	t.Run("crash_after_fork_keeps_fork", func(t *testing.T) {
		p := filepath.Join(t.TempDir(), "s.jsonl")
		w, err := Create(p, SessionData{Version: sessionVersion})
		require.NoError(t, err)
		e1, aerr := w.Append(TypeMessage, MessageData{Message: llmText("one")})
		require.NoError(t, aerr)
		_, aerr = w.Append(TypeMessage, MessageData{Message: llmText("two")})
		require.NoError(t, aerr)
		w.SetHead(e1.ID) // fork back to one, cursor recorded
		e3, aerr := w.Append(TypeMessage, MessageData{Message: llmText("three")})
		require.NoError(t, aerr)
		// a crash before the next Sync
		require.NoError(t, w.Close())

		w2, oerr := Open(p)
		require.NoError(t, oerr)
		t.Cleanup(func() { _ = w2.Close() })
		assert.Equal(t, e3.ID, w2.Head())
	})

	// data flushes before the cursor, so the cursor never names a lost entry
	t.Run("sync_flushes_before_cursor", func(t *testing.T) {
		p := filepath.Join(t.TempDir(), "s.jsonl")
		w, err := Create(p, SessionData{Version: sessionVersion})
		require.NoError(t, err)
		t.Cleanup(func() { _ = w.Close() })
		e1, aerr := w.Append(TypeMessage, MessageData{Message: llmText("one")})
		require.NoError(t, aerr)

		require.NoError(t, w.Sync())

		entries, _, rerr := Read(p) // the flushed data is on disk
		require.NoError(t, rerr)
		assert.Equal(t, e1.ID, Head(entries))
	})

	// a reopen resumes the persisted branch rather than the file tail
	t.Run("open_recovers_branch_not_tail", func(t *testing.T) {
		p := filepath.Join(t.TempDir(), "s.jsonl")
		w, err := Create(p, SessionData{Version: sessionVersion})
		require.NoError(t, err)

		e1, aerr := w.Append(TypeMessage, MessageData{Message: llmText("one")})
		require.NoError(t, aerr)
		e2, aerr := w.Append(TypeMessage, MessageData{Message: llmText("two")}) // tail
		require.NoError(t, aerr)
		w.SetHead(e1.ID) // fork back to one
		require.NoError(t, w.Sync())
		require.NoError(t, w.Close())

		// the file tail is e2 but the cursor points at e1, so a reopen must resume from e1
		w2, oerr := Open(p)
		require.NoError(t, oerr)
		assert.Equal(t, e1.ID, w2.Head())
		e3, err := w2.Append(TypeMessage, MessageData{Message: llmText("three")})
		require.NoError(t, err)
		assert.Equal(t, e1.ID, e3.ParentID)

		// and that fork is now a new tip alongside the abandoned one
		entries, _, rerr := Read(p)
		require.NoError(t, rerr)
		// both the abandoned tip and the new fork stay reachable
		assert.Equal(t, []string{e2.ID, e3.ID}, tipIDs(entries))
	})

	// a sibling session in the same directory keeps its own branch
	t.Run("sibling_session_keeps_its_branch", func(t *testing.T) {
		dir := t.TempDir()
		pa := filepath.Join(dir, "a.jsonl")
		wa, err := Create(pa, SessionData{Version: sessionVersion})
		require.NoError(t, err)
		a1, err := wa.Append(TypeMessage, MessageData{Message: llmText("one")})
		require.NoError(t, err)
		_, err = wa.Append(TypeMessage, MessageData{Message: llmText("two")}) // tail
		require.NoError(t, err)
		wa.SetHead(a1.ID) // rewind, then leave this session alone
		require.NoError(t, wa.Close())

		// a second session syncing afterwards must not clear a's cursor
		pb := filepath.Join(dir, "b.jsonl")
		wb, err := Create(pb, SessionData{Version: sessionVersion})
		require.NoError(t, err)
		t.Cleanup(func() { _ = wb.Close() })
		_, err = wb.Append(TypeMessage, MessageData{Message: llmText("other")})
		require.NoError(t, err)
		require.NoError(t, wb.Sync())

		wa2, oerr := Open(pa)
		require.NoError(t, oerr)
		t.Cleanup(func() { _ = wa2.Close() })
		assert.Equal(t, a1.ID, wa2.Head())
	})
}

func TestWriterAppendTimestamp(t *testing.T) {
	// resets the package counter and clock, so this cannot run in parallel

	t.Run("ts_tracks_monotonic_not_wall", func(t *testing.T) {
		base := time.Now().Add(time.Hour).UTC()
		t.Cleanup(pinClock(base))

		p := filepath.Join(t.TempDir(), "s.jsonl")
		w, err := Create(p, SessionData{Version: sessionVersion})
		require.NoError(t, err)
		t.Cleanup(func() { _ = w.Close() })

		e1, aerr := w.Append(TypeNotice, NoticeData{Message: "one"})
		require.NoError(t, aerr)
		assert.Equal(t, base.UnixMilli(), e1.TS)      // the pinned clock, not the real one
		assert.Equal(t, e1.TS/1000, idTimeSec(e1.ID)) // paired with the entry's own id

		setClock(base.Add(-time.Minute)) // the wall clock steps backward mid-session
		e2, aerr := w.Append(TypeNotice, NoticeData{Message: "two"})
		require.NoError(t, aerr)

		assert.Equal(t, e1.TS, e2.TS)                 // ts holds its millisecond
		assert.Equal(t, e2.TS/1000, idTimeSec(e2.ID)) // still paired with the new id
		assert.Greater(t, e2.ID, e1.ID)               // ids keep advancing past it
	})
}

func TestAppendFencesTornTailMidSession(t *testing.T) {
	t.Parallel()

	p := filepath.Join(t.TempDir(), "s.jsonl")
	w, err := Create(p, SessionData{Version: sessionVersion})
	require.NoError(t, err)
	e1, aerr := w.Append(TypeMessage, MessageData{Message: llmText("one")})
	require.NoError(t, aerr)
	require.NoError(t, w.Sync())

	// a peer tears mid-write after the open repair already ran
	line, merr := json.Marshal(e1)
	require.NoError(t, merr)
	f, oerr := os.OpenFile(p, os.O_APPEND|os.O_WRONLY, 0)
	require.NoError(t, oerr)
	_, werr := f.Write(line[:len(line)/2])
	require.NoError(t, werr)
	require.NoError(t, f.Close())

	e2, aerr := w.Append(TypeMessage, MessageData{Message: llmText("two")})
	require.NoError(t, aerr)
	require.NoError(t, w.Close())

	assert.Equal(t, e1.ID, e2.ParentID) // chain intact, no glued link
	entries, warns, rerr := Read(p)
	require.NoError(t, rerr)
	assert.Empty(t, warns)
	assert.Equal(t, []string{e1.ID, e2.ID}, ids(entries)[1:])
	torn, terr := os.ReadFile(tornPath(p))
	require.NoError(t, terr)
	assert.Equal(t, string(line[:len(line)/2]), string(torn)) // bytes preserved
}

func TestWriterOpenRefusesNewerBeforeRepair(t *testing.T) {
	t.Parallel()

	// a complete newer entry followed by a torn tail refuses untouched
	t.Run("newer_entry_with_torn_tail", func(t *testing.T) {
		p := filepath.Join(t.TempDir(), "s.jsonl")
		original := fmt.Sprintf("{\"id\":\"n\",\"type\":\"session\",\"ts\":1,\"data\":{\"version\":%d}}\n", sessionVersion+1) +
			`{"id":"m","type":"notice","ts":2,"data":{"mess`
		require.NoError(t, os.WriteFile(p, []byte(original), 0o600))

		_, _, _, err := OpenEntries(p)
		require.ErrorIs(t, err, ErrNewerFormat)

		after, rerr := os.ReadFile(p)
		require.NoError(t, rerr)
		assert.Equal(t, original, string(after)) // every byte untouched
		assert.False(t, fileExists(tornPath(p))) // nothing was quarantined
	})

	// a torn line that is itself the newer stamp refuses with nothing parsed
	t.Run("torn_newer_entry", func(t *testing.T) {
		p := filepath.Join(t.TempDir(), "s.jsonl")
		original := fmt.Sprintf(`{"id":"n","type":"session","ts":1,"data":{"version":%d,"cwd":"/hom`, sessionVersion+1)
		require.NoError(t, os.WriteFile(p, []byte(original), 0o600))

		_, entries, _, err := OpenEntries(p)
		require.ErrorIs(t, err, ErrNewerFormat)
		assert.Empty(t, entries)

		after, rerr := os.ReadFile(p)
		require.NoError(t, rerr)
		assert.Equal(t, original, string(after))
		assert.False(t, fileExists(tornPath(p)))
	})

	// a stamp cut off before its value is no evidence of a newer format:
	// the torn first write of a supported session still repairs
	t.Run("torn_stamp_without_value_repairs", func(t *testing.T) {
		p := filepath.Join(t.TempDir(), "s.jsonl")
		torn := `{"id":"n","type":"session","ts":1,"data":{"version":}`
		require.NoError(t, os.WriteFile(p, []byte(torn), 0o600))

		w, _, _, err := OpenEntries(p)
		require.NoError(t, err)
		t.Cleanup(func() { _ = w.Close() })
		assert.Empty(t, w.Head())

		after, rerr := os.ReadFile(p)
		require.NoError(t, rerr)
		assert.Empty(t, after) // the whole file was one torn line

		kept, terr := os.ReadFile(tornPath(p))
		require.NoError(t, terr)
		assert.Equal(t, torn, string(kept))
	})

	// a supported format keeps its torn-tail repair beside the gate
	t.Run("supported_torn_tail_still_repairs", func(t *testing.T) {
		p := filepath.Join(t.TempDir(), "s.jsonl")
		w, err := Create(p, SessionData{Version: sessionVersion})
		require.NoError(t, err)
		e1, aerr := w.Append(TypeMessage, MessageData{Message: llmText("one")})
		require.NoError(t, aerr)
		require.NoError(t, w.Sync())
		require.NoError(t, w.Close())

		before, rerr := os.ReadFile(p) // the durable prefix, both lines terminated
		require.NoError(t, rerr)

		line, merr := json.Marshal(e1)
		require.NoError(t, merr)
		f, oerr := os.OpenFile(p, os.O_APPEND|os.O_WRONLY, 0)
		require.NoError(t, oerr)
		_, werr := f.Write(line[:len(line)/2])
		require.NoError(t, werr)
		require.NoError(t, f.Close())

		w2, oerr := Open(p)
		require.NoError(t, oerr)
		t.Cleanup(func() { _ = w2.Close() })
		assert.Equal(t, e1.ID, w2.Head())

		after, rerr := os.ReadFile(p)
		require.NoError(t, rerr)
		assert.Equal(t, string(before), string(after)) // torn bytes cut, prefix intact

		kept, terr := os.ReadFile(tornPath(p))
		require.NoError(t, terr)
		assert.Equal(t, line[:len(line)/2], kept)
	})
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

func TestWriterOpenRepairsTornTail(t *testing.T) {
	t.Parallel()

	// a torn tail is quarantined aside and the next append stays line-atomic
	t.Run("open_truncates_torn_tail", func(t *testing.T) {
		p := filepath.Join(t.TempDir(), "s.jsonl")
		w, err := Create(p, SessionData{Version: sessionVersion})
		require.NoError(t, err)
		e1, aerr := w.Append(TypeMessage, MessageData{Message: llmText("one")})
		require.NoError(t, aerr)
		line, merr := json.Marshal(e1)
		require.NoError(t, merr)
		require.NoError(t, w.Sync())
		require.NoError(t, w.Close())

		// simulate a crashed partial write of the next entry
		f, oerr := os.OpenFile(p, os.O_APPEND|os.O_WRONLY, 0)
		require.NoError(t, oerr)
		_, werr := f.Write(line[:len(line)/2])
		require.NoError(t, werr)
		require.NoError(t, f.Close())

		w2, oerr := Open(p)
		require.NoError(t, oerr)
		t.Cleanup(func() { _ = w2.Close() })
		assert.Equal(t, e1.ID, w2.Head()) // head is the last complete entry

		e2, aerr := w2.Append(TypeMessage, MessageData{Message: llmText("two")})
		require.NoError(t, aerr)
		assert.Equal(t, e1.ID, e2.ParentID) // chain intact, no glued link

		entries, warns, rerr := Read(p)
		require.NoError(t, rerr)
		assert.Empty(t, warns)
		assert.Equal(t, []string{e2.ID}, ids(entries)[2:]) // e1 then the new tip

		torn, terr := os.ReadFile(tornPath(p))
		require.NoError(t, terr)
		assert.Equal(t, string(line[:len(line)/2]), string(torn)) // bytes preserved
	})

	// a torn tail longer than the scan window falls back to the full backward scan
	t.Run("torn_tail_repaired_past_window", func(t *testing.T) {
		for _, n := range []int{tornScanWindow + 1, tornScanWindow + 77, 2*tornScanWindow + 13} {
			t.Run(fmt.Sprintf("junk_%d", n), func(t *testing.T) {
				p := filepath.Join(t.TempDir(), "s.jsonl")
				w, err := Create(p, SessionData{Version: sessionVersion})
				require.NoError(t, err)
				e1, aerr := w.Append(TypeMessage, MessageData{Message: llmText("one")})
				require.NoError(t, aerr)
				require.NoError(t, w.Sync())
				require.NoError(t, w.Close())

				before, rerr := os.ReadFile(p) // the durable prefix, both lines terminated
				require.NoError(t, rerr)

				// simulate a crashed partial write past the window, newline never lands
				f, oerr := os.OpenFile(p, os.O_APPEND|os.O_WRONLY, 0)
				require.NoError(t, oerr)
				junk := bytes.Repeat([]byte("x"), n)
				_, werr := f.Write(junk)
				require.NoError(t, werr)
				require.NoError(t, f.Close())

				w2, oerr := Open(p)
				require.NoError(t, oerr)
				t.Cleanup(func() { _ = w2.Close() })

				after, rerr := os.ReadFile(p)
				require.NoError(t, rerr)
				assert.Equal(t, string(before), string(after)) // prefix intact, its final newline too

				torn, terr := os.ReadFile(tornPath(p))
				require.NoError(t, terr)
				assert.Equal(t, junk, torn) // only the torn bytes fenced aside

				assert.Equal(t, e1.ID, w2.Head()) // the last complete entry survives
				e2, aerr := w2.Append(TypeMessage, MessageData{Message: llmText("two")})
				require.NoError(t, aerr)
				assert.Equal(t, e1.ID, e2.ParentID) // chain intact, no glued link

				entries, warns, rerr := Read(p)
				require.NoError(t, rerr)
				assert.Empty(t, warns)
				assert.Equal(t, []string{e2.ID}, ids(entries)[2:])
			})
		}
	})

	// an unterminated file longer than the window is one whole torn write
	t.Run("open_quarantines_whole_file_tear", func(t *testing.T) {
		p := filepath.Join(t.TempDir(), "s.jsonl")
		junk := bytes.Repeat([]byte("x"), tornScanWindow+5)
		require.NoError(t, os.WriteFile(p, junk, 0o600))

		w2, oerr := Open(p)
		require.NoError(t, oerr)
		t.Cleanup(func() { _ = w2.Close() })

		raw, rerr := os.ReadFile(p)
		require.NoError(t, rerr)
		assert.Empty(t, raw)

		torn, terr := os.ReadFile(tornPath(p))
		require.NoError(t, terr)
		assert.Equal(t, junk, torn)
	})

	// a healthy file is left byte-identical and no sidecar appears
	t.Run("open_untouched_healthy_file", func(t *testing.T) {
		p := filepath.Join(t.TempDir(), "s.jsonl")
		w, err := Create(p, SessionData{Version: sessionVersion})
		require.NoError(t, err)
		_, aerr := w.Append(TypeMessage, MessageData{Message: llmText("one")})
		require.NoError(t, aerr)
		require.NoError(t, w.Close())

		before, rerr := os.ReadFile(p)
		require.NoError(t, rerr)

		w2, oerr := Open(p)
		require.NoError(t, oerr)
		t.Cleanup(func() { _ = w2.Close() })

		after, rerr := os.ReadFile(p)
		require.NoError(t, rerr)
		assert.Equal(t, string(before), string(after))
		assert.False(t, fileExists(tornPath(p)))
	})
}
