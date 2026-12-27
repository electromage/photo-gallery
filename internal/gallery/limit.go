package gallery

import (
	"context"
	"errors"
	"runtime"
	"sync"
)

// Decoding a full-size JPEG costs roughly 4 bytes per pixel, plus another copy for
// rotation — around 200 MB for a 24 MP photo. Without a bound, a burst of parallel
// download or uncached thumbnail requests could exhaust memory, so every full
// decode (requests and cache warming alike) takes a slot from decodeLimiter first.

// maxConcurrentDecodes returns the decode slot count: one per CPU, capped at 4.
func maxConcurrentDecodes() int {
	return min(max(runtime.NumCPU(), 1), 4)
}

type decodeLimiter chan struct{}

func newDecodeLimiter(n int) decodeLimiter { return make(decodeLimiter, n) }

// acquire waits for a free slot, giving up if ctx is canceled first (for example
// when the client disconnects while queued). On success the caller must release.
func (l decodeLimiter) acquire(ctx context.Context) error {
	select {
	case l <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (l decodeLimiter) release() { <-l }

// rendition is the encoded output of one variant render.
type rendition struct {
	data []byte
	ext  string
}

// flightGroup collapses concurrent renders of the same rendition into one, so a
// page full of visitors hitting an uncached thumbnail decodes it once, not once
// per request. (A minimal stand-in for golang.org/x/sync/singleflight.)
type flightGroup struct {
	mu    sync.Mutex
	calls map[string]*flightCall
}

type flightCall struct {
	done chan struct{}
	val  rendition
	err  error
}

// do runs fn once for key; concurrent callers with the same key wait for and
// share its result. If the leader's request is canceled, followers whose own
// requests are still live retry (one of them becomes the new leader) rather than
// failing because someone else hung up.
func (f *flightGroup) do(ctx context.Context, key string, fn func(context.Context) (rendition, error)) (rendition, error) {
	for {
		f.mu.Lock()
		if f.calls == nil {
			f.calls = map[string]*flightCall{}
		}
		if c, ok := f.calls[key]; ok {
			f.mu.Unlock()
			select {
			case <-c.done:
			case <-ctx.Done():
				return rendition{}, ctx.Err()
			}
			if isCanceled(c.err) && ctx.Err() == nil {
				continue
			}
			return c.val, c.err
		}
		c := &flightCall{done: make(chan struct{})}
		f.calls[key] = c
		f.mu.Unlock()

		c.val, c.err = fn(ctx)

		f.mu.Lock()
		delete(f.calls, key)
		f.mu.Unlock()
		close(c.done)
		return c.val, c.err
	}
}

func isCanceled(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}
