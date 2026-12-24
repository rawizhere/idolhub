package gallery

import (
	"maps"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"
)

// cacheTTL bounds how long a view can miss changes made outside the app, such as files copied into downloads/.
const cacheTTL = 10 * time.Minute

// cache keeps one value per key until it expires or is dropped. Concurrent misses share one load.
type cache[V any] struct {
	mu      sync.Mutex
	entries map[string]cacheEntry[V]
	// gen counts drops per lowercase key, so a load that started before a drop cannot store its stale result
	gen    map[string]int
	flight singleflight.Group
}

type cacheEntry[V any] struct {
	v  V
	at time.Time
}

// get returns the cached value or loads it. A value that comes with an error is returned but not kept.
func (c *cache[V]) get(key string, load func() (V, error)) V {
	c.mu.Lock()
	e, ok := c.entries[key]
	gen := c.gen[strings.ToLower(key)]
	c.mu.Unlock()
	if ok && time.Since(e.at) <= cacheTTL {
		return e.v
	}
	v, _, _ := c.flight.Do(key+"#"+strconv.Itoa(gen), func() (any, error) {
		v, err := load()
		c.mu.Lock()
		defer c.mu.Unlock()
		if err == nil && c.gen[strings.ToLower(key)] == gen {
			if c.entries == nil {
				c.entries = map[string]cacheEntry[V]{}
			}
			c.entries[key] = cacheEntry[V]{v, time.Now()}
		}
		return v, nil
	})
	return v.(V)
}

// drop forgets a key in every letter case: handles ignore case, but folders may not.
func (c *cache[V]) drop(key string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	maps.DeleteFunc(c.entries, func(k string, _ cacheEntry[V]) bool { return strings.EqualFold(k, key) })
	if c.gen == nil {
		c.gen = map[string]int{}
	}
	c.gen[strings.ToLower(key)]++
}
