package wire

import (
	"errors"
	"io"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jentfoo/ajent/llm"
)

// errBody is a body whose Close fails, the noise a drained stream should swallow.
type errBody struct{ io.ReadCloser }

func (errBody) Close() error { return errors.New("close: connection reset") }

func TestStreamPumpClose(t *testing.T) {
	t.Parallel()

	t.Run("never_returns_an_error", func(t *testing.T) {
		p := newStreamPump(t.Context(), errBody{}, func() []llm.Event { return nil }, nil)
		require.NoError(t, p.Close())
		assert.True(t, p.isClosed())
	})

	t.Run("reports_through_the_transport_log", func(t *testing.T) {
		var logged []llm.HTTPLogEvent
		p := newStreamPump(t.Context(), errBody{}, func() []llm.Event { return nil },
			func(ev llm.HTTPLogEvent) { logged = append(logged, ev) })
		require.NoError(t, p.Close())
		require.Len(t, logged, 1)
		assert.ErrorContains(t, logged[0].Err, "connection reset")
	})

	t.Run("second_close_is_a_no_op", func(t *testing.T) {
		var logged []llm.HTTPLogEvent
		p := newStreamPump(t.Context(), errBody{}, func() []llm.Event { return nil },
			func(ev llm.HTTPLogEvent) { logged = append(logged, ev) })
		require.NoError(t, p.Close())
		require.NoError(t, p.Close())
		assert.Len(t, logged, 1) // the body is closed once
	})
}
