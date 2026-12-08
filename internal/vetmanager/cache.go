package vetmanager

import (
	"strings"
	"sync"
	"time"
)

// Cache keeps answers in memory for a short time, so a doctor refreshing the
// schedule does not hit VetManager every time. Nothing is written to disk: the
// data is the clinic's, and Aura does not keep a copy of it.
type Cache struct {
	mu  sync.Mutex
	m   map[string]cacheEntry
	now func() time.Time
}

type cacheEntry struct {
	value   any
	expires time.Time
}

const maxCacheEntries = 2000

func NewCache() *Cache { return &Cache{m: map[string]cacheEntry{}, now: time.Now} }

func (c *Cache) get(key string) (any, bool) {
	if c == nil {
		return nil, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.m[key]
	if !ok || !c.now().Before(e.expires) {
		delete(c.m, key)
		return nil, false
	}
	return e.value, true
}

func (c *Cache) set(key string, value any, ttl time.Duration) {
	if c == nil || ttl <= 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.m) >= maxCacheEntries {
		now := c.now()
		for k, e := range c.m {
			if !now.Before(e.expires) {
				delete(c.m, k)
			}
		}
		if len(c.m) >= maxCacheEntries {
			c.m = map[string]cacheEntry{}
		}
	}
	c.m[key] = cacheEntry{value: value, expires: c.now().Add(ttl)}
}

// forgetPrefix drops every answer whose key starts with prefix.
func (c *Cache) forgetPrefix(prefix string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for k := range c.m {
		if strings.HasPrefix(k, prefix) {
			delete(c.m, k)
		}
	}
}
