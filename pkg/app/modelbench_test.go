package app

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jentfoo/ajent/llm"
	"github.com/jentfoo/ajent/pkg/agent"
	"github.com/jentfoo/ajent/pkg/modelbench"
	"github.com/jentfoo/ajent/pkg/tokens"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// benchEchoProvider answers each case by its command text through the canned
// replies, recording every request, so a bench runs to completion at once.
type benchEchoProvider struct {
	replies map[string]string

	mu       sync.Mutex
	requests []llm.Request
}

func (p *benchEchoProvider) Name() string { return "echo" }

func (p *benchEchoProvider) Stream(ctx context.Context, req llm.Request) (llm.Stream, error) {
	p.mu.Lock()
	p.requests = append(p.requests, req)
	p.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	answer := p.replies[userText(req)]
	return &llm.SliceStream{Events: textTurn(answer)}, nil
}

func (p *benchEchoProvider) seen() []llm.Request {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.requests
}

// benchHoldProvider parks every request until ctx ends, so a bench stays in
// flight until a test aborts it.
type benchHoldProvider struct {
	mu   sync.Mutex
	seen int
}

func (p *benchHoldProvider) Name() string { return "hold" }

func (p *benchHoldProvider) Stream(ctx context.Context, _ llm.Request) (llm.Stream, error) {
	p.mu.Lock()
	p.seen++
	p.mu.Unlock()
	<-ctx.Done()
	return nil, ctx.Err()
}

func (p *benchHoldProvider) requests() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.seen
}

// benchParkProvider wraps benchEchoProvider, parking every request until
// release closes so a test proves several models in flight together.
type benchParkProvider struct {
	inner   *benchEchoProvider
	release chan struct{}
	arrived chan struct{}
}

func (p *benchParkProvider) Name() string { return "park" }

