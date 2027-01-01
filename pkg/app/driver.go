package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/jentfoo/ajent/llm"
	"github.com/jentfoo/ajent/llm/loop"
	"github.com/jentfoo/ajent/llm/registry"
	llmtokens "github.com/jentfoo/ajent/llm/tokens"
	"github.com/jentfoo/ajent/pkg/agent"
	"github.com/jentfoo/ajent/pkg/command"
	"github.com/jentfoo/ajent/pkg/config"
	"github.com/jentfoo/ajent/pkg/mcp"
	"github.com/jentfoo/ajent/pkg/modelbench"
	"github.com/jentfoo/ajent/pkg/permit"
	"github.com/jentfoo/ajent/pkg/refs"
	"github.com/jentfoo/ajent/pkg/session"
	"github.com/jentfoo/ajent/pkg/subagent"
	"github.com/jentfoo/ajent/pkg/tokens"
	"github.com/jentfoo/ajent/pkg/tools"
	"github.com/jentfoo/ajent/pkg/tui"
	tuisink "github.com/jentfoo/ajent/pkg/tui/sink"
)

const (
	secretPrefix = "secret:"

	subAgentToolStart = "agent_start"
	subAgentToolPoll  = "agent_poll"
	subAgentToolList  = "agent_list"
)

// shutdownDrainWait bounds the exit wait for the drain goroutine's abort fill.
// Local work only: buffered file writes survive process exit and a cancelled
// provider read unblocks on context, so this is the worst-case bound.
const shutdownDrainWait = 100 * time.Millisecond

