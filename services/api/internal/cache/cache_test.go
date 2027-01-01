package cache

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestCacheHitExpiryAndEviction(t *testing.T) {
	now := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
	c := newWithClock[string, int](2, 30*time.Second, func() time.Time { return now })

	var loads atomic.Int64
	load := func(val int) func(context.Context) (int, error) {
		return func(context.Context) (int, error) {
			loads.Add(1)
			return val, nil
		}
	}

	v, err := c.GetOrLoad(context.Background(), "a", load(1))
	if err != nil || v != 1 {
		t.Fatalf("got (%d, %v), want (1, nil)", v, err)
	}
	v, err = c.GetOrLoad(context.Background(), "a", load(999))
	if err != nil || v != 1 {
		t.Fatalf("expected cached 1, got (%d, %v)", v, err)
	}
	if loads.Load() != 1 {
		t.Fatalf("expected 1 load, got %d", loads.Load())
	}

	// Fill capacity (2) and trigger LRU eviction of "b" after refreshing "a".
	_, _ = c.GetOrLoad(context.Background(), "b", load(2))
	_, _ = c.GetOrLoad(context.Background(), "a", load(999)) // promotes "a"
	_, _ = c.GetOrLoad(context.Background(), "c", load(3))   // evicts "b"

	if c.Len() != 2 {
		t.Fatalf("expected bounded len 2, got %d", c.Len())
	}
	if st := c.Stats(); st.Evictions != 1 {
		t.Fatalf("expected 1 eviction, got %+v", st)
	}

	// Advance clock past TTL -> "a" must reload.
	now = now.Add(31 * time.Second)
	v, err = c.GetOrLoad(context.Background(), "a", load(10))
	if err != nil || v != 10 {
		t.Fatalf("expected reloaded 10 after TTL expiry, got (%d, %v)", v, err)
	}
}

func TestCacheErrorsNotCached(t *testing.T) {
	c := New[string, int](8, time.Minute)
	sentinel := errors.New("db down")
	calls := 0
	_, err := c.GetOrLoad(context.Background(), "k", func(context.Context) (int, error) {
		calls++
		return 0, sentinel
	})
	if !errors.Is(err, sentinel) {
		t.Fatalf("expected sentinel error, got %v", err)
	}
	v, err := c.GetOrLoad(context.Background(), "k", func(context.Context) (int, error) {
		calls++
		return 42, nil
	})
	if err != nil || v != 42 || calls != 2 {
		t.Fatalf("expected retry after error: v=%d err=%v calls=%d", v, err, calls)
	}
}

func TestCacheSingleflightCoalescing(t *testing.T) {
	c := New[string, string](16, time.Minute)
	var loads atomic.Int64
	gate := make(chan struct{})
	started := make(chan struct{}, 1)

	const workers = 16
	var wg sync.WaitGroup
	wg.Add(workers)
	results := make([]string, workers)
	for i := 0; i < workers; i++ {
		go func(idx int) {
			defer wg.Done()
			v, err := c.GetOrLoad(context.Background(), "hot", func(context.Context) (string, error) {
				loads.Add(1)
				select {
				case started <- struct{}{}:
				default:
				}
				<-gate
				return "fresh", nil
			})
			if err != nil {
				t.Errorf("worker %d err: %v", idx, err)
				return
			}
			results[idx] = v
		}(i)
	}

	<-started
	time.Sleep(10 * time.Millisecond)
	close(gate)
	wg.Wait()

	if loads.Load() != 1 {
		t.Fatalf("expected singleflight to coalesce %d callers into 1 load, got %d", workers, loads.Load())
	}
	for i, r := range results {
		if r != "fresh" {
			t.Fatalf("worker %d got %q, want fresh", i, r)
		}
	}
	if st := c.Stats(); st.Coalesced < 1 {
		t.Fatalf("expected coalesced count > 0, got %+v", st)
	}
}

