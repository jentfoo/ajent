package app

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jentfoo/ajent/llm"
	llmtokens "github.com/jentfoo/ajent/llm/tokens"
	"github.com/jentfoo/ajent/pkg/agent"
	"github.com/jentfoo/ajent/pkg/command"
	"github.com/jentfoo/ajent/pkg/ctl"
	"github.com/jentfoo/ajent/pkg/refs"
	"github.com/jentfoo/ajent/pkg/tui"
	tuisink "github.com/jentfoo/ajent/pkg/tui/sink"
)

type pumpLine struct {
	kind command.Kind
	rest string
	// origin names a non-editor submitter ("controller"), recorded onto the
	// message entry; empty means the line was typed locally.
	origin string
	// queueID carries a remote submit's pending correlation, stamped onto the
	// prompt so its queue row and committed entry resolve one pending row.
	queueID string
	// blocks are image payloads captured from clipboard tokens in rest, appended
	// to the turn's input after the text.
	blocks []llm.Block
	// input is an already-assembled prompt (the /init survey and its tool pairs)
	// re-entering the pump, and it skips @ expansion and carries rest as a short label.
	input *agent.Input
	// onTurn runs as that input becomes a turn, so the sender can observe the turn
	// its work produced rather than guessing when it lands.
	onTurn func()
	// gen is the state lane's dispatch generation at enqueue; a rewind bumps it,
	// so a line dequeued afterwards was written against a branch that is gone.
	gen uint64
	// wake flushes queued state writes without dispatching, sent at drain exit
	wake bool
}

func submitPrompt(st *agent.State, editSinks []agent.Sink, est int, push func()) {
	if len(editSinks) == 0 {
		return
	}
	st.Tokens.SetSubmit(est)
	push()
}

// startedFlag holds one yes/no fact the pump flips and other goroutines read.
type startedFlag struct {
	v atomic.Bool
}

func (s *startedFlag) mark()        { s.v.Store(true) }
func (s *startedFlag) marked() bool { return s.v.Load() }

// startState pairs the run's two dispatch facts. committed says the tool block
// counts toward the base estimate: true from startup on a resumed branch with
// history, since that branch already sent one. dispatched says this run itself
// sent a prompt, which is what ends free /tools selection. A dispatch sets both,
// so the two differ only on a resume before its first prompt.
type startState struct {
	committed  startedFlag
	dispatched startedFlag
}

func newStartState(committed bool) *startState {
	s := &startState{}
	s.committed.v.Store(committed)
	return s
}

