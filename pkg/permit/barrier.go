package permit

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"

	"github.com/go-analyze/bulk"

	"github.com/jentfoo/ajent/pkg/agent"
	"github.com/jentfoo/ajent/pkg/tools"
)

// unattendedDenyReason is the one refusal for an offered call nobody approved:
// a denied or failed review, a prompter that cannot open, and an unnameable
// shell line under plain auto all read the same, so a script never parses why.
const unattendedDenyReason = "permission not given"

// maxClassifierArgs bounds a non-bash call's payload sent to auto classification,
// so a large write body never inflates the model request.
const maxClassifierArgs = 500

// elideKeep is the runes kept on each side of an over-budget payload's marker,
// sized so head, tail and any count an int can hold stay within maxClassifierArgs.
const elideKeep = 232

// Barrier gates every tool call through static classification plus an optional
// approval dialog, holding the live mode and any open dialogs.
type Barrier struct {
	mu sync.Mutex
	// announceMu serializes each mode mutation with its announcement, so a
	// superseded announcement can never publish over a newer mode. Taken
	// before mu and released after OnModeChange. The hook takes the hub
	// lock, so the two locks must not nest.
	announceMu   sync.Mutex
	mode         Mode
	dialogs      *Dialogs                   // ask-a-person paths, nil meaning unattended
	classifier   *cachedClassifier          // auto-mode verdicts for every gated call
	notice       func(string)               // transient UI notices (auto-allow)
	onModeChange func(Mode)                 // front end's live mode mirror, nil ignored
	dryRun       func(agent.ToolCall) error // registry-backed edit dry run
	ro           func(string) bool
	safe         func(agent.ToolCall) bool // config-declared safe commands, nil = none
	deny         func(agent.ToolCall) bool // config-declared denied commands, nil = none
	scope        writeScope                // auto+write's writable roots, zero allows nothing

	blockAutoDenied bool            // no dialog for a call the classifier did not approve
	grants          []string        // construction grants, re-applied after every mode change
	allows          map[string]bool // session allows by allowSessionKey
	open            []*pendingAsk   // live dialogs, re-evaluated on mode change
	warm            map[string]context.CancelFunc
}

// pendingAsk tracks one open approval dialog so a mode change can resolve it.
type pendingAsk struct {
	call       agent.ToolCall
	dlg        Dialog
	auto       bool   // an allow verdict resolved this dialog (auto mode)
	cancelAuto func() // stops a racing classification, nil when none runs
}

// Dialogs carries everything an interactive barrier needs to ask a person.
// Dialogs open only through Prompter, and every outcome flows back through
// Noter (steering notes) and Preview (the dialog's subject line). The three
// install as one unit so a prompter never exists without its note path or
// render; nil means an unattended run where no dialog can ever open.
type Dialogs struct {
	Prompter Prompter
	Noter    Noter                       // allow/deny note injection for dialog outcomes
	Preview  func(agent.ToolCall) string // enhanced dialog subject (a write's diff summary)
}

// Options carries the decision inputs a front end installs at construction.
// Mode names the starting gate, ModeSet false leaving the default allow-read.
// Grants pre-populate the session-allow memory and survive the mode changes
// that clear earned grants.
type Options struct {
	Mode       Mode // starting gate, ignored unless ModeSet
	ModeSet    bool // whether Mode overrides the default
	Grants     []string
	Dialogs    *Dialogs     // approval UI, nil meaning unattended
	Classifier ClassifierFn // required: auto-mode verdicts for every gated call
	// ClassifierModel keys the model Classifier runs on, so a verdict banked
	// under one model never serves another after a switch. Nil ignores it.
	ClassifierModel func() string
	Notice          func(string)               // required: transient status notices
	DryRun          func(agent.ToolCall) error // required: registry-backed edit dry run
	SafeCommands    []string                   // exact tool names or bash lines skipping the prompt
	DeniedCommands  []string                   // exact tool names or bash lines refused in every mode
	WriteRoots      []string                   // auto+write's writable roots, empty allowing none
	BlockAutoDenied bool                       // settle asks fail-closed instead of opening an approval dialog
	OnModeChange    func(Mode)                 // fires after every live mode change, nil ignored
}

// NewBarrier builds a Barrier from o, consulting ro for whether built-in tools
// are read-only. Classifier, Notice and DryRun are required: construction
// panics without one rather than leaving the gate unable to decide mid-run.
func NewBarrier(ro func(string) bool, o Options) *Barrier {
	if o.Classifier == nil || o.Notice == nil || o.DryRun == nil {
		panic("permit: Classifier, Notice and DryRun are required at construction")
	}
	b := &Barrier{
		mode:            ModeAllowRead,
		allows:          make(map[string]bool),
		warm:            make(map[string]context.CancelFunc),
		ro:              ro,
		grants:          o.Grants,
		dialogs:         o.Dialogs,
		classifier:      newCachedClassifier(o.Classifier, classCacheMax, o.ClassifierModel),
		notice:          o.Notice,
		onModeChange:    o.OnModeChange,
		dryRun:          o.DryRun,
		blockAutoDenied: o.BlockAutoDenied,
	}
	if len(o.WriteRoots) > 0 {
		b.scope = newWriteScope(o.WriteRoots[0], o.WriteRoots[1:]...)
	}
	if len(o.SafeCommands) > 0 {
		scope := b.scope
		b.safe = func(call agent.ToolCall) bool { return safeMatches(call, o.SafeCommands, scope) }
	}
	if len(o.DeniedCommands) > 0 {
		b.deny = func(call agent.ToolCall) bool { return DenyMatches(call, o.DeniedCommands) }
	}
	if o.ModeSet {
		b.mode = o.Mode
	}
	b.grantSessionAllowsLocked(o.Grants)
	return b
}