// Driver runs the real agent loop: it builds an Agent over the registry and
// drives turns from submitted messages, steering mid-turn input into the running
// turn rather than starting a second one. sessMode decides whether this run starts
// fresh or resumes a saved transcript, and sessTarget names it for the id and name
// modes. sessResolved carries CheckSessionTarget's resolution of sessTarget
// for the open to adopt directly. helpDocs carries the build-embedded user-facing
// documentation /help answers from; empty leaves /help warning that this build
// has no docs. A nil term runs serve mode: the control
// socket is the only front end and a startup failure returns a non-nil error.
// Returns the transcript label for an exit-time `--resume` hint, empty when
// there is nothing to resume.
func Driver(term *tui.UI, set *config.Set, reg *registry.Registry, thresholds config.ModelThresholds, active llm.Model, sessMode ResumeMode, sessTarget string, sessResolved SessionResolution, args []string, scope ToolScope, blockAutoDenied bool, helpDocs []HelpDoc) (string, error) {
	serve := term == nil
	providers := registry.NewProviders(reg)
	rc := reasoningFor(set.Settings().Reasoning, active)
	st := &agent.State{
		Model:        active,
		Reasoning:    rc,
		HideThinking: set.Settings().Reasoning.Hide,
		Tokens:       tokens.New(active, compactFor(thresholds, compactionDefault(set), active)),
	}

	// the broker fronts every dialog before one can open (the resume picker
	// below is the first), and the hub makes every later surface change and
	// control entry cross one seam. Both exist before the first notice.
	dialogs := newInteractionBroker(localRacer(term), nil, nil)
	env := agent.DetectEnvironment()
	hub := newSessionHub(hubDeps{
		ui: term, dialogs: dialogs, active: active,
		workspace: config.Cwd(), cwd: env.Cwd, acct: st.Tokens,
	})

	// one state lane serializes the transactions that swap or move the branch
	// (rewind, fork, the compactor's append-then-swap) against turn dispatch,
	// so a turn never starts against a state a swap is halfway through replacing
	lane := newStateLane()

	// every turn is recorded into the workspace transcript so double-Esc while idle
	// can open the context-tree picker and rewind onto an earlier point.
	var modelKey string
	if active.ID != "" {
		modelKey = active.Key() // a modelless start stays unstamped, "/" would warn on resume
	}
	rec, serr := newSession(term, dialogs, sessMode, sessTarget, modelKey, sessResolved)
	hub.bindSession(rec)
	if rec != nil {
		rec.lane = lane // the session's branch swaps serialize from birth
		rec.set = set
		rec.thresholds = thresholds
	}
	ui := hub.ui // every consumer below sees the wrapper, never the raw TUI
	if serve && rec == nil {
		// every serve session is recorded: a transcript that cannot open is a
		// failed start, not an unrecorded run
		var reason string
		if serr != nil {
			reason = serr.Error()
		} else {
			reason = "recording is unavailable"
		}
		return "", fmt.Errorf("serve needs a recorded session: %s", reason)
	}
	if rec == nil {
		msg := "session recording disabled; Esc will not rewind"
		if serr != nil {
			// an explicit resume target that cannot open must not read as a
			// routine no-recording run
			msg = "session open failed: " + serr.Error() + "; recording disabled, Esc will not rewind"
		}
		ui.Notify(msg, tui.LevelWarn)
	} else if rec.note != "" {
		ui.Notify(rec.note, tui.LevelWarn) // e.g. --continue skipped newer-format sessions
	}
	// one app-lifetime root ties every derived operation (the prompt pump, staged
	// shell runs, setup probes) to process shutdown. cancel fires when quit does,
	// and again on any return path via the defer, so tool work dies with the app.
	// Signal handling installs here, ahead of the control socket binding below,
	// so a socket that exists proves a signal will be caught.
	appRoot, stopApp := context.WithCancel(context.Background())
	defer stopApp()
	// decision dialogs root here so teardown settles them with the run
	dialogs.root = appRoot

	quit := make(chan struct{})

	go func() {
		select {
		case <-quit:
			stopApp()
		case <-appRoot.Done():
		}
	}()

	// quitNow ends the run from any path, idempotent so a signal racing a user
	// quit is dropped
	var quitOnce sync.Once
	quitNow := func() {
		quitOnce.Do(func() { close(quit) })
	}

	// shutdownDone closes when teardown finishes, retiring the force-exit path
	shutdownDone := make(chan struct{})

	// signals quit through the driver so teardown runs, plain mode included
	// where Ctrl+C arrives as SIGINT with no keyboard controls to catch it.
	// A second signal while teardown is still running force-exits, restoring the
	// terminal first since the process dies without unwinding further.
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer signal.Stop(sig)
	go func() {
		select {
		case <-sig:
			quitNow()
		case <-quit:
			return
		}
		select {
		case <-sig:
			if term != nil {
				ui.Close()
			}
			os.Exit(ExitTurn)
		case <-shutdownDone:
		}
	}()

	// the control socket binds before any loop starts, so a controller never
	// races creation. Serve mode always has one (its only front end); an
	// interactive run needs the deliberate config opt-in.
	var ctlSrv *controlServer
	if serve || set.Settings().Control.Enabled {
		srv, warns, cerr := startControl(appRoot, hub, dialogs, rec, controlModes{serve: serve}, lane)
		for _, warn := range warns {
			// serve mode has no terminal: the supervisor's stderr is the surface
			if serve {
				_, _ = fmt.Fprintln(os.Stderr, "ajent: control: "+warn)
			} else {
				ui.Notify("control: "+warn, tui.LevelWarn)
			}
		}
		ctlSrv = srv
		if cerr != nil {
			if serve {
				return "", fmt.Errorf("control socket: %w", cerr)
			}
			ui.Notify("control: "+cerr.Error(), tui.LevelWarn) // alive peer names the session, run continues
		}
	}

	// the terminal sink renders turns locally; serve mode runs hub-only, its
	// sink (fanout plus spinner tracking) standing in as the front end
	var sink agent.Sink
	if term != nil {
		sink = tuisink.New(term)
	} else {
		sink = hub.sink()
	}

	// ask_user rides the TUI's question queue, so it never pre-empts a permission
	// dialog. It stays disabled until a workflow enables it.
	// background bash runs publish one aggregated status segment: the tool owns
	// the count, this side owns the wording and placement.
	toolsReg, terr := builtinTools(set, reg, askUser(dialogs), func(msg string) { ui.Notify(msg, tui.LevelWarn) },
		func(running int) { ui.SetStatusSegment(bashBgSegment(running)) })
	if terr != nil {
		ui.Notify("tools disabled: "+terr.Error(), tui.LevelWarn)
	}
	hub.setToolsRegistry(toolsReg)
	// a role model the registry cannot resolve names itself, since it silently falls back
	for _, w := range roleModelWarns(set, reg) {
		ui.Notify(w, tui.LevelWarn)
	}
	// a configured enabled set replaces the built-in default (read/write/edit/bash),
	// so find/grep/ls come on when config.json lists them.
	if toolsReg != nil && len(set.Settings().Tools.Enabled) > 0 {
		toolsReg.SetEnabled(set.Settings().Tools.Enabled)
	}

	// the compactor is wired lazily so the agent options can close over it before
	// the *Agent it needs exists, and it is assigned once, right after agent.New.
	var comp *compactor
	// user-global instructions layer before the project's, so the more specific
	// cwd file comes later in context. An unresolvable home is skipped silently.
	globalDir, _ := config.Home()
	proj, perr := agent.LoadProjectInstructions(globalDir, env.Cwd)
	if perr != nil {
		ui.Notify("could not read AGENTS.md: "+perr.Error(), tui.LevelWarn)
	}
	// /reload swaps the instructions here so sub-agents read one live copy; the
	// agent's own block is swapped through SetProjectInstructions in reloadDeps.
	projStore := &projectStore{p: proj}
	opts := agent.Options{
		Sinks:               []agent.Sink{sink},
		Env:                 env,
		ProjectInstructions: proj,
		SystemPrompt:        set.Settings().Agent.SystemPrompt, // config or --system, replaces default guidance
		Tools:               toolsReg,
		Provider: func(m llm.Model) (llm.Provider, error) {
			return providers.ProviderFor(m)
		},
		Compact: func(ctx context.Context, t loop.Transcript, reason agent.CompactReason) (bool, error) {
			if comp == nil {
				return false, nil // recording is off, nothing to compact
			}
			return comp.run(ctx, t, reason, "")
		},
		TurnBoundary: func() {
			if comp != nil {
				comp.endTurn()
			}
		},
		MaxSteps:    set.Settings().Agent.MaxSteps, // <= 0 or unset means unlimited
		TurnRetries: set.Settings().Agent.TurnRetries,
		SessionID:   sessionHint(rec),
	}
	if rec != nil {
		// recorder first, hub after: attach clients reconcile the transcript with
		// live events, so an entry is recorded before its event can reach them.
		opts.Sinks = []agent.Sink{rec.rec.Sink(sink)}
		opts.OnMessage = []func(agent.MessageInfo){rec.rec.Message}
		rec.rebuild(set, ui, reg, st, toolsReg)
	}
	if term != nil {
		opts.Sinks = append(opts.Sinks, hub.sink()) // the hub fans out after every sink above
	}

	// the editor's in-progress text feeds accounting (SetOnEdit below), and the
	// reserve it holds releases once a submitted batch lands.
	editSinks := opts.Sinks
	// pushContext repaints the bar through the run's sinks; hubUI.SetContext
	// paints the same numbers again through the shared applier, by design: the
	// sink path covers wiring without a hub, the applier path is what publishes.
	pushContext := func() {
		c := st.Tokens.Context()
		for _, s := range editSinks {
			s.Context(c)
		}
	}

	// the stager owns `!` shell lines: they run immediately through the real bash
	// tool and stage their output for delivery to the model. Built before the
	// steer queue, whose delivery paths flush staged output into the batch.
	stager := command.NewStager(appRoot, toolsReg, stagerSink(sink, term != nil, hub))
	hub.stager = stager
	// prompts submitted while a turn runs queue here: they render as dimmed rows,
	// hand over at the next step boundary (or the next turn), and recover to the
	// editor on interrupt or Alt+Up. Staged shell output rides whichever prompt
	// delivers, never a submission that might be recalled or aborted.
	q := newSteerQueue(ui,
		func(est int) { submitPrompt(st, editSinks, est, pushContext) },
		stager.WaitReady,
		stager.TakeReady,
		hub.queueDroppedCause,
	)
	hub.q = q
	// /copy reads the transcript as of the last turn end while a turn streams,
	// never the live list the loop goroutine is appending to
	snap := &turnSnapshot{st: st}
	snap.seed(st.Messages)
	// hints arbitrates the one hint status line across its sources: the typing hold and
	// the control loop's quit/cancel notices
	hints := uiHintBoard(ui)
	// typingGate holds the next step boundary while the user is mid-message, so a
	// prompt they are still typing lands in this step instead of behind it.
	searching := func() (bool, time.Time) { return false, time.Time{} } // serve: no editor, no search
	if term != nil {
		searching = ui.Searching
	}
	gate := &typingGate{
		idle:      typingIdle,
		handoff:   typingHandoff,
		poll:      typingPoll,
		pending:   q.pending,
		searching: searching,
	}
	// the hold speaks through the shared hint board, so a quit countdown can
	// take the line and hand it back to a still-held boundary when it releases.
	gate.status = hints.Line().Set
	// drafts feed accounting and the boundary hold; they never leave this process
	if term != nil {
		ui.SetOnEdit(func(text string) {
			gate.edit(text)
			st.Tokens.SetCompose(llmtokens.EstimateText(text, llmtokens.KindProse))
			pushContext()
		})
	}
	var ag *agent.Agent

	// sub-agent investigations fan read-only work into throwaway child agents,
	// each a fresh headless loop whose only return value is a final summary.
	var sag *subagent.Manager
	if toolsReg != nil {
		// tally rides the manager's publish serialization: Tally fires immediately
		// before each Status call, so pairing them needs no lock of our own
		var tally subagent.Tally
		sag = subagent.New(subagent.Options{
			Provider: func(m llm.Model) (llm.Provider, error) { return providers.ProviderFor(m) },
			Model:    func() llm.Model { return resolveRoleModel(set.Settings().Subagent.Model, reg, st) },
			Reasoning: func() llm.ReasoningConfig {
				return st.Reasoning
			},
			HideThinking:        func() bool { return st.HideThinking },
			CompactAt:           func(m llm.Model) int { return compactFor(thresholds, compactionDefault(set), m) },
			Parent:              func() *tokens.Accounting { return st.Tokens },
			Tools:               childToolSource{reg: toolsReg},
			Env:                 env,
			ProjectInstructions: projStore.get, // resolved per job, so /reload reaches later ones
			Root:                appRoot,       // job contexts die with the app root, not only at Close

			Activity: func(key, text string, rank int) {
				// ranked by job number so rows hold their place, oldest first,
				// however the parallel agent_start calls happen to publish
				ui.SetActivityRanked(key, text, rank)
			},
			Notice: func(msg string) { ui.NotifyKeyed("subagent", msg, tui.LevelInfo) },
			Tally:  func(t subagent.Tally) { tally = t },
			Status: func(text, short string) {
				// the prose keeps its human shape; counts ride beside it for
				// controllers that would otherwise parse it
				seg := segment(segSubagents, text, short)
				if text != "" {
					seg.Counts = tally.Counts()
				}
				ui.SetStatusSegment(seg)
			},
			Deliver: func(in agent.Input) bool {
				if ag == nil || !ag.Running() { // never start a turn on an idle parent
					return false
				}
				return ag.Steer(in)
			},
			MaxConcurrent: set.Settings().Subagent.MaxConcurrent,
			PollTimeout: subagentPollWait(set, func(msg string) {
				ui.Notify(msg, tui.LevelWarn)
			}),
			MaxSteps: set.Settings().Subagent.MaxSteps,
		})
		for _, t := range sag.Tools() {
			// builtin source so /tools sorts the trio up front with core tools
			// SelfBounded: a poll result is the deliverable, never spilled to a file
			toolsReg.RegisterFrom(tools.SourceBuiltin, tools.SelfBounded(t), true) // enabled by default, /tools toggles
		}
		// the trio toggles together in /tools under one "subagents" row.
		toolsReg.RegisterGroup(tools.ToolGroup{
			Name:   "subagents",
			Source: tools.SourceBuiltin,
			Tools:  []string{subAgentToolStart, subAgentToolPoll, subAgentToolList},
		})
		// agent_* delegate read-only work, so allow-read runs them free.
		toolsReg.MarkReadOnly([]string{subAgentToolStart, subAgentToolPoll, subAgentToolList})
		// a resumed session's recorded set re-applies after every synchronous
		// registration (the trio above) so late registrants honor the resumed frame.
		// Unknown names are ignored; MCP tools take the set from Restore on connect.
		// An empty recorded set means the session ran with everything off, not
		// unrecorded: disable all rather than fall back to config defaults.
		if st.Tools != nil {
			toolsReg.SetEnabled(st.Tools)
		}
		// flush pending completion steers into the running parent turn at start.
		opts.Sinks = append(opts.Sinks, subagentSink{mgr: sag})
	}

	// record each turn's outcome so a turn-boundary hook can tell a clean stop
	// from an abort or a provider error.
	turnRec := &turnRecorder{}
	opts.Sinks = append(opts.Sinks, turnRec, snap)

	// /init's write lands inside a normal turn, and this watches for it so the driver
	// can say the new file only applies on the next start.
	initSeen := &initWatch{notify: ui.Notify}
	opts.Sinks = append(opts.Sinks, initSeen)

	// queued mid-turn prompts land at the next step boundary via this hook.
	opts.OnBoundary = q.pull
	// AwaitInput may hold that boundary while the user finishes a message, so a
	// prompt typed during it lands in this same step rather than behind another call.
	opts.AwaitInput = gate.hold

	// the permission barrier gates every tool call through static classification and
	// an approval dialog. Read-only work runs free, but writes prompt unless allowed or
	// blocked by mode. It starts from the resolved config default so a restart always
	// uses the configured (or CLI-flagged) mode. In-session cycling never persists.
	// It must exist before agent.New: Options is copied there, so the batch hooks
	// (sub-agent id reservation, classification prefetch) wire directly, not through
	// a forward reference.
	idx := refs.NewIndex(config.Cwd()) // one path index feeds the prompt completer and reason @ refs
	var barrier *permit.Barrier
	if toolsReg != nil {
		var po permit.Options
		if mstr := set.Settings().Permissions.Mode; mstr != "" {
			if m, ok := permit.ParseMode(mstr); ok {
				po.Mode, po.ModeSet = m, true
			}
		}
		// a CLI permission flag overrides the configured default for this invocation
		// only. It never persists and is not stored in any session.
		if m, ok := scope.barrierMode(); ok {
			po.Mode, po.ModeSet = m, true
		}
		// --block-autodenied: asks settle fail-closed instead of opening a dialog,
		// orthogonal to which gate starts live
		po.BlockAutoDenied = blockAutoDenied
		// the hook mirrors barrier-chosen flips (the dialog's auto+write jump) onto
		// the status segment and the permission event, same as Shift+Tab does
		po.OnModeChange = func(m permit.Mode) { setPermissionMode(ui, m) }
		// the ask-a-person paths install as one unit: dialogs open through the
		// broker, note injection steers the running turn without stopping
		// it, and Hold runs the typing gate's dialog hold so an approval dialog
		// never steals a draft's focus.
		po.Dialogs = &permit.Dialogs{
			Prompter: promptAdapter{ui: ui, hold: gate.holdDialog, path: command.NewPathCompleter(idx)},
			Noter: func(note string) {
				// system context, not a user prompt, echoed where it lands
				ag.Steer(agent.Input{Text: note, Echo: note, Injected: true})
			},
			// the full diff is already committed above the dialog by guardedTool.Execute,
			// so the subject names it rather than repeating a truncated copy.
			Preview: func(call agent.ToolCall) string {
				ch, ok := toolsReg.Preview(call)
				if !ok {
					return ""
				}
				return tui.DiffSummary(ch.Path, ch.Before, ch.After)
			},
		}
		bd := barrierOptions{
			reg:         toolsReg,
			providerFor: providers.ProviderFor,
			model:       func() llm.Model { return resolveRoleModel(set.Settings().Permissions.ClassifierModel, reg, st) },
			spend:       func(key string, u llm.Usage) { st.Tokens.Spend(key, u) },
			session:     sessionHint(rec),
			notify:      func(msg string, level agent.Level) { ui.Notify(msg, tui.Level(level)) },
			safe:        set.Settings().Permissions.SafeCommands,
			denied:      set.Settings().Permissions.DeniedCommands,
		}
		barrier = permit.NewBarrier(toolsReg.ReadOnly, bd.options(po))
		bd.install(barrier)
		showPermissionIndicator(ui, barrier)
		hub.barrier = barrier

		// OnToolBatch hands each step's calls (in message order) to sub-agent id
		// reservation and permission prefetch, wired before agent.New copies Options.
		wireBatchHooks(&opts, sag, barrier)
	}
	if sag != nil {
		// completion steers join the same boundary: membership is decided at the
		// moment the message lands, so ids a poll already claimed are never named.
		queued := opts.OnBoundary
		opts.OnBoundary = func() []agent.Input {
			out := sag.Boundary()
			out = append(out, queued()...)
			return out
		}
	}

	// steered, follow-up and host-supplied inputs expand through the same @
	// pipeline a submitted prompt gets, via the agent's append-point seam.
	// vision reads the registry's active model, the same source the read
	// tool's gate pulls from, so @ and read can never disagree.
	expander := refs.NewExpander(toolsReg, sink, tools.PathPolicy{Cwd: config.Cwd()},
		func() bool { return reg.Active().Caps.Images })
	opts.NormalizeInput = func(in agent.Input) agent.Input {
		return refs.Normalize(expander, in, func(n string) { ui.Notify(n, tui.LevelWarn) })
	}

	ag = agent.New(st, opts)
	hub.ag = ag
	hub.syncLedger() // a resume rebuilt the ledger snapshots read

	// starts answers the run's two dispatch questions: committed gates whether
	// tool schemas count toward the bar (a resumed branch with history already
	// sent one), dispatched gates whether /tools may still reshape the set.
	starts := newStartState(len(st.Messages) > 0)

	// seed the constant request overhead (system + AGENTS.md) so the bar is honest
	// from startup. Tool schemas join only once the block is committed, since until
	// then /tools can still take one away. The pump re-seeds at the first prompt,
	// when MCP servers have connected and their schemas are in the registry, and
	// Agent.stream's own SetBase replaces this floor once a turn actually starts.
	var seedToolsOnce sync.Once
	st.Tokens.SetBase(ag.BaseEstimate(starts.committed.marked()))
	pushContext()

	if rec != nil {
		comp = &compactor{
			rec: rec, st: st, ag: ag, reg: reg,
			sink:        opts.Sinks[0], // set above when rec != nil
			notify:      func(msg string, level agent.Level) { ui.Notify(msg, tui.Level(level)) },
			busy:        ui.Busy,
			providerFor: providers.ProviderFor,
			cfg:         func() config.Compaction { return set.Settings().Compaction },
		}
		rec.resumeAuto = comp.resumeAuto
	}

	// the prompt is at rest until a turn starts, double-Esc rewinds from here
	ui.SetIdle(true)

	showReasoningIndicator(ui, set, st)

	// MCP servers bridge their remote tools into the registry and are supervised by
	// a manager. Every server connects in full, eagerly, just before the user's
	// first message.
	servers, mwarns, merr := mcp.LoadConfig(config.Cwd())
	if merr != nil {
		ui.Notify("mcp: "+merr.Error(), tui.LevelWarn)
	}
	for _, w := range mwarns {
		ui.Notify("mcp: "+w, tui.LevelWarn)
	}
	var mgr *mcp.Manager
	if toolsReg != nil {
		// a broken mcp.json still gets a manager, so /reload can pick up the fix
		mgr = mcp.New(servers, mcp.Options{
			Registrar: registryAdapter{toolsReg},
			Workspace: config.Cwd(),
			Restore:   st.Tools,
			Notice:    func(msg string, warn bool) { ui.Notify(msg, levelOf(warn)) },
			Status:    func(text, short string) { ui.SetStatusSegment(segment(segMCP, text, short)) },
		})
		// dial every server in the background now so spawn + discovery hide behind
		// typing. LoadOnFirstMessage waits for these before a prompt is built.
		mgr.Preload()
	}

	// the command registry, shell stager and @ expander own the single dispatch path
	// for submitted lines. Commands run inline. Shell lines stage and flush ahead of
	// the next prompt. Prompts expand @ refs and steer the agent.
	cmds := command.NewRegistry()
	// `!` output is context the next prompt will carry, so the bar counts it from
	// the moment the command finishes rather than waiting for a submission
	stager.SetOnChange(func(est int) {
		st.Tokens.SetStaged(est)
		pushContext()
	})
	if rec != nil {
		rec.discardStaged = stager.Discard
	}
	pump := make(chan pumpLine, 16)
	// trySend queues one stamped line without blocking, so a full pump refuses
	// remote submissions instead of parking them on the channel.
	trySend := func(line pumpLine) bool {
		line.gen = lane.stamp()
		select {
		case pump <- line:
			return true
		default:
			return false
		}
	}
	// send queues a line for the pump, stamped with the dispatch generation so a
	// rewind can age it out. The pump is never closed: runPump exits via appRoot,
	// so the arm drops the line once shutdown cancels it instead of blocking on a
	// full channel no one drains.
	send := func(line pumpLine) {
		if trySend(line) {
			return
		}
		select {
		case pump <- line:
		case <-appRoot.Done():
		}
	}
	console := &uiConsole{
		ui: ui, set: set, reg: reg, thresholds: thresholds, st: st, tools: toolsReg, commands: cmds,
		starts: starts, quit: quitNow, permit: barrier,
		q: q, snap: snap, hub: hub, dialogs: dialogs, lane: lane,
		reload: reloadDeps{
			// drainLive, not ag.Running: State is owned from dispatch until the drain
			// settles, including the gap between batched turns
			running: q.drainLive,
			project: func(p []agent.ProjectInstruction) bool {
				if !ag.SetProjectInstructions(p) {
					return false
				}
				projStore.set(p) // sub-agents spawned after this read the same copy
				return true
			},
			startup: startupKeysOf(set.Settings()),
		},
	}
	console.refreshBase = func() {
		// BaseEstimate reports 0 while a turn owns State, and that turn's own SetBase
		// picks a widened tool block up at its next step, so skip rather than zero it
		if est := ag.BaseEstimate(starts.committed.marked()); est > 0 {
			st.Tokens.SetBase(est)
			pushContext()
		}
	}
	if mgr != nil {
		console.mcp = mcpAdapter{mgr}
	}
	if sag != nil {
		console.agents = agentsAdapter{sag}
	}
	if rec != nil {
		console.rec = rec.rec
		console.sess = rec
		console.comp = comp
	}
	// the control server's console-backed methods (tools, models, mode,
	// settings) apply through the same console the slash commands use. Wired
	// before the server starts dispatching, like every other hub seam
	hub.setConsole(console)
	// the plan workflow needs a transcript to branch and a registry to scope,
	// without either it is simply absent and nothing else changes.
	ctl := newPlanController(planDeps{
		rec: rec, ag: ag, reg: reg, st: st, ui: ui, console: console, toolsReg: toolsReg, q: q,
	})
	hooks := planHooksFor(ctl, turnRec)
	// the survey needs the tool registry to run read and agent_* through. Without
	// one /init is simply absent, like the plan workflow without a transcript.
	ictl := newInitController(initDeps{
		cwd: config.Cwd(), toolsReg: toolsReg, sink: sink, ag: ag,
		notify: ui.Notify, agents: sag, watch: initSeen, send: send,
	})
	hub.initCtl = ictl
	if ictl != nil {
		ictl.runner.Seed(st.Messages) // a resumed transcript already holds /init ids
	}
	// the docs controller answers /help from the build-embedded files on its own
	// warm thread. Without them /help warns that this build carries no docs.
	hctl := newHelpController(helpDeps{
		ag: ag, st: st, ui: ui,
		providerFor: providers.ProviderFor,
		session:     sessionHint(rec),
		docs:        helpDocs,
	})
	hub.helpCtl = hctl
	console.help = hctl
	// the bench controller answers /model-bench from the embedded bench set on its
	// own goroutine. Without a provider seam it is nil and the command warns.
	mbc := newModelBenchController(modelBenchDeps{
		ui: ui, providerFor: providers.ProviderFor, suite: modelbench.ToolClassify(),
	})
	hub.benchCtl = mbc
	console.bench = mbc
	command.RegisterBuiltins(cmds, console)
	for _, c := range append(planCommands(ctl), initCommands(ictl)...) {
		cmds.Register(c)
	}
	if ctl != nil && comp != nil {
		// automatic compaction inside a phase keeps its own focus; a manual /compact,
		// bare or instructed, never inherits it.
		comp.focus = ctl.Focus
	}
	expander.Seed(st.Messages) // a resumed transcript already holds ref ids
	if rec != nil {
		rec.starts = starts
		rec.onSwitch = func(msgs []llm.Message, cause string) {
			hub.syncLedger() // a switch replaced the ledger snapshots read
			hub.setHead(rec.w.Head(), cause)
			if t := toolsReg.Tracker(); t != nil {
				t.Reset() // reads the new context lacks must re-inject, not dedupe
			}
			expander.Seed(msgs)
			if ictl != nil {
				ictl.runner.Seed(msgs) // a rewound or forked transcript holds /init ids too
			}
			snap.seed(msgs) // mid-turn /copy reflects the switched context, not the old branch
		}
	}
	if term != nil {
		ui.SetCompleter(command.NewCompleter(cmds, console, idx))
	}

	// Ctrl+R searches this workspace's typed lines merged with recorded prompts
	// across sessions; plain ↑/↓ recall only the open session's own tree, falling
	// back to that search scope until the session has prompts of its own. Every
	// submitted line lands in the editor-history file whichever surface typed it,
	// so a controller's prompt recalls exactly like a keyboard line: the served
	// run is the store's one writer, serve mode included. Only the recall gestures
	// themselves need a terminal.
	var hist *session.EditorHistory
	if store := promptStore(rec); store != nil {
		hist, _ = session.NewEditorHistory(store, config.Cwd(), secretPrefix)
		defer hist.Compact() // bounded rewrite at exit, last writer wins under concurrency
		// a delivered merged run records its joined text here: the combined user
		// message is what recall should offer, not only its individual lines
		q.record = hist.Append
		if term != nil {
			idx := session.NewRecallIndex(store, config.Cwd(), secretPrefix, hist)
			ui.SetHistorySearch(func() []tui.SearchItem { return searchItems(idx.Lines()) })
			if rec != nil && rec.w != nil {
				sess := session.NewTranscriptIndex(rec.w.Path(), secretPrefix)
				ui.SetPromptHistory(func() []string { return session.PromptTexts(sess.Prompts()) })
			}
		}
	}

	// shared dispatch for every submitted line, so a second source routes unchanged.
	// Wired before the control loop starts, so every hub entry is live from the
	// first keypress.
	router := &lineRouter{ui: ui, send: send, trySend: trySend, stager: stager, gate: gate, hist: hist}
	hub.setSubmitLine(router.submit)
	if term != nil {
		go controlLoop(appRoot, ui.Controls(), hints, hub, quitNow)
	}

	// the rewind entry both fronts share: a manual double-Esc and a remote
	// session.rewind run one transaction, state swap then head move then
	// publish, so live state and the writer head cannot diverge and the last
	// rewind wins whichever surface sent it. Wired before the control server
	// starts dispatching, like every hub seam.
	if rec != nil {
		// dispatched work the rewind must refuse against: a running turn, or a
		// drain that owns the next one in the between-turns window
		rec.busy = func() bool { return ag.Running() || q.drainLive() }
		// queued prompts clear inside the rewind transaction: the drop event and
		// the emptied rows publish in one queue critical section, so a prompt
		// re-offered after the rewind keeps its fresh pending row. Only the
		// notice entry records here.
		rec.clearQueued = q.clearForRewind
		rewindTo := func(head, cause string) (string, error) {
			if ctl != nil && ctl.Active() {
				// the stop's restoring fork joins the lane itself, so it runs
				// before this transaction claims it
				ctl.Stop()
			}
			return rec.rewindTo(ui, ag, reg, head, cause)
		}
		hub.setRewindTo(rewindTo)
		if term != nil {
			ui.SetOnRewind(func() {
				if head, ok := rec.pickRewind(ui); ok {
					_, _ = rewindTo(head, rewindCauseRewind)
				}
			})
		}
	}
	if ctl != nil {
		ctl.Restore() // pick a mid-workflow session back up before the first prompt
	}
	if ctlSrv != nil {
		// wiring is complete, so every hub entry and snapshot source reads
		// consistent: connection loops may start dispatching against it now
		ctlSrv.start()
	}

	// a first start with no palette chosen picks one before any output exists;
	// serve mode renders nothing, so no palette applies
	if term != nil && ui.Mode() != tui.ModePlain {
		if terr := command.ThemeSetup(appRoot, console); terr != nil {
			ui.Notify("theme: "+terr.Error(), tui.LevelWarn)
		}
	}

	// a first start with nothing configured walks through the first provider
	// (the probe and prompts abandon when the user quits mid-setup, so the exit is
	// never held up by a discovery pass). It rides appRoot, which cancels on quit.
	// Serve mode skips it: no terminal renders the wizard, so its skip notice
	// reaches controllers through the hub like every other startup notice.
	if len(reg.ProviderNames()) == 0 {
		skipped := "provider setup skipped; add one to ~/.ajent/" + config.ModelsFileName
		if serve {
			ui.Notify(skipped, tui.LevelInfo)
		} else if err := command.ProviderSetup(appRoot, console); err != nil {
			if errors.Is(err, tui.ErrCancelled) {
				ui.Notify(skipped, tui.LevelInfo)
			} else {
				ui.Notify("setup: "+err.Error(), tui.LevelWarn)
			}
		}
		if m := reg.Active(); m.ID != "" && m.Key() != st.Model.Key() {
			console.SetModel(m) // applies the model, the bar and the session record
			st.Tokens.SetBase(ag.BaseEstimate(starts.committed.marked()))
			pushContext()
		}
	}
	if reg.Active().ID == "" {
		ui.Notify("no model configured; use /model to pick one", tui.LevelWarn)
	}

	var drain drainWaiter
	// a drain exit wakes the pump so queued state writes land without input
	drain.wake = func() { send(pumpLine{wake: true}) }
	go runPump(appRoot,
		pump, ag, console, expander, rec != nil, ui, starts,
		q, lane, gate, st, editSinks, &seedToolsOnce, pushContext, hooks, &drain)

	// an argv prompt is the user's own input, recalled like a typed line. It carries no
	// editor escape, so Append sees the very text the transcript records and its secret
	// exclusion cannot diverge from the transcript-derived indexes.
	if initial := argvPrompt(args); initial != "" {
		hist.Append(initial) // durable in the workspace store for ↑/↓ and Ctrl+R
		// echo and accounting happen in the pump like every other prompt.
		send(pumpLine{kind: command.KindPrompt, rest: initial})
	}

	// teardown order is load-bearing: cancel the root, interrupt, bounded drain
	// wait, component closes. The root cancel stops the running turn and bars
	// new ones (a boundary compaction included), so the wait only covers the
	// abort fill landing. The UI closes after Driver returns, never onto a
	// restored terminal.
	//
	// Run explicitly at each loop return before finish reads the transcript, and
	// again from a defer as panic safety. The once makes the pair idempotent.
	var shutdownOnce sync.Once
	shutdown := func() {
		shutdownOnce.Do(func() {
			stopApp()
			ag.Interrupt()
			if drain.wait(shutdownDrainWait) {
				// the quiesce bound is explicit: a wedged tool cannot hang exit,
				// and hitting it is worth saying before the exit stamps
				_, _ = fmt.Fprintln(os.Stderr, "ajent: shutdown drain bound hit; exiting with the turn unsettled")
			}

			var wg sync.WaitGroup
			if sag != nil {
				wg.Add(1)
				go func() {
					defer wg.Done()
					sag.Close() // cancel every running investigation and wait briefly
				}()
			}
			if toolsReg != nil {
				toolsReg.Close() // kill background commands so none outlives the run
			}
			if mgr != nil {
				wg.Add(1)
				go func() {
					defer wg.Done()
					mgr.Close()
				}()
			}
			wg.Wait()
			if ctlSrv != nil {
				// session.exit flushes to every observer, then the socket unlinks
				ctlSrv.Close("")
			}
			close(shutdownDone)
		})
	}
	defer shutdown()

	// serve mode reads no editor lines: the nil channel blocks this case out of
	// the select and the run ends on quit alone
	var editorLines <-chan string
	if term != nil {
		editorLines = ui.Messages()
	}
	for {
		select {
		case msg, ok := <-editorLines:
			if !ok {
				// UI went away (stdin EOF): same ordered teardown as a user quit
				shutdown()
				return rec.exitLabel(), nil // drop an abandoned session, else the resume hint label
			}
			router.route(msg, true)
		case <-quit:
			shutdown()
			return rec.exitLabel(), nil // drop an abandoned session, else the resume hint label
		}
	}
}

