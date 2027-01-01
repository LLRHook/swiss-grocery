package cache

import (
	"container/list"
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"
)

// ErrLoaderPanicked is returned to coalesced waiters when the leader flight panics.
var ErrLoaderPanicked = errors.New("cache loader panicked")

// Stats captures deterministic cache and coalescing counters.
type Stats struct {
	Hits          int64
	Misses        int64
	Coalesced     int64
	Evictions     int64
	Invalidations int64
}

type entry[K comparable, V any] struct {
	key       K
	value     V
	expiresAt time.Time
}

type flight[V any] struct {
	done           chan struct{}
	val            V
	err            error
	invalidated    bool
	leaderCanceled bool
}

// Cache is a bounded, TTL-expiring LRU cache with singleflight request coalescing
// and detached-flight invalidation. Memory is strictly bounded to O(maxEntries +
// active in-flight calls) with zero auxiliary per-key generation maps.
type Cache[K comparable, V any] struct {
	maxEntries int
	ttl        time.Duration
	now        func() time.Time

	mu       sync.Mutex
	items    map[K]*list.Element
	lru      *list.List
	inflight map[K]*flight[V]

	hits          atomic.Int64
	misses        atomic.Int64
	coalesced     atomic.Int64
	evictions     atomic.Int64
	invalidations atomic.Int64
}

// New returns a bounded TTL LRU cache. When maxEntries <= 0 or ttl <= 0,
// caching is disabled and GetOrLoad invokes loader directly without storing.
func New[K comparable, V any](maxEntries int, ttl time.Duration) *Cache[K, V] {
	return newWithClock[K, V](maxEntries, ttl, time.Now)
}

func newWithClock[K comparable, V any](maxEntries int, ttl time.Duration, now func() time.Time) *Cache[K, V] {
	c := &Cache[K, V]{
		maxEntries: maxEntries,
		ttl:        ttl,
		now:        now,
	}
	if maxEntries > 0 && ttl > 0 {
		c.items = make(map[K]*list.Element, maxEntries)
		c.lru = list.New()
		c.inflight = make(map[K]*flight[V])
	}
	return c
}

// Enabled reports whether caching is active.
func (c *Cache[K, V]) Enabled() bool {
	return c != nil && c.maxEntries > 0 && c.ttl > 0
}

// GetOrLoad returns a fresh cached value for key or invokes loader once across
// concurrent callers for the same key. Errors and panics are never cached.
//
// Invalidation semantics: Delete/Clear detach any active flight immediately so
// readers arriving after a mutation start a fresh load and cannot observe stale
// pre-mutation results, while the detached old flight cannot overwrite newer
// cache entries when it finishes.
func (c *Cache[K, V]) GetOrLoad(ctx context.Context, key K, loader func(context.Context) (V, error)) (V, error) {
	if !c.Enabled() {
		return loader(ctx)
	}

	for {
		now := c.now()

		c.mu.Lock()
		if elem, ok := c.items[key]; ok {
			ent := elem.Value.(*entry[K, V])
			if now.Before(ent.expiresAt) {
				c.lru.MoveToFront(elem)
				val := ent.value
				c.mu.Unlock()
				c.hits.Add(1)
				return val, nil
			}
			c.removeElementLocked(elem)
		}

		if fl, ok := c.inflight[key]; ok {
			c.mu.Unlock()
			c.coalesced.Add(1)
			select {
			case <-fl.done:
				// If the leader failed only because its own context was canceled
				// while our context is still alive, retry cleanly as a fresh load.
				if fl.err != nil && fl.leaderCanceled && ctx.Err() == nil {
					continue
				}
				return fl.val, fl.err
			case <-ctx.Done():
				var zero V
				return zero, ctx.Err()
			}
		}

		fl := &flight[V]{
			done: make(chan struct{}),
		}
		c.inflight[key] = fl
		c.mu.Unlock()

		c.misses.Add(1)

		return c.runFlight(ctx, key, fl, loader)
	}
}

func (c *Cache[K, V]) runFlight(ctx context.Context, key K, fl *flight[V], loader func(context.Context) (V, error)) (V, error) {
	var (
		val      V
		err      error
		panicked = true
	)
	defer func() {
		c.mu.Lock()
		if cur, ok := c.inflight[key]; ok && cur == fl {
			delete(c.inflight, key)
		}
		if panicked {
			fl.err = ErrLoaderPanicked
		} else {
			fl.val = val
			fl.err = err
			fl.leaderCanceled = err != nil && ctx.Err() != nil
			if err == nil && !fl.invalidated {
				c.putLocked(key, val, c.now().Add(c.ttl))
			}
		}
		close(fl.done)
		c.mu.Unlock()
	}()

	val, err = loader(ctx)
	panicked = false
	return val, err
}

// Delete removes key from the cache and detaches any in-flight load for key so
// subsequent callers immediately start a fresh load and the old flight cannot
// populate the cache when it completes.
func (c *Cache[K, V]) Delete(key K) {
	if !c.Enabled() {
		return
	}
	c.mu.Lock()
	if elem, ok := c.items[key]; ok {
		c.removeElementLocked(elem)
	}
	if fl, ok := c.inflight[key]; ok {
		fl.invalidated = true
		delete(c.inflight, key)
	}
	c.mu.Unlock()
	c.invalidations.Add(1)
}

// Clear empties the cache and detaches all active in-flight loads.
func (c *Cache[K, V]) Clear() {
	if !c.Enabled() {
		return
	}
	c.mu.Lock()
	clear(c.items)
	c.lru.Init()
	for k, fl := range c.inflight {
		fl.invalidated = true
		delete(c.inflight, k)
	}
	c.mu.Unlock()
	c.invalidations.Add(1)
}

// Len returns the current number of cached entries.
func (c *Cache[K, V]) Len() int {
	if !c.Enabled() {
		return 0
	}
	c.mu.Lock()
	n := len(c.items)
	c.mu.Unlock()
	return n
}

// InflightLen returns the current number of active tracked flights.
func (c *Cache[K, V]) InflightLen() int {
	if !c.Enabled() {
		return 0
	}
	c.mu.Lock()
	n := len(c.inflight)
	c.mu.Unlock()
	return n
}

// Stats returns a snapshot of cache counters.
func (c *Cache[K, V]) Stats() Stats {
	if c == nil {
		return Stats{}
	}
	return Stats{
		Hits:          c.hits.Load(),
		Misses:        c.misses.Load(),
		Coalesced:     c.coalesced.Load(),
		Evictions:     c.evictions.Load(),
		Invalidations: c.invalidations.Load(),
	}
}

func (c *Cache[K, V]) putLocked(key K, val V, expiresAt time.Time) {
	if elem, ok := c.items[key]; ok {
		ent := elem.Value.(*entry[K, V])
		ent.value = val
		ent.expiresAt = expiresAt
		c.lru.MoveToFront(elem)
		return
	}
	if c.lru.Len() >= c.maxEntries {
		oldest := c.lru.Back()
		if oldest != nil {
			c.removeElementLocked(oldest)
			c.evictions.Add(1)
		}
	}
	ent := &entry[K, V]{
		key:       key,
		value:     val,
		expiresAt: expiresAt,
	}
	elem := c.lru.PushFront(ent)
	c.items[key] = elem
}

func (c *Cache[K, V]) removeElementLocked(elem *list.Element) {
	c.lru.Remove(elem)
	ent := elem.Value.(*entry[K, V])
	delete(c.items, ent.key)
}
