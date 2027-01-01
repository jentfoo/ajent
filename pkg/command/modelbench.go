package command

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/jentfoo/ajent/llm"
	"github.com/jentfoo/ajent/pkg/tui"
)

// errNoBenchModels reports a picker that confirmed nothing.
var errNoBenchModels = errors.New("no models selected")

// benchConcurrentLabel is the pinned picker row that runs every picked model
// at once instead of one after another.
const benchConcurrentLabel = "run models concurrently"

// modelBenchCommand benchmarks models as the permission classifier: bare, a
// multi-select over the registry with the active model preselected and a
// pinned row switching the run to concurrent; with names, exactly those models
// (key or alias), run one after another. The run itself is the host's
// (Console.StartModelBench), in the background and off the session.
func modelBenchCommand(ctx context.Context, arg string, c Console) error {
	models := c.Models().Models()
	if len(models) == 0 {
		c.Notify(errNoModels.Error(), levelWarn)
		return nil
	}
	var picked []llm.Model
	var concurrent bool
	if strings.TrimSpace(arg) == "" {
		var err error
		picked, concurrent, err = pickBenchModels(ctx, c, models)
		if err != nil {
			return nil // cancelled
		}
	} else {
		for _, name := range strings.Fields(arg) {
			m, rerr := c.Models().Resolve(name)
			if rerr != nil {
				notifyUnresolvedModel(c, name, rerr)
				return nil
			}
			picked = append(picked, m)
		}
	}
	if len(picked) == 0 {
		c.Notify(errNoBenchModels.Error(), levelInfo)
		return nil
	}
	if err := c.StartModelBench(ctx, picked, concurrent); err != nil {
		c.Notify(err.Error(), levelWarn)
	}
	return nil
}

// pickBenchModels opens the multi-select over models with the active model
// preselected and the concurrent row pinned on top, returning the chosen
// models in registry order and whether the concurrent row was checked. It
// returns tui.ErrCancelled when dismissed.
func pickBenchModels(ctx context.Context, c Console, models []llm.Model) ([]llm.Model, bool, error) {
	active := c.Models().Active().Key()
	var initial []int
	if i := slices.IndexFunc(models, func(m llm.Model) bool { return m.Key() == active }); i >= 0 {
		initial = append(initial, i+1) // one past the pinned concurrent row
	}
	items := append([]tui.PickItem{{Label: benchConcurrentLabel, Detail: "all at once, a status line each"}}, modelItems(models)...)
	idx, err := c.MultiPick(ctx, "Models to bench", items,
		tui.MultiPickOptions{Placeholder: filterPlaceholder, Initial: initial, Pinned: []int{0}})
	if err != nil {
		return nil, false, err
	}
	var concurrent bool
	slices.Sort(idx) // registry order whatever order the rows were toggled in
	picked := make([]llm.Model, 0, len(idx))
	for _, i := range idx {
		if i == 0 {
			concurrent = true
			continue
		}
		picked = append(picked, models[i-1])
	}
	return picked, concurrent, nil
}

// notifyUnresolvedModel explains why name did not select a model.
func notifyUnresolvedModel(c Console, name string, err error) {
	var ambiguous *llm.ErrAmbiguousModel
	if errors.As(err, &ambiguous) {
		c.Notify(name+" matches "+strings.Join(ambiguous.Candidates, ", "), levelWarn)
		return
	}
	c.Notify("no model matches "+name, levelWarn)
}

// modelBenchCompletion completes /model-bench arguments with model keys and
// aliases, matching the final word so several names can be listed.
func modelBenchCompletion(c Console) func(prefix string) []string {
	return func(prefix string) []string {
		return filterPrefix(modelCandidates(c), lastWord(prefix))
	}
}

// lastWord returns the final whitespace-separated word of s.
func lastWord(s string) string {
	return s[strings.LastIndexAny(s, " \t")+1:]
}
