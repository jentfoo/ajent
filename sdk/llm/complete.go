package llm

import "context"

// Completion is one blocking model call's outcome.
type Completion struct {
	Message Message    // the accumulated assistant message
	Usage   Usage      // what the provider reported, including on failure
	Stop    StopReason // EndTurn, MaxTokens, Incomplete, ...
	Meta    StreamMeta // model id and request id the response carried
}

// Complete streams req to its end and returns the accumulated assistant
// message. On a transport, stream or context error the Message is zero, Usage
// carries what was billed, and the error is returned. Stop reports why the
// model stopped; a MaxTokens stop is not an error. Builders call Prepare
// themselves, so Complete does not.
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
		return Completion{Usage: acc.Usage()}, err // deliberate close leaves st.Err nil, never return partial text
	}
	if err := st.Err(); err != nil {
		return Completion{Usage: acc.Usage()}, err
	}
	if err := acc.Err(); err != nil {
		return Completion{Usage: acc.Usage()}, err
	}
	return Completion{
		Message: acc.Message(),
		Usage:   acc.Usage(),
		Stop:    acc.StopReason(),
		Meta:    acc.Meta(),
	}, nil
}
