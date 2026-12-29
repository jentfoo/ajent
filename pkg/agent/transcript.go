package agent

import (
	"github.com/jentfoo/ajent/llm"
	"github.com/jentfoo/ajent/llm/loop"
)

// stateTranscript adapts State to loop.Transcript: Messages reads through
// assembly and Append routes through the agent's append pipeline. It is not a
// loop.Replacer: compaction swaps the reduced messages through State directly,
// on the turn goroutine that owns it.
type stateTranscript struct{ a *Agent }

func (a *Agent) transcript() loop.Transcript { return stateTranscript{a} }

func (s stateTranscript) Messages() []llm.Message {
	return assemble(s.a.state, s.a.opts.Transforms)
}

func (s stateTranscript) Append(app loop.Appended) {
	s.a.append(MessageInfo{Message: app.Message, Usage: app.Usage, Stop: app.Message.Stop})
	// a synthetic result (unknown tool, malformed args, interrupt fill, step limit)
	// closes any header OnDispatch committed for a call no Handler ran
	if s.a.dones != nil {
		s.a.dones.closeFor(app.Message)
	}
}
