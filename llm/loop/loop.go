package loop

import (
	"context"
	"slices"
	"sync"

	"github.com/jentfoo/ajent/llm"
)

// Transcript is the history the kernel drives. Messages feeds each step's
// request and Append receives what the turn produces, so whatever the host does
// at a step boundary shapes the next request with no notification. The kernel
// never rewrites history: replacement is the Replacer capability a host adds
// when its store can install a whole new view.
type Transcript interface {
	// Messages returns exactly what the next model call should send, the system
	// block excluded. The slice is a snapshot stable for the step: the kernel
	// reads it, never mutates or retains it past the step. A host serving
	// across goroutines returns a copy, since a concurrent append must not
	// write into the caller's backing array.
	Messages() []llm.Message

	// Append lands one kernel-produced message at the tail. Called only from the
	// step's goroutine: the assistant reply before any tool runs, then the user
	// turn carrying its tool results.
	Append(Appended)
}

// Replacer is the replace capability a Transcript may carry: Fold needs it to
// install a folded view, the kernel itself never does. Hosts implement it one
// of three ways: rebuild the store's projection from the given view, assign it
// outright (Memory), or no-op when the host's Compact hook already mutated the
// view Messages returns. That last form is correct only there, since Fold
// reports the change through its return value alone and has nothing else to
// tell the host a fold landed.
type Replacer interface {
	Transcript

	// Replace installs a whole new live view. The contract is "Messages
	// reflects this going forward", not that any storage was destroyed: an
	// append-backed implementation satisfies it by rebuilding its projection.
	Replace([]llm.Message)
}

// Appended is one kernel-produced message and what the provider billed for it.
// Usage is non-zero on assistant replies only.
type Appended struct {
	Message llm.Message
	Usage   llm.Usage
}

// Memory is a mutex-guarded slice-backed Transcript for hosts whose store is a
// message list. It is also a Replacer. Usage is accepted and ignored.
type Memory struct {
	mu   sync.Mutex
	msgs []llm.Message
}

// NewMemory returns a Memory holding a copy of initial, so a later append on
// either side cannot write into the caller's spare capacity.
func NewMemory(initial ...llm.Message) *Memory {
	return &Memory{msgs: slices.Clone(initial)}
}

// Messages returns a snapshot of the stored messages.
func (m *Memory) Messages() []llm.Message {
	m.mu.Lock()
	defer m.mu.Unlock()

	return slices.Clone(m.msgs)
}

// Append lands one message at the tail.
func (m *Memory) Append(a Appended) {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.msgs = append(m.msgs, a.Message)
}

// Replace installs a copy of msgs as the live view.
func (m *Memory) Replace(msgs []llm.Message) {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.msgs = slices.Clone(msgs)
}

// adapted is the Transcript Adapt builds from two closures.
type adapted struct {
	messages func() []llm.Message
	add      func(Appended)
}

// Adapt builds a Transcript from two closures, for a store that already has
// the operations under other names. A nil closure is a no-op. A host whose
// store can also install a whole new view implements Replacer directly, or
// through AdaptReplacer.
func Adapt(messages func() []llm.Message, add func(Appended)) Transcript {
	return adapted{messages: messages, add: add}
}

func (a adapted) Messages() []llm.Message {
	if a.messages == nil {
		return nil
	}
	return a.messages()
}

func (a adapted) Append(v Appended) {
	if a.add != nil {
		a.add(v)
	}
}

// adaptedReplacer is the Replacer AdaptReplacer builds from three closures.
type adaptedReplacer struct {
	adapted
	replace func([]llm.Message)
}

// AdaptReplacer builds a Replacer from three closures. A nil replace closure
// no-ops, the form that is correct only when the host's Compact already
// mutated the view Messages returns.
func AdaptReplacer(messages func() []llm.Message, add func(Appended),
	replace func([]llm.Message)) Replacer {
	return adaptedReplacer{adapted{messages: messages, add: add}, replace}
}

func (a adaptedReplacer) Replace(msgs []llm.Message) {
	if a.replace != nil {
		a.replace(msgs)
	}
}

// FixedTools returns a Tools closure that always returns tools.
func FixedTools(tools []Tool) func(context.Context) []Tool {
	return func(context.Context) []Tool { return tools }
}

// FixedProvider returns a Provider closure that always resolves to the same
// provider and model.
func FixedProvider(p llm.Provider, m llm.Model) func(context.Context) (llm.Provider, llm.Model, error) {
	return func(context.Context) (llm.Provider, llm.Model, error) { return p, m, nil }
}
