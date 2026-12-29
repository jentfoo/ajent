package config

// Settings is the typed surface of every configuration layer. Enum valued keys
// are stored as their text names and parsed by the caller (llm.ParseLevel,
// llm.ParseRetain, tui.ParseMode, tools.ParseDiffEcho).
type Settings struct {
	Model       string      `json:"model,omitempty"`
	Reasoning   Reasoning   `json:"reasoning,omitzero"`
	Agent       Agent       `json:"agent,omitzero"` // turn loop (pkg/agent)
	Tools       Tools       `json:"tools,omitzero"`
	Permissions Permissions `json:"permissions,omitzero"` // enforced by the tool guard chain
	Compaction  Compaction  `json:"compaction,omitzero"`
	Subagent    Subagent    `json:"subagent,omitzero"` // research sub-agents
	UI          UI          `json:"ui,omitzero"`
	Images      Images      `json:"images,omitzero"`  // image capture and delivery
	Control     Control     `json:"control,omitzero"` // local control socket surface

	// DisableUpdateCheck turns off the startup update-available notice.
	DisableUpdateCheck bool `json:"disableUpdateCheck,omitzero"`
}

// Reasoning is the session reasoning choice. Level and Retain are text names.
type Reasoning struct {
	Level  string `json:"level,omitempty"`  // llm.Level name
	Retain string `json:"retain,omitempty"` // llm.RetainPolicy name
	Budget int    `json:"budget,omitempty"`
	Hide   bool   `json:"hide,omitzero"` // true hides thinking from the UI, shown by default
}

// Agent configures the turn loop. MaxSteps optionally caps one turn's
// tool-calling iterations, and absent or <= 0 (the zero value) means unlimited.
type Agent struct {
	MaxSteps    int `json:"maxSteps,omitempty"`
	TurnRetries int `json:"turnRetries,omitempty"` // failed model call re-requests, <= 0 takes the default
	// SystemPrompt replaces ajent's default prose guidance when set.
	// Environment facts, project instructions and snippets still follow.
	SystemPrompt string `json:"systemPrompt,omitempty"`
}

// Tools configures the enabled set and output bounds.
type Tools struct {
	Enabled []string `json:"enabled,omitempty"`
	// ShellCommands names extra shell commands the bash tool description may
	// advertise when bash is enabled. PATH probing and deny filtering happen at
	// startup in pkg/app.
	ShellCommands []string `json:"shellCommands,omitempty"`
	// DiffEcho names when write/edit results echo a unified diff of the change.
	DiffEcho string     `json:"diffEcho,omitempty"`
	Limits   ToolLimits `json:"limits,omitzero"`
}

// ToolLimits is the configurable subset of pkg/tools' built-in output bounds,
// one Limit per tool. A zero field leaves that dimension at its default.
type ToolLimits struct {
	Bash      Limit `json:"bash,omitzero"`
	Read      Limit `json:"read,omitzero"`
	Find      Limit `json:"find,omitzero"`
	Grep      Limit `json:"grep,omitzero"`
	Ls        Limit `json:"ls,omitzero"`
	Git       Limit `json:"git,omitzero"`   // shared by git_status/log/show/diff
	Other     Limit `json:"other,omitzero"` // tools without their own bound (MCP, extensions)
	RefInject Limit `json:"refInject,omitzero"`
	RefTotal  Limit `json:"refTotal,omitzero"`
}

// Limit bounds one tool's output. A zero field means that dimension is unbounded.
type Limit struct {
	Lines int `json:"lines,omitempty"`
	Bytes int `json:"bytes,omitempty"`
}

// Compaction tunes automatic context reduction. Threshold is the fraction of the
// window (or an absolute token count) at which it fires. MinSteps and
// VerbatimFraction bound the recent work a compaction keeps verbatim: at least
// MinSteps steps whatever they weigh, extended with older steps while the kept
// region stays within VerbatimFraction of the threshold.
type Compaction struct {
	Auto             bool    `json:"auto,omitzero"`
	Threshold        float64 `json:"threshold,omitzero"`
	MinSteps         int     `json:"minSteps,omitzero"`
	VerbatimFraction float64 `json:"verbatimFraction,omitzero"`
}

// Subagent configures research sub-agents.
type Subagent struct {
	// Model is the model key children run on. Empty or "default" inherits the
	// session model (ModelInherits), so a /model switch moves children too.
	Model string `json:"model,omitempty"`
	// MaxConcurrent and MaxSteps are startup-only: an override reaches a later
	// run (/reload reports it), never the live manager.
	MaxConcurrent int `json:"maxConcurrent,omitempty"`
	// MaxPollWait is how long one agent_poll blocks before reporting the job
	// still running: a Go duration string ("20m", "90s"), empty takes the
	// built-in default. Read once when pkg/app builds the manager.
	MaxPollWait string `json:"maxPollWait,omitempty"`
	// MaxSteps caps one child turn's tool-calling iterations, <= 0 means unlimited.
	MaxSteps int `json:"maxSteps,omitempty"`
}