// stagerSink returns the sink the `!` stager writes through: the run's front
// end, plus the hub in a terminal session.
func stagerSink(front agent.Sink, terminal bool, hub *sessionHub) agent.Sink {
	if !terminal {
		return front
	}
	// the stager sits outside the agent's sink list, and its output commits only
	// with the next prompt, so without the hub a controller never sees the run
	return agent.Fanout(func() []agent.Sink { return []agent.Sink{front, hub.sink()} })
}

// appendHistory records one submitted editor line on the workspace recall store;
// a nil hist is a no-op. The pasted-secret exclusion is decided here, once per
// submission and always on line.Rest (the exact text reaching the transcript), so
// a raw line's escape space cannot land an excluded value in the durable file.
func appendHistory(hist *session.EditorHistory, prefix string, msg string, line command.Line) {
	switch {
	case line.Kind == command.KindCommand:
		hist.AppendHidden(msg) // slash commands stay durable yet excluded from ↑/↓ and Ctrl+R
	case line.Kind == command.KindPrompt && session.HasSecretPrefix(prefix, line.Rest):
		// skipped from history exactly as the transcript-derived indexes drop it
	default:
		hist.Append(msg) // every prompt and !shell line recorded for recall
	}
}

// lineRouter dispatches every submitted line: shell lines stage at once,
// commands and prompts queue for the pump. Editor-coupled side effects (recall
// history, clipboard image tokens) stay behind fromEditor.
type lineRouter struct {
	ui      *hubUI
	send    func(pumpLine)
	trySend func(pumpLine) bool // non-blocking variant, remote submissions only
	stager  *command.Stager
	gate    *typingGate
	hist    *session.EditorHistory // nil when no recall store exists
}

