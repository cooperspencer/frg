package forge

import (
	"sync"

	"github.com/cooperspencer/frg/internal/gitx"
)

const (
	maxPRDiffCacheEntries = 64
	maxPRDiffCacheBytes   = 16 << 20 // 16 MiB cap across all cached PR diffs
)

type prDiffKey struct {
	repoID  int64
	baseSHA string
	headSHA string
	open    bool
}

type prDiffEntry struct {
	commits   []gitx.Commit
	files     []gitx.FileDiff
	conflicts []string
	mergeable bool
	bytes     int
}

// prDiffCache is a bounded FIFO cache of immutable Git outputs for PRStatus
// (commits, unified diff, and mergeability check) keyed by (repoID, baseSHA,
// headSHA, open). Both entry count and total patch bytes are capped.
type prDiffCache struct {
	mu    sync.RWMutex
	items map[prDiffKey]prDiffEntry
	order []prDiffKey
	bytes int
}

func (c *prDiffCache) get(k prDiffKey) (prDiffEntry, bool) {
	c.mu.RLock()
	e, ok := c.items[k]
	c.mu.RUnlock()
	return e, ok
}

func (c *prDiffCache) put(k prDiffKey, e prDiffEntry) {
	sz := 0
	for i := range e.files {
		sz += len(e.files[i].Patch) + len(e.files[i].OldPath) + len(e.files[i].NewPath)
	}
	if sz > maxPRDiffCacheBytes/2 {
		return // don't evict the whole cache for one giant PR diff
	}
	e.bytes = sz

	c.mu.Lock()
	defer c.mu.Unlock()
	if c.items == nil {
		c.items = make(map[prDiffKey]prDiffEntry, 16)
	}
	if old, exists := c.items[k]; exists {
		c.bytes -= old.bytes
		c.items[k] = e
		c.bytes += e.bytes
		return
	}
	for len(c.order) >= maxPRDiffCacheEntries || (len(c.order) > 0 && c.bytes+e.bytes > maxPRDiffCacheBytes) {
		evict := c.order[0]
		c.order = c.order[1:]
		if old, ok := c.items[evict]; ok {
			c.bytes -= old.bytes
			delete(c.items, evict)
		}
	}
	c.items[k] = e
	c.bytes += e.bytes
	c.order = append(c.order, k)
}
