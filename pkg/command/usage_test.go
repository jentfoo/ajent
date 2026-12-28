package command

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jentfoo/ajent/llm"
	"github.com/jentfoo/ajent/pkg/agent"
	"github.com/jentfoo/ajent/pkg/strutil"
	"github.com/jentfoo/ajent/pkg/tokens"
)

func TestUsageOf(t *testing.T) {
	t.Parallel()

	a := tokens.New(llm.Model{ID: "alpha", Provider: "test"}, 0)
	a.Response("test/alpha", llm.Usage{Input: 1000, Output: 200}, 900, true)
	a.EstimatedTurn("test/alpha")
	child := a.Child()
	child.Response("test/beta", llm.Usage{Input: 300, Output: 50}, 250, true)

	got := UsageOf(a)

	assert.Equal(t, a.Context(), got.Context)
	assert.Equal(t, 2, got.Turns)
	assert.Equal(t, 1, got.EstimatedTurns)
	assert.Equal(t, llm.Usage{Input: 1300, Output: 250}, got.Total)
	assert.Equal(t, llm.Usage{Input: 300, Output: 50}, got.Child)
	assert.Equal(t, map[string]llm.Usage{
		"test/alpha": {Input: 1000, Output: 200},
		"test/beta":  {Input: 300, Output: 50},
	}, got.ByModel)

	// the per-model map is a copy: a snapshot holder cannot reach the ledger
	got.ByModel["test/alpha"] = llm.Usage{}
	assert.Equal(t, llm.Usage{Input: 1000, Output: 200}, a.ByModel()["test/alpha"])
}

func TestUsageCommand(t *testing.T) {
	t.Parallel()

	// child spend is shown when work was delegated
	t.Run("shows_child_spend_when_delegated", func(t *testing.T) {
		c := newFakeConsole(t)
		a := tokens.New(llm.Model{ID: "alpha", Provider: "test"}, 0)
		c.state.Tokens = a

		// parent spends, then a child rolls its own spend up separately
		a.Response("test/alpha", llm.Usage{Input: 1000, Output: 200}, 900, true)
		child := a.Child()
		child.Response("test/alpha", llm.Usage{Input: 300, Output: 50}, 250, true)

		err := usageCommand(t.Context(), "", c)
		require.NoError(t, err)

		out := strings.Join(c.prints, "\n")
		ct := a.ChildTotal() // the delegated subset is exactly what /usage shows
		assert.Contains(t, out, "of which sub-agents:")
		assert.Contains(t, out, strutil.FormatTokens(ct.Input)+" in / "+strutil.FormatTokens(ct.Output)+" out")
	})

	// the child row is omitted when nothing was delegated
	t.Run("omits_child_row_without_delegation", func(t *testing.T) {
		c := newFakeConsole(t)
		a := tokens.New(llm.Model{ID: "alpha", Provider: "test"}, 0)
		a.Response("test/alpha", llm.Usage{Input: 1000, Output: 200}, 900, true)
		c.state.Tokens = a

		err := usageCommand(t.Context(), "", c)
		require.NoError(t, err)

		out := strings.Join(c.prints, "\n")
		assert.NotContains(t, out, "of which sub-agents:")
	})

	// the session ledger is printed
	t.Run("prints_session_ledger", func(t *testing.T) {
		c := newFakeConsole(t)
		r := NewRegistry()
		c.commands = r
		RegisterBuiltins(r, c)

		// give the fake state a ledger with one reported turn so /usage has data
		st := &agent.State{
			Model:     llm.Model{ID: "alpha", Provider: "test"},
			Reasoning: llm.ReasoningConfig{},
			Tokens:    tokens.New(llm.Model{ID: "alpha", Provider: "test"}, 0),
		}
		tok := tokens.New(st.Model, 0)
		const key = "test/alpha"
		tok.Response(key, llm.Usage{Input: 1000, Output: 200}, 900, true)
		st.Tokens = tok
		c.state = st

		cmd, ok := r.Get("usage")
		require.True(t, ok)
		require.NoError(t, cmd.Handler(t.Context(), "", c))

		require.Len(t, c.prints, 1)
		assert.Contains(t, c.prints[0], "# Usage")
		assert.Contains(t, c.prints[0], "input")
		assert.Contains(t, c.prints[0], "output")
	})

	// the model's declared window wins over the ledger's own
	t.Run("prefers_declared_window", func(t *testing.T) {
		c := newFakeConsole(t)
		c.state.Tokens = tokens.New(llm.Model{ID: "alpha", Provider: "test"}, 0) // no window
		c.state.Model = llm.Model{ID: "alpha", Provider: "test", ContextWindow: 200000}

		err := usageCommand(t.Context(), "", c)
		require.NoError(t, err)

		require.Len(t, c.prints, 1)
		assert.Contains(t, c.prints[0], "/ 200k")
	})

	// a fused delimiter row stops GFM parsing the block as a table at all
	t.Run("table_rows_stay_on_own_lines", func(t *testing.T) {
		c := newFakeConsole(t)
		a := tokens.New(llm.Model{ID: "alpha", Provider: "test"}, 0)

		// two model keys fill the by-model table, a child spends, one turn estimates
		a.Response("test/alpha", llm.Usage{Input: 1000, Output: 200}, 900, true)
		child := a.Child()
		child.Response("test/beta", llm.Usage{Input: 300, Output: 50}, 250, true)
		a.EstimatedTurn("test/alpha")
		c.state.Tokens = a

		err := usageCommand(t.Context(), "", c)
		require.NoError(t, err)

		require.Len(t, c.prints, 1)
		lines := strings.Split(strings.TrimSuffix(c.prints[0], "\n"), "\n")
		assert.Contains(t, lines, "| turns | input | output |")
		assert.Contains(t, lines, "|------:|------:|-------:|")
		total := a.Total()
		want := fmt.Sprintf("| %d | %s | %s |", a.TurnsCount(),
			strutil.FormatTokens(total.Input), strutil.FormatTokens(total.Output))
		assert.Contains(t, lines, want)
		assert.Contains(t, lines, "|-------|------:|-------:|")
		assert.Contains(t, lines, "| test/alpha | 1k | 200 |")
		assert.Contains(t, lines, "| test/beta | 300 | 50 |")
	})
}