// grantSessionAllowsLocked keys each name as both a tool grant and a bash
// head grant, so a tool name that is also a command head covers both shapes.
// Caller holds the lock.
func (b *Barrier) grantSessionAllowsLocked(names []string) {
	for _, n := range names {
		n = strings.TrimSpace(n)
		if n == "" {
			continue
		}
		b.allows[n] = true
		if n != tools.ToolBash {
			b.allows["bash:"+n] = true
		}
	}
}

// Mode returns the current live mode.
func (b *Barrier) Mode() Mode {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.mode
}

// SetMode swaps the live mode: earned session allows reset (construction
// grants reapplied), open dialogs re-evaluate under m, and OnModeChange
// announces the flip. The announcement also fires when m already holds, so a
// viewer that missed an earlier event resyncs by naming it again. Never
// rewrites config.
func (b *Barrier) SetMode(m Mode) {
	b.announceMu.Lock() // the write and its announcement land as one step
	defer b.announceMu.Unlock()

	b.mu.Lock()
	old := b.mode
	var opens []*pendingAsk
	if old != m {
		b.mode = m
		b.resetSessionAllowsLocked() // each mode starts from its own default approvals
		opens = slices.Clone(b.open)
	}
	b.mu.Unlock()

	b.announceMode(m) // same-mode republish converges stale viewers
	if len(opens) > 0 {
		b.reevaluateOpens(m, opens)
	}
}

// Cycle advances to the next mode in order and re-evaluates open dialogs.
func (b *Barrier) Cycle() Mode { return b.rotate(true) }

// Prev steps back one mode in cycle order, with Cycle's dialog re-evaluation
// and session-allow reset.
func (b *Barrier) Prev() Mode { return b.rotate(false) }

// rotate applies one mode step from the live gate in the given direction:
// session allows never cross a mode change, open dialogs re-evaluate under
// the new mode, and the neighbour is computed under the lock so concurrent
// cycles each move from the mode they actually saw.
func (b *Barrier) rotate(next bool) Mode {
	b.announceMu.Lock() // the write and its announcement land as one step
	defer b.announceMu.Unlock()

	b.mu.Lock()
	m := b.mode
	if next {
		m = m.Next()
	} else {
		m = m.Prev()
	}
	b.mode = m
	b.resetSessionAllowsLocked() // a new mode never inherits the previous gate's approvals
	opens := slices.Clone(b.open)
	b.mu.Unlock()

	b.announceMode(m)
	if len(opens) > 0 {
		b.reevaluateOpens(m, opens)
	}
	return m
}

// announceMode fires the front end's mode mirror, so a barrier-chosen flip
// still reaches the status line and controllers. Construction-immutable, read
// without the lock.
func (b *Barrier) announceMode(m Mode) {
	if b.onModeChange != nil {
		b.onModeChange(m)
	}
}

// reevaluateOpens settles dialogs still open after a mode change: the new mode's
// static verdict may allow one outright, and any racing auto classification is
// cancelled since the mode that launched it no longer decides.
func (b *Barrier) reevaluateOpens(m Mode, opens []*pendingAsk) {
	b.mu.Lock()
	cancels := make([]func(), 0, len(opens))
	for _, pa := range opens {
		if pa.cancelAuto != nil {
			cancels = append(cancels, pa.cancelAuto)
			pa.cancelAuto = nil
		}
	}
	b.mu.Unlock()
	for _, cancel := range cancels {
		cancel()
	}

	g := b.gateFor(m)
	for _, pa := range opens {
		if g.staticVerdict(context.Background(), pa.call).Action == tools.ActionAllow {
			pa.dlg.Resolve(int(optAllow))
		}
	}
}

// resetSessionAllowsLocked clears earned session memory so a mode change never
// carries one gate level's approvals into another, then re-applies the
// construction grants, which hold across modes. Caller holds the lock.
func (b *Barrier) resetSessionAllowsLocked() {
	clear(b.allows)
	b.grantSessionAllowsLocked(b.grants)
}

// Guard returns the static gate: user-initiated and allow-all always permit,
// rejections deny with guidance, and block-all asks even for reads. Never blocks.
func (b *Barrier) Guard() tools.Guard {
	return func(ctx context.Context, call agent.ToolCall) tools.Decision {
		return b.gateNow().staticVerdict(ctx, call)
	}
}