// Regression: a reader arriving AFTER Delete must NOT join the pre-mutation
// in-flight load, must immediately start a fresh load, and the old flight must
// not overwrite the fresh cache entry when it completes later.
func TestCacheDeleteDetachesInFlightForSubsequentReaders(t *testing.T) {
	c := New[string, string](16, time.Minute)
	oldStarted := make(chan struct{})
	oldRelease := make(chan struct{})
	oldDone := make(chan struct{})

	go func() {
		defer close(oldDone)
		_, _ = c.GetOrLoad(context.Background(), "list:1", func(context.Context) (string, error) {
			close(oldStarted)
			<-oldRelease
			return "stale-v1", nil
		})
	}()

	<-oldStarted
	// Mutation invalidates the key while old flight is still running.
	c.Delete("list:1")

	// Reader starting AFTER Delete must immediately run a fresh load without
	// blocking on oldRelease or receiving "stale-v1".
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	got, err := c.GetOrLoad(ctx, "list:1", func(context.Context) (string, error) {
		return "fresh-v2", nil
	})
	if err != nil || got != "fresh-v2" {
		t.Fatalf("post-Delete reader got (%q, %v), want (fresh-v2, nil)", got, err)
	}

	// Now allow the old pre-mutation flight to complete; it must NOT overwrite fresh-v2.
	close(oldRelease)
	<-oldDone

	after, err := c.GetOrLoad(context.Background(), "list:1", func(context.Context) (string, error) {
		return "unexpected-reload", nil
	})
	if err != nil || after != "fresh-v2" {
		t.Fatalf("old flight corrupted cache: got (%q, %v), want (fresh-v2, nil)", after, err)
	}
	if c.InflightLen() != 0 {
		t.Fatalf("expected 0 active flights, got %d", c.InflightLen())
	}
}

// Regression: Clear detaches all in-flight loads just like Delete.
func TestCacheClearDetachesInFlight(t *testing.T) {
	c := New[string, string](16, time.Minute)
	oldStarted := make(chan struct{})
	oldRelease := make(chan struct{})
	oldDone := make(chan struct{})

	go func() {
		defer close(oldDone)
		_, _ = c.GetOrLoad(context.Background(), "k1", func(context.Context) (string, error) {
			close(oldStarted)
			<-oldRelease
			return "stale", nil
		})
	}()

	<-oldStarted
	c.Clear()

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	got, err := c.GetOrLoad(ctx, "k1", func(context.Context) (string, error) {
		return "fresh", nil
	})
	if err != nil || got != "fresh" {
		t.Fatalf("post-Clear reader got (%q, %v), want (fresh, nil)", got, err)
	}

	close(oldRelease)
	<-oldDone

	after, err := c.GetOrLoad(context.Background(), "k1", func(context.Context) (string, error) {
		return "unexpected", nil
	})
	if err != nil || after != "fresh" {
		t.Fatalf("old flight overwrote cache after Clear: got (%q, %v)", after, err)
	}
}

// Regression: if a leader flight panics, coalesced waiters must NOT hang forever
// and subsequent callers must be able to load cleanly.
func TestCacheLeaderPanicDoesNotStrandWaiters(t *testing.T) {
	c := New[string, string](16, time.Minute)
	started := make(chan struct{})
	proceed := make(chan struct{})

	leaderPanicked := make(chan bool, 1)
	go func() {
		defer func() {
			leaderPanicked <- (recover() != nil)
		}()
		_, _ = c.GetOrLoad(context.Background(), "boom", func(context.Context) (string, error) {
			close(started)
			<-proceed
			panic("boom!")
		})
	}()

	<-started
	waiterDone := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_, err := c.GetOrLoad(ctx, "boom", func(context.Context) (string, error) {
			return "should-coalesce", nil
		})
		waiterDone <- err
	}()

	// Let waiter attach to the active flight, then trigger panic.
	time.Sleep(15 * time.Millisecond)
	close(proceed)

	if !<-leaderPanicked {
		t.Fatal("expected leader panic to propagate")
	}
	if err := <-waiterDone; !errors.Is(err, ErrLoaderPanicked) {
		t.Fatalf("expected waiter to receive ErrLoaderPanicked, got %v", err)
	}
	if c.InflightLen() != 0 {
		t.Fatalf("expected inflight map cleaned after panic, got %d", c.InflightLen())
	}

	// Subsequent call must succeed cleanly.
	v, err := c.GetOrLoad(context.Background(), "boom", func(context.Context) (string, error) {
		return "recovered", nil
	})
	if err != nil || v != "recovered" {
		t.Fatalf("expected recovery after panic, got (%q, %v)", v, err)
	}
}