// UI configures the terminal surface.
type UI struct {
	Render string `json:"render,omitempty"` // tui.Mode name
	Color  string `json:"color,omitempty"`  // tui.ColorProfile name
	Theme  string `json:"theme,omitempty"`  // tui.Palette name
	Keymap Keymap `json:"keymap,omitzero"`  // editor submit/newline key bindings
}

// Keymap names the keys that submit a prompt and those that insert a newline.
// Names are tui keymap identifiers. An empty list leaves that action at its
// default. A key bound to both actions, or an override leaving no submit key,
// is rejected at startup.
type Keymap struct {
	Submit  []string `json:"submit,omitempty"`
	Newline []string `json:"newline,omitempty"`
}

// Images configures how image blocks flow to providers.
type Images struct {
	// Block, default off, prevents any image block from reaching providers:
	// every image becomes an "Image reading is disabled." text placeholder.
	Block bool `json:"block,omitzero"`
}

// Control configures the local control socket. Startup-read only: no
// /settings row, no session override, restart to change it.
type Control struct {
	// Enabled, default off, exposes the running session on a same-user unix
	// socket for read-only controllers and enables --serve.
	Enabled bool `json:"enabled,omitzero"`
	// Oneshot, default off, gives one-shot (-p, piped) runs the same socket:
	// observers watch the turn, submit steers it and interrupt aborts it, while
	// every other seat verb refuses.
	Oneshot bool `json:"oneshot,omitzero"`
}

// Permissions configures the tool guard chain.
type Permissions struct {
	Mode string `json:"mode,omitempty"` // interactive barrier mode name
	// HeadlessMode is the one-shot (-p, piped) barrier mode, defaulting to
	// auto+write. Interactive and headless sessions gate so differently that one
	// key serving both reads wrong, so mode stays interactive-only.
	HeadlessMode string `json:"headlessMode,omitempty"`
	// ClassifierModel is the model key for the classifier judging auto and
	// auto+write calls. Empty or "default" inherits the session model
	// (ModelInherits).
	ClassifierModel string   `json:"classifierModel,omitempty"`
	SafeCommands    []string `json:"safeCommands,omitzero"`   // exact tool names / bash lines auto-allowed as read-only
	DeniedCommands  []string `json:"deniedCommands,omitzero"` // exact tool names / bash lines always denied, never prompted
}

// modelInheritKey is the keyword a role's model key takes in place of empty.
const modelInheritKey = "default"

// ModelInherits reports whether a role model key (subagent.model,
// permissions.classifierModel) means the session model: empty or "default".
func ModelInherits(key string) bool {
	return key == "" || key == modelInheritKey
}

// defaultsJSON is layer one, the compiled-in configuration. Keeping it a JSON
// literal rather than struct zero values lets Explain report "(default)" as an
// ordinary source and mirrors today's constants exactly.
// Its compaction minSteps/verbatimFraction (2 / 0.1) twin pkg/compact's
// defaultMinSteps/defaultVerbatimDivisor, and the two must agree. The subagent
// maxPollWait ("10m") likewise twins pkg/subagent's defaultPollTimeout, and
// its maxSteps (200) pins a child that would otherwise investigate forever.
const defaultsJSON = `{
  "reasoning": { "level": "medium" },
  "tools": {
    "enabled": ["read", "write", "edit", "bash"],
    "diffEcho": "validate",
    "limits": {
      "bash":     { "lines": 4000, "bytes": 32768 },
      "read":     { "lines": 2000, "bytes": 536870912 },
      "find":     { "lines": 500 },
      "grep":     { "lines": 1000, "bytes": 131072 },
      "ls":       { "lines": 500 },
      "refInject":{ "lines": 2000, "bytes": 131072 },
      "refTotal": { "bytes": 131072 }
    }
  },
  "permissions": { "mode": "allow-read" },
  "compaction": { "auto": true, "threshold": 0.8, "minSteps": 2, "verbatimFraction": 0.1 },
  "subagent": { "maxConcurrent": 8, "maxPollWait": "10m", "maxSteps": 200 },
  "ui": { "render": "auto", "color": "auto", "theme": "dark" }
}`

// Defaults returns the compiled-in configuration layer.
func Defaults() Layer {
	return Layer{Name: "default", Data: []byte(defaultsJSON)}
}