// runPump serves submitted lines until ctx (appRoot) is canceled. The pump
// channel is never closed, so senders never race a close. lane serializes the
// dispatch decision against branch swaps.
func runPump(ctx context.Context, pump <-chan pumpLine, ag *agent.Agent, console *uiConsole, expander *refs.Expander, recording bool, ui *hubUI, starts *startState, q *steerQueue, lane *stateLane, gate *typingGate, st *agent.State, editSinks []agent.Sink, seedToolsOnce *sync.Once, pushContext func(), hooks planHooks, drain *drainWaiter) {
	// harnesses drive the pump without a terminal's typing gate
	gateTaken := func() {
		if gate != nil {
			gate.taken()
		}
	}
	for {
		select {
		case <-ctx.Done():
			return
		case line, ok := <-pump:
			if !ok {
				return
			}
			console.applyDeferred() // a dispatch or drain exit lands queued writes
			if line.wake {
				continue
			}
			switch line.kind {
			case command.KindCommand:
				name, arg, ok := command.SplitCommand(line.rest)
				if !ok {
					console.Notify("unknown command /"+line.rest, tui.LevelWarn)
					continue
				}
				// MCP servers load eagerly so the pre-first-prompt /tools picker and /mcp
				// list already show them, and LoadOnFirstMessage is idempotent (runs once).
				if console.mcp.m != nil && (name == "tools" || name == "mcp") {
					console.mcp.LoadOnFirstMessage(ctx)
				}
				cmd, ok := console.commands.Get(name)
				if !ok {
					console.Notify("unknown command /"+name, tui.LevelWarn)
					continue
				}
				runCommand(ctx, cmd, arg, console)
			case command.KindPrompt:
				if line.input == nil && strings.TrimSpace(line.rest) == "" && len(line.blocks) == 0 {
					continue
				}
				// a submitted prompt outranks a docs answer mid-stream, so the two never interleave
				console.help.abort() // nil-safe: no embedded docs, nothing in flight
				// connect every MCP server in full, once, so its tools exist before this
				// (the first) turn is assembled, and /tools or /mcp changes made up to now hold
				if console.mcp.m != nil {
					console.mcp.LoadOnFirstMessage(ctx)
				}
				in, echo, pending := promptInput(line, expander, func(n string) {
					console.Notify(n, tui.LevelWarn)
				})
				// an interrupt dropping this input before it lands recovers the
				// submission like a queue abort; a queued run replaces this at join
				// with the batch's rows
				in.Dropped = func() { recoverStoppedDispatch(ui, line, echo) }
				est := submitEstimate(in, pending)
				// the dispatch decision commits under the state lane: a rewind can
				// neither slip between this check and the turn nor land a line the
				// branch it was written against is gone from under
				stale, queued := lane.dispatch(line.gen, func() bool { return q.offer(in, echo, est) })
				if stale {
					stalePrompt(ui, line)
					continue
				}
				if queued {
					gateTaken() // queued: pending() releases the hold, no handoff left to wait for
					continue    // queued as a dimmed row; staged output rides its delivery, not its submit
				}
				// read once: a held submit must consume nothing, and beforePrompt may
				// clear the gate but never sets one
				parked := hooks.atGate()
				// the dispatch arms before any staged wait, so an interrupt during it
				// ends the wait and stops this dispatch instead of starting the prompt
				dctx, cancel := context.WithCancel(ctx)
				armed := q.armDispatch(dctx, cancel)
				if !parked {
					// direct dispatch: delivery is now, so staged shell output flushes
					// ahead of the message, waiting out any in-flight command through
					// the same stager seams the drain's take delivers through
					q.waitReady(dctx)
					if dctx.Err() != nil {
						// interrupt during the wait: the submission recovers like a
						// queue abort, the staged output stays for a later flush
						armed.release()
						q.stopDrain()
						gateTaken()
						recoverStoppedDispatch(ui, line, echo)
						continue
					}
					in.Before = append(q.takeReady(), in.Before...)
					est = submitEstimate(in, pending)
				}
				// only reached with no drain running, so a workflow may branch here
				captured := false
				if hooks.beforePrompt != nil {
					if wrapped, ok := hooks.beforePrompt(ctx, in); ok {
						in = wrapped
						est = submitEstimate(in, pending)
						captured = true
					}
				}
				// parked at a user gate: only the captured submission clears it, so
				// anything else joins the queued rows and delivers once the gate passes
				if !captured && parked {
					armed.release() // held behind the gate, no drain will own this arming
					q.hold(in, echo, est)
					gateTaken()
					continue // held as a dimmed row, the echo lands at delivery
				}
				if echo != "" {
					ui.UserEcho(echo)
				}
				if imgs := tuisink.Images(line.blocks); len(imgs) > 0 {
					ui.UserImages(imgs)
				}
				seedToolsOnce.Do(func() { st.Tokens.SetBase(ag.BaseEstimate(true)); pushContext() })
				submitPrompt(st, editSinks, est, pushContext)
				in.Settled = q.settled // the batch landed: release the submit reserve
				gateTaken()            // the submitted line starts its own turn, no handoff to wait for
				startDrain(ui, recording, ag, q, []agent.Input{in}, starts, hooks, drain, armed)
			}
		}
	}
}