// Regression: if the leader cancels its context, a coalesced waiter with a live
// context retries cleanly instead of failing with the leader's cancellation error.
func TestCacheLeaderCancelDoesNotFailLiveWaiter(t *testing.T) {
	c := New[string, string](16, time.Minute)
	leaderCtx, leaderCancel := context.WithCancel(context.Background())
	started := make(chan struct{})

	leaderErrCh := make(chan error, 1)
	go func() {
		_, err := c.GetOrLoad(leaderCtx, "cancel-key", func(ctx context.Context) (string, error) {
			close(started)
			<-ctx.Done()
			return "", ctx.Err()
		})
		leaderErrCh <- err
	}()

	<-started
	waiterResCh := make(chan string, 1)
	waiterErrCh := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		v, err := c.GetOrLoad(ctx, "cancel-key", func(ctx context.Context) (string, error) {
			return "waiter-fresh", nil
		})
		waiterResCh <- v
		waiterErrCh <- err
	}()

	time.Sleep(15 * time.Millisecond)
	leaderCancel()

	if err := <-leaderErrCh; !errors.Is(err, context.Canceled) {
		t.Fatalf("expected leader context.Canceled, got %v", err)
	}
	if err := <-waiterErrCh; err != nil {
		t.Fatalf("expected live waiter to retry and succeed, got err=%v", err)
	}
	if got := <-waiterResCh; got != "waiter-fresh" {
		t.Fatalf("expected waiter-fresh, got %q", got)
	}
}

// Regression: repeated Delete calls across many unique keys while another key
// stays in flight must not accumulate unbounded internal metadata.
func TestCacheBoundedStateUnderDeleteChurn(t *testing.T) {
	c := New[string, int](4, time.Minute)
	holdStarted := make(chan struct{})
	holdRelease := make(chan struct{})
	holdDone := make(chan struct{})

	go func() {
		defer close(holdDone)
		_, _ = c.GetOrLoad(context.Background(), "inflight-holder", func(context.Context) (int, error) {
			close(holdStarted)
			<-holdRelease
			return 1, nil
		})
	}()
	<-holdStarted

	for i := 0; i < 2000; i++ {
		k := fmt.Sprintf("churn-%d", i)
		_, _ = c.GetOrLoad(context.Background(), k, func(context.Context) (int, error) { return i, nil })
		c.Delete(k)
	}

	close(holdRelease)
	<-holdDone

	if c.Len() > 4 {
		t.Fatalf("cache len exceeded maxEntries: %d", c.Len())
	}
	if c.InflightLen() != 0 {
		t.Fatalf("expected 0 inflight entries after completion, got %d", c.InflightLen())
	}
}

func TestCacheDisabledPassThrough(t *testing.T) {
	c := New[string, int](0, 0)
	if c.Enabled() {
		t.Fatal("expected cache disabled")
	}
	calls := 0
	for i := 0; i < 3; i++ {
		v, err := c.GetOrLoad(context.Background(), "k", func(context.Context) (int, error) {
			calls++
			return calls, nil
		})
		if err != nil || v != i+1 {
			t.Fatalf("iteration %d: got (%d, %v)", i, v, err)
		}
	}
	if calls != 3 {
		t.Fatalf("expected 3 direct calls, got %d", calls)
	}
}
