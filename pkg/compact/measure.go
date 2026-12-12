package compact

import (
	"math"

	"github.com/jentfoo/ajent/llm"
	llmtokens "github.com/jentfoo/ajent/llm/tokens"
	"github.com/jentfoo/ajent/pkg/session"
)

// tokensFor estimates the input tokens branch contributes under cd through the
// same ContextMessages and Prepare passes assembly uses, so what measures is what
// the next request gets. resolve stamps each assistant message with its producing
// model. Nil leaves them unstamped (foreign). base adds the fixed request overhead.
func tokensFor(branch []session.Entry, cd session.CompactionData, model llm.Model, retain llm.RetainPolicy, base int, resolve func(string) (llm.Model, error)) int {
	msgs, warns := session.ContextMessages(branch, cd, resolve)
	if msgs == nil && len(warns) > 0 {
		return math.MaxInt // assembly warned and produced nothing: no plan saves that
	}
	return base + llmtokens.EstimateFor(model, retain, msgs)
}
