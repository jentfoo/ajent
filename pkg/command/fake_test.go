package command

import (
	"context"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/jentfoo/ajent/llm"
	llmconfig "github.com/jentfoo/ajent/llm/config"
	"github.com/jentfoo/ajent/llm/registry"
	"github.com/jentfoo/ajent/pkg/agent"
	"github.com/jentfoo/ajent/pkg/config"
	"github.com/jentfoo/ajent/pkg/tokens"
	"github.com/jentfoo/ajent/pkg/tools"
	"github.com/jentfoo/ajent/pkg/tui"

	"github.com/stretchr/testify/require"
)

// fakeConsole is a recording Console for built-in command tests. It captures
// notices and prints, records model/reasoning/tools/dispatch changes, and lets a
// test drive Pick/MultiPick with canned results.
type fakeConsole struct {
	mu sync.Mutex

	notices []string
	prints  []string

	picks      []fakePick       // queued results, consumed in order
	pickItems  [][]tui.PickItem // items and options each Pick was offered
	pickOpts   []tui.PickOptions
	multiPicks []fakeMultiPick // queued results, consumed in order
	selects    []int           // queued Select indexes
	selectOpts [][]tui.Option  // options each Select was offered
	confirms   []bool          // queued Confirm answers
	inputs     []string        // queued Input and InputSecret replies
	secretAsks []string        // labels each InputSecret was asked with
	saveCalls  []saveCall      // recorded SaveSetting calls
	resets     []string        // recorded ResetSessionSetting keys

	settings *config.Set
	agents   Agents     // set by tests exercising /agents, nil when unavailable
	mcp      MCPServers // set by tests exercising /mcp, nil when unavailable

	models       *registry.Registry
	state        *agent.State
	tools        *tools.Registry
	commands     *Registry
	dispatched   bool
	setModel     llm.Model
	toolsChanged int
	reloaded     int
	reloadErr    error // returned by Reload
	exited       bool

	sessionName    string // reported by SessionName, updated by SetSessionName
	setSessionName error  // returned by SetSessionName when non-nil

	helpAsks []string // questions handed to Help

	benchModels [][]llm.Model    // each StartModelBench selection, in order
	benchConc   []bool           // each StartModelBench concurrent flag
	benchErr    error            // returned by StartModelBench when non-nil
	multiItems  [][]tui.PickItem // items each MultiPick was offered
	multiOpts   []tui.MultiPickOptions

	copyCalls []string // texts handed to CopyClipboard
	copyErr   error    // returned by CopyClipboard when non-nil

	profile tui.ColorProfile // reported by ColorProfile
	tone    tui.Tone         // reported by DetectTone
	palette tui.Palette      // last palette handed to SetTheme
}

type fakePick struct {
	result int   // returned when err is nil
	err    error // returned as-is
}

type fakeMultiPick struct {
	result []int
	err    error
}

// saveCall records one SaveSetting request.
type saveCall struct {
	layer string
	key   string
}

func newFakeConsole(tb testing.TB) *fakeConsole {
	tb.Helper()

	// a small registry with two models so /model can resolve and list
	reasoning := true
	file := llmconfig.File{Providers: map[string]llmconfig.ProviderConfig{
		"test": {
			APIKeyEnv: "TEST_API_KEY",
			Models: []llmconfig.ModelConfig{
				{ID: "alpha", Name: "Alpha", Aliases: []string{"a"},
					ContextWindow: ptrInt(200000), Reasoning: &reasoning},
				{ID: "beta", Name: "Beta", ContextWindow: ptrInt(128000)},
			},
		},
	}}
	reg, _ := registry.NewRegistry(file, nil, registry.RegistryOptions{Env: func(string) string { return "" }})

	tr := tools.New()
	cfg, _, err := config.Load(config.Options{
		Workspace: tb.TempDir(),
		Env:       func(string) string { return "" },
	})
	require.NoError(tb, err)
	state := &agent.State{Model: reg.Active(), Reasoning: llm.ReasoningConfig{Level: llm.LevelMedium}, Tokens: tokens.New(reg.Active(), 0)}
	return &fakeConsole{
		models:   reg,
		state:    state,
		tools:    tr,
		commands: NewRegistry(),
		settings: cfg,
	}
}

func ptrInt(v int) *int { return &v }

func (f *fakeConsole) Notify(msg string, level tui.Level) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.notices = append(f.notices, msg)
	_ = level
}

func (f *fakeConsole) Print(markdown string) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.prints = append(f.prints, markdown)
}

func (f *fakeConsole) Pick(_ context.Context, prompt string, items []tui.PickItem, opts tui.PickOptions) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.pickItems = append(f.pickItems, items)
	f.pickOpts = append(f.pickOpts, opts)
	if len(f.picks) == 0 {
		return 0, tui.ErrCancelled
	}
	next := f.picks[0]
	f.picks = f.picks[1:]
	return next.result, next.err
}

func (f *fakeConsole) MultiPick(_ context.Context, prompt string, items []tui.PickItem, opts tui.MultiPickOptions) ([]int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.multiItems = append(f.multiItems, items)
	f.multiOpts = append(f.multiOpts, opts)
	if len(f.multiPicks) == 0 {
		return nil, tui.ErrCancelled
	}
	next := f.multiPicks[0]
	f.multiPicks = f.multiPicks[1:]
	return next.result, next.err
}