// Prefetch starts background classification for every call in calls that would
// reach the model classifier at ask time, so a later approval dialog consumes a
// ready verdict instead of waiting on a fresh request.
// Identical subjects share one request, launched goroutines observe ctx so an
// abort stops them, and answering the dialog a request fronts cancels it.
// Never blocks.
func (b *Barrier) Prefetch(ctx context.Context, calls []agent.ToolCall) {
	g := b.gateNow()
	for _, call := range calls {
		if !b.classifyCall(g.mode, call.Name) {
			continue // core writer or non-auto mode: never classified at ask time either
		}
		if call.Name == tools.ToolBash && !g.mode.allowsWrites() &&
			!nameableForModel(bashCommand(call.Input)) {
			continue // plain auto refuses unnameable lines, never the model
		}
		if g.staticVerdict(ctx, call).Action != tools.ActionAsk {
			continue // statically resolved (read-only, config safe/deny, write scope): no model
		}
		if _, ok := b.sessionAllowed(call); ok {
			continue // an allow-for-session grant already covers it: no dialog, no model
		}
		b.startWarm(ctx, classifySubject(g.mode, call))
	}
}

// startWarm launches one prefetched classification for s, deduped by subject.
func (b *Barrier) startWarm(ctx context.Context, s Subject) {
	key := s.key()
	wctx, cancel := context.WithCancel(ctx)
	b.mu.Lock()
	if _, ok := b.warm[key]; ok {
		b.mu.Unlock()
		cancel() // one request serves every dialog with this subject
		return
	}
	b.warm[key] = cancel
	b.mu.Unlock()
	go func() {
		defer cancel()
		b.classifier.Classify(wctx, s) // warms the LRU, unsure never cached
		b.mu.Lock()
		delete(b.warm, key) // only the owner removes, startWarm never overwrites
		b.mu.Unlock()
	}()
}

// cancelWarm stops the prefetched classification for s, if one still runs.
func (b *Barrier) cancelWarm(s Subject) {
	b.mu.Lock()
	defer b.mu.Unlock()

	if cancel, ok := b.warm[s.key()]; ok {
		cancel()
	}
}

// cachedVerdict returns a verdict already banked for s, ok false on a miss. It
// never blocks and never starts a request.
func (b *Barrier) cachedVerdict(s Subject) (Class, bool) {
	return b.classifier.peek(s)
}

// holdForDialog waits out typing so the next Open never steals focus from a
// draft, returning early on an allow verdict. It returns the unconsumed verdict
// channel (nil once a verdict landed) and whether that verdict allows.
// verdict may be nil, which never selects.
func holdForDialog(ctx context.Context, p Prompter, verdict <-chan Class) (<-chan Class, bool) {
	holdCtx, cancel := context.WithCancel(ctx)
	defer cancel() // releases the hold when a verdict wins the race
	held := make(chan struct{})
	go func() { p.Hold(holdCtx); close(held) }()
	for {
		select {
		case <-ctx.Done(): // a stuck Hold must not deadlock the ask
			return nil, false
		case <-held: // typing settled, the dialog may open
			select { // a verdict racing the pause settles here, not in a flash dialog
			case c := <-verdict:
				return nil, c == ClassAllow && ctx.Err() == nil
			default:
				return verdict, false
			}
		case c := <-verdict:
			if c == ClassAllow && ctx.Err() == nil {
				return nil, true
			}
			verdict = nil // deny/unsure needs a person, keep holding
		}
	}
}

