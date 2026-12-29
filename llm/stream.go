package llm

import (
	"cmp"
	"context"
	"encoding/json"
	"slices"
	"strings"
	"sync"
)

// Stream is a single model response, pulled one event at a time.
//
// Next blocks until the next event. It returns false at end of stream, after
// which Err reports any failure. Close is safe to call from another goroutine
// and unblocks a blocked Next. A deliberate Close leaves Err nil. Close is
// idempotent: a drainer that pairs `CloseOnDone` with its own deferred Close,
// `llm/loop` included, reaches it twice, so a wrapper releasing a resource on
// Close must guard it.
//
// The error return keeps the io.Closer shape for wrappers that depend on it;
// every implementation in this module returns nil, because a body-close
// failure on a drained response is noise. A wrapper that releases its own
// resources on Close should return nil too, so a harness trusting this
// contract never has to guess.
//
// A Stream is single-goroutine: Next and Err belong to the draining goroutine,
// and Close is the only method safe from another.
type Stream interface {
	Next() (Event, bool)
	Err() error
	Close() error
}

// CloseOnDone closes s as soon as ctx finishes, so a blocked Next unblocks and
// buffered events are abandoned rather than drained. The returned stop function
// ends the watch, so call it once the stream is drained or deliberately closed.
func CloseOnDone(ctx context.Context, s Stream) (stop func()) {
	var once sync.Once
	done := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			_ = s.Close()
		case <-done:
		}
	}()
	return func() { once.Do(func() { close(done) }) }
}

// Accumulator rebuilds the assistant message from a stream's events, so a
// caller can forward deltas to the UI in the same loop it assembles them.
type Accumulator struct {
	blocks   BlockList
	order    []int // event index of blocks[i], so content assembles in stream order
	partial  map[int]*partialBlock
	pos      map[int]int // output index -> position in blocks, for re-emitted end events
	usage    Usage
	stop     StopReason
	stopRaw  string
	meta     StreamMeta
	err      error
	callErrs []callErrEntry
}

// callErrEntry pairs a failed call with its stream index, so CallErrors can
// report in call order, the same order the assembled message uses.
type callErrEntry struct {
	index int
	ce    CallError
}

// partialBlock buffers deltas in case the stream ends before its end event.
// Pointer-stored so the builder's no-copy rule holds.
type partialBlock struct {
	typ   BlockType
	text  strings.Builder
	id    string
	name  string
	index int
	done  bool
}

// Add folds one event into the assembled message.
func (a *Accumulator) Add(ev Event) {
	switch ev.Type {
	case EventMessageStart:
		if ev.Meta != nil {
			a.meta = *ev.Meta
		}
	case EventThinkingStart:
		a.open(ev.Index, BlockThinking, "", "")
	case EventTextStart:
		a.open(ev.Index, BlockText, "", "")
	case EventToolCallStart:
		a.open(ev.Index, BlockToolCall, ev.ToolCallID, ev.ToolName)
	case EventThinkingDelta, EventTextDelta, EventToolCallDelta:
		if p := a.partial[ev.Index]; p != nil {
			p.text.WriteString(ev.Text)
		}
	case EventThinkingEnd, EventTextEnd:
		a.close(ev)
	case EventToolCallEnd:
		a.close(ev) // the block lands even when its arguments failed
		a.recordCallErr(ev)
	case EventUsage:
		a.usage = ev.Usage // last wins
	case EventDone:
		a.stop = ev.StopReason
		a.stopRaw = ev.StopRaw
		if ev.Err != nil {
			a.err = ev.Err
		}
	}
}

// open records the start of a content block.
func (a *Accumulator) open(index int, typ BlockType, id, name string) {
	if a.partial == nil {
		a.partial = make(map[int]*partialBlock)
	}
	a.partial[index] = &partialBlock{typ: typ, id: id, name: name, index: index}
}

// close appends the completed block, preferring the one the event carries. A
// re-emitted end for an index that already closed replaces its prior position.
func (a *Accumulator) close(ev Event) {
	p := a.partial[ev.Index]
	if p != nil {
		p.done = true
	}
	var block Block
	switch {
	case ev.Block != nil:
		block = ev.Block
	case p != nil:
		block = p.build()
	default:
		return // no content to close
	}
	if pos, ok := a.pos[ev.Index]; ok && pos < len(a.blocks) {
		a.blocks[pos] = block // re-emitted end replaces the prior block for this index
		return
	}
	a.blocks = append(a.blocks, block)
	a.order = append(a.order, ev.Index) // kept beside blocks so Message can sort by it
	if a.pos == nil {
		a.pos = make(map[int]int)
	}
	a.pos[ev.Index] = len(a.blocks) - 1 // record so a later end replaces it
}

// recordCallErr tracks one call's current end state, replacing an earlier
// entry for the same stream index as the block it mirrors does. A clean
// re-emission clears a stale failure.
func (a *Accumulator) recordCallErr(ev Event) {
	for i, prev := range a.callErrs {
		if prev.index != ev.Index {
			continue
		}
		if ev.Err == nil {
			a.callErrs = slices.Delete(a.callErrs, i, i+1)
			return
		}
		a.callErrs[i] = callErrEntry{index: ev.Index,
			ce: CallError{CallID: ev.ToolCallID, Name: ev.ToolName, Err: ev.Err}}
		return
	}
	if ev.Err != nil {
		a.callErrs = append(a.callErrs, callErrEntry{index: ev.Index,
			ce: CallError{CallID: ev.ToolCallID, Name: ev.ToolName, Err: ev.Err}})
	}
}

