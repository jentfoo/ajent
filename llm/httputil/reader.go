package httputil

import (
	"context"
	"errors"
	"io"
	"net/url"
	"sync"
	"time"
)

// ErrIdleTimeout is returned when a response stalled past the idle timeout.
var ErrIdleTimeout = errors.New("httputil: stream idle timeout")

// ErrHeaderTimeout matches a hc.Do failure the transport's header bound raised
// while the caller's context was still live, so a caller can classify it
// without this package's unexported marker type.
var ErrHeaderTimeout = errors.New("httputil: response header timeout")

// headerTimeoutError marks a hc.Do failure the transport's header bound raised
// while the caller's context was still live: a deadline-shaped error from a
// live context can only be this bound. The *url.Error stays reachable through
// Unwrap with its message intact, but its cause is rebuilt without the
// context.DeadlineExceeded identity, so a caller-ctx deadline keeps matching
// that sentinel and only the marker classifies this failure.
type headerTimeoutError struct {
	urlErr *url.Error
}

func (e *headerTimeoutError) Error() string { return e.urlErr.Error() }
func (e *headerTimeoutError) Unwrap() error { return e.urlErr }

// Is matches ErrHeaderTimeout and nothing else: the rebuilt cause dropped the
// DeadlineExceeded identity, so this marker is the only classification left.
func (e *headerTimeoutError) Is(target error) bool { return target == ErrHeaderTimeout }

// transportTimeout is the rebuilt cause of a headerTimeoutError: it keeps the
// timed-out net.Error shape and message of what the transport raised, so
// transport classification still retries it, but carries no error identity of
// its own.
type transportTimeout struct {
	msg string
}

func (e *transportTimeout) Error() string   { return e.msg }
func (e *transportTimeout) Timeout() bool   { return true }
func (e *transportTimeout) Temporary() bool { return true }

// stopper cancels a pending timer.
type stopper interface{ Stop() bool }

// cancelReader releases the request context once the stream is closed.
type cancelReader struct {
	io.ReadCloser
	cancel context.CancelFunc
	once   sync.Once
}

func (r *cancelReader) Close() error {
	err := r.ReadCloser.Close()
	r.once.Do(r.cancel)
	return err
}

// idleReader fails a stream that stops producing bytes for d.
type idleReader struct {
	rc        io.ReadCloser
	d         time.Duration
	afterFunc func(time.Duration, func()) stopper

	mu    sync.Mutex
	timer stopper
	fired bool
}

// Read resets the idle timer on progress, and reports ErrIdleTimeout once a
// stall closed the underlying body.
func (r *idleReader) Read(p []byte) (int, error) {
	r.arm()
	n, err := r.rc.Read(p)
	r.disarm()

	if n > 0 {
		return n, err
	} else if err != nil && r.didFire() {
		return n, ErrIdleTimeout
	}
	return n, err
}

// Close stops the timer and closes the underlying body.
func (r *idleReader) Close() error {
	r.disarm()
	return r.rc.Close()
}

func (r *idleReader) arm() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.timer != nil {
		return
	}
	r.timer = r.afterFunc(r.d, r.expire)
}

func (r *idleReader) disarm() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.timer != nil {
		r.timer.Stop()
		r.timer = nil
	}
}

// expire closes the body, which unblocks the pending Read.
func (r *idleReader) expire() {
	r.mu.Lock()
	r.fired = true
	r.mu.Unlock()
	_ = r.rc.Close()
}

func (r *idleReader) didFire() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.fired
}

// SleepContext waits for d, returning ctx.Err() if ctx finishes first.
func SleepContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
