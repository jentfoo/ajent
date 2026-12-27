package session

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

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

func TestRead(t *testing.T) {
	t.Parallel()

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
