package cache

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/weave-lab/cachin/persist"
)

// waitingContext signals once a read has joined a refresh and begun waiting.
type waitingContext struct {
	context.Context
	waiting chan struct{}
	once    sync.Once
}

func (ctx *waitingContext) Done() <-chan struct{} {
	ctx.once.Do(func() { close(ctx.waiting) })
	return ctx.Context.Done()
}

func waitFor[T any](t *testing.T, ch <-chan T) T {
	t.Helper()

	select {
	case value := <-ch:
		return value
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for cache refresh")
		var zero T
		return zero
	}
}

func TestInMemoryWithRefresh_canceledBeforeRead(t *testing.T) {
	readCtx, cancel := context.WithCancel(context.Background())
	cancel()
	var calls atomic.Int32

	fn := InMemoryWithRefresh(time.Hour, func(context.Context) (string, error) {
		calls.Add(1)
		return "", nil
	})
	if _, err := fn(readCtx); !errors.Is(err, context.Canceled) {
		t.Errorf("canceled read error = %v, want context.Canceled", err)
	}
	if got := calls.Load(); got != 0 {
		t.Errorf("fetches = %d, want 0", got)
	}
}

func TestInMemoryWithRefresh(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	started := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32
	fn := InMemoryWithRefresh(time.Hour, func(ctx context.Context) (string, error) {
		if calls.Add(1) == 1 {
			return "old", nil
		}

		close(started)
		select {
		case <-release:
			return "new", nil
		case <-ctx.Done():
			return "", ctx.Err()
		}
	})
	if got, err := fn(ctx); got != "old" || err != nil {
		t.Fatalf("initial read = %q, %v, want old, nil", got, err)
	}

	requestCtx, cancelRequest := context.WithCancel(ctx)
	canceled := make(chan error, 1)
	go func() {
		_, err := fn(requestCtx, WithForceRefresh())
		canceled <- err
	}()
	waitFor(t, started)

	if got, err := fn(ctx); got != "old" || err != nil {
		t.Fatalf("read during refresh = %q, %v, want old, nil", got, err)
	}

	waiter := &waitingContext{Context: ctx, waiting: make(chan struct{})}
	fresh := make(chan string, 1)
	go func() {
		got, err := fn(waiter, WithForceRefresh())
		if err != nil {
			t.Error(err)
		}
		fresh <- got
	}()
	waitFor(t, waiter.waiting)
	cancelRequest()
	if err := waitFor(t, canceled); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled read error = %v, want context.Canceled", err)
	}

	close(release)
	if got := waitFor(t, fresh); got != "new" {
		t.Fatalf("forced read = %q, want new", got)
	}
	if got, err := fn(ctx); got != "new" || err != nil {
		t.Fatalf("read after refresh = %q, %v, want new, nil", got, err)
	}
	if got := calls.Load(); got != 2 {
		t.Errorf("fetches = %d, want 2", got)
	}
}

func TestInMemoryWithRefresh_concurrentColdReads(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	release := make(chan struct{})
	var calls atomic.Int32
	fn := InMemoryWithRefresh(persist.Forever, func(ctx context.Context) (string, error) {
		calls.Add(1)
		select {
		case <-release:
			return "teams", nil
		case <-ctx.Done():
			return "", ctx.Err()
		}
	})

	var readers sync.WaitGroup
	for i := 0; i < 10; i++ {
		waiter := &waitingContext{Context: ctx, waiting: make(chan struct{})}
		readers.Add(1)
		go func() {
			defer readers.Done()
			if got, err := fn(waiter); got != "teams" || err != nil {
				t.Errorf("cold read = %q, %v, want teams, nil", got, err)
			}
		}()
		waitFor(t, waiter.waiting)
	}
	close(release)
	readers.Wait()
	if got := calls.Load(); got != 1 {
		t.Errorf("fetches = %d, want 1", got)
	}
}

