package app

import (
	"context"
	"strings"
	"sync"

	"github.com/go-analyze/bulk"

	"github.com/jentfoo/ajent/llm"
	"github.com/jentfoo/ajent/llm/registry"
	"github.com/jentfoo/ajent/pkg/agent"
	"github.com/jentfoo/ajent/pkg/command"
	"github.com/jentfoo/ajent/pkg/plan"
	"github.com/jentfoo/ajent/pkg/session"
	"github.com/jentfoo/ajent/pkg/tools"
	"github.com/jentfoo/ajent/pkg/tui"
)

// planHooks are the workflow seams the pump and drain loop consult. A zero
// value disables them, leaving dispatch exactly as it is with no workflow running.
type planHooks struct {
	// beforePrompt decides a submitted input before it starts a turn: taken runs
	// the returned input, recovered means the workflow already returned the text
	// so the pump drops it, passed leaves it to the host. It runs on the pump
	// goroutine with the agent idle, so it may switch branches.
	beforePrompt func(context.Context, agent.Input) (agent.Input, plan.PromptVerdict)
	// advance runs at every turn boundary on the drain goroutine, errored turns
	// included. A returned input continues the same drain loop as the next turn.
	advance func(context.Context) (agent.Input, bool)
	// parked reports whether the workflow waits at a user gate: no turn may run
	// until a captured submission clears it, queued steering included.
	parked func() bool
}

// atGate reports whether the workflow holds the next turn behind its user gate;
// without hooks nothing parks.
func (h planHooks) atGate() bool { return h.parked != nil && h.parked() }

// turnRecorder keeps the last turn's result so a turn-boundary hook can tell a clean stop from an
// abort or a provider error. Prompt only returns an error, and an aborted turn is not one.
type turnRecorder struct {
	agent.NopSink

	mu     sync.Mutex
	result agent.TurnResult
}

func (t *turnRecorder) TurnEnd(r agent.TurnResult) {
	t.mu.Lock()
	defer t.mu.Unlock()

	t.result = r
}

func (t *turnRecorder) last() agent.TurnResult {
	t.mu.Lock()
	defer t.mu.Unlock()

	return t.result
}

// planDeps is what the plan Host is assembled from, gathered so driver's wiring
// block stays one call.
type planDeps struct {
	rec      *sessRec
	ag       *agent.Agent
	reg      *registry.Registry
	st       *agent.State
	ui       *hubUI
	console  *uiConsole
	toolsReg *tools.Registry
	q        *steerQueue
}

// newPlanController builds the workflow controller over the live driver. It
// returns nil when the session or tool registry is missing, since a workflow
// needs a transcript to branch and a registry to scope.
func newPlanController(d planDeps) *plan.Controller {
	if d.rec == nil || d.toolsReg == nil {
		return nil
	}
	return plan.New(plan.Host{
		PickModel: func(ctx context.Context, title string) (llm.Model, bool) {
			if !d.ui.Interactive() {
				// serve mode has no terminal to pick with; the embedded UI is nil
				return llm.Model{}, false
			}
			if d.ui.Mode() == tui.ModePlain {
				return llm.Model{}, false
			}
			m, err := command.PickModel(ctx, d.console, title, d.st.Model.Key(),
				tui.PickOptions{Silent: true})
			return m, err == nil
		},
		ActiveModel: func() llm.Model { return d.st.Model },
		Running:     d.ag.Running,
		Abort: func() {
			d.q.abort() // queued prompts return to the editor rather than the next phase
			d.ag.Interrupt()
		},

		ToolNames: d.toolsReg.Names,
		// the planner may delegate read-only research to the enabled sub-agent tools
		PlannerTools: func() []string {
			all := bulk.SliceToSet(d.toolsReg.AllNames(tools.SourceBuiltin))
			return bulk.SliceFilterInPlace(func(n string) bool { _, ok := all[n]; return ok },
				[]string{subAgentToolStart, subAgentToolPoll, subAgentToolList})
		},
		SetTools: func(names []string) {
			// a phase scope narrows deliberately, which /tools refuses to do after the
			// first prompt, but it is user-initiated and restored on every exit path.
			d.toolsReg.SetEnabled(names)
			d.console.ToolsChanged()
		},
		AddTools: func(ts []agent.Tool) {
			for _, t := range ts {
				d.toolsReg.RegisterFrom(plan.Source, t, true)
			}
			d.toolsReg.RegisterGroup(tools.ToolGroup{
				Name:   "plan",
				Source: plan.Source,
				Tools: []string{plan.DevImplementTool, plan.DevReviewTool,
					plan.DevReviseTool, plan.DevCompleteTool},
			})
			// control calls change nothing on disk, so they never need approval
			d.toolsReg.MarkReadOnly([]string{plan.DevImplementTool, plan.DevReviewTool,
				plan.DevReviseTool, plan.DevCompleteTool})
		},
		DropTools: func() { d.toolsReg.Unregister(plan.Source) },

		Fork: func(head string, m llm.Model) error { return d.rec.forkTo(d.ui, d.ag, d.reg, head, m) },
		Head: d.rec.w.Head,

		Persist: func(v any) error { return d.rec.rec.Custom(plan.CustomType, v) },
		Restore: func(v any) bool {
			branch, ok := resumedBranch(d.rec.w)
			if !ok {
				return false
			}
			return session.LatestCustom(branch, plan.CustomType, v)
		},
		Landed: func() bool {
			branch, ok := resumedBranch(d.rec.w)
			if !ok {
				return true // unreadable: leave the phase as persisted
			}
			return session.CustomLanded(branch, plan.CustomType)
		},
		ResolveModel: func(key string) (llm.Model, bool) {
			m, err := d.reg.Resolve(key)
			if err != nil {
				return llm.Model{}, false
			}
			// bare model: the compaction point resolves where it enters state and
			// its ledger rebases (forkTo), never here
			return m, true
		},

		Messages: func() []llm.Message { return d.st.Messages },

		SetInput: d.ui.SetInput,
		Ask: func(ctx context.Context, q string, opts []string) (int, error) {
			return d.ui.dialogs.Select(ctx, q, tuiOptions(opts))
		},
		Notify: func(msg string, level agent.Level) { d.ui.Notify("plan: "+msg, tui.Level(level)) },
		Status: func(text, short string) {
			d.ui.SetStatusSegment(segment(segPlan, text, short))
		},
		Git: plan.GitState,
	})
}

