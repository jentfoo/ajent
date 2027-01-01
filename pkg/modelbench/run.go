package modelbench

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jentfoo/ajent/llm"
)

// DefaultConcurrency is how many cases Evaluate keeps in flight per model:
// one-word requests in a short burst, so eight cuts wall time several-fold
// without the long streams a sub-agent's slot carries.
const DefaultConcurrency = 8

// ErrNotRun marks a case Evaluate never attempted because ctx ended first.
var ErrNotRun = errors.New("case not run")

// Verdict is one judged case: what the model answered, or why it could not.
type Verdict struct {
	Case    Case
	Got     Label // parsed reply, "" when unsure or the request failed
	Err     error // request failure, ErrNotRun when never attempted, nil otherwise
	Latency time.Duration
	Usage   llm.Usage
}

// Judge classifies one case with one model. The host supplies the model call.
type Judge func(ctx context.Context, m llm.Model, c Case) Verdict

// NewJudge builds suite's Judge over providerFor: the suite prompt as a
// fresh-context system block and the command as the only user turn, reasoning
// off like the barrier's own classifier. Nothing of a session reaches the
// request, so two models see byte-identical input for the same case.
func NewJudge(providerFor func(llm.Model) (llm.Provider, error), suite Suite) Judge {
	return func(ctx context.Context, m llm.Model, c Case) Verdict {
		start := time.Now()
		p, err := providerFor(m)
		if err != nil {
			return Verdict{Case: c, Err: err, Latency: time.Since(start)}
		}
		budget := m.MaxOutput
		if budget <= 0 {
			budget = 4096 // unknown window: enough for one word plus thought
		}
		req := llm.Request{
			Model:     m,
			System:    llm.BlockList{llm.TextBlock{Text: suite.Prompt}},
			Messages:  []llm.Message{{Role: llm.RoleUser, Content: llm.BlockList{llm.TextBlock{Text: c.Command}}}},
			MaxTokens: min(budget, 20480),
			// one constant system block re-sent per case, cacheable end to end
			Cache:     llm.CachePolicy{Enabled: true},
			SessionID: "model-bench/" + suite.Name,
		}
		req.Reasoning = llm.ReasoningConfig{Level: llm.ClampLevel(m, llm.LevelOff)}
		out, usage, err := llm.CompleteText(ctx, p, req)
		v := Verdict{Case: c, Usage: usage, Latency: time.Since(start)}
		if err != nil {
			v.Err = err
			return v
		}
		v.Got = NormalizeLabel(out)
		return v
	}
}

// RunOptions tunes Evaluate. A zero Concurrency takes DefaultConcurrency.
// Progress, when set, is called after each case settles with the running count
// and the total, never concurrently.
type RunOptions struct {
	Concurrency int
	Progress    func(done, total int)
}

// ModelResult is one model's run over a suite: the verdicts in case order
// however they completed, the wall time and the summed usage.
type ModelResult struct {
	Model    llm.Model
	Verdicts []Verdict
	Elapsed  time.Duration
	Usage    llm.Usage
}

// Evaluate judges every case with m, at most opts.Concurrency requests in
// flight, and returns the verdicts in case order. A ctx that ends stops
// dispatch: every case not yet attempted keeps ErrNotRun.
func Evaluate(ctx context.Context, m llm.Model, cases []Case, judge Judge, opts RunOptions) ModelResult {
	start := time.Now()
	res := ModelResult{Model: m, Verdicts: make([]Verdict, len(cases))}
	for i, c := range cases {
		res.Verdicts[i] = Verdict{Case: c, Err: ErrNotRun}
	}
	workers := opts.Concurrency
	if workers <= 0 {
		workers = DefaultConcurrency
	}
	workers = min(workers, len(cases))

	var cursor, settled atomic.Int64
	var progressMu sync.Mutex // Progress never runs concurrently
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for ctx.Err() == nil {
				i := int(cursor.Add(1)) - 1
				if i >= len(cases) {
					return
				}
				res.Verdicts[i] = judge(ctx, m, cases[i])
				if opts.Progress != nil {
					progressMu.Lock()
					opts.Progress(int(settled.Add(1)), len(cases))
					progressMu.Unlock()
				}
			}
		}()
	}
	wg.Wait()

	res.Elapsed = time.Since(start)
	for _, v := range res.Verdicts {
		res.Usage.Add(v.Usage)
	}
	return res
}
