package agent

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jentfoo/ajent/llm"
	"github.com/jentfoo/ajent/pkg/tokens"
)

func TestWithState(t *testing.T) {
	t.Parallel()

	t.Run("mutates_live_state", func(t *testing.T) {
		a := New(&State{Model: llm.Model{ID: "test"}, Tokens: tokens.New(llm.Model{ID: "test"}, 0)}, Options{
			Provider: func(llm.Model) (llm.Provider, error) { return nil, nil },
		})
		ok := a.WithState(func(s *State) { s.Messages = []llm.Message{llm.Text(llm.RoleUser, "x")} })
		assert.True(t, ok)
		require.Len(t, a.state.Messages, 1)
	})

	t.Run("refused_while_running", func(t *testing.T) {
		block := make(chan struct{})
		set := &mapSet{tools: map[string]Tool{"bash": &stubTool{name: "bash", result: "ok", block: block}}}
		p := &llm.ScriptedProvider{Turns: []llm.ScriptedTurn{
			{Events: toolCallEvents("c1", "bash")},
			{Events: textOnly("done")},
		}}
		a := New(&State{Model: llm.Model{ID: "test"}, Tokens: tokens.New(llm.Model{ID: "test"}, 0)}, Options{
			Provider: func(llm.Model) (llm.Provider, error) { return p, nil },
			Env:      testEnv,
			Tools:    set,
		})

		errCh := make(chan error, 1)
		go func() { errCh <- a.Prompt(t.Context(), Input{Text: "x"}) }()
		require.Eventually(t, func() bool { return a.Running() }, defaultTimeout, pollInterval)

		assert.False(t, a.WithState(func(*State) {})) // refused mid-turn
		close(block)
		require.NoError(t, <-errCh)

		assert.True(t, a.WithState(func(*State) {})) // accepted once at rest
	})
}
