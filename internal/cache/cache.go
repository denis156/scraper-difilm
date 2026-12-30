// Package cache provides a small in-memory TTL cache with in-flight request
// deduplication (singleflight). It keeps the service dependency-free beyond
// x/crypto and bounds memory usage with maxEntries.
package cache

import (
	"context"
	"errors"
	"sync"
	"time"
)

type entry[T any] struct {
	value     T
	expiresAt time.Time
}

type call[T any] struct {
	done  chan struct{}
	value T
	err   error
}

// Cache is a concurrency-safe TTL cache for values of type T.
type Cache[T any] struct {
	mu         sync.Mutex
	ttl        time.Duration
	maxEntries int
	entries    map[string]entry[T]
	inflight   map[string]*call[T]
	now        func() time.Time
}

// New returns a cache whose entries live for ttl and whose map is capped at
// maxEntries (<= 0 means unlimited).
func New[T any](ttl time.Duration, maxEntries int) *Cache[T] {
	return &Cache[T]{
		ttl:        ttl,
		maxEntries: maxEntries,
		entries:    make(map[string]entry[T]),
		inflight:   make(map[string]*call[T]),
		now:        time.Now,
	}
}

// GetOrLoad returns a cached value if present and unexpired; otherwise it calls
// load once, sharing the result with concurrent callers for the same key. The
// returned hit is true only when the value came from the cache. Errors are not
// cached. load must honor ctx cancellation.
func (c *Cache[T]) GetOrLoad(ctx context.Context, key string, load func(context.Context) (T, error)) (T, bool, error) {
	var zero T
	if c.ttl <= 0 {
		v, err := load(ctx)
		return v, false, err
	}
	if v, ok := c.get(key); ok {
		return v, true, nil
	}

	c.mu.Lock()
	if v, ok := c.getLocked(key); ok {
		c.mu.Unlock()
		return v, true, nil
	}
	if cl, ok := c.inflight[key]; ok {
		c.mu.Unlock()
		select {
		case <-cl.done:
			return cl.value, false, cl.err
		case <-ctx.Done():
			return zero, false, ctx.Err()
		}
	}
	cl := &call[T]{done: make(chan struct{})}
	c.inflight[key] = cl
	c.mu.Unlock()

	var val T
	var err error
	func() {
		defer func() {
			rec := recover()
			c.mu.Lock()
			if rec != nil {
				cl.value, cl.err = zero, errors.New("cache: loader panicked")
			} else {
				cl.value, cl.err = val, err
				if err == nil {
					c.setLocked(key, val)
				} else {
					cl.value = zero
				}
			}
			delete(c.inflight, key)
			close(cl.done)
			c.mu.Unlock()
			if rec != nil {
				panic(rec)
			}
		}()
		val, err = load(ctx)
	}()

	return cl.value, false, cl.err
}

func (c *Cache[T]) get(key string) (T, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.getLocked(key)
}

func (c *Cache[T]) getLocked(key string) (T, bool) {
	var zero T
	ent, ok := c.entries[key]
	if !ok {
		return zero, false
	}
	if !c.now().Before(ent.expiresAt) {
		delete(c.entries, key)
		return zero, false
	}
	return ent.value, true
}

func (c *Cache[T]) setLocked(key string, value T) {
	now := c.now()
	expiresAt := now.Add(c.ttl)
	if _, exists := c.entries[key]; !exists && c.maxEntries > 0 && len(c.entries) >= c.maxEntries {
		for k, ent := range c.entries {
			if !now.Before(ent.expiresAt) {
				delete(c.entries, k)
			}
		}
		for len(c.entries) >= c.maxEntries {
			var oldestKey string
			var oldest time.Time
			first := true
			for k, ent := range c.entries {
				if first || ent.expiresAt.Before(oldest) {
					oldestKey, oldest, first = k, ent.expiresAt, false
				}
			}
			delete(c.entries, oldestKey)
		}
	}
	c.entries[key] = entry[T]{value: value, expiresAt: expiresAt}
}
