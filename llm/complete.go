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
	// Ordinal is the failed call's position among Message.ToolCalls(), as
	// CallErrors sets it, for pairing when CallID is empty or duplicated. -1 when
	// no call block pairs.
	Ordinal int
}

// Completion is one blocking model call's outcome.
type Completion struct {
	Message Message    // the accumulated assistant message
	Usage   Usage      // what the provider reported, including on failure
	Stop    StopReason // EndTurn, MaxTokens, Incomplete, StopAborted on a cancel, ...
	// StopRaw is the provider's own stop spelling, for logs and unknown reasons.
	StopRaw    string
	Meta       StreamMeta  // model id and request id the response carried
	CallErrors []CallError // tool calls whose arguments failed, in call order
}

// Complete streams req to its end and returns the accumulated assistant
// message. On a transport failure before the stream opened the Message is
// zero. A cancelled context or a stream that failed mid-reply keeps the
// partial reply: Message carries what arrived with Stop stamped from the
// stream's terminal reason, StopAborted on a cancel, and Usage carries what
// was billed. The returned Message carries Origin from req.Model, so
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
			// cancelled: stop consuming the response, keep the partial reply
			return completePartial(acc, req, StopAborted), ctx.Err()
		}
	}
	if err := ctx.Err(); err != nil {
		// a deliberate close leaves st.Err nil, so the cancel reports through ctx
		return completePartial(acc, req, StopAborted), err
	}
	if err := st.Err(); err != nil {
		return completePartial(acc, req, acc.StopReason()), err
	}
	if err := acc.Err(); err != nil {
		return completePartial(acc, req, acc.StopReason()), err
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

// completePartial is a failed call's outcome: everything the stream assembled
// with its bill, as the kernel's drain reports a partial reply. stop overrides
// the accumulator's reason, which a mid-stream cancel never delivered.
func completePartial(acc Accumulator, req Request, stop StopReason) Completion {
	msg := acc.MessageFor(req.Model)
	msg.Stop = stop
	return Completion{
		Message: msg, Usage: acc.Usage(), Stop: stop, StopRaw: acc.StopRaw(),
		Meta: acc.Meta(), CallErrors: acc.CallErrors(),
	}
}
