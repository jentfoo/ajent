package session

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func writeLines(t *testing.T, p string, lines []string) {
	t.Helper()

	f, err := os.Create(p)
	require.NoError(t, err)
	for _, l := range lines {
		_, err = f.WriteString(l + "\n")
		require.NoError(t, err)
	}
	require.NoError(t, f.Close())
}

// faulting reads data through, then fails with err where EOF would land.
func faulting(data string, err error) io.Reader {
	return io.MultiReader(strings.NewReader(data), iotest.ErrReader(err))
}

func TestRead(t *testing.T) {
	t.Parallel()

	const (
		lineA = `{"id":"a","type":"session","ts":1,"data":{"version":1}}` + "\n"
		lineB = `{"id":"b","parentId":"a","type":"notice","ts":2,"data":{"message":"m"}}` + "\n"
		tornC = `{"id":"c","parentId":"b","type":"notice","ts":3,"data":{"message":"par`
	)
	var diskFault = errors.New("disk fault")

	// garbage and truncation are tolerated with warnings
	t.Run("tolerates_garbage_and_truncation", func(t *testing.T) {
		p := filepath.Join(t.TempDir(), "s.jsonl")
		writeLines(t, p, []string{
			`{"id":"a","type":"session","ts":1,"data":{"version":1}}`,
			"garbage line not json", // middle garbage becomes a warning
			``,
			`{"id":"b","parentId":"a","type":"notice","ts":2,"data":{"message":"m"}}`,
		})

		f, err := os.OpenFile(p, os.O_APPEND|os.O_WRONLY, 0)
		require.NoError(t, err)
		_, werr := f.WriteString(`{"id":"c","parentId":"b","type":"notice","ts":3,"data":{"message":"partial"}}`)
		require.NoError(t, werr)
		require.NoError(t, f.Close()) // trailing line without newline: partial write

		entries, warns, rerr := Read(p)
		require.NoError(t, rerr)
		assert.Len(t, entries, 2) // garbage + blank skipped
		assert.NotEmpty(t, warns) // the garbage line warned
		assert.Equal(t, []string{"a", "b"}, ids(entries))
	})

	// a session with a newer version is refused, classified as ErrNewerFormat,
	// and keeps the parsed entries so listing can still identify the file
	t.Run("rejects_newer_version", func(t *testing.T) {
		p := filepath.Join(t.TempDir(), "s.jsonl")
		writeLines(t, p, []string{`{"id":"a","type":"session","ts":1,"data":{"version":99}}`})

		entries, _, err := Read(p)
		require.ErrorIs(t, err, ErrNewerFormat)
		require.ErrorContains(t, err, "newer than supported v1")
		assert.Equal(t, []string{"a"}, ids(entries))
	})

	// a torn trailing write that already carries a newer stamp refuses too,
	// so no repair path can damage it as a partial write
	t.Run("rejects_torn_newer_version", func(t *testing.T) {
		p := filepath.Join(t.TempDir(), "s.jsonl")
		original := fmt.Sprintf(`{"id":"a","type":"session","ts":1,"data":{"version":%d,"cwd":"/hom`, sessionVersion+1)
		require.NoError(t, os.WriteFile(p, []byte(original), 0o600))

		entries, _, err := Read(p)
		require.ErrorIs(t, err, ErrNewerFormat)
		assert.Empty(t, entries)
	})

	// a torn supported-format write stays a skipped partial write
	t.Run("skips_torn_supported_session", func(t *testing.T) {
		p := filepath.Join(t.TempDir(), "s.jsonl")
		original := fmt.Sprintf(`{"id":"a","type":"session","ts":1,"data":{"version":%d,"cwd":"/hom`, sessionVersion)
		require.NoError(t, os.WriteFile(p, []byte(original), 0o600))

		entries, warns, err := Read(p)
		require.NoError(t, err)
		assert.Empty(t, warns)
		assert.Empty(t, entries)
	})

	// an unknown entry type is kept through a read
	t.Run("keeps_unknown_entry_type", func(t *testing.T) {
		p := filepath.Join(t.TempDir(), "s.jsonl")
		writeLines(t, p, []string{
			`{"id":"a","type":"session","ts":1,"data":{"version":1}}`,
			`{"id":"b","parentId":"a","type":"future_thing","ts":2,"data":{"x":1}}`,
		})

		entries, warns, err := Read(p)
		require.NoError(t, err)
		assert.Empty(t, warns)
		assert.Len(t, entries, 2)
		assert.Equal(t, Type("future_thing"), entries[1].Type)
	})

	// a read fault mid-file returns the parsed prefix with one warning naming
	// the offset and the error, since the prefix is still the best available state
	t.Run("warns_on_read_error", func(t *testing.T) {
		entries, warns, err := parseEntries(faulting(lineA+lineB, diskFault))
		require.NoError(t, err)
		assert.Equal(t, []string{"a", "b"}, ids(entries))
		off := len(lineA) + len(lineB)
		assert.Equal(t, []string{fmt.Sprintf("offset %d: read error: disk fault", off)}, warns)
	})

	// a torn line meeting the fault stays a skipped partial write: only the
	// fault warns
	t.Run("torn_tail_then_read_error", func(t *testing.T) {
		entries, warns, err := parseEntries(faulting(lineA+tornC, diskFault))
		require.NoError(t, err)
		assert.Equal(t, []string{"a"}, ids(entries))
		off := fmt.Sprintf("offset %d: read error: disk fault", len(lineA)+len(tornC))
		assert.Equal(t, []string{off}, warns)
	})
}

