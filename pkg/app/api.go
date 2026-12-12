package app

import (
	"io"

	"github.com/jentfoo/ajent/llm"
	"github.com/jentfoo/ajent/llm/registry"
	"github.com/jentfoo/ajent/pkg/config"
	"github.com/jentfoo/ajent/pkg/permit"
	"github.com/jentfoo/ajent/pkg/session"
	"github.com/jentfoo/ajent/pkg/tui"
)

// Exit codes a script can branch on. They are the same for text and json output.
const (
	ExitOK    = 0 // the turn completed and produced a final answer
	ExitUsage = 1 // bad flags, unknown model, or any setup failure before the turn
	ExitTurn  = 2 // the turn itself failed, was interrupted, or produced nothing
)

// Output shapes for a one-shot run.
const (
	OutputText = "text"
	OutputJSON = "json"
)

// ToolScope picks this invocation's permission posture: which tools a headless
// run offers the model, and the barrier mode its permission flag starts. A
// scope that names no mode leaves the configured default alone interactively,
// and runs auto+write headless (permissions.headlessMode overriding) where no
// dialog can settle a prompt and the model classifier is final. ToolScopeNone
// is a real scope, not an absence of one, so those guarantees hold as tools
// are added.
type ToolScope uint8

const (
	ToolScopeDefault   ToolScope = iota // all built-ins; headless mode from permissions.headlessMode (default auto+write)
	ToolScopeAllowAll                   // everything incl. bash; starts at allow-all
	ToolScopeReadOnly                   // verifiably read-only tools only; starts at auto
	ToolScopeAuto                       // every built-in but the core writers; starts at auto
	ToolScopeAutoWrite                  // everything incl. bash; starts at auto+write
	ToolScopeNone                       // no tools at all, built-ins and MCP alike
)

// barrierMode maps a scope onto the barrier mode its permission flag starts
// in, ok false when the scope names none and leaves the configured default
// alone. The zero Mode carries no meaning on false.
func (s ToolScope) barrierMode() (permit.Mode, bool) {
	switch s {
	case ToolScopeAllowAll:
		return permit.ModeAllowAll, true
	case ToolScopeReadOnly:
		// the offered set asks nothing, so auto never classifies unattended
		return permit.ModeAuto, true
	case ToolScopeAuto:
		return permit.ModeAuto, true
	case ToolScopeAutoWrite:
		return permit.ModeAutoWrite, true
	default:
		return 0, false
	}
}

// ResumeMode says what this run should do with saved sessions.
type ResumeMode int

const (
	ResumeNewSession  ResumeMode = iota // no flag: always a brand-new transcript
	ResumeContinue                      // --continue: auto-resume the most recent one
	ResumePick                          // bare --resume: terminal picker; headless refuses, never silent fresh
	ResumeID                            // --resume <id|name>: reopen that exact saved transcript directly
	ResumeSessionName                   // --session <name>: resume that name, creating it when new
)

// SessionResolution names the transcript CheckSessionTarget resolved, for the
// open to adopt as a locator instead of rescanning the workspace.
type SessionResolution = session.Info

// HelpDoc is one embedded document /help answers from. Only the repo-root
// package can embed README.md beside docs/features/*.md, so main constructs
// these and every run option carries the same value down to the driver.
type HelpDoc struct {
	Name string // path as the model sees it: "README.md" or "docs/features/cli.md"
	Body string
}

// HeadlessOptions carries everything main resolved before deciding not to open a UI.
type HeadlessOptions struct {
	Set        *config.Set
	Reg        *registry.Registry
	Thresholds config.ModelThresholds // per-model compaction triggers lifted from models.json
	Active     llm.Model
	SessMode   ResumeMode
	SessTarget string
	// SessResolved is the check-time resolution of SessTarget, adopted by the
	// open as a locator when it still fits the live store.
	SessResolved SessionResolution
	Warnings     []string

	Prompt     string
	Output     string // OutputText or OutputJSON
	Stats      bool
	Scope      ToolScope
	AllowTools []string
	DenyTools  []string
	// BlockAutoDenied is accepted for script parity and changes nothing: a
	// one-shot never opens an approval dialog to begin with.
	BlockAutoDenied bool

	Out      io.Writer
	Errw     io.Writer
	Provider func(llm.Model) (llm.Provider, error)
}

// RunOptions carries the parsed command line into app.Run.
type RunOptions struct {
	Model       string
	Render      string // ui.render override, "auto" means unset
	System      string // --system: replaces ajent's default prose guidance when non-empty
	Prompt      string
	Output      string // OutputText or OutputJSON
	Stats       bool
	Scope       ToolScope
	AllowTools  []string
	DenyTools   []string
	Args        []string // positional arguments, joined into a bootstrap prompt
	Serve       bool     // --serve: run with the control socket as the only front end
	Attach      string   // --attach [name|id|socket]: mirror that session's control socket
	AttachGiven bool     // --attach was given, bare or with a target
	Force       bool     // --force: with --attach take the control seat from its holder
	// BlockAutoDenied settles every ask fail-closed instead of opening an
	// approval dialog; orthogonal to Scope, which only names the starting gate.
	BlockAutoDenied bool

	// HelpDocs carries the build-embedded docs /help answers from: README plus
	// docs/features. Empty leaves /help warning that this build has no docs.
	HelpDocs []HelpDoc

	SessMode     ResumeMode
	SessTarget   string
	SessResolved SessionResolution // check-time target resolution, avoids a second scan
}

// ServeOptions carries what RunServe needs; the driver derives the rest from
// the set and registry.
type ServeOptions struct {
	Set             *config.Set
	Reg             *registry.Registry
	Thresholds      config.ModelThresholds // per-model compaction triggers lifted from models.json
	Active          llm.Model
	SessMode        ResumeMode
	SessTarget      string
	SessResolved    SessionResolution
	Warnings        []string
	Scope           ToolScope
	BlockAutoDenied bool // passes through to Driver like Scope does

	// HelpDocs carries the build-embedded docs /help answers from; empty leaves
	// /help warning that this build has no docs.
	HelpDocs []HelpDoc
}

// AttachOptions carries what RunAttach needs: the socket to follow and the
// resolved local terminal settings. The attached run opens no transcript, so
// session and model options do not apply.
type AttachOptions struct {
	Socket   string
	Mode     tui.Mode
	Color    tui.ColorProfile
	Palette  tui.Palette
	Keymap   tui.Keymap
	Warnings []string
	Force    bool // --force: take the control seat from its live holder
}