// build reconstructs a block from buffered deltas, for a stream that ended
// before its end event arrived.
func (p *partialBlock) build() Block {
	text := p.text.String()
	switch p.typ {
	case BlockThinking:
		return ThinkingBlock{Text: text}
	case BlockToolCall:
		input := json.RawMessage(text)
		if !json.Valid(input) {
			input = json.RawMessage("{}")
		}
		return ToolCallBlock{ID: p.id, Name: p.name, Input: input}
	default:
		return TextBlock{Text: text}
	}
}

// Message returns the assembled assistant message, including any block whose
// end event never arrived. Stop carries the stream's terminal reason, so a
// caller that appends the message to history gets the same drop-on-error
// behavior on the next Prepare pass. Content is in stream order (by event
// index), not end-event arrival order: parallel tool calls can finish streaming
// out of order, and callers pairing results or reserving ordered identity read
// this list as the order the model emitted the calls in.
func (a *Accumulator) Message() Message {
	if a.settled() {
		return Message{Role: RoleAssistant, Content: a.blocks, Stop: a.stop, Effort: a.meta.Effort}
	}
	items := a.assemble()
	content := make(BlockList, len(items))
	for i, it := range items {
		content[i] = it.block
	}
	return Message{Role: RoleAssistant, Content: content, Stop: a.stop, Effort: a.meta.Effort}
}

// MessageFor returns Message with Origin stamped from m, so a fresh response
// can be appended to history without a separate StampOrigin call. A zero m.ID
// leaves Origin nil.
func (a *Accumulator) MessageFor(m Model) Message {
	msg := a.Message()
	if m.ID != "" {
		msg.Origin = &Origin{Provider: m.Provider, Dialect: m.Caps.Dialect, Model: m.ID}
	}
	return msg
}

// indexedBlock pairs a block with its event index for stream-order assembly.
type indexedBlock struct {
	index int
	block Block
}

// settled reports whether the blocks need no assembling: none pending, all in
// stream order.
func (a *Accumulator) settled() bool {
	return len(a.pendingIndexes()) == 0 && slices.IsSorted(a.order)
}

// assemble returns every block beside its event index in stream order, the
// ones whose end never arrived included.
func (a *Accumulator) assemble() []indexedBlock {
	items := make([]indexedBlock, 0, len(a.blocks)+len(a.partial))
	for i, blk := range a.blocks {
		items = append(items, indexedBlock{index: a.order[i], block: blk})
	}
	for _, i := range a.pendingIndexes() { // never-closed blocks join their stream position
		items = append(items, indexedBlock{index: i, block: a.partial[i].build()})
	}
	slices.SortStableFunc(items, func(x, y indexedBlock) int { return cmp.Compare(x.index, y.index) })
	return items
}

// pendingIndexes returns the indexes of blocks opened but never closed, in index order.
func (a *Accumulator) pendingIndexes() []int {
	out := make([]int, 0, len(a.partial))
	for i, p := range a.partial {
		if !p.done {
			out = append(out, i)
		}
	}
	slices.Sort(out)
	return out
}

// Usage returns the last usage the provider reported.
func (a *Accumulator) Usage() Usage { return a.usage }

// StopReason returns why the response ended.
func (a *Accumulator) StopReason() StopReason { return a.stop }

// StopRaw returns the provider's own stop string, empty when none arrived.
func (a *Accumulator) StopRaw() string { return a.stopRaw }

// CallErrors returns the calls that failed, in call order. Empty when every
// call parsed. Each carries its Ordinal among Message.ToolCalls().
func (a *Accumulator) CallErrors() []CallError {
	if len(a.callErrs) == 0 {
		return nil
	}
	entries := slices.Clone(a.callErrs)
	slices.SortStableFunc(entries, func(x, y callErrEntry) int { return cmp.Compare(x.index, y.index) })
	items := a.assemble()
	out := make([]CallError, len(entries))
	for i, e := range entries {
		e.ce.Ordinal = callOrdinal(items, e.index)
		out[i] = e.ce
	}
	return out
}

// callOrdinal returns the position of the stream index's block among the tool
// calls in items, -1 when the block is not one or is absent.
func callOrdinal(items []indexedBlock, index int) int {
	ordinal := 0
	for _, it := range items {
		_, isCall := it.block.(ToolCallBlock)
		if it.index == index {
			if isCall {
				return ordinal
			}
			return -1
		}
		if isCall {
			ordinal++
		}
	}
	return -1
}

// Meta returns what the provider reported before any content.
func (a *Accumulator) Meta() StreamMeta { return a.meta }

// Err returns the failure that ended the stream: the error carried on
// EventDone, or ErrStopError when the provider sent stop reason error without
// one. A deliberate Close leaves it nil.
func (a *Accumulator) Err() error {
	if a.err != nil {
		return a.err
	}
	if a.stop == StopError {
		return ErrStopError
	}
	return nil
}

// SliceStream is a Stream over a fixed event slice, for tests and fakes. The loop
// drains it on one goroutine while an interrupt watcher may close it on another,
// so Next and Close share a lock.
type SliceStream struct {
	Events []Event
	Error  error

	mu     sync.Mutex
	pos    int
	closed bool
}

// Next returns the next event, or false once the slice is drained or closed.
func (s *SliceStream) Next() (Event, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.closed || s.pos >= len(s.Events) {
		return Event{}, false
	}
	ev := s.Events[s.pos]
	s.pos++
	return ev, true
}

// Err returns the failure that ended the stream, or nil after a deliberate close.
func (s *SliceStream) Err() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.closed {
		return nil
	}
	return s.Error
}

// Close stops the stream. Safe to call more than once or while Next runs.
func (s *SliceStream) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.closed = true
	return nil
}
