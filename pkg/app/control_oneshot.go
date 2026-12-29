package app

import (
	"context"
	"errors"

	"github.com/jentfoo/ajent/pkg/agent"
	"github.com/jentfoo/ajent/pkg/command"
)

// errOneshotPromptOnly refuses controller lines with no headless surface.
var errOneshotPromptOnly = errors.New("one-shot accepts prompts only: /commands and shell lines have no surface here")

// errOneshotIdle refuses steering once the run's turn has drained.
var errOneshotIdle = errors.New("no turn is running; a one-shot exits after its single prompt")

// turnSteerer is the running-turn surface the controller verbs act on:
// submit steers, interrupt aborts. Satisfied by *agent.Agent.
type turnSteerer interface {
	Running() bool
	Steer(agent.Input) bool
	Interrupt()
}

// oneshotControl is a one-shot run's control socket: observers watch the turn,
// submit steers it and interrupt aborts it, while every other seat verb refuses.
// A nil receiver means no socket serves, so wireAgent, start and close are
// nil-safe.
type oneshotControl struct {
	srv *controlServer
	ag  turnSteerer // wired once the run's agent exists, before start()
}

// startOneshotControl binds the socket when enabled and returns nil when none
// serves: the key is off, no session is recorded or the bind failed. Each
// refusal notifies and the turn runs regardless. lane is the state lane the
// compaction transaction shares with the server's Close quiesce.
func startOneshotControl(ctx context.Context, enabled bool, rec *sessRec,
	deps hubDeps, lane *stateLane, notify func(string, agent.Level)) *oneshotControl {
	if !enabled {
		return nil
	}
	if rec == nil {
		notify("control: one-shot serving needs a recorded session", agent.LevelWarn)
		return nil
	}
	hub := newSessionHub(deps)
	hub.bindSession(rec)
	hub.setIdle(false) // no prompt ever rests in a one-shot
	srv, warns, err := startControl(ctx, hub, deps.dialogs, rec, controlModes{oneshot: true}, lane)
	for _, w := range warns {
		notify("control: "+w, agent.LevelWarn)
	}
	if err != nil {
		notify("control: "+err.Error(), agent.LevelWarn)
		return nil
	}
	c := &oneshotControl{srv: srv}
	hub.setSubmitLine(c.submitLine) // live before dispatch starts, like every hub seam
	hub.setTurnAbort(c.interrupt)
	return c
}

// wireAgent attaches the run's agent once it exists; earlier submits refuse.
func (c *oneshotControl) wireAgent(ag turnSteerer) {
	if c != nil {
		c.ag = ag
	}
}

// submitLine routes one controller line into the running turn: a plain prompt
// steers, anything else refuses. The run still exits when the drained turn ends,
// so steering is only ever additive work inside its lifetime.
func (c *oneshotControl) submitLine(line, queueID, origin string) error {
	parsed := command.ParseLine(line)
	if parsed.Kind != command.KindPrompt {
		return errOneshotPromptOnly
	}
	in := agent.Input{Text: parsed.Rest, Origin: origin}
	if queueID != "" {
		in.QueueIDs = []string{queueID}
	}
	if c.ag == nil || !c.ag.Running() || !c.ag.Steer(in) {
		return errOneshotIdle
	}
	return nil
}

// interrupt aborts the running turn, reporting whether one ran. The run
// exits once the aborted turn drains, so this is a one-shot's stop.
func (c *oneshotControl) interrupt() bool {
	if c.ag == nil || !c.ag.Running() {
		return false
	}
	c.ag.Interrupt()
	return true
}

// sink returns the hub observer turn events fan out through, placed after the
// recorder so an entry is recorded before its event reaches observers.
func (c *oneshotControl) sink() agent.Sink {
	return c.srv.hub.sink()
}

// start begins serving connections once the run's wiring is complete.
func (c *oneshotControl) start() {
	if c != nil {
		c.srv.start()
	}
}

// close announces session.exit to every observer, then unlinks the socket.
func (c *oneshotControl) close() {
	if c != nil {
		c.srv.Close("")
	}
}
