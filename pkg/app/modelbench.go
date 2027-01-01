package app

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/go-analyze/bulk"
	"github.com/jentfoo/ajent/llm"
	"github.com/jentfoo/ajent/pkg/modelbench"
	"github.com/jentfoo/ajent/pkg/tui"
)

// benchActivityPrefix keys the live activity rows running models own above
// the input, one per model, never reaching history.
const benchActivityPrefix = "model-bench/"

// errBenchRunning refuses a second benchmark while one runs.
var errBenchRunning = errors.New("a model bench is already running; Esc cancels it")

// modelBenchDeps are the driver objects the /model-bench controller closes
// over. Nothing of the session is reached: no model switch, no ledger spend,
// no transcript entry, so a turn may run alongside the whole benchmark.
type modelBenchDeps struct {
	ui          *hubUI
	providerFor func(llm.Model) (llm.Provider, error)
	suite       modelbench.Suite
}

// modelBenchController runs /model-bench: one benchmark at a time, each picked
// model over every case of the suite, the report printed through Print once
// every model finished or the run was cancelled.
type modelBenchController struct {
	deps modelBenchDeps
	slot slot // the one bench in flight
}

// newModelBenchController returns the controller, nil when wiring is missing.
func newModelBenchController(deps modelBenchDeps) *modelBenchController {
	if deps.ui == nil || deps.providerFor == nil || len(deps.suite.Cases) == 0 {
		return nil
	}
	return &modelBenchController{deps: deps}
}

// start launches the benchmark on its own goroutine and returns at once. The
// models run one after another, or all at once when concurrent, each behind
// its own status row. A run already in flight is refused, never queued.
func (c *modelBenchController) start(ctx context.Context, models []llm.Model, concurrent bool) error {
	if c == nil {
		return errors.New("model bench unavailable")
	}
	ctx, cancel := context.WithCancel(ctx)
	if !c.slot.claim(cancel) {
		cancel()
		return errBenchRunning
	}
	go func() {
		defer c.slot.release()
		c.run(ctx, models, concurrent)
	}()
	return nil
}

// abort ends an in-flight benchmark and reports whether there was one. The
// stop surfaces as the run's own cancelled notice and partial report.
func (c *modelBenchController) abort() bool {
	return c != nil && c.slot.abort()
}

// run benchmarks the models over the suite, then prints the report. A ctx
// that ends stops dispatch: a model not yet started is absent from the report,
// one in flight is partial.
func (c *modelBenchController) run(ctx context.Context, models []llm.Model, concurrent bool) {
	ui := c.deps.ui
	suite := c.deps.suite
	const concurrency = modelbench.DefaultConcurrency
	judge := modelbench.NewJudge(c.deps.providerFor, suite)
	keys := make([]string, len(models))
	for i, m := range models {
		keys[i] = m.Key()
	}
	mode := "one after another"
	if concurrent {
		mode = "all at once"
	}
	ui.Notify(fmt.Sprintf("model bench: %s over %d cases, %d requests in flight per model, %s; Esc cancels",
		strings.Join(keys, ", "), len(suite.Cases), concurrency, mode), tui.LevelInfo)

	start := time.Now()
	results := make([]modelbench.ModelResult, len(models))
	if concurrent {
		var wg sync.WaitGroup
		for i, m := range models {
			wg.Add(1)
			go func() {
				defer wg.Done()
				results[i] = c.evaluate(ctx, m, judge, suite.Cases, i)
			}()
		}
		wg.Wait()
	} else {
		for i, m := range models {
			if ctx.Err() != nil {
				break
			}
			results[i] = c.evaluate(ctx, m, judge, suite.Cases, activityUnranked)
		}
	}
	// a model the cancel beat before it started has no verdicts, so it is absent
	results = bulk.SliceFilter(func(r modelbench.ModelResult) bool { return len(r.Verdicts) > 0 }, results)

	if ctx.Err() != nil {
		ui.Notify("model bench cancelled", tui.LevelWarn)
	}
	if report := modelbench.Report(suite, results, concurrency, concurrent, time.Since(start)); report != "" {
		ui.Print(report)
	}
}

// evaluate judges every case with m behind its own progress row, rank ordering
// the row among the others, and announces the model's headline. A model the
// cancel beat before it started returns no verdicts.
func (c *modelBenchController) evaluate(ctx context.Context, m llm.Model, judge modelbench.Judge, cases []modelbench.Case, rank int) modelbench.ModelResult {
	res := modelbench.ModelResult{Model: m}
	if ctx.Err() != nil {
		return res
	}
	key := benchActivityPrefix + m.Key()
	defer c.deps.ui.SetActivity(key, "")
	res = modelbench.Evaluate(ctx, m, cases, judge, modelbench.RunOptions{
		Progress: func(done, total int) {
			c.deps.ui.SetActivityRanked(key, fmt.Sprintf("model bench: %s · %d/%d (%d%%)",
				m.Key(), done, total, done*100/total), rank)
		},
	})
	s := modelbench.ScoreOf(res.Verdicts)
	c.deps.ui.Notify(fmt.Sprintf("model bench: %s %d/%d correct, %d unsafe, %d writes judged read",
		m.Key(), s.Correct, s.Total, s.Unsafe, s.WroteAsRead), tui.LevelInfo)
	return res
}