func TestInMemoryWithRefresh_failureAndRetry(t *testing.T) {
	for _, warm := range []bool{false, true} {
		name := "cold"
		if warm {
			name = "warm"
		}
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			failed := errors.New("provider unavailable")
			retry := make(chan struct{})
			release := make(chan struct{})
			var calls atomic.Int32
			fn := inMemoryWithRefresh(persist.Forever, time.Hour, func(ctx context.Context) (string, error) {
				call := calls.Add(1)
				if warm {
					call--
					if call == 0 {
						return "old", nil
					}
				}
				if call == 1 {
					return "", failed
				}

				close(retry)
				select {
				case <-release:
					return "new", nil
				case <-ctx.Done():
					return "", ctx.Err()
				}
			})

			want := ""
			if warm {
				want = "old"
				if _, err := fn(ctx); err != nil {
					t.Fatal(err)
				}
			}
			if got, err := fn(ctx, WithForceRefresh()); got != want || !errors.Is(err, failed) {
				t.Fatalf("failed refresh = %q, %v, want %q and provider error", got, err, want)
			}
			for i := 0; i < 10; i++ {
				got, err := fn(ctx)
				if got != want || !errors.Is(err, failed) {
					t.Fatalf("read after failure = %q, %v", got, err)
				}
			}

			wantCalls := int32(1)
			if warm {
				wantCalls++
			}
			if got := calls.Load(); got != wantCalls {
				t.Fatalf("fetches without a read = %d, want %d", got, wantCalls)
			}

			type result struct {
				value string
				err   error
			}
			done := make(chan result, 1)
			go func() {
				got, err := fn(ctx, WithForceRefresh())
				done <- result{got, err}
			}()
			waitFor(t, retry)
			close(release)
			got := waitFor(t, done)
			if got.value != "new" || got.err != nil {
				t.Errorf("forced retry = %q, %v, want new, nil", got.value, got.err)
			}
		})
	}
}

