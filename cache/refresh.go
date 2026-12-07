package cache

import (
	"context"
	"sync"
	"time"

	"github.com/weave-lab/cachin/persist"
)

type refreshResult[T any] struct {
	done  chan struct{}
	value T
	err   error
}

// InMemoryWithRefresh serves the last successful value and refreshes expired values
// in the background on the next read. Reads return the last refresh error with the
// cached value. Cold reads and WithForceRefresh wait for a shared refresh.
// Fetches retain the initiating read's context values, but not its cancellation or deadline.
// Failed refreshes are retried on a read after one minute. A panic in the function
// is not recovered and will crash the process. Cached values must not be mutated by callers.
func InMemoryWithRefresh[T any](ttl time.Duration, fn func(context.Context) (T, error)) func(context.Context, ...Option) (T, error) {
	return inMemoryWithRefresh(ttl, time.Minute, fn)
}

func inMemoryWithRefresh[T any](ttl, retryInterval time.Duration, fn func(context.Context) (T, error)) func(context.Context, ...Option) (T, error) {
	var mu sync.Mutex
	var data persist.Data[T]
	var active *refreshResult[T]
	var lastErr error
	var retryAt time.Time

	// Called with mu held.
	startRefresh := func(ctx context.Context) *refreshResult[T] {
		if active != nil {
			return active
		}

		result := &refreshResult[T]{done: make(chan struct{})}
		active = result
		go func() {
			refreshCtx := context.WithoutCancel(ctx)
			value, err := fn(refreshCtx)

			mu.Lock()
			if err == nil {
				// Set can not fail if it's just in memory.
				_ = data.Set(refreshCtx, value)
				retryAt = time.Time{}
			} else {
				retryAt = time.Now().Add(retryInterval)
			}

			lastErr = err
			result.value, result.err = data.Get(), err
			active = nil
			close(result.done)
			mu.Unlock()
		}()

		return result
	}

	return func(readCtx context.Context, options ...Option) (T, error) {
		read := readOptions{}
		for _, option := range options {
			option(&read)
		}

		mu.Lock()
		value := data.Get()
		if err := readCtx.Err(); err != nil {
			mu.Unlock()
			return value, err
		}
		if read.refreshTTL && !data.IsUnset() && !data.IsExpired(ttl) {
			data.ResetTTL()
			if active == nil && !retryAt.IsZero() && ttl != persist.Forever {
				retryAt = time.Now().Add(ttl)
			}
		}

		wait := data.IsUnset() || read.forceRefresh
		err := lastErr
		result := active
		if data.IsUnset() && result == nil && !read.forceRefresh && time.Now().Before(retryAt) {
			mu.Unlock()
			return value, err
		}

		due := data.IsUnset() || data.IsExpired(ttl) || lastErr != nil
		if read.forceRefresh || (due && !time.Now().Before(retryAt)) {
			result = startRefresh(readCtx)
		}
		mu.Unlock()

		if !wait {
			return value, err
		}

		select {
		case <-readCtx.Done():
			return value, readCtx.Err()
		case <-result.done:
			return result.value, result.err
		}
	}
}