func TestBranchInfo(t *testing.T) {
	t.Parallel()

	// a dropped middle line leaves its child naming a parent no read can find
	t.Run("reports_dangling_parent", func(t *testing.T) {
		entries := []Entry{
			{ID: "root", Type: TypeSession},
			{ID: "c", ParentID: "b", Type: TypeMessage, Data: msgData("m2")}, // b never parsed
		}
		chain, walk := BranchInfo(entries, "c")
		assert.Equal(t, []string{"c"}, ids(chain))
		assert.Equal(t, BranchWalk{Head: "c", MissingParent: "b"}, walk)
		assert.Equal(t, "branch from c ends at missing parent b, so earlier history is not in context", walk.Warning())
	})

	t.Run("intact_chain_reports_nothing", func(t *testing.T) {
		entries := []Entry{
			{ID: "root", Type: TypeSession},
			{ID: "a", ParentID: "root", Type: TypeMessage, Data: msgData("m1")},
			{ID: "b", ParentID: "a", Type: TypeMessage, Data: msgData("m2")},
		}
		chain, walk := BranchInfo(entries, "b")
		assert.Equal(t, []string{"root", "a", "b"}, ids(chain))
		assert.Equal(t, BranchWalk{}, walk)
		assert.Empty(t, walk.Warning())
	})

	// a second root and the cycle guard end the walk as a root does: nothing is missing
	t.Run("root_and_cycle_report_nothing", func(t *testing.T) {
		_, walk := BranchInfo([]Entry{{ID: "a", Type: TypeMessage, Data: msgData("m1")}}, "a")
		assert.Equal(t, BranchWalk{}, walk)

		cycle := []Entry{
			{ID: "a", ParentID: "b", Type: TypeMessage, Data: msgData("m1")},
			{ID: "b", ParentID: "a", Type: TypeNotice, Data: noticeData("n")},
		}
		_, walk = BranchInfo(cycle, "b")
		assert.Equal(t, BranchWalk{}, walk)
	})

	// a head absent from the entries is the first parent the walk cannot find,
	// with or without any entries to walk
	t.Run("unknown_head", func(t *testing.T) {
		chain, walk := BranchInfo(nil, "ghost")
		assert.Empty(t, chain)
		assert.Equal(t, BranchWalk{Head: "ghost", MissingParent: "ghost"}, walk)

		chain, walk = BranchInfo([]Entry{{ID: "root", Type: TypeSession}}, "ghost")
		assert.Empty(t, chain)
		assert.Equal(t, BranchWalk{Head: "ghost", MissingParent: "ghost"}, walk)
	})

	t.Run("new_root", func(t *testing.T) {
		chain, walk := BranchInfo([]Entry{{ID: "root", Type: TypeSession}}, "")
		assert.Nil(t, chain)
		assert.Equal(t, BranchWalk{}, walk)
	})
}

func TestBranchFollowsHeadIgnoresSibling(t *testing.T) {
	t.Parallel()

	entries := []Entry{
		{ID: "root", Type: TypeSession},
		{ID: "a", ParentID: "root", Type: TypeMessage, Data: msgData("m1")},
		{ID: "b", ParentID: "a", Type: TypeMessage, Data: msgData("m2")}, // head
	}
	assert.Equal(t, []string{"root", "a", "b"}, ids(Branch(entries, "b")))

	forked := slices.Clone(entries)
	forked = append(forked, Entry{ID: "c", ParentID: "a", Type: TypeNotice, Data: noticeData("sibling")})
	// Branch from b still follows root->a->b and ignores the fork c
	assert.Equal(t, []string{"root", "a", "b"}, ids(Branch(forked, "b")))
}

func TestBranchCycleGuard(t *testing.T) {
	t.Parallel()

	// a parent pointing at itself ends the branch there instead of looping forever
	t.Run("breaks_self_parent_loop", func(t *testing.T) {
		entries := []Entry{
			{ID: "root", Type: TypeSession},
			{ID: "a", ParentID: "root", Type: TypeMessage, Data: msgData("m1")},
			{ID: "b", ParentID: "b", Type: TypeMessage, Data: msgData("m2")}, // hand-edited self-loop
		}
		assert.Equal(t, []string{"b"}, ids(Branch(entries, "b")))
	})

	// two entries pointing at each other are walked once each
	t.Run("breaks_two_entry_cycle", func(t *testing.T) {
		entries := []Entry{
			{ID: "a", ParentID: "b", Type: TypeMessage, Data: msgData("m1")},
			{ID: "b", ParentID: "a", Type: TypeNotice, Data: noticeData("n")},
		}
		assert.Equal(t, []string{"a", "b"}, ids(Branch(entries, "b")))
		assert.Equal(t, []string{"b", "a"}, ids(Branch(entries, "a")))
	})

	// a parent id missing from the file ends the branch there
	t.Run("stops_at_unknown_parent", func(t *testing.T) {
		entries := []Entry{
			{ID: "a", ParentID: "missing", Type: TypeMessage, Data: msgData("m1")},
		}
		assert.Equal(t, []string{"a"}, ids(Branch(entries, "a")))
	})
}