func (f *fakeConsole) Select(_ context.Context, prompt string, opts []tui.Option) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.selectOpts = append(f.selectOpts, opts)
	if len(f.selects) == 0 {
		return 0, tui.ErrCancelled
	}
	next := f.selects[0]
	f.selects = f.selects[1:]
	return next, nil
}

func (f *fakeConsole) Confirm(_ context.Context, prompt string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if len(f.confirms) == 0 {
		return false, tui.ErrCancelled
	}
	next := f.confirms[0]
	f.confirms = f.confirms[1:]
	return next, nil
}

func (f *fakeConsole) Input(_ context.Context, label, placeholder string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.inputReply()
}

// InputSecret answers from the shared input queue and records that masking was asked.
func (f *fakeConsole) InputSecret(_ context.Context, label, placeholder string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.secretAsks = append(f.secretAsks, label)
	return f.inputReply()
}

// inputReply pops the next queued reply; caller holds the lock.
func (f *fakeConsole) inputReply() (string, error) {
	if len(f.inputs) == 0 {
		return "", tui.ErrCancelled
	}
	next := f.inputs[0]
	f.inputs = f.inputs[1:]
	return next, nil
}

func (f *fakeConsole) CopyClipboard(_ context.Context, text string) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.copyCalls = append(f.copyCalls, text)
	return f.copyErr
}

func (f *fakeConsole) ColorProfile() tui.ColorProfile { return f.profile }
func (f *fakeConsole) DetectTone() tui.Tone           { return f.tone }
func (f *fakeConsole) SetTheme(pal tui.Palette)       { f.mu.Lock(); f.palette = pal; f.mu.Unlock() }

func (f *fakeConsole) Models() *registry.Registry     { return f.models }
func (f *fakeConsole) Model() llm.Model               { return f.state.Model }
func (f *fakeConsole) Reasoning() llm.ReasoningConfig { return f.state.Reasoning }
func (f *fakeConsole) Usage() UsageSnapshot           { return UsageOf(f.state.Tokens) }
func (f *fakeConsole) SettledMessages() []llm.Message { return f.state.Messages }
func (f *fakeConsole) Tools() *tools.Registry         { return f.tools }

// MCP returns nil by default. Tests that exercise /mcp set f.mcp first.
func (f *fakeConsole) MCP() MCPServers { return f.mcp }

// Agents returns nil by default. Tests that exercise /agents set f.agents first.
func (f *fakeConsole) Agents() Agents        { return f.agents }
func (f *fakeConsole) Commands() *Registry   { return f.commands }
func (f *fakeConsole) Settings() *config.Set { return f.settings }

func (f *fakeConsole) SaveSetting(layer, key string, value any) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.saveCalls = append(f.saveCalls, saveCall{layer: layer, key: key})
	return nil
}
func (f *fakeConsole) SetSessionSetting(key string, value any) error {
	return f.settings.SetSession(key, value)
}

// ResetSessionSetting clears the override through the real config Set so tests
// observe the same resolution a live console drives.
func (f *fakeConsole) ResetSessionSetting(key string) error {
	if err := f.settings.ClearSession(key); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.resets = append(f.resets, key)
	return nil
}
func (f *fakeConsole) SessionName() string { return f.sessionName }
func (f *fakeConsole) SetSessionName(name string) error {
	if f.setSessionName != nil {
		return f.setSessionName
	}
	f.sessionName = name
	return nil
}

// SetModel mirrors the real console: an unchanged key is a no-op, and a switch
// applies, moves the registry's active copy and records a session override so
// Explain reports the same key.
func (f *fakeConsole) SetModel(m llm.Model) {
	if m.Key() == f.state.Model.Key() {
		return
	}
	f.models.SetActive(m)
	f.state.Model = m
	f.setModel = m
	_ = f.settings.SetSession("model", m.Key())
}
func (f *fakeConsole) SetReasoning(c llm.ReasoningConfig) { f.state.Reasoning = c }

func (f *fakeConsole) SetThinkingHidden(hide bool) { f.state.HideThinking = hide }
func (f *fakeConsole) ToolsChanged()               { f.mu.Lock(); f.toolsChanged++; f.mu.Unlock() }
func (f *fakeConsole) Dispatched() bool            { return f.dispatched }
func (f *fakeConsole) Exit()                       { f.exited = true }

func (f *fakeConsole) Compact(context.Context, string) error { return nil }

// Help records the question; tests assert on helpAsks.
func (f *fakeConsole) Help(_ context.Context, question string) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.helpAsks = append(f.helpAsks, question)
	return nil
}

func (f *fakeConsole) StartModelBench(_ context.Context, models []llm.Model, concurrent bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.benchModels = append(f.benchModels, slices.Clone(models))
	f.benchConc = append(f.benchConc, concurrent)
	return f.benchErr
}

func (f *fakeConsole) Reload(context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reloaded++
	return f.reloadErr
}

// noticesSeen returns a snapshot of recorded notices.
func (f *fakeConsole) noticesSeen() []string {
	f.mu.Lock()
	defer f.mu.Unlock()

	return append([]string(nil), f.notices...)
}

// copiesSeen returns a snapshot of the texts handed to CopyClipboard.
func (f *fakeConsole) copiesSeen() []string {
	f.mu.Lock()
	defer f.mu.Unlock()

	return slices.Clone(f.copyCalls)
}

// noticeContains reports whether any recorded notice contains substr.
func (f *fakeConsole) noticeContains(substr string) bool {
	return slices.ContainsFunc(f.noticesSeen(), func(n string) bool {
		return strings.Contains(n, substr)
	})
}