// Asker resolves a guard's ask into allow or deny. It consults session allows,
// holds the prompter while the user types, then opens an approval dialog. In the
// auto modes a concurrent classification can approve the call without a dialog.
// With BlockAutoDenied no dialog exists: anything short of a classifier allow
// settles as an unattended run's ask would.
func (b *Barrier) Asker() tools.Asker {
	return func(ctx context.Context, call agent.ToolCall) tools.Decision {
		g := b.gateNow()
		m := g.mode

		if _, ok := b.sessionAllowed(call); ok {
			return allowDecision()
		}

		// the guard's ask can predate a mode change landing in the dispatch gap,
		// and this snapshot already names the new gate, so a verdict that allows
		// outright never opens a dialog
		if g.staticVerdict(ctx, call).Action == tools.ActionAllow {
			return allowDecision()
		}

		if b.dialogs == nil { // nobody to ask; the auto modes still get a verdict
			return b.unattendedAsk(ctx, call)
		}

		// block-autodenied: no approval dialog exists, so any non-allow verdict
		// settles fail-closed exactly as an unattended run's would. Prefetch has
		// still warmed the cache, so a banked verdict resolves at once.
		if g.blockAutoDenied {
			d := b.unattendedAsk(ctx, call)
			if d.Action != tools.ActionAllow && ctx.Err() == nil { // an abort explains itself, like the dialog path
				b.autoDenyNotice()
			}
			return d
		}

		// the auto modes classify the call while the user types, the verdict racing
		// the hold and the open dialog. A verdict Prefetch already banked answers
		// synchronously (no goroutine), an allow running the tool without a draft.
		var classifierCtx context.Context
		cancel := func() {}
		var subject Subject
		var verdict <-chan Class
		if b.classifyCall(m, call.Name) {
			subject = classifySubject(m, call)
			if c, ok := b.cachedVerdict(subject); ok {
				// banked: allow approves at once, deny/unsure still needs a person
				if c == ClassAllow && ctx.Err() == nil && b.Mode() == m {
					b.resolveNotice("once", true)
					return allowDecision()
				}
			} else {
				classifierCtx, cancel = context.WithCancel(ctx)
				ch := make(chan Class, 1)
				verdict = ch
				go func() { ch <- b.classifier.Classify(classifierCtx, subject) }()
			}
		}
		stop := func() { cancel(); b.cancelWarm(subject) }

		// the hold defers the dialog while the user types; an allow verdict ends it
		// at once, so an AI-approved tool runs mid-keystroke
		var allowed bool
		verdict, allowed = holdForDialog(ctx, b.dialogs.Prompter, verdict)
		if (verdict != nil || allowed) && b.Mode() != m {
			// a mode change since the snapshot: the racing (or winning) verdict no
			// longer speaks for the gate, so only a person or the new mode may allow
			stop()
			verdict, allowed = nil, false
		}
		if allowed {
			stop()
			b.resolveNotice("once", true)
			return allowDecision()
		}
		if ctx.Err() != nil { // aborted during the hold, nobody left to ask
			stop()
			return tools.Deny(unattendedDenyReason)
		}

		dlg, err := b.dialogs.Prompter.Open(promptText(m, call.Name), b.dialogSubject(call), buildOptions(m, call.Name, bashCommand(call.Input)))
		if err != nil || dlg == nil {
			// no dialog can open (plain render, a UI that went away): settle the ask
			// exactly as a run without a prompter would, so permission behavior follows
			// "can this session open a dialog", never which front end is attached
			d := b.unattendedAsk(ctx, call)
			stop()
			return d
		}

		b.mu.Lock()
		pa := &pendingAsk{call: call, dlg: dlg}
		if verdict != nil && classifierCtx.Err() == nil {
			pa.cancelAuto = cancel // registered with the dialog so SetMode cannot miss it
		}
		b.open = append(b.open, pa)
		mNow := b.mode                             // same-lock capture so a concurrent SetMode/Cycle is ordered against registration
		stale := mNow != m && pa.cancelAuto != nil // SetMode swept before this dialog existed
		if stale {
			pa.cancelAuto = nil
		}
		b.mu.Unlock()

		// stop() at Wait's return cancels again; context cancel is idempotent
		if stale {
			cancel() // the mode that launched the verdict no longer decides
		}

		// a Shift+Tab landed between Open and registration, so re-evaluate under the new mode.
		if mNow != m && b.gateFor(mNow).staticVerdict(ctx, call).Action == tools.ActionAllow {
			dlg.Resolve(int(optAllow))
		}

		if verdict != nil && classifierCtx.Err() == nil {
			go func() {
				// a user answer cancels the context, skipping both the resolve and its
				// auto-allowed report so a denial is never claimed as auto-allowed.
				if c := <-verdict; c != ClassAllow || classifierCtx.Err() != nil {
					return
				}
				b.mu.Lock()
				pa.auto = true // set before Resolve so Wait's return already sees it
				b.mu.Unlock()
				dlg.Resolve(int(optAllow)) // first resolver wins, a keystroke beats this
			}()
		}

		idx, werr := dlg.Wait(ctx)
		stop() // the user answered or gave up, stop the classification and its prefetch

		b.mu.Lock()
		auto := pa.auto
		b.open = bulk.SliceFilterInPlace(func(p *pendingAsk) bool { return p != pa }, b.open)
		b.mu.Unlock()

		if werr != nil {
			if errors.Is(werr, ErrDenied) {
				return tools.Deny("denied by user")
			}
			return tools.Deny(unattendedDenyReason)
		}
		// map the answer under the ask-time mode the dialog was built with
		return b.resolveChoice(ctx, m, call, idx, auto)
	}
}

// unattendedAsk decides a prompted call with no UI: the auto modes take the
// model verdict as final, every other mode has nobody to decide. auto+write
// judges every bash call the dialog path would, plain auto only nameable lines.
// The live gate is snapshotted so a mode change since the asker entered still
// applies.
func (b *Barrier) unattendedAsk(ctx context.Context, call agent.ToolCall) tools.Decision {
	g := b.gateNow()
	if g.staticVerdict(ctx, call).Action == tools.ActionAllow {
		return allowDecision()
	}
	m := g.mode
	// a core writer never classifies, so an offered one outside auto+write's scope
	// is withheld by the gate itself rather than left to a missing UI. classifyCall
	// denying it lands on the same refusal below
	if !b.classifyCall(m, call.Name) {
		return tools.Deny(unattendedDenyReason)
	}
	// plain auto's read-only verdict never blesses a line the barrier cannot
	// name, auto+write's write consent covering the model instead
	if call.Name == tools.ToolBash && !m.allowsWrites() &&
		!nameableForModel(bashCommand(call.Input)) {
		return tools.Deny(unattendedDenyReason)
	}
	switch b.classifier.Classify(ctx, classifySubject(m, call)) {
	case ClassAllow:
		if ctx.Err() != nil { // the run ended under the verdict, nothing left to allow
			return tools.Deny(unattendedDenyReason)
		}
		// a verdict from a replaced mode counts only when the live gate allows,
		// mirroring the dialog path's racing-verdict discard
		if b.Mode() != m && b.gateNow().staticVerdict(ctx, call).Action != tools.ActionAllow {
			return tools.Deny(unattendedDenyReason)
		}
		b.resolveNotice("once", true)
		return allowDecision()
	default:
		// a deny verdict and an errored review both leave no permission: fail closed
		return tools.Deny(unattendedDenyReason)
	}
}

