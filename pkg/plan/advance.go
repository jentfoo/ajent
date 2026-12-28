package plan

import (
	"context"
	"strconv"
	"strings"

	"github.com/jentfoo/ajent/llm"
	"github.com/jentfoo/ajent/pkg/agent"
	"github.com/jentfoo/ajent/pkg/llmtext"
)

// PromptVerdict is BeforePrompt's decision on one submitted input.
type PromptVerdict int

const (
	// PromptPasses leaves the input to the host: it runs as typed, or a parked gate holds it
	PromptPasses PromptVerdict = iota
	// PromptTaken runs the returned input as the next turn
	PromptTaken
	// PromptRecovered means the workflow already returned the text, so the host drops the input
	PromptRecovered
)

// BeforePrompt decides a submitted input before it starts a turn. It runs on
// the pump goroutine with the agent idle, so it may switch branches.
func (c *Controller) BeforePrompt(ctx context.Context, in agent.Input) (agent.Input, PromptVerdict) {
	c.mu.Lock()
	defer c.mu.Unlock()

	text := strings.TrimSpace(in.Text)
	switch {
	case c.phase == PhasePlanning && !in.Injected && !c.goalCaptured && text != "":
		// the contract rides as its own block so the echoed line stays the goal.
		// appendSteer emits Text before Blocks, keeping goal then contract
		c.goalCaptured = true
		c.persistLocked()
		in.Blocks = append(llm.BlockList{llm.TextBlock{Text: planningContract()}}, in.Blocks...)
		return in, PromptTaken

	case c.phase == PhaseAwaitingPlan && !in.Injected && text != "":
		// whatever the user submits is the plan of record, edits included. The
		// branch opens first: a failed switch leaves the gate and the draft as they
		// were and the text back in the editor, so the pump drops the submission
		// rather than running it or holding a second copy behind the gate
		kickoff, ok := c.beginImplementationLocked(text, "")
		if !ok {
			if c.h.SetInput != nil {
				c.h.SetInput(in.Text)
			}
			return in, PromptRecovered
		}
		// staged output and images would pin themselves ahead of the kickoff and its
		// planned @ reads behind it. The fresh root starts from the kickoff alone
		in.Before = nil
		in.Blocks = nil
		in.After = nil
		in.Text = kickoff
		// the text is workflow-authored now, so the host's expansion seam skips it
		in.Prepared = true
		in.Injected = true
		return in, PromptTaken

	case c.kickoffDue && (c.phase == PhaseImplementing || c.phase == PhaseReviewing):
		// a crash recorded the phase before its kickoff landed, so it rides ahead
		// of this prompt rather than the round running with nothing to go on
		c.kickoffDue = false
		kickoff := agent.MessageInfo{
			Message: llm.Text(llm.RoleUser, c.repairKickoff(ctx)), Injected: true, Replayed: true,
		}
		in.Before = append([]agent.MessageInfo{kickoff}, in.Before...)
		if c.phase == PhaseImplementing && !in.Injected {
			c.retries = 0 // hand continuation restarts the budget
		}
		return in, PromptTaken

	case c.phase == PhaseImplementing && !in.Injected:
		// hand continuation restarts the budget, so a post-pause error retries
		// rather than re-pausing with no attempts left
		c.retries = 0
	}
	return in, PromptPasses
}

// Advance applies the transition a control tool recorded, or the one a turn
// ending implies. It runs at every turn boundary on the drain goroutine, errored
// turns included, and returns the next turn's input when the workflow owns it.
// A stalled review asks the user, which blocks on a dialog, so that part runs
// with the lock released and revalidates the answer against the phase it left.
func (c *Controller) Advance(ctx context.Context, last agent.TurnResult) (agent.Input, bool) {
	c.mu.Lock()
	in, ok, stalled := c.advanceLocked(ctx, last)
	c.mu.Unlock()
	if stalled {
		c.stalledReviewer(ctx)
	}
	return in, ok
}