// resumedBranch reads the live transcript's branch at the writer head, the
// one a resume continues. ok is false when the file cannot be read.
func resumedBranch(w *session.Writer) ([]session.Entry, bool) {
	entries, _, err := session.Read(w.Path())
	if err != nil {
		return nil, false
	}
	return session.Branch(entries, resumeHead(w.Head(), entries)), true
}

// planHooksFor adapts the controller onto the pump and drain seams, reading the
// last turn's outcome from turnRec at the boundary.
func planHooksFor(ctl *plan.Controller, turnRec *turnRecorder) planHooks {
	if ctl == nil {
		return planHooks{}
	}
	return planHooks{
		beforePrompt: ctl.BeforePrompt,
		parked:       ctl.Parked,
		advance: func(ctx context.Context) (agent.Input, bool) {
			return ctl.Advance(ctx, turnRec.last())
		},
	}
}

// planCommands are the workflow's slash commands, registered alongside the
// built-ins rather than in place of them.
func planCommands(ctl *plan.Controller) []command.Command {
	if ctl == nil {
		return nil
	}
	return []command.Command{
		{
			Name:        "plan",
			Description: "start a two-model plan, implement and review workflow",
			Args:        "[goal]",
			Handler: func(ctx context.Context, args string, c command.Console) error {
				if msg := ctl.Start(ctx, strings.TrimSpace(args)); msg != "" {
					c.Notify("plan: "+msg, tui.LevelWarn)
				}
				return nil
			},
		},
		{
			Name:        "plan-stop",
			Description: "stop the plan workflow and restore the original model and tools",
			Handler: func(context.Context, string, command.Console) error {
				ctl.Stop()
				return nil
			},
		},
		{
			Name:        "plan-status",
			Description: "show the plan workflow's phase, round and models",
			Handler: func(_ context.Context, _ string, c command.Console) error {
				status := ctl.Status()
				if status == "" {
					status = "no plan workflow is running"
				}
				c.Notify("plan: "+status, tui.LevelInfo)
				return nil
			},
		},
	}
}

// forkTo points the session and agent state at head's branch and applies m as
// its model. An empty head starts a new root, whose first entry is the model
// change so a resumed branch can resolve it. The whole switch runs under the
// state lane, the rewind transaction's rule, so a rewind or dispatch can never
// interleave with it.
func (r *sessRec) forkTo(ui *hubUI, ag *agent.Agent, reg *registry.Registry, head string, m llm.Model) error {
	r.lane.lock()
	defer r.lane.unlock()

	moved := head != r.w.Head() // a fork in place only records the model, nothing to divide
	if err := r.switchState(ui, ag, reg, head, rewindCauseFork, "plan: "); err != nil {
		return err
	}
	// record ahead of the live restore: a moved head keeps its model entry even
	// on a refused restore, trading a stale record for a resolvable root
	r.rec.ModelChange(m, "plan")
	if err := r.restoreForkModel(ui, ag, reg, m); err != nil {
		ui.Notify("plan: model "+m.Key()+" recorded but not applied while a turn runs, "+
			"/model applies it", tui.LevelWarn)
		return err
	}
	if moved && ui.Interactive() {
		// serve mode renders nothing: the embedded terminal is nil there
		ui.Divider() // phase boundaries read as breaks in scrollback
	}
	return nil
}

// askUser adapts the broker onto the ask_user tool's asker. It reports declined
// on Esc, answers in its own words when Chat is set, and holds for a remote
// controller when no local surface can ask.
func askUser(b *interactionBroker) tools.AskFunc {
	return func(ctx context.Context, question string, opts []string) (int, string, bool, error) {
		ans, err := b.Ask(ctx, tui.Question{Text: question, Options: tuiOptions(opts)})
		if err != nil {
			return 0, "", false, err
		} else if ans.Chat { // replied in their own words rather than choosing
			return -1, ans.Text, false, nil
		}
		return ans.Index, ans.Text, ans.Declined, nil
	}
}