// resolveChoice maps a dialog answer to an allow/deny decision and applies its
// side effects (mode lift, session memory, note injection). m is the ask-time
// mode the option list was built under; displayIdx is the position in the
// rendered list, translated through optionActions so Deny on a plain command
// still refuses.
func (b *Barrier) resolveChoice(ctx context.Context, m Mode, call agent.ToolCall, displayIdx int, auto bool) tools.Decision {
	actions := optionActions(m, call.Name, bashCommand(call.Input))
	if displayIdx >= 0 && displayIdx < len(actions) {
		switch actions[displayIdx] {
		case optAllow:
			b.resolveNotice("once", auto)
			return allowDecision()
		case optAllowNote:
			if note, ok := b.dialogs.Prompter.Reason(ctx, "note for allowing"); ok && strings.TrimSpace(note) != "" {
				b.noteAllowed(call, note)
			}
			b.resolveNotice("once", auto)
			return allowDecision()
		case optModeSwitch:
			// lift the gate, then allow, covering a write still outside the roots
			b.SetMode(ModeAutoWrite) //nolint:contextcheck // SetMode is synchronous and deliberately ctx-less
			b.modeNotice(ModeAutoWrite)
			return allowDecision()
		case optAllowSession:
			if keys, ok := b.allowSessionKeys(call); ok && len(keys) > 0 {
				b.mu.Lock()
				for _, k := range keys {
					b.allows[k] = true
				}
				b.mu.Unlock()
			}
			b.resolveNotice("session", auto)
			return allowDecision()
		}
	}
	// default and any out-of-range answer refuse, prompting for a reason when one is available.
	var reason string
	if r, ok := b.dialogs.Prompter.Reason(ctx, "reason for denying"); ok {
		reason = strings.TrimSpace(r)
	}
	b.noteDenied(call, reason) // a typed denial reason reaches the model as a user message
	if reason == "" {
		return tools.Deny("denied by user")
	}
	return tools.Deny("denied by user: " + reason)
}

// allowSessionKeys returns the keys an "allow for session" remembers: the tool name,
// or one "bash:<name>" per identifiable non-readonly command. (nil,false) when the
// line offers no session memory (redirect/substitution, unnameable head).
func (b *Barrier) allowSessionKeys(call agent.ToolCall) ([]string, bool) {
	if call.Name != tools.ToolBash {
		return []string{call.Name}, true // tool name for non-bash
	}
	names, ok := sessionNames(bashCommand(call.Input))
	if !ok || len(names) == 0 {
		return nil, false // complex compound: no named grant to remember
	}
	keys := make([]string, 0, len(names))
	for _, n := range names {
		keys = append(keys, "bash:"+n)
	}
	return keys, true
}

// sessionAllowed checks the in-memory allow sets for a call. The returned string
// is empty when no grant matched, ok distinguishing a match from none. A named grant
// covers a plain command and any compound whose non-readonly heads are all granted;
// the bare `bash` grant covers every nameable shell call except a network redirect;
// a line no grant covers (redirect/substitution, unnameable head) never matches, so
// it re-prompts every time.
func (b *Barrier) sessionAllowed(call agent.ToolCall) (string, bool) {
	cmd := bashCommand(call.Input)
	if call.Name == tools.ToolBash {
		s := scanCommand(cmd)
		if s.HasNetworkRedirect() {
			return "", false // an outbound connection is never grant-covered
		}
		// a grant never blesses a write the barrier cannot place: redirect lines
		// match grants only where writes are in play and every target resolves in
		// scope, plain auto being read-only no matter the roots
		if len(s.Redirects) > 0 {
			if !b.Mode().allowsWrites() || !b.scope.redirectsInScope(call.Input, s) {
				return "", false
			}
		}
	}
	if call.Name != tools.ToolBash || !compound(cmd) { // plain command or non-bash tool
		key := allowSessionKey(call)

		b.mu.Lock()
		defer b.mu.Unlock()

		if b.allows[key] || call.Name == tools.ToolBash && b.allows[tools.ToolBash] {
			return key, true
		}
		// a head grant covers every line the key narrowed beyond it
		if h, _, ok := strings.Cut(strings.TrimPrefix(key, "bash:"), " "); ok && b.allows["bash:"+h] {
			return key, true
		}
		return key, false
	}

	heads, ok := compoundGoverningHeads(cmd)
	if !ok || len(heads) == 0 {
		return "", false // unidentifiable: no grant can cover it, re-prompt
	}

	b.mu.Lock()
	granted := maps.Clone(b.allows)
	b.mu.Unlock()

	for _, h := range heads {
		// the bare `bash` grant stands in for any head a compound could name,
		// and a head grant covers every line its subcommand narrowing keys
		if granted["bash:"+h] || granted[tools.ToolBash] {
			continue
		}
		if head, _, ok := strings.Cut(h, " "); ok && granted["bash:"+head] {
			continue
		}
		return "", false // an ungranted head: re-prompt
	}
	return "session", true // every governing command is granted by name
}