// route parses one submitted editor line and hands it to its dispatcher.
// fromEditor marks a line that left the prompt editor. Other sources pass
// false and carry no origin.
func (r *lineRouter) route(msg string, fromEditor bool) {
	// the editor path never errors: deliver only reports a full remote queue
	_ = r.dispatch(msg, fromEditor, "", "")
}

// submit routes one line from a non-editor source, reporting a full prompt
// queue rather than blocking: the control lane must never park behind a wedged
// pump, or its priority interrupts would queue behind it. queueID carries the
// submitter's pending correlation; empty mints one in the pump.
func (r *lineRouter) submit(line, queueID, origin string) error {
	return r.dispatch(line, false, queueID, origin)
}

func (r *lineRouter) dispatch(msg string, fromEditor bool, queueID, origin string) error {
	line := command.ParseLine(msg)
	if line.Multiline {
		r.ui.Notify("multiline input sent as a prompt; /commands must be one line", tui.LevelWarn)
	}
	var blocks []llm.Block
	if fromEditor && line.Kind == command.KindPrompt {
		// image tokens become blocks, and the recorded line keeps them, so
		// recall restores the text an image rode in on. Orphaned tokens
		// (slot consumed earlier) drop here with a notice.
		var notices []string
		line.Rest, blocks, notices = pendingImages.take(line.Rest)
		for _, n := range notices {
			r.ui.Notify(n, tui.LevelWarn)
		}
	}
	// whichever surface submitted, the line records the same way: the served
	// run is the one writer of the workspace recall store both terminals read
	appendHistory(r.hist, secretPrefix, msg, line)
	switch line.Kind {
	case command.KindShell:
		r.stager.Run(line.Rest, line.Excluded)
		return nil
	case command.KindCommand:
		return r.deliver(pumpLine{kind: command.KindCommand, rest: line.Rest}, origin)
	default:
		// arm the handoff at submit time. A remote prompt arms too so a held
		// boundary treats it like a just-typed line
		r.gate.submitted()
		return r.deliver(pumpLine{kind: command.KindPrompt, rest: line.Rest,
			queueID: queueID, origin: origin, blocks: blocks}, origin)
	}
}

