package gallery

import (
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"
)

// cacheTTL bounds how long a view can miss changes made outside the app, such as files copied into downloads/.
const cacheTTL = 10 * time.Minute

// cache keys ignore case.
type cache[V any] struct {
	mu      sync.Mutex
	entries map[string]cacheEntry[V]
	gen     map[string]int
	flight  singleflight.Group
}

type cacheEntry[V any] struct {
	v  V
	at time.Time
}

func (c *cache[V]) get(key string, load func() (V, error)) V {
	key = strings.ToLower(key)
	c.mu.Lock()
	e, ok := c.entries[key]
	gen := c.gen[key]
	c.mu.Unlock()
	if ok && time.Since(e.at) <= cacheTTL {
		return e.v
	}
	v, _, _ := c.flight.Do(key+"#"+strconv.Itoa(gen), func() (any, error) {
		v, err := load()
		c.mu.Lock()
		defer c.mu.Unlock()
		if err == nil && c.gen[key] == gen {
			if c.entries == nil {
				c.entries = map[string]cacheEntry[V]{}
			}
			c.entries[key] = cacheEntry[V]{v, time.Now()}
		}
		return v, nil
	})
	return v.(V)
}

func (c *cache[V]) drop(key string) {
	key = strings.ToLower(key)
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.entries, key)
	if c.gen == nil {
		c.gen = map[string]int{}
	}
	c.gen[key]++
}
