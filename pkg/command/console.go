package command

import (
	"context"

	"github.com/jentfoo/ajent/llm"
	"github.com/jentfoo/ajent/llm/registry"
	"github.com/jentfoo/ajent/pkg/config"
	"github.com/jentfoo/ajent/pkg/tools"
	"github.com/jentfoo/ajent/pkg/tui"
)

// MCPServers is the MCP manager's view /mcp needs, declared here so pkg/command
// does not import pkg/mcp. The host's uiConsole returns the real manager.
type MCPServers interface {
	ServerNames() []string
	// LoadOnFirstMessage connects and registers every server in full, exactly once.
	// The driver calls it just before assembling the user's first message.
	LoadOnFirstMessage(ctx context.Context)
	Status(ctx context.Context) []MCPServerStatus
	Connect(ctx context.Context, name string) error
	Disconnect(name string)
	Reload(ctx context.Context) error // re-reads mcp.json and reconciles
	Logs(name string) []string
	Groups() []MCPGroup // per-server /tools group metadata
	RefreshStatus()     // republish the status ratio after tool-set changes
}

// Console is a command's view of the world: UI interactions, session, copies of
// the live agent state, registries and config. It is an interface rather than a
// grab-bag struct so an extension host can back it over a wire protocol.
type Console interface {
	// Notify commits a marked line to history at the given level.
	Notify(msg string, level tui.Level)
	// Print renders markdown into history, the form /help uses.
	Print(markdown string)
	// Pick presents a filterable list and returns the chosen index, or ErrCancelled on Esc.
	Pick(ctx context.Context, prompt string, items []tui.PickItem, opts tui.PickOptions) (int, error)
	// MultiPick presents a filterable multi-select list and returns the chosen
	// indexes, or ErrCancelled on Esc.
	MultiPick(ctx context.Context, prompt string, items []tui.PickItem, opts tui.MultiPickOptions) ([]int, error)
	// Select presents options and returns the chosen index.
	Select(ctx context.Context, prompt string, options []tui.Option) (int, error)
	// Confirm asks a yes or no question.
	Confirm(ctx context.Context, prompt string) (bool, error)
	// Input prompts for one line of text.
	Input(ctx context.Context, label, placeholder string) (string, error)
	// InputSecret prompts for one line of sensitive text; bullets replace the
	// typed content on screen and in history.
	InputSecret(ctx context.Context, label, placeholder string) (string, error)
	// CopyClipboard writes text to the system clipboard.
	CopyClipboard(ctx context.Context, text string) error

	// ColorProfile reports the color support the UI detected.
	ColorProfile() tui.ColorProfile
	// DetectTone reports the terminal's background tone, ToneUnknown when it
	// cannot be established. It queries the terminal, so callers keep it on a
	// startup path with no interaction in flight.
	DetectTone() tui.Tone
	// SetTheme recolors the live UI and everything committed after it.
	SetTheme(pal tui.Palette)

	// Models returns the live model registry, the single source of truth for the active model.
	Models() *registry.Registry
	// Model returns the model the next request goes to. Model, Reasoning and
	// Usage are copies the host takes under its state lane, so a handler never
	// races a control verb writing the same fields.
	Model() llm.Model
	// Reasoning returns the live reasoning config. Changes go through
	// SetReasoning and SetThinkingHidden, never the returned copy.
	Reasoning() llm.ReasoningConfig
	// Usage returns the ledger snapshot /usage renders.
	Usage() UsageSnapshot
	// SettledMessages returns the transcript for a reader that may run while a
	// turn streams: the live list when idle, else the last settled copy. Callers
	// must not mutate the returned slice.
	SettledMessages() []llm.Message
	// Tools returns the live tool registry, the single source of truth for the
	// enabled set.
	Tools() *tools.Registry
	// MCP returns the MCP server manager, nil when no servers are configured or
	// wiring is unavailable. /mcp uses it to list and control servers.
	MCP() MCPServers
	// Agents returns the sub-agent manager, nil when wiring is unavailable.
	// /agents uses it to list jobs and cancel them.
	Agents() Agents
	// Commands returns the command registry, so /help can enumerate itself.
	Commands() *Registry
	// Settings returns the resolved configuration handle for this workspace.
	Settings() *config.Set
	// SaveSetting writes key into a config layer file ("user" or "project").
	SaveSetting(layer, key string, value any) error
	// SetSessionSetting applies key as a session override and records it so a
	// resume restores it. The caller owns the in-memory update.
	SetSessionSetting(key string, value any) error
	// ResetSessionSetting clears key's session override so lower config layers
	// apply again, records the reset so a resume keeps it, and re-applies the
	// key's live effect from the resolved settings.
	ResetSessionSetting(key string) error

	// SessionName returns this session's name, empty when it has none.
	SessionName() string
	// SetSessionName names the running session so --resume and --session reach it
	// by name. It errors when the name is malformed or already reaches another
	// session in this workspace.
	SetSessionName(name string) error

	// SetModel makes m active, reflects it in the status line and agent state,
	// records a model-change entry and sets a session override. Persistence to
	// a file layer is the caller's job.
	SetModel(m llm.Model)
	// SetReasoning sets the session reasoning level and persists it.
	SetReasoning(c llm.ReasoningConfig)

	// SetThinkingHidden applies the live half of a reasoning.hide change. The
	// settings editor records the session setting itself.
	SetThinkingHidden(hide bool)
	// ToolsChanged persists the enabled set to the session so a resume keeps it.
	ToolsChanged()

	// Dispatched reports whether this run has dispatched a prompt. The /tools
	// picker is unrestricted before it and widen-only after, so a resumed session
	// can reshape the recorded set ahead of its first prompt.
	Dispatched() bool
	// Reload re-reads config.json, models.json, mcp.json and AGENTS.md and
	// re-applies them to the live session. Tools a reload discovers arrive
	// disabled; only /tools enables them.
	Reload(ctx context.Context) error
	// Compact reduces the session context toward the compaction threshold.
	// instructions is an optional /compact <instructions> focus for the summariser.
	Compact(ctx context.Context, instructions string) error
	// Help answers one question about ajent from its embedded documentation,
	// rendering the answer through Print. Refused while a turn streams.
	Help(ctx context.Context, question string) error
	// StartModelBench benchmarks models as the permission classifier against the
	// embedded bench set in the background, printing the report through Print
	// when done: one after another, or all at once when concurrent. The session's
	// model, context and state are never touched, so a turn may run alongside.
	// It errors when a bench is already running.
	StartModelBench(ctx context.Context, models []llm.Model, concurrent bool) error
	// Exit signals the driver to quit.
	Exit()
}
