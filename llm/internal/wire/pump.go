package wire

import (
	"context"
	"errors"
	"io"
	"sync"

	"github.com/jentfoo/ajent/llm"
)

// streamPump holds the shared event-pumping state every provider stream uses:
// the Next loop, buffered events, terminal done/error flags and close semantics.
// read decodes one frame into zero or more events, and it is set by the embedding
// stream, which keeps all decode-specific state on itself.
type streamPump struct {
	pending []llm.Event
	done    bool
	err     error
	// ctx backs the closed-or-cancelled triage in terminal
	ctx context.Context
	// onCloseErr reports a body-close failure to the transport log hook, nil
	// where none is wired. Close itself never fails.
	onCloseErr func(llm.HTTPLogEvent)

	mu     sync.Mutex
	closed bool

	body io.ReadCloser // closed by Close
	read func() []llm.Event
}

// newStreamPump returns a pump that reads frames through read and closes body.
func newStreamPump(ctx context.Context, body io.ReadCloser, read func() []llm.Event,
	onCloseErr func(llm.HTTPLogEvent)) *streamPump {
	return &streamPump{ctx: ctx, body: body, read: read, onCloseErr: onCloseErr}
}

// Next returns the next event, or false at end of stream. A close abandons
// anything still buffered.
func (p *streamPump) Next() (llm.Event, bool) {
	for {
		if p.isClosed() {
			return llm.Event{}, false
		} else if len(p.pending) > 0 {
			ev := p.pending[0]
			p.pending = p.pending[1:]
			return ev, true
		} else if p.done {
			return llm.Event{}, false
		}
		p.pending = append(p.pending, p.read()...)
	}
}

// Err returns the failure that ended the stream, or nil after a deliberate close.
func (p *streamPump) Err() error {
	if p.isClosed() {
		return nil
	}
	return p.err
}

// Close stops the stream and unblocks a pending Next. A body-close failure on
// a drained response is noise, so it never surfaces as an error: it is
// reported through the transport log hook when one is wired.
func (p *streamPump) Close() error {
	p.mu.Lock()
	already := p.closed
	p.closed = true
	p.mu.Unlock()
	if already {
		return nil
	}
	if err := p.body.Close(); err != nil && p.onCloseErr != nil {
		p.onCloseErr(llm.HTTPLogEvent{Err: err})
	}
	return nil
}

func (p *streamPump) isClosed() bool {
	p.mu.Lock()
	defer p.mu.Unlock()

	return p.closed
}

// terminal emits the stream's final EventDone, or nil when already finished.
// A non-EOF cause becomes its error with StopError. An EOF without sawTerminal
// reports ErrStreamTruncated unless the caller closed or cancelled. infer
// resolves the stop reason and never returns StopUnknown; stopRaw is the
// provider's own stop spelling for logs, empty when none arrived.
func (p *streamPump) terminal(cause error, sawTerminal bool,
	infer func() llm.StopReason, stopRaw string, usage llm.Usage) []llm.Event {
	if p.done {
		return nil
	}
	p.done = true

	stop := infer()
	var streamErr error
	switch {
	case cause != nil && !errors.Is(cause, io.EOF):
		streamErr = cause
		stop = llm.StopError
		p.err = cause
	case !sawTerminal:
		// EOF without a terminal frame is truncation unless closed or cancelled
		if !p.isClosed() && p.ctx.Err() == nil {
			streamErr = llm.ErrStreamTruncated
			stop = llm.StopError
			p.err = streamErr
		}
	}
	return []llm.Event{{Type: llm.EventDone, StopReason: stop, StopRaw: stopRaw, Usage: usage, Err: streamErr}}
}