// noteAllowed injects a steering note naming what was allowed and why.
func (b *Barrier) noteAllowed(call agent.ToolCall, note string) {
	if strings.TrimSpace(note) == "" {
		return
	}
	b.dialogs.Noter("Allowed with note: " + strings.TrimSpace(note))
}

// noteDenied injects a denial reason as a user message so the model sees why a
// call was refused, mirroring allow-with-note, an empty reason injecting nothing.
func (b *Barrier) noteDenied(call agent.ToolCall, reason string) {
	if strings.TrimSpace(reason) == "" {
		return
	}
	b.dialogs.Noter("Denied with note: " + strings.TrimSpace(reason))
}

// classifyCall reports whether mode sends this call to the model classifier:
// the auto modes judge bash and MCP/extension calls (with their metadata). A
// core writer never goes to the model.
func (b *Barrier) classifyCall(m Mode, name string) bool {
	switch m {
	case ModeAuto, ModeAutoWrite:
		if name == tools.ToolBash {
			return true
		}
		_, isWrite := coreWriteTools[name]
		return !isWrite // MCP and other extension tools, judged with their metadata
	default:
		return false
	}
}

// classifySubject builds the classifier's subject for call: the bash command,
// or the tool name plus its elided arguments for any other (MCP) tool.
// AllowWrite selects the workspace rule set, and only for a shell command.
func classifySubject(m Mode, call agent.ToolCall) Subject {
	if call.Name == tools.ToolBash {
		// the declared cwd rebases every relative path, so the model must see it
		return Subject{
			Name:       tools.ToolBash,
			Args:       bashCommand(call.Input),
			Cwd:        bashCwd(call.Input),
			AllowWrite: m.allowsWrites(),
		}
	}
	full := strings.TrimSpace(string(call.Input))
	args, elided := elideClassifierArgs(full)
	s := Subject{Name: call.Name, Args: args}
	if elided {
		s.Digest = argsDigest(full) // past the clip the rendering alone no longer identifies the payload
	}
	return s
}

// elideClassifierArgs bounds s to maxClassifierArgs runes, keeping head and tail
// around a marker naming the withheld count, so the classifier sees both ends of
// a large payload and knows text was hidden rather than absent. The bool reports
// whether anything was cut.
func elideClassifierArgs(s string) (string, bool) {
	r := []rune(s)
	if len(r) <= maxClassifierArgs {
		return s, false
	}
	mid := fmt.Sprintf("…[%d chars elided]…", len(r)-2*elideKeep)
	return string(r[:elideKeep]) + mid + string(r[len(r)-elideKeep:]), true
}

// argsDigest hashes a full payload so two calls sharing an elided rendering never
// share one cached verdict. sha256 truncated to 128 bits keeps collision work
// beyond anything a model could search.
func argsDigest(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:16])
}

// resolveNotice reports how an approved call was granted, replacing the dialog's
// generic prompt echo with a descriptive outcome line.
func (b *Barrier) resolveNotice(scope string, auto bool) {
	b.mu.Lock()
	n := b.notice
	b.mu.Unlock()
	switch {
	case auto:
		n("Tool auto allowed")
	case scope == "session":
		n("Tool allowed for session")
	default:
		n("Tool call allowed this time")
	}
}

// modeNotice reports a barrier-chosen flip, the same text a Shift+Tab cycle shows.
func (b *Barrier) modeNotice(m Mode) {
	b.mu.Lock()
	n := b.notice
	b.mu.Unlock()

	n("permissions mode: " + m.String())
}

// autoDenyNotice reports one auto-denied call where a dialog no longer opens,
// so an interactive user sees why the tool never ran.
func (b *Barrier) autoDenyNotice() {
	b.mu.Lock()
	n := b.notice
	b.mu.Unlock()

	n("Tool auto denied")
}

// gate is the barrier's decision state, snapshotted under the lock so a verdict
// never races a Set* installer.
type gate struct {
	mode            Mode
	ro              func(string) bool
	dryRun          func(agent.ToolCall) error
	safe            func(agent.ToolCall) bool
	deny            func(agent.ToolCall) bool
	scope           writeScope
	blockAutoDenied bool
}

// gateFor snapshots the decision state alongside mode.
func (b *Barrier) gateFor(m Mode) gate {
	b.mu.Lock()
	defer b.mu.Unlock()

	return gate{mode: m, ro: b.ro, dryRun: b.dryRun, safe: b.safe, deny: b.deny,
		scope: b.scope, blockAutoDenied: b.blockAutoDenied}
}