// advanceLocked is Advance under mu. stalled reports a review that ended with
// no verdict and a host that can ask, the one transition that waits on the user
// and so runs with the lock released. Caller holds mu.
func (c *Controller) advanceLocked(ctx context.Context, last agent.TurnResult) (agent.Input, bool, bool) {
	if !c.phase.active() {
		return agent.Input{}, false, false
	}
	// capture and clear first: an abandoned turn discards its transition
	pending := c.pending
	c.pending = nil

	if c.cancelled || last.Stop == llm.StopAborted {
		c.stopLocked("plan workflow stopped")
		return agent.Input{}, false, false
	}

	switch c.phase {
	case PhasePlanning:
		if pending != nil && pending.to == PhaseAwaitingPlan {
			return c.awaitPlanLocked(pending.payload), false, false
		}

	case PhaseImplementing:
		// a turn that errored or ran out of room stopped short of the work, so
		// reviewing it would judge an implementation that never finished
		if last.Err != nil || last.Stop == llm.StopMaxTokens {
			in, ok := c.retryImplementationLocked()
			return in, ok, false
		}
		c.retries = 0
		// a stopped implementor is a finished implementor, dev_review or not. But the
		// reviewer must still hear what it did, so an unreported round falls back to
		// its closing message. Read before the fork replaces the context.
		if pending != nil && pending.to == PhaseReviewing {
			c.execSummary = pending.payload
		}
		if strings.TrimSpace(c.execSummary) == "" && c.h.Messages != nil {
			c.execSummary = llmtext.LastAssistantText(c.h.Messages())
		}
		in, ok := c.beginReviewLocked(ctx)
		return in, ok, false

	case PhaseReviewing:
		switch {
		case pending != nil && pending.to == PhaseDone:
			c.stopLocked("plan workflow complete")
			return agent.Input{}, false, false
		case pending != nil && pending.to == PhaseImplementing:
			in, ok := c.beginRevisionLocked(pending.payload)
			return in, ok, false
		default:
			// nil Ask is documented valid on Host: pause in place like a dismissed dialog
			if c.h.Ask == nil {
				c.notify("the review ended without a verdict. Continue by hand or /plan-stop",
					agent.LevelWarn)
				return agent.Input{}, false, false
			}
			return agent.Input{}, false, true
		}
	}
	return agent.Input{}, false, false
}

// awaitPlanLocked parks the workflow with the plan in the editor. It starts no
// turn: the user's next submission is the gate. Caller holds mu.
func (c *Controller) awaitPlanLocked(plan string) agent.Input {
	if c.h.Head != nil {
		c.planTip = c.h.Head() // review round 1 forks from here
	}
	c.draftPlan = plan
	c.setPhaseLocked(PhaseAwaitingPlan)
	if c.h.SetInput != nil {
		c.h.SetInput(plan)
	}
	c.notify("plan ready. Edit and submit to hand it to "+c.implementor.Key()+
		", or /plan-stop to cancel", agent.LevelInfo)
	return agent.Input{}
}

// beginImplementationLocked opens a fresh root for the implementor and returns
// its kickoff text, or false when the fork failed and the workflow paused in its
// previous phase. plan is the plan of record the round implements, revision the
// review instructions driving a follow-up round, empty on the first. Caller
// holds mu.
func (c *Controller) beginImplementationLocked(plan, revision string) (string, bool) {
	// empty head: a fresh root with only this round's work. The commit below
	// belongs to that root, so it waits for the switch to hold
	if !c.forkOrPauseLocked("", c.implementor) {
		return "", false
	}
	c.approvedPlan, c.draftPlan = plan, "" // gate passed, no draft to restore
	if revision != "" {
		c.revisionRounds = append(c.revisionRounds, revision)
	}
	c.execSummary = ""
	c.retries = 0
	c.applyScopeLocked(PhaseImplementing)
	c.setPhaseLocked(PhaseImplementing)
	c.notify("implementing with "+c.implementor.Key()+" (round "+strconv.Itoa(c.round())+
		"/"+strconv.Itoa(maxRevisions)+")", agent.LevelInfo)
	return c.implementKickoffText(), true
}

// beginRevisionLocked records a review round and re-enters implementation, or
// ends the workflow at the revision cap. A failed fork leaves the workflow
// reviewing with the round unspent. Caller holds mu.
func (c *Controller) beginRevisionLocked(instructions string) (agent.Input, bool) {
	if c.h.Head != nil {
		c.reviewTip = c.h.Head() // later rounds continue from this review
	}
	// recording this round would reach the cap, so nothing is opened
	if len(c.revisionRounds)+1 >= maxRevisions {
		c.stopLocked(capReport(instructions))
		return agent.Input{}, false
	}
	kickoff, ok := c.beginImplementationLocked(c.approvedPlan, instructions)
	if !ok {
		return agent.Input{}, false
	}
	return kickoffInput(kickoff), true
}

// beginReviewLocked forks onto the review branch and returns its kickoff, or
// false when the fork failed and the workflow paused in implementing. Caller
// holds mu.
func (c *Controller) beginReviewLocked(ctx context.Context) (agent.Input, bool) {
	target := c.reviewTip
	if target == "" {
		target = c.planTip
	}
	if !c.forkOrPauseLocked(target, c.planner) {
		return agent.Input{}, false
	}
	c.applyScopeLocked(PhaseReviewing)
	c.setPhaseLocked(PhaseReviewing)

	c.notify("reviewing with "+c.planner.Key()+" (round "+strconv.Itoa(c.round())+
		"/"+strconv.Itoa(maxRevisions)+")", agent.LevelInfo)
	return kickoffInput(c.reviewKickoffText(ctx)), true
}

