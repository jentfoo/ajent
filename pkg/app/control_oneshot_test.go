package app

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jentfoo/ajent/pkg/agent"
)

// stubSteerer records what one-shot submits route into the running turn.
type stubSteerer struct {
	running bool
	accepts bool
	steered []agent.Input
	aborts  int
}

func (s *stubSteerer) Running() bool { return s.running }

func (s *stubSteerer) Steer(in agent.Input) bool {
	if !s.accepts {
		return false
	}
	s.steered = append(s.steered, in)
	return true
}

func (s *stubSteerer) Interrupt() { s.aborts++ }

func TestOneshotSubmitLine(t *testing.T) {
	t.Parallel()

	t.Run("steers running prompt", func(t *testing.T) {
		t.Parallel()
		stub := &stubSteerer{running: true, accepts: true}
		c := &oneshotControl{ag: stub}

		require.NoError(t, c.submitLine("check the logs again", "q1", "controller"))
		require.Len(t, stub.steered, 1)
		assert.Equal(t, "check the logs again", stub.steered[0].Text)
		assert.Equal(t, []string{"q1"}, stub.steered[0].QueueIDs)
		assert.Equal(t, "controller", stub.steered[0].Origin)
	})

	t.Run("refuses command lines", func(t *testing.T) {
		t.Parallel()
		stub := &stubSteerer{running: true, accepts: true}
		c := &oneshotControl{ag: stub}

		require.ErrorIs(t, c.submitLine("/model", "", "controller"), errOneshotPromptOnly)
		assert.Empty(t, stub.steered)
	})

	t.Run("refuses shell lines", func(t *testing.T) {
		t.Parallel()
		stub := &stubSteerer{running: true, accepts: true}
		c := &oneshotControl{ag: stub}

		require.ErrorIs(t, c.submitLine("!ls -la", "", "controller"), errOneshotPromptOnly)
		assert.Empty(t, stub.steered)
	})

	t.Run("refuses when idle", func(t *testing.T) {
		t.Parallel()
		stub := &stubSteerer{running: false, accepts: true}
		c := &oneshotControl{ag: stub}

		require.ErrorIs(t, c.submitLine("another", "", "controller"), errOneshotIdle)
		assert.Empty(t, stub.steered)
	})

	t.Run("refuses when steer races settle", func(t *testing.T) {
		t.Parallel()
		stub := &stubSteerer{running: true, accepts: false}
		c := &oneshotControl{ag: stub}

		require.ErrorIs(t, c.submitLine("another", "", "controller"), errOneshotIdle)
		assert.Empty(t, stub.steered)
	})

	t.Run("refuses before agent wires", func(t *testing.T) {
		t.Parallel()
		c := &oneshotControl{}

		require.ErrorIs(t, c.submitLine("another", "", "controller"), errOneshotIdle)
	})
}

func TestOneshotInterrupt(t *testing.T) {
	t.Parallel()

	t.Run("aborts running turn", func(t *testing.T) {
		t.Parallel()
		stub := &stubSteerer{running: true}
		c := &oneshotControl{ag: stub}

		assert.True(t, c.interrupt())
		assert.Equal(t, 1, stub.aborts)
	})

	t.Run("idle reports nothing", func(t *testing.T) {
		t.Parallel()
		stub := &stubSteerer{}
		c := &oneshotControl{ag: stub}

		assert.False(t, c.interrupt())
		assert.Zero(t, stub.aborts)
	})

	t.Run("refuses before agent wires", func(t *testing.T) {
		t.Parallel()
		c := &oneshotControl{}

		assert.False(t, c.interrupt())
	})
}