// gateNow snapshots the decision state with the live mode.
func (b *Barrier) gateNow() gate {
	b.mu.Lock()
	defer b.mu.Unlock()

	return gate{mode: b.mode, ro: b.ro, dryRun: b.dryRun, safe: b.safe, deny: b.deny,
		scope: b.scope, blockAutoDenied: b.blockAutoDenied}
}

// staticVerdict computes the guard's verdict for call under mode without blocking.
// Precedence is load-bearing: user-initiation allows first, outranking even a
// configured denial (a staged ! line is exempt in every permission mode). A config
// denied command refuses next, before allow-all or any scope grant.
func (g gate) staticVerdict(ctx context.Context, call agent.ToolCall) tools.Decision {
	m := g.mode
	// a user-issued ! line runs regardless of config denial or mode
	if tools.IsUserInitiated(ctx) {
		return tools.Allow(call)
	}
	// a config-declared denied command is refused outright in every mode.
	if g.deny != nil && g.deny(call) {
		return tools.Deny(deniedReason(call))
	}
	if m.allowsEverything() {
		return tools.Allow(call)
	}
	// workspace-confined writes run before Classify, which always prompts a core writer
	if m.allowsWrites() && g.scope.allows(call) {
		return tools.Allow(call)
	}
	switch Classify(call, g.ro) {
	case VerdictReject:
		return tools.Deny(rejectionReason(call))
	case VerdictPrompt:
		// a doomed edit runs so its natural error surfaces instead of prompting,
		// even under block-all where approval cannot change the outcome
		if g.doomedEdit(call) {
			return tools.Allow(call)
		}
		// a config-declared safe command skips the prompt, otherwise ask. A hard
		// reject above is never overridable, so sed -i stays refused.
		if g.safe == nil || !g.safe(call) {
			return askDecision()
		}
	}
	// VerdictAllow, or a Prompt matched by a configured safe command: auto-run
	// unless block-all prompts everything (reads included).
	if m == ModeBlockAll {
		return askDecision()
	}
	return tools.Allow(call)
}

// doomedEdit reports whether the edit tool's dry run predicts the call will fail,
// so its natural error reaches the model instead of a prompt that cannot matter.
func (g gate) doomedEdit(call agent.ToolCall) bool {
	return call.Name == "edit" && g.dryRun(call) != nil
}

// argvCovers reports whether toks start with any configured entry's resolved
// tokens, so quoting or escaping the head ("git" push, git pus\x68) cannot slip
// past a list. Deny matching folds the line head through stripPath on purpose:
// a refusal may over-match. The safe list compares heads literally instead,
// through safeArgvCovers. Both resolve tokens through tokenizeRaw, the same
// argv view the sed/awk/git checkers match on; an entry longer than the line
// can never match. Never mutates toks.
func argvCovers(toks []string, cmds []string) bool {
	return entriesCoverArgv(toks, cmds, stripPath)
}

// CommandRefused reports whether the deny configuration refuses bash cmd at
// all: the bare invocation matches an entry, or an entry runs cmd with
// arguments. Callers advertising example commands use it to hide anything the
// barrier would question.
func CommandRefused(cmd string, denied []string) bool {
	if len(denied) == 0 {
		return false
	}
	if entryCovered(cmd, denied) {
		return true
	}
	return slices.ContainsFunc(denied, func(e string) bool {
		fields := strings.Fields(e)
		return len(fields) > 0 && fields[0] == cmd
	})
}

// safeMatches reports whether call is named by a configured safe command: an exact
// tool name (or an MCP server namespace, covering every `srv__*` tool it exposes)
// for any non-bash tool, or, for bash, the trimmed command line matched as a
// token-boundary prefix, so "git" covers every git invocation and "git status"
// its subcommands. A compound line matches only when every component is either a
// listed entry or verifiably read-only (mirroring allSegmentsReadOnly's
// all-or-nothing gate), so an appended write never rides in. Redirect targets
// must resolve in scope, the zero scope allowing none. write/edit can never
// be listed, so no config entry overrides a known writer.
func safeMatches(call agent.ToolCall, cmds []string, scope writeScope) bool {
	if _, isWrite := coreWriteTools[call.Name]; isWrite {
		return false
	}
	for _, e := range cmds {
		e = strings.TrimSpace(e)
		if e == "" {
			continue
		}
		if call.Name != tools.ToolBash && toolNameCovered(call.Name, e) {
			return true
		}
	}
	if call.Name == tools.ToolBash {
		return safeBashLine(bashCommand(call.Input), cmds, scope, call.Input)
	}
	return false
}