// deliver hands one pump line to the queue. The editor path blocks on send,
// riding its own goroutine; a remote submission tries once and reports a full
// queue so its reply fails legibly instead of wedging the control lane.
func (r *lineRouter) deliver(line pumpLine, origin string) error {
	if origin == "" || r.trySend == nil {
		r.send(line)
		return nil
	}
	if !r.trySend(line) {
		return errPromptQueueFull
	}
	return nil
}

type subagentSink struct {
	agent.NopSink
	mgr *subagent.Manager
}

func (s subagentSink) TurnStart(agent.TurnInfo) { s.mgr.Flush() }

func (s subagentSink) TurnEnd(r agent.TurnResult) {
	if r.Stop == llm.StopAborted {
		s.mgr.Interrupted()
	}
}

// resolveRoleModel is the model a role runs on, a sub-agent child or the
// permission classifier: its configured key when that resolves, else the
// session's. An empty or "default" key always inherits.
func resolveRoleModel(key string, reg *registry.Registry, st *agent.State) llm.Model {
	if !config.ModelInherits(key) {
		if r, err := reg.Resolve(key); err == nil {
			return r
		}
	}
	return st.Model
}

// roleModelWarns names every configured role model the registry cannot resolve.
// Each falls back to the session model, so a typo must not pass silently.
func roleModelWarns(set *config.Set, reg *registry.Registry) []string {
	s := set.Settings()
	var out []string
	for _, role := range []struct{ key, name string }{
		{"subagent.model", s.Subagent.Model},
		{"permissions.classifierModel", s.Permissions.ClassifierModel},
	} {
		if config.ModelInherits(role.name) {
			continue
		}
		if _, err := reg.Resolve(role.name); err != nil {
			out = append(out, fmt.Sprintf("%s: model %q unavailable, using the session model: %v", role.key, role.name, err))
		}
	}
	return out
}