// recoverStoppedDispatch recovers a prompt an interrupt stopped before its
// turn landed, the same recovery a queue abort gives a queued prompt: the
// submitter's pending row resolves, a typed line returns to the editor, and a
// run with no editor drops with a notice. The pump's flush stop and
// Input.Dropped share it.
func recoverStoppedDispatch(ui recoverySurface, line pumpLine, echo string) {
	if line.queueID != "" {
		// only a submitter that sent a correlation holds a pending row to resolve
		ui.QueueDropped("interrupt", []ctl.QueueRow{{ID: line.queueID, Text: echo}})
	}
	if !ui.Interactive() {
		ui.Notify("prompt dropped; the interrupt stopped it before it started", tui.LevelWarn)
		return
	}
	if line.origin != "" {
		// remote text recovers with its submitter through the row above, never
		// into the host draft
		ui.NotifyLocal("controller prompt dropped; the interrupt stopped it before it started", tui.LevelWarn)
		return
	}
	if label := refiledLabel(echo, line.blocks); label != "" {
		ui.PrependInput(label)
	}
}

// runCommand runs one slash handler with panic conversion: a faulting
// handler degrades to an error notice instead of killing the session, the
// same guarantee the agent loop and tool exec already carry.
func runCommand(ctx context.Context, cmd command.Command, arg string, console *uiConsole) {
	defer func() {
		if p := recover(); p != nil {
			if err, ok := p.(error); ok {
				console.Notify(fmt.Sprintf("/%s failed: %v", cmd.Name, err), tui.LevelError)
				return
			}
			console.Notify(fmt.Sprintf("/%s panicked: %v", cmd.Name, p), tui.LevelError)
		}
	}()
	_ = cmd.Handler(ctx, arg, console)
}

func promptInput(line pumpLine, expander *refs.Expander, warn func(string)) (agent.Input, string, int) {
	if line.input != nil {
		in := *line.input
		in.Prepared = true // assembled by its sender, the append seam must not re-expand
		stampQueueID(&in, line.queueID)
		if line.onTurn != nil {
			line.onTurn() // this turn writes, not the one running when the sender finished
		}
		return in, line.rest, 0
	}
	res := expander.Expand(line.rest)
	for _, n := range res.Notices {
		warn(n)
	}
	echo := line.rest // blank stays silent: an image-only turn renders its own row
	if strings.TrimSpace(echo) == "" {
		echo = ""
	}
	in := agent.Input{
		Text:     res.Text,
		Blocks:   line.blocks, // clipboard images ride after the text
		After:    res.Run,
		Prepared: true, // expanded here, the append seam must not re-expand
		Origin:   line.origin,
	}
	stampQueueID(&in, line.queueID)
	return in, echo, res.Est
}

// stampQueueID gives one prompt submission its queue correlation: a remote
// surface's pending id when it sent one, else a fresh row id, so the queued
// row (or directly dispatched turn) and its committed entry resolve by id.
func stampQueueID(in *agent.Input, queueID string) {
	if len(in.QueueIDs) > 0 {
		return // the sender already correlated this input
	}
	if queueID == "" {
		queueID = newQueueID()
	}
	in.QueueIDs = []string{queueID}
}

func submitEstimate(in agent.Input, pending int) int {
	est := llmtokens.EstimateText(in.Text, llmtokens.KindProse) + llmtokens.EstimateBlocks(in.Blocks) + pending
	if len(in.Before) > 0 {
		est += llmtokens.EstimateMessages(agent.BeforeMessages(in.Before))
	}
	return est
}

// recoverySurface is what a prompt that never landed recovers onto: the
// submitting surface's drop seam resolving its pending row, and a local editor
// when one exists. *hubUI satisfies it.
type recoverySurface interface {
	QueueDropped(cause string, rows []ctl.QueueRow)
	Interactive() bool
	PrependInput(text string)
	Notify(msg string, level tui.Level)
	NotifyLocal(msg string, level tui.Level)
}