// implementKickoffText returns the current round's implementation kickoff.
// Caller holds mu.
func (c *Controller) implementKickoffText() string {
	// the most recent revision instructions, empty on round one
	rounds := c.revisionRounds
	latest := ""
	if len(rounds) > 0 {
		latest = rounds[len(rounds)-1]
	}
	return implementKickoff(c.approvedPlan, latest)
}

// reviewKickoffText returns the review kickoff with a fresh capture of the
// working tree. Caller holds mu.
func (c *Controller) reviewKickoffText(ctx context.Context) string {
	var status, diffStat string
	if c.h.Git != nil {
		status, diffStat = c.h.Git(ctx)
	}
	return reviewKickoff(c.approvedPlan, status, diffStat, c.execSummary)
}

// repairKickoff rebuilds the kickoff a crash dropped. Caller holds mu.
func (c *Controller) repairKickoff(ctx context.Context) string {
	if c.phase == PhaseReviewing {
		return c.reviewKickoffText(ctx)
	}
	return c.implementKickoffText()
}

// retryImplementationLocked resumes an implementation turn that died on a
// provider error, or pauses the workflow once the budget is spent. Caller holds mu.
func (c *Controller) retryImplementationLocked() (agent.Input, bool) {
	c.retries++
	if c.retries > maxExecRetries {
		c.notify("implementation failed repeatedly; the workflow is paused in place. "+
			"Continue by hand or /plan-stop", agent.LevelError)
		return agent.Input{}, false
	}
	c.notify("implementation turn errored; retrying ("+strconv.Itoa(c.retries)+"/"+
		strconv.Itoa(maxExecRetries)+")", agent.LevelWarn)
	return kickoffInput(execContinue()), true
}

// stalledReviewer asks the user what to do about a review that ended with no
// verdict. It blocks on the user with mu free, so Parked, Status and Stop answer
// meanwhile, and the answer applies only while the workflow still reviews.
// Never starts a turn.
func (c *Controller) stalledReviewer(ctx context.Context) {
	const (
		optRevise   = "Request revisions"
		optComplete = "Accept and finish"
		optContinue = "Keep reviewing"
	)
	choice, err := c.h.Ask(ctx, "The review ended without a verdict. What now?",
		[]string{optRevise, optComplete, optContinue})

	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cancelled {
		// a stop deferred its restore to this boundary while the dialog was open
		c.stopLocked("plan workflow stopped")
		return
	}
	if err != nil || c.phase != PhaseReviewing {
		// dismissed, or stopped and already restored meanwhile: the answer is moot
		return
	}
	switch choice {
	case 0:
		c.notify("tell the reviewer what still needs work, or /plan-stop", agent.LevelInfo)
	case 1:
		c.stopLocked("plan workflow complete")
	}
}

// kickoffInput wraps one round of workflow-authored turn text. Prepared marks it
// past the host's expansion seam: an @path quoted in a plan, summary or
// instruction is a pointer for the receiving model, never a reference to expand.
func kickoffInput(text string) agent.Input {
	return agent.Input{Text: text, Injected: true, Prepared: true}
}

// forkLocked switches the workflow onto head with model m. A nil Fork is no
// switch at all. Caller holds mu.
func (c *Controller) forkLocked(head string, m llm.Model) error {
	if c.h.Fork == nil {
		return nil
	}
	return c.h.Fork(head, m)
}

// forkOrPauseLocked switches onto head with model m, or aborts the calling
// transition on failure: the switch is reported and false returned with nothing
// changed, so the workflow keeps its previous phase, scope and record for a hand
// continuation or /plan-stop. Caller holds mu.
func (c *Controller) forkOrPauseLocked(head string, m llm.Model) bool {
	err := c.forkLocked(head, m)
	if err == nil {
		return true
	}
	c.notify("could not complete the branch switch ("+err.Error()+"); the workflow is "+
		"paused in place. Continue by hand or /plan-stop", agent.LevelError)
	return false
}

// forkOrReportLocked switches onto head with model m and reports a failure
// without stopping the caller, for the forks no phase is built on: in place
// at Start, back on exit. The workflow continues on whatever branch is live.
// Caller holds mu.
func (c *Controller) forkOrReportLocked(head string, m llm.Model) {
	if err := c.forkLocked(head, m); err != nil {
		c.notify("could not complete the branch switch ("+err.Error()+"), the context "+
			"may be stale, consider /plan-stop", agent.LevelError)
	}
}
