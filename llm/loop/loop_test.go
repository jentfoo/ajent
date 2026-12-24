package loop

import (
	"context"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jentfoo/ajent/llm"
)

func TestMemoryAppend(t *testing.T) {
	t.Parallel()

	m := NewMemory(llm.Text(llm.RoleUser, "one"))
	m.Append(Appended{Message: llm.Text(llm.RoleAssistant, "two")})
	m.Append(Appended{Message: llm.Text(llm.RoleUser, "three")})

	msgs := m.Messages()
	require.Len(t, msgs, 3)
	assert.Equal(t, "one", msgs[0].Text())
	assert.Equal(t, "two", msgs[1].Text())
	assert.Equal(t, "three", msgs[2].Text())
}

func TestMemoryReplace(t *testing.T) {
	t.Parallel()

	m := NewMemory(llm.Text(llm.RoleUser, "one"))
	in := []llm.Message{llm.Text(llm.RoleUser, "replaced")}
	m.Replace(in)

	got := m.Messages()
	assert.Equal(t, in, got)
	in[0] = llm.Text(llm.RoleUser, "mutated")
	assert.Equal(t, "replaced", got[0].Text())
}

func TestMemoryOwnsItsSlices(t *testing.T) {
	t.Parallel()

	t.Run("new_memory_clones_initial", func(t *testing.T) {
		initial := []llm.Message{llm.Text(llm.RoleUser, "one")}
		m := NewMemory(initial...)
		initial[0] = llm.Text(llm.RoleUser, "mutated")
		assert.Equal(t, "one", m.Messages()[0].Text())
	})

	t.Run("messages_returns_a_snapshot", func(t *testing.T) {
		m := NewMemory(llm.Text(llm.RoleUser, "one"))
		got := m.Messages()
		m.Append(Appended{Message: llm.Text(llm.RoleUser, "two")})
		assert.Len(t, got, 1) // the snapshot is stable past the append
		assert.Len(t, m.Messages(), 2)
	})

	t.Run("append_never_writes_the_callers_array", func(t *testing.T) {
		// spare capacity shared with the caller must not carry an append
		msgs := make([]llm.Message, 1, 8)
		msgs[0] = llm.Text(llm.RoleUser, "one")
		m := NewMemory(msgs...)
		m.Append(Appended{Message: llm.Text(llm.RoleUser, "two")})
		assert.Len(t, msgs, 1)
	})
}

func TestTranscriptForms(t *testing.T) {
	t.Parallel()

	t.Run("memory_is_a_replacer", func(t *testing.T) {
		var tr Transcript = NewMemory()
		rp, ok := tr.(Replacer)
		require.True(t, ok)
		rp.Replace([]llm.Message{llm.Text(llm.RoleUser, "new")})
		assert.Equal(t, "new", tr.Messages()[0].Text())
	})

	t.Run("adapt_is_not_a_replacer", func(t *testing.T) {
		msgs := []llm.Message{llm.Text(llm.RoleUser, "live")}
		tr := Adapt(func() []llm.Message { return msgs }, nil)
		_, ok := tr.(Replacer)
		assert.False(t, ok)
		assert.Equal(t, "live", tr.Messages()[0].Text())
	})

	t.Run("adapt_replacer_replaces", func(t *testing.T) {
		var live []llm.Message
		tr := AdaptReplacer(
			func() []llm.Message { return live },
			func(a Appended) { live = append(live, a.Message) },
			func(m []llm.Message) { live = m },
		)
		tr.Append(Appended{Message: llm.Text(llm.RoleUser, "x")})
		tr.Replace([]llm.Message{llm.Text(llm.RoleUser, "new view")})
		assert.Equal(t, "new view", tr.Messages()[0].Text())
	})

	t.Run("fold_needs_a_replacer", func(t *testing.T) {
		// a host that cannot install a view gets a typed error naming it, not a
		// fold that reports a change nothing received
		msgs := []llm.Message{
			llm.Text(llm.RoleUser, "p"), assistant(), toolResults(), assistant(), toolResults(),
		}
		tr := Adapt(func() []llm.Message { return msgs }, nil)
		did, err := Fold(FoldOptions{Keep: 1,
			Summarizer: func(context.Context, []llm.Message) (string, error) { return "S", nil },
		})(t.Context(), tr, OccasionStep)
		assert.False(t, did)

		var nre *NoReplaceError
		require.ErrorAs(t, err, &nre)
		assert.Contains(t, nre.Error(), "loop.adapted")
		assert.Len(t, msgs, 5) // nothing was folded
	})

	t.Run("fold_uses_the_replacer", func(t *testing.T) {
		msgs := []llm.Message{
			llm.Text(llm.RoleUser, "p"), assistant(), toolResults(), assistant(), toolResults(),
		}
		tr := AdaptReplacer(func() []llm.Message { return msgs }, nil,
			func(m []llm.Message) { msgs = m })
		did, err := Fold(FoldOptions{Keep: 1,
			Summarizer: func(context.Context, []llm.Message) (string, error) { return "S", nil },
		})(t.Context(), tr, OccasionStep)
		require.NoError(t, err)
		assert.True(t, did)
		assert.Len(t, msgs, 3)
	})
}

func TestMemoryConcurrentAppend(t *testing.T) {
	t.Parallel()

	m := NewMemory()
	var wg sync.WaitGroup
	for g := 0; g < 2; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 50; i++ {
				m.Append(Appended{Message: llm.Text(llm.RoleUser, "x")})
			}
		}()
	}
	wg.Wait()

	assert.Len(t, m.Messages(), 100)
}