// safeBashLine reports whether a bash line is covered by configured entries. A
// single command matches on the token-boundary prefix of its trimmed text, while
// a compound (control operators or substitution) requires every component to be
// either a listed entry or verifiably read-only, so "make lint" can never
// smuggle in an appended write. Redirect targets must resolve in scope from
// every cd baseline, the zero scope allowing none.
func safeBashLine(cmd string, cmds []string, scope writeScope, input json.RawMessage) bool {
	s := scanCommand(cmd)
	if s.HasUnsafeOp || s.RedirectsUnresolved() { // substitution defeats analysis
		return false
	}
	if len(s.Redirects) > 0 && !scope.redirectsInScope(input, s) {
		return false
	}
	if !s.HasSplitOp && len(s.Segments) <= 1 {
		return entryCovered(strings.TrimSpace(cmd), cmds) || bareEntryCoversArgv(cmd, cmds)
	}
	for i, seg := range s.Segments {
		var rw string
		if i < len(s.Raw) { // Segments and Raw stay index-aligned from pushSegment
			rw = s.Raw[i]
		}
		if entryCovered(seg, cmds) || bareEntryCoversArgv(rw, cmds) || segmentIsReadOnly(seg, rw) {
			continue
		}
		return false
	}
	return true
}

// bareEntryCoversArgv reports whether raw starts with a configured entry at a
// token boundary under a slash-free head: the file behind a path-qualified one
// need not be what its basename suggests, so a safe command never blesses a
// binary planted under an allowlisted name. A launcher prefix is resolved past
// where the grammar allows, an unknown flag leaving the launcher heading tokens
// no entry names. Deny entries keep folding basenames (argvCovers), a refusal
// over-matching on purpose.
func bareEntryCoversArgv(raw string, cmds []string) bool {
	toks := tokenizeRaw(raw)
	if len(toks) == 0 || strings.Contains(toks[0], "/") {
		return false
	}
	if safeArgvCovers(toks, cmds) {
		return true
	}
	unwrapped := unwrapLaunchers(toks)
	h := firstToken(unwrapped)
	if len(unwrapped) == len(toks) || h == "" || strings.Contains(h, "/") {
		return false // grammar refused or the wrapped head is path-qualified
	}
	return safeArgvCovers(unwrapped, cmds)
}

// safeArgvCovers is the allow-side twin of argvCovers: heads compare exactly,
// so a listed entry covers only its own literal spelling and stripPath's .sh
// fold cannot bless a differently-named script on PATH.
func safeArgvCovers(toks []string, cmds []string) bool {
	return entriesCoverArgv(toks, cmds, nil)
}

// entriesCoverArgv runs the shared token-prefix loop, toks[0] compared as fold
// resolves it (nil compares literally).
func entriesCoverArgv(toks []string, cmds []string, fold func(string) string) bool {
	if len(toks) == 0 {
		return false
	}
	head := toks[0]
	if fold != nil {
		head = stripPath(head)
	}
	for _, e := range cmds {
		et := tokenizeRaw(strings.TrimSpace(e))
		if len(et) == 0 || len(et) > len(toks) || et[0] != head {
			continue
		}
		if slices.Equal(toks[1:len(et)], et[1:]) {
			return true
		}
	}
	return false
}

// entryCovered reports whether line starts with a configured command at a token boundary.
func entryCovered(line string, cmds []string) bool {
	return slices.ContainsFunc(cmds, func(e string) bool {
		return commandHasPrefix(line, strings.TrimSpace(e))
	})
}

// toolNameCovered reports whether a non-bash tool name is covered by a configured
// entry: the exact tool name, or (when the entry names an MCP server namespace,
// tools are registered server__tool) every tool that server exposes. An extension
// whose own name carries __ still matches exactly.
func toolNameCovered(name, e string) bool {
	if name == e {
		return true
	}
	return strings.HasPrefix(name, e+"__")
}

// commandHasPrefix reports whether cmd starts with prefix at a token boundary, so
// "git status" matches any git-status subcommand but "cat" never matches "catalog".
func commandHasPrefix(cmd, prefix string) bool {
	cmd = strings.TrimSpace(cmd)
	if !strings.HasPrefix(cmd, prefix) {
		return false
	}
	rest := cmd[len(prefix):]
	if rest == "" {
		return true
	}
	switch rest[0] { // a boundary ends the matched token, a letter continues it
	case ' ', '\t', ';', '|', '&', '<', '>':
		return true
	default:
		return false
	}
}

// rejectionReason names what was refused and why, guiding the model.
func rejectionReason(call agent.ToolCall) string {
	if call.Name == tools.ToolBash {
		return "refused: in-place write (sed -i); use the edit tool instead"
	}
	return "refused: " + call.Name
}

// deniedReason names a config-denied command and why, guiding the model.
func deniedReason(call agent.ToolCall) string {
	if call.Name == tools.ToolBash {
		return "denied by configuration, ask user to run if necessary"
	}
	return "refused: " + call.Name
}

// promptText is the dialog's question line for a mode and tool.
func promptText(m Mode, name string) string {
	if m == ModeBlockAll { // block-all genuinely prompts everything
		return "block-all permits nothing without approval. Run this?"
	}
	return fmt.Sprintf("Allow `%s` tool call?", name)
}

// allowDecision builds an allow decision (no reason needed).
func allowDecision() tools.Decision { return tools.Decision{Action: tools.ActionAllow} }

// askDecision asks for approval, the asker resolving it into allow or deny.
func askDecision() tools.Decision { return tools.Decision{Action: tools.ActionAsk} }