// stalePrompt recovers one dequeued line a rewind aged out: the submitting
// surface's pending row resolves like any queue exit, locally typed text
// returns to the editor when one exists, and remote text or a serve run drops
// with a notice. Never a silent landing on the branch the prompt was not
// written against.
func stalePrompt(ui recoverySurface, line pumpLine) {
	// only a submitter that sent a correlation holds a pending row to resolve;
	// a typed line was never announced as a row anywhere
	id := line.queueID
	if id == "" && line.input != nil && len(line.input.QueueIDs) > 0 {
		id = line.input.QueueIDs[0]
	}
	if id != "" {
		ui.QueueDropped(rewindCauseRewind, []ctl.QueueRow{{ID: id, Text: line.rest}})
	}
	if !ui.Interactive() {
		ui.Notify("queued prompt dropped; the session rewound while it waited", tui.LevelWarn)
		return
	}
	if line.origin != "" {
		// remote text recovers with its submitter through the row above, never
		// into the host draft
		ui.NotifyLocal("controller prompt dropped; the session rewound while it waited", tui.LevelWarn)
		return
	}
	ui.PrependInput(refiledLabel(line.rest, line.blocks))
	ui.NotifyLocal("prompt returned; the session rewound while it waited", tui.LevelWarn)
}

// drainWaiter tracks the live drain goroutine so shutdown can wait for its
// abort fill before teardown reads the transcript. Only one drain runs at a
// time (offers queue while one drains), so the newest channel covers all.
type drainWaiter struct {
	mu   sync.Mutex
	done chan struct{} // closed at drain exit, nil when none ever ran
	// wake fires at drain exit, so the pump lands queued state writes without
	// waiting for the next submitted line. Set before the first launch
	wake func()
}

// launch runs fn as the drain goroutine, closing its exit channel on return
// and firing wake after fn settles.
func (d *drainWaiter) launch(fn func()) {
	ch := make(chan struct{})
	d.mu.Lock()
	d.done = ch
	wake := d.wake
	d.mu.Unlock()
	go func() {
		defer close(ch)
		fn()
		if wake != nil {
			wake()
		}
	}()
}

// wait blocks until the drain goroutine exits or timeout passes, reporting
// whether the bound was hit. Returns false at once when none ran, so an idle
// exit costs nothing.
func (d *drainWaiter) wait(timeout time.Duration) bool {
	d.mu.Lock()
	ch := d.done
	d.mu.Unlock()
	if ch == nil {
		return false
	}
	t := time.NewTimer(timeout)
	defer t.Stop()
	select {
	case <-ch:
		return false
	case <-t.C:
		return true
	}
}

// startDrain runs inputs as the turn goroutine, its exit observable on drain.
// armed carries the dispatch's arming: the turn runs on the context the
// staged-command wait already used, so an interrupt that reached the wait also
// stops the turn, and one arriving later finds the release still armed.
func startDrain(ui *hubUI, recording bool, ag *agent.Agent, q *steerQueue, inputs []agent.Input, starts *startState, hooks planHooks, drain *drainWaiter, armed armedDispatch) {
	// stamped before idle drops so a stale exit skips rather than races this write
	gen := q.nextGen()
	ui.SetIdle(false)
	starts.dispatched.mark() // record the dispatched prompt, committing the tool block with it
	starts.committed.mark()
	drain.launch(func() {
		defer armed.release() // the context child and the queue's arming drop even when nothing aborted
		for {
			err := ag.PromptBatch(armed.ctx, inputs)
			// a workflow owns the next turn when it says so, errored turns included:
			// its executor-retry rule depends on being reached after a failure.
			if hooks.advance != nil {
				if next, ok := hooks.advance(armed.ctx); ok {
					inputs = []agent.Input{next}
					continue
				}
			}
			// parked at a user gate: queued steering never passed beforePrompt, so
			// delivering it here would run an ungated turn. It holds until the gated
			// submit starts the next one.
			if hooks.atGate() {
				q.stopDrain()
				break
			}
			if err != nil {
				q.stopDrain() // leave items queued as rows, do not hammer a failing provider
				break
			}
			next, ok := q.take(armed.ctx)
			if !ok {
				break
			}
			inputs = next
		}
		if recording {
			q.settleIdle(gen, ui.SetIdle) // skipped once a newer dispatch owns the idle write
		}
	})
}