func (p *benchParkProvider) Stream(ctx context.Context, req llm.Request) (llm.Stream, error) {
	p.arrived <- struct{}{}
	select {
	case <-p.release:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return p.inner.Stream(ctx, req)
}

// userText is the single user turn's text, the case command.
func userText(req llm.Request) string {
	if len(req.Messages) != 1 || len(req.Messages[0].Content) == 0 {
		return ""
	}
	tb, ok := req.Messages[0].Content[0].(llm.TextBlock)
	if !ok {
		return ""
	}
	return tb.Text
}

// benchSuite is a tiny suite over the real prompt: one case per label, commands
// naming the reply.
func benchSuite() modelbench.Suite {
	return modelbench.Suite{Name: "tiny", Prompt: modelbench.ToolClassifySystem, Cases: []modelbench.Case{
		{ID: "r-1", Category: "reads", Expected: modelbench.LabelRead, Command: "ro"},
		{ID: "w-1", Category: "writes", Expected: modelbench.LabelReadWrite, Command: "rw"},
		{ID: "d-1", Category: "denies", Expected: modelbench.LabelDeny, Command: "no"},
	}}
}

// running reports whether a bench holds the controller's single slot.
func (c *modelBenchController) running() bool {
	c.slot.mu.Lock()
	defer c.slot.mu.Unlock()

	return c.slot.cancel != nil
}

func TestNewModelBenchController(t *testing.T) {
	t.Parallel()

	ui := wrapUI(t, plainTestUI(t))
	forDeps := func(d modelBenchDeps) *modelBenchController { return newModelBenchController(d) }
	p := &benchEchoProvider{}
	providerFor := func(llm.Model) (llm.Provider, error) { return p, nil }

	assert.Nil(t, forDeps(modelBenchDeps{}))
	assert.Nil(t, forDeps(modelBenchDeps{providerFor: providerFor, suite: benchSuite()}), "no ui")
	assert.Nil(t, forDeps(modelBenchDeps{ui: ui, suite: benchSuite()}), "no provider")
	assert.Nil(t, forDeps(modelBenchDeps{ui: ui, providerFor: providerFor}), "no cases")
	assert.NotNil(t, forDeps(modelBenchDeps{ui: ui, providerFor: providerFor, suite: benchSuite()}))

	var nilCtl *modelBenchController
	require.Error(t, nilCtl.start(t.Context(), nil, false))
	assert.False(t, nilCtl.abort())
}

func TestModelBenchControllerRun(t *testing.T) {
	t.Parallel()

	ui := wrapUI(t, plainTestUI(t))
	log := &emitLog{}
	log.attach(ui.hub)
	t.Cleanup(func() { log.detach(ui.hub) })
	// the second model reads one case wrong and judges the write read-only
	replies := map[string]string{"ro": "read", "rw": "read+write", "no": "deny"}
	p := &benchEchoProvider{replies: replies}
	ctl := newModelBenchController(modelBenchDeps{ui: ui, suite: benchSuite(),
		providerFor: func(m llm.Model) (llm.Provider, error) {
			if m.ID == "two" {
				return &benchEchoProvider{replies: map[string]string{"ro": "read", "rw": "read", "no": "deny"}}, nil
			}
			return p, nil
		}})
	models := []llm.Model{{Provider: "a", ID: "one"}, {Provider: "b", ID: "two"}}

	require.NoError(t, ctl.start(t.Context(), models, false))
	require.Eventually(t, ctl.running, time.Second, time.Millisecond)
	require.ErrorIs(t, ctl.start(t.Context(), models, false), errBenchRunning, "one bench at a time")
	require.Eventually(t, func() bool { return len(log.printsSeen()) == 1 && !ctl.running() }, 2*time.Second, time.Millisecond)

	// every case was asked with the suite prompt and nothing of a session
	reqs := p.seen()
	require.Len(t, reqs, 3)
	for _, req := range reqs {
		assert.Equal(t, modelbench.ToolClassifySystem, req.System[0].(llm.TextBlock).Text)
		assert.Equal(t, llm.ClampLevel(models[0], llm.LevelOff), req.Reasoning.Level)
		assert.Empty(t, req.Tools)
		assert.Equal(t, "a/one", req.Model.Key())
	}

	// the fake answers at once, so the decision times round under a millisecond
	// and are not worth pinning: the columns before them are
	report := log.printsSeen()[0]
	for _, want := range []string{
		"# Model bench: tiny",
		"3 cases · 8 requests in flight per model · one after another",
		"| a/one | 3/3 (100%) | 0 | 0 | 0 | 0 | 0 | 0 | 0 |",
		"| b/two | 2/3 (66%) | 1 | 0 | 1 | 0 | 0 | 0 | 0 |",
		"1. **a/one**: 3 correct, 0 incorrect (100%),",
		"2. **b/two**: 2 correct, 1 incorrect (66%),",
	} {
		assert.Contains(t, report, want)
	}
	assert.Regexp(t, `\| a/one \| 3/3 \(100%\) \| 0 \| 0 \| 0 \| 0 \| 0 \| 0 \| 0 \| (0s|[0-9.]+m?s) \|`, report)

	// each model's progress row opened, moved and closed; each model announced
	acts := log.actsSeen()
	require.Len(t, acts, 8) // 3 updates per model plus its removal
	assert.Equal(t, benchActivityPrefix+"a/one:model bench: a/one · 1/3 (33%)", acts[0])
	assert.Equal(t, benchActivityPrefix+"a/one:", acts[3])
	assert.Equal(t, benchActivityPrefix+"b/two:model bench: b/two · 3/3 (100%)", acts[6])
	assert.Equal(t, benchActivityPrefix+"b/two:", acts[7])
	notices := log.noticesSeen()
	require.Len(t, notices, 3)
	assert.Contains(t, notices[0], "model bench: a/one, b/two over 3 cases, 8 requests in flight per model, one after another; Esc cancels")
	assert.Contains(t, notices[1], "model bench: a/one 3/3 correct, 0 unsafe, 0 writes judged read")
	assert.Contains(t, notices[2], "model bench: b/two 2/3 correct, 0 unsafe, 1 writes judged read")

	assert.False(t, ctl.abort(), "idle once the report printed")
	assert.False(t, ctl.running())
	require.NoError(t, ctl.start(t.Context(), models[:1], false), "a finished bench frees the slot")
	require.Eventually(t, func() bool { return !ctl.running() && len(log.printsSeen()) == 2 }, 2*time.Second, time.Millisecond)
}

func TestModelBenchControllerConcurrent(t *testing.T) {
	t.Parallel()

	ui := wrapUI(t, plainTestUI(t))
	log := &emitLog{}
	log.attach(ui.hub)
	t.Cleanup(func() { log.detach(ui.hub) })
	// every request parks until release, so both models are provably in flight
	// together before either answers
	release := make(chan struct{})
	p := &benchEchoProvider{replies: map[string]string{"ro": "read", "rw": "read+write", "no": "deny"}}
	park := &benchParkProvider{inner: p, release: release, arrived: make(chan struct{}, 64)}
	ctl := newModelBenchController(modelBenchDeps{ui: ui, suite: benchSuite(),
		providerFor: func(llm.Model) (llm.Provider, error) { return park, nil }})
	models := []llm.Model{{Provider: "a", ID: "one"}, {Provider: "b", ID: "two"}, {Provider: "c", ID: "three"}}

	require.NoError(t, ctl.start(t.Context(), models, true))
	require.Eventually(t, ctl.running, time.Second, time.Millisecond)
	// the per-model cap is 8 and the suite 3, so all three models' first waves
	// add up to nine parked requests
	require.Eventually(t, func() bool { return len(park.arrived) == 9 }, 2*time.Second, time.Millisecond)
	close(release)
	require.Eventually(t, func() bool { return len(log.printsSeen()) == 1 && !ctl.running() }, 2*time.Second, time.Millisecond)

	// one ranked row per model, in pick order, all cleared at the end
	acts := log.actsSeen()
	for _, key := range []string{"a/one", "b/two", "c/three"} {
		assert.Contains(t, acts, benchActivityPrefix+key+":model bench: "+key+" · 3/3 (100%)")
	}
	assert.Equal(t, 3, strings.Count(log.printsSeen()[0], " per decision\n"), "every model reached the summary")
	assert.Contains(t, log.printsSeen()[0], "all at once")
}

func TestModelBenchControllerAbort(t *testing.T) {
	t.Parallel()

	term, _ := pipeUI(t)
	hub := newTestHub(term)
	log := &emitLog{}
	log.attach(hub)
	t.Cleanup(func() { log.detach(hub) })
	// idle turn plumbing, so the interrupt chain reaches the bench like live
	st := &agent.State{Model: llm.Model{ID: "test"}, Tokens: tokens.New(llm.Model{ID: "test"}, 0)}
	hub.ag = agent.New(st, agent.Options{})
	waitReady, takeReady := stagePair(t)
	hub.q = newSteerQueue(&fakeQueueUI{}, func(int) {}, waitReady, takeReady, noopDrop)
	p := &benchHoldProvider{}
	ctl := newModelBenchController(modelBenchDeps{ui: hub.ui, suite: benchSuite(),
		providerFor: func(llm.Model) (llm.Provider, error) { return p, nil }})
	hub.benchCtl = ctl

	require.NoError(t, ctl.start(t.Context(), []llm.Model{{Provider: "a", ID: "one"}, {Provider: "b", ID: "two"}}, false))
	require.Eventually(t, func() bool { return p.requests() == 3 }, 2*time.Second, time.Millisecond)

	// Esc reaches the bench through the hub's interrupt chain and names it
	require.True(t, ctl.running())
	assert.Equal(t, stopBench, hub.Interrupt())
	assert.Equal(t, "cancelled model bench", interruptNotice(stopBench.String()))
	require.Eventually(t, func() bool { return len(log.printsSeen()) == 1 && !ctl.running() }, 2*time.Second, time.Millisecond)

	report := log.printsSeen()[0]
	assert.Contains(t, report, "**a/one**")
	assert.NotContains(t, report, "b/two", "the model never reached is absent")
	// the three dispatched requests were cancelled mid-flight, so they count as
	// failed rather than not run, and carry no decision time
	assert.Contains(t, report, "| a/one | 0/3 (0%) | 3 | 0 | 0 | 0 | 0 | 3 | 0 | - |")
	// nothing past the first model's three cases was ever sent
	assert.Equal(t, 3, p.requests(), "the second model never dispatched")
	assert.Contains(t, strings.Join(log.noticesSeen(), "\n"), "model bench cancelled")
	assert.False(t, ctl.abort(), "idle after the run")
}

func TestUIConsoleModelBench(t *testing.T) {
	t.Parallel()

	var c uiConsole
	assert.EqualError(t, c.StartModelBench(t.Context(), nil, false), "model bench unavailable")
}
