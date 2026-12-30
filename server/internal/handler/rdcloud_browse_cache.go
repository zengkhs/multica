package handler

import (
	"sync"
	"time"
)

const (
	rdcloudProjectsCacheTTL     = 1 * time.Minute
	rdcloudRepositoriesCacheTTL = 2 * time.Minute
	rdcloudActiveCatalogTTL     = 5 * time.Minute
	rdcloudBrowseCacheMax       = 512
)

type rdcloudBrowseEntry struct {
	value   any
	expires time.Time
}

// rdcloudBrowseTTLCache holds successful 研发云 picker responses for a short TTL
// so reopening the dialog or switching back to a recent project does not repeat
// the signed capability-open calls. Entries are keyed by the acting 研发云 user
// id plus the query, never by credentials; failed calls are never cached.
type rdcloudBrowseTTLCache struct {
	mu      sync.RWMutex
	entries map[string]rdcloudBrowseEntry
}

var rdcloudBrowseCache = newRdcloudBrowseTTLCache()

func newRdcloudBrowseTTLCache() *rdcloudBrowseTTLCache {
	return &rdcloudBrowseTTLCache{entries: make(map[string]rdcloudBrowseEntry)}
}

func (c *rdcloudBrowseTTLCache) get(key string) (any, bool) {
	if c == nil {
		return nil, false
	}
	now := time.Now()
	c.mu.RLock()
	entry, ok := c.entries[key]
	c.mu.RUnlock()
	if !ok {
		return nil, false
	}
	if now.After(entry.expires) {
		c.mu.Lock()
		if cur, exists := c.entries[key]; exists && now.After(cur.expires) {
			delete(c.entries, key)
		}
		c.mu.Unlock()
		return nil, false
	}
	return entry.value, true
}

func (c *rdcloudBrowseTTLCache) set(key string, value any, ttl time.Duration) {
	if c == nil {
		return
	}
	now := time.Now()
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.entries) >= rdcloudBrowseCacheMax {
		for k, e := range c.entries {
			if now.After(e.expires) {
				delete(c.entries, k)
			}
		}
		for len(c.entries) >= rdcloudBrowseCacheMax {
			for k := range c.entries {
				delete(c.entries, k)
				break
			}
		}
	}
	c.entries[key] = rdcloudBrowseEntry{value: value, expires: now.Add(ttl)}
}

func (c *rdcloudBrowseTTLCache) clear() {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.entries = make(map[string]rdcloudBrowseEntry)
	c.mu.Unlock()
}
