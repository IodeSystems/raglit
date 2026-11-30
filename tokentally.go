package raglit

import (
	"sync"

	"github.com/iodesystems/agentkit/llm"
)

// What one ingest job's LLM calls spent, in tokens.
//
// The model clients already report every completed response through
// Models.OnUsage — role, model, token count, and whether that count is the
// endpoint's or an estimate. raglit set no listener, so the count existed as a
// callback that no host ever wired, and the savings report had nothing left to
// say but proxies: pages read, embeddings made, model-seconds.
//
// The shape mirrors RetryTally: the worker empties it at the job's start and
// takes it at the job's end, so a job that died mid-document still carries the
// tokens it spent — and a requeue does not double-count, because the tally was
// already taken off the workers that ran.

// TokenSummary is one job's token spend, flattened.
type TokenSummary struct {
	// Input is the sum of PromptTokens over every role that reported; Output
	// the sum of CompletionTokens.
	Input, Output int
	// Estimated is set by any contribution flagged estimated=true (the "embed"
	// role: agentkit discards the response's usage and reports ceil(bytes/4)).
	// The report marks such rows estimated even when the endpoint-reported
	// roles make up most of the count.
	Estimated bool
}

// TokenTally accumulates llm.Usage reports for one job.
//
// Safe for concurrent use for the same reason RetryTally is: the hook runs on
// the request goroutine, and a tally that silently under-counts the moment
// OCR and embedding overlap is the same class of error it exists to catch.
type TokenTally struct {
	mu sync.Mutex
	s  TokenSummary
}

// Observe is the Models.OnUsage hook.
func (t *TokenTally) Observe(role, model string, u llm.Usage, estimated bool) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.s.Input += u.PromptTokens
	t.s.Output += u.CompletionTokens
	t.s.Estimated = t.s.Estimated || estimated
}

// Take returns the accumulated summary and clears it, so the next job starts
// from zero.
func (t *TokenTally) Take() TokenSummary {
	if t == nil {
		return TokenSummary{}
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	s := t.s
	t.s = TokenSummary{}
	return s
}
