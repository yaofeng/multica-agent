package web

import (
	"fmt"
	"sync"
	"time"
)

// harnessProbeCache stores the results of subprocess probes used by the
// Harness view. Loads are single-flight per key, so concurrent page/API
// requests share one probe execution, and invalidate bumps a generation so an
// in-flight load cannot repopulate the cache after an explicit user action.
type harnessProbeCache struct {
	now func() time.Time

	mu         sync.Mutex
	generation uint64
	entries    map[string]*harnessProbeEntry
}

type harnessProbeEntry struct {
	loading    bool
	done       chan struct{}
	value      any
	err        error
	expires    time.Time
	generation uint64
}

func newHarnessProbeCache(now func() time.Time) *harnessProbeCache {
	if now == nil {
		now = time.Now
	}
	return &harnessProbeCache{
		now:     now,
		entries: make(map[string]*harnessProbeEntry),
	}
}

func (c *harnessProbeCache) do(key string, ttl time.Duration, load func() (any, error)) (any, error) {
	for {
		c.mu.Lock()
		now := c.now()
		if entry, ok := c.entries[key]; ok {
			if entry.loading {
				done := entry.done
				c.mu.Unlock()
				<-done
				continue
			}
			if now.Before(entry.expires) {
				value, err := entry.value, entry.err
				c.mu.Unlock()
				return value, err
			}
			delete(c.entries, key)
		}
		entry := &harnessProbeEntry{
			loading:    true,
			done:       make(chan struct{}),
			generation: c.generation,
		}
		c.entries[key] = entry
		c.mu.Unlock()

		value, err := load()

		c.mu.Lock()
		if c.generation != entry.generation {
			// An explicit invalidation happened while the probe was running.
			// Drop this result and retry against the new generation so the
			// caller observes data produced after the invalidation.
			if c.entries[key] == entry {
				delete(c.entries, key)
			}
			close(entry.done)
			c.mu.Unlock()
			continue
		}
		if err != nil {
			if c.entries[key] == entry {
				delete(c.entries, key)
			}
			close(entry.done)
			c.mu.Unlock()
			return nil, err
		}
		entry.loading = false
		entry.value = value
		entry.err = nil
		entry.expires = c.now().Add(ttl)
		close(entry.done)
		c.mu.Unlock()
		return value, nil
	}
}

func (c *harnessProbeCache) invalidate() {
	c.mu.Lock()
	c.generation++
	c.entries = make(map[string]*harnessProbeEntry)
	c.mu.Unlock()
}

func (c *harnessProbeCache) generationValue() uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.generation
}

func harnessProbeCached[T any](c *harnessProbeCache, key string, ttl time.Duration, load func() (T, error)) (T, error) {
	var zero T
	raw, err := c.do(key, ttl, func() (any, error) {
		return load()
	})
	if err != nil {
		return zero, err
	}
	value, ok := raw.(T)
	if !ok {
		return zero, fmt.Errorf("harness probe cache type mismatch for %s", key)
	}
	return value, nil
}