// subagentPollWait resolves subagent.maxPollWait for the manager's poll
// timeout; zero falls back to pkg/subagent's built-in default.
func subagentPollWait(set *config.Set, warn func(string)) time.Duration {
	raw := set.Settings().Subagent.MaxPollWait
	if raw == "" {
		return 0
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d < 0 {
		warn(fmt.Sprintf("unknown subagent.maxPollWait %q, using the built-in default", raw))
		return 0
	}
	return d
}

// abortRunning stops a running turn Esc-style: queued prompts return to the
// editor, the stream cancels, any staged shell beside it dies too. The drain's
// between-turns window counts as running, and so does a direct dispatch parked
// in its staged-command wait: aborting cancels that wait, so the pending
// prompt never starts. Reports whether anything was stopped so callers
// can fall through to other cancel targets.
func abortRunning(ag *agent.Agent, q *steerQueue, stager *command.Stager) bool {
	if !ag.Running() && !q.drainLive() {
		return false
	}
	q.abort()
	q.cancelDrain() // release the drain's take() wait
	ag.Interrupt()
	if stager.Pending() {
		stager.Cancel() // a staged shell runs beside the turn, stop it too
	}
	return true
}

// controlLoop serves the terminal's out-of-band keys until this run ends,
// routing each through the same hub methods an out-of-process client calls.
func controlLoop(ctx context.Context, controls <-chan tui.Control, hints *hintBoard, hub *sessionHub, quitNow func()) {
	ui := hub.ui
	// the quit gesture is shared with attach's loop, labels only differ
	quit := quitArm{hints: hints, again: "ctrl+c again to quit", going: "quitting…"}
	for {
		select {
		case <-ctx.Done():
			return // the run ended; tui never closes Controls itself
		case c, ok := <-controls:
			if !ok {
				return
			}
			switch c {
			case tui.ControlClipboardImage:
				// off the control loop: a slow backend must not delay interrupts
				go func() {
					token, notice := captureClipboardImage(ctx)
					switch {
					case notice != "":
						ui.Notify(notice, tui.LevelWarn)
					case token != "":
						ui.Insert(token)
					}
				}()
			case tui.ControlCopySelection:
				// read the selection here, under lock, so it matches the press
				text, ok := ui.CopySelection()
				if !ok {
					continue // a stale ctrl+x outlived its picker: silent no-op
				}
				go func() {
					notice, level, ok := copyText(ctx, ui, text)
					if ok {
						ui.Notify(notice, level)
					}
				}()
			case tui.ControlEscape:
				hub.Interrupt()
			case tui.ControlInterrupt:
				if stopped := hub.Interrupt().String(); stopped != "" {
					if n := interruptNotice(stopped); n != "" {
						hints.ShowFor(n, "", hintNoticeTTL)
					}
					continue // something was running: the press did its work
				}
				if quit.fire() {
					// teardown still has to run, and fire said so on the hint line
					// rather than leaving "again to quit" up, which reads as a press that missed
					quitNow()
					return
				}
			case tui.ControlEOF:
				if hub.ag.Running() {
					continue // ignored while a turn streams, per the key table
				}
				quitNow()
				return
			case tui.ControlRecallQueued:
				hub.q.recall() // Alt+Up: pop the newest queued message back into the editor
			case tui.ControlModeCycle:
				hub.ModeCycle(false)
			case tui.ControlModeCycleBack:
				hub.ModeCycle(true)
			}
		}
	}
}
