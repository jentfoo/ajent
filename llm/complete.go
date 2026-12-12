package llm

import (
	"context"
)

// CallError is one tool call whose arguments failed at the stream boundary.
// Err wraps ErrMalformedToolArgs or ErrReusedToolIndex. The block in Message
// keeps the raw bytes the model sent.
type CallError struct {
	CallID string
	Name   string
	Err    error
}

// Completion is one blocking model call's outcome.
type Completion struct {
	Message Message    // the accumulated assistant message
	Usage   Usage      // what the provider reported, including on failure
	Stop    StopReason // EndTurn, MaxTokens, Incomplete, ...
	// StopRaw is the provider's own stop spelling, for logs and unknown reasons.
	StopRaw    string
	Meta       StreamMeta  // model id and request id the response carried
	CallErrors []CallError // tool calls whose arguments failed, in call order
}

// Complete streams req to its end and returns the accumulated assistant
// message. On a transport, stream or context error the Message is zero, Usage
// carries what was billed, and the error is returned. The returned Message
// carries Stop from the stream's terminal reason and Origin from req.Model, so
// appending it to history keeps same-model handling without another stamp.
// Stop reports why the model stopped; a MaxTokens stop is not an error. A
// malformed tool call fails that call, never the turn: the raw block stays in
// Message and CallErrors names it, so a caller that dispatches calls checks
// that field. Builders call Prepare themselves, so Complete does not.
func Complete(ctx context.Context, p Provider, req Request) (Completion, error) {
	st, err := p.Stream(ctx, req)
	if err != nil {
		return Completion{}, err
	}
	defer func() { _ = st.Close() }()
	stop := CloseOnDone(ctx, st)
	defer stop()

	var acc Accumulator
	for ev, ok := st.Next(); ok; ev, ok = st.Next() {
		acc.Add(ev)
		if ctx.Err() != nil {
			return Completion{Usage: acc.Usage()}, ctx.Err() // cancelled: stop consuming the response
		}
	}
	if err := ctx.Err(); err != nil {
		// deliberate close leaves st.Err nil, never partial text
		return Completion{Usage: acc.Usage()}, err
	}
	if err := st.Err(); err != nil {
		return Completion{Usage: acc.Usage()}, err
	}
	if err := acc.Err(); err != nil {
		return Completion{Usage: acc.Usage()}, err
	}
	return Completion{
		Message:    acc.MessageFor(req.Model),
		Usage:      acc.Usage(),
		Stop:       acc.StopReason(),
		StopRaw:    acc.StopRaw(),
		Meta:       acc.Meta(),
		CallErrors: acc.CallErrors(),
	}, nil
}