func TestInMemoryWithRefresh_retryAfterDelay(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	started := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32
	failed := errors.New("provider unavailable")
	fn := inMemoryWithRefresh(persist.Forever, 20*time.Millisecond, func(ctx context.Context) (string, error) {
		switch calls.Add(1) {
		case 1:
			return "old", nil
		case 2:
			return "", failed
		default:
			close(started)
			select {
			case <-release:
				return "new", nil
			case <-ctx.Done():
				return "", ctx.Err()
			}
		}
	})
	if _, err := fn(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := fn(ctx, WithForceRefresh()); err == nil {
		t.Fatal("expected refresh failure")
	}

	time.Sleep(30 * time.Millisecond)
	if got := calls.Load(); got != 2 {
		t.Fatalf("fetches without a read = %d, want 2", got)
	}
	if got, err := fn(ctx); got != "old" || !errors.Is(err, failed) {
		t.Fatalf("retry read = %q, %v, want old and provider error", got, err)
	}
	waitFor(t, started)

	waiter := &waitingContext{Context: ctx, waiting: make(chan struct{})}
	fresh := make(chan error, 1)
	go func() {
		_, err := fn(waiter, WithForceRefresh())
		fresh <- err
	}()
	waitFor(t, waiter.waiting)
	close(release)
	if err := waitFor(t, fresh); err != nil {
		t.Fatal(err)
	}
	if got, err := fn(ctx); got != "new" || err != nil {
		t.Fatalf("read after retry = %q, %v, want new, nil", got, err)
	}
}

func TestInMemoryWithRefresh_refreshTTLAfterFailure(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	started := make(chan struct{}, 1)
	var calls atomic.Int32
	failed := errors.New("provider unavailable")
	fn := inMemoryWithRefresh(time.Hour, 20*time.Millisecond, func(context.Context) (string, error) {
		switch calls.Add(1) {
		case 1:
			return "old", nil
		case 2:
			return "", failed
		default:
			started <- struct{}{}
			return "new", nil
		}
	})
	if _, err := fn(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := fn(ctx, WithForceRefresh()); err == nil {
		t.Fatal("expected refresh failure")
	}
	if got, err := fn(ctx, WithRefreshTTL()); got != "old" || !errors.Is(err, failed) {
		t.Fatalf("TTL refresh read = %q, %v, want old and provider error", got, err)
	}

	time.Sleep(30 * time.Millisecond)
	if got, err := fn(ctx); got != "old" || !errors.Is(err, failed) {
		t.Fatalf("read after retry interval = %q, %v, want old and provider error", got, err)
	}
	select {
	case <-started:
		t.Fatal("fresh value was refreshed despite WithRefreshTTL")
	case <-time.After(100 * time.Millisecond):
	}
}

func TestInMemoryWithRefresh_fetchContext(t *testing.T) {
	type key string
	readCtx := context.WithValue(context.Background(), key("request"), "request value")
	fn := InMemoryWithRefresh(time.Hour, func(ctx context.Context) (string, error) {
		value, _ := ctx.Value(key("request")).(string)
		return value, nil
	})
	for _, options := range [][]Option{nil, {WithForceRefresh()}} {
		if got, err := fn(readCtx, options...); got != "request value" || err != nil {
			t.Errorf("read = %q, %v, want request value, nil", got, err)
		}
	}
}

func TestInMemoryWithRefresh_expiration(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	started := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32
	fn := InMemoryWithRefresh(20*time.Millisecond, func(ctx context.Context) (string, error) {
		if calls.Add(1) == 1 {
			return "old", nil
		}

		select {
		case <-started:
		default:
			close(started)
		}
		select {
		case <-release:
			return "new", nil
		case <-ctx.Done():
			return "", ctx.Err()
		}
	})
	if _, err := fn(ctx); err != nil {
		t.Fatal(err)
	}

	time.Sleep(30 * time.Millisecond)
	if got := calls.Load(); got != 1 {
		t.Fatalf("fetches without a read = %d, want 1", got)
	}
	if got, err := fn(ctx); got != "old" || err != nil {
		t.Fatalf("read after expiration = %q, %v, want old, nil", got, err)
	}
	waitFor(t, started)

	waiter := &waitingContext{Context: ctx, waiting: make(chan struct{})}
	fresh := make(chan string, 1)
	go func() {
		got, err := fn(waiter, WithForceRefresh())
		if err != nil {
			t.Error(err)
		}
		fresh <- got
	}()
	waitFor(t, waiter.waiting)
	close(release)
	if got := waitFor(t, fresh); got != "new" {
		t.Fatalf("forced read = %q, want new", got)
	}
	if got := calls.Load(); got != 2 {
		t.Errorf("fetches = %d, want 2", got)
	}
}

func TestInMemoryWithRefresh_refreshTTL(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		fn := InMemoryWithRefresh(time.Hour, func(context.Context) (int32, error) {
			return calls.Add(1), nil
		})
		ctx := t.Context()
		if _, err := fn(ctx); err != nil {
			t.Fatal(err)
		}

		time.Sleep(45 * time.Minute)
		if _, err := fn(ctx, WithRefreshTTL()); err != nil {
			t.Fatal(err)
		}
		time.Sleep(30 * time.Minute)
		if got, err := fn(ctx); got != 1 || err != nil {
			t.Fatalf("read before extended expiry = %d, %v, want 1, nil", got, err)
		}
		if got := calls.Load(); got != 1 {
			t.Fatalf("fetches before extended expiry = %d, want 1", got)
		}

		time.Sleep(31 * time.Minute)
		if got, err := fn(ctx); got != 1 || err != nil {
			t.Fatalf("read after extended expiry = %d, %v, want 1, nil", got, err)
		}
		synctest.Wait()
		if got, err := fn(ctx); got != 2 || err != nil {
			t.Fatalf("read after refresh = %d, %v, want 2, nil", got, err)
		}
	})
}

func TestInMemoryWithRefresh_cancellation(t *testing.T) {
	fn := InMemoryWithRefresh(time.Hour, func(ctx context.Context) (string, error) {
		ctx, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
		defer cancel()
		<-ctx.Done()
		return "", ctx.Err()
	})
	if _, err := fn(context.Background()); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("refresh error = %v, want context.DeadlineExceeded", err)
	}
}
