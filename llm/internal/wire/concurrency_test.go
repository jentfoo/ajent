package wire

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/jentfoo/ajent/llm"
)

// concurrentSSE is one canned completions text stream served to every request.
const concurrentSSE = "data: {\"id\":\"c1\",\"model\":\"m1\",\"choices\":[{\"index\":0," +
	"\"delta\":{\"content\":\"Hi\"}}]}\n\n" +
	"data: {\"id\":\"c1\",\"model\":\"m1\",\"choices\":[{\"index\":0,\"delta\":{}," +
	"\"finish_reason\":\"stop\"}]}\n\n" +
	"data: [DONE]\n\n"

// The provider contract is safe for concurrent Stream calls; the race detector
// covers the shared HTTP client, the header merge and the usageRejected atomic.
func TestAdapterConcurrentStream(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, concurrentSSE)
	}))
	t.Cleanup(srv.Close)

	p, err := NewAdapter(AdapterOptions{
		Name:    "local",
		Dialect: llm.DialectOpenAICompletions,
		BaseURL: srv.URL,
	})
	require.NoError(t, err)

	m := llm.Model{Provider: "local", ID: "m1", Caps: llm.Capabilities{
		Dialect:        llm.DialectOpenAICompletions,
		MaxTokensField: llm.FieldMaxTokens,
	}}
	ctx := t.Context()

	const goroutines, calls = 8, 4
	errs := make([]error, goroutines*calls)
	var wg sync.WaitGroup
	for g := range goroutines {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for c := range calls {
				errs[g*calls+c] = concurrentStreamOnce(ctx, p, m)
			}
		}()
	}
	wg.Wait()

	for _, err := range errs {
		require.NoError(t, err)
	}
}

// concurrentStreamOnce drains one stream through an Accumulator and checks the
// canned answer arrived whole.
func concurrentStreamOnce(ctx context.Context, p llm.Provider, m llm.Model) error {
	st, err := p.Stream(ctx, llm.Request{Model: m})
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }()

	var acc llm.Accumulator
	for ev, ok := st.Next(); ok; ev, ok = st.Next() {
		acc.Add(ev)
	}
	if err := st.Err(); err != nil {
		return err
	}
	if err := acc.Err(); err != nil {
		return err
	}
	if got := acc.Message().Text(); got != "Hi" {
		return fmt.Errorf("streamed %q, want \"Hi\"", got)
	}
	return nil
}
