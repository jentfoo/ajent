package app

import (
	"context"
	"sync"
)

// slot is the one background job a controller allows in flight: claimed under
// a lock at start, so a second start is refused rather than queued, released
// when the job ends. The job's cancel fires on every path out, abort included.
type slot struct {
	mu     sync.Mutex
	cancel context.CancelFunc // the job in flight, nil when idle
}

// claim takes the slot for cancel and reports false when a job already holds it.
func (s *slot) claim(cancel context.CancelFunc) bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.cancel != nil {
		return false
	}
	s.cancel = cancel
	return true
}

// abort cancels the job in flight and reports whether there was one.
func (s *slot) abort() bool {
	s.mu.Lock()
	cancel := s.cancel
	s.mu.Unlock()
	if cancel == nil {
		return false
	}
	cancel()
	return true
}

// release frees the slot for the next job, cancelling this one's context.
func (s *slot) release() {
	s.mu.Lock()
	cancel := s.cancel
	s.cancel = nil
	s.mu.Unlock()
	if cancel != nil { // abort may have fired it already, a repeat is a no-op
		cancel()
	}
}
