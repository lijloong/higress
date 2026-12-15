package edge_prefix_cache

import (
	"container/list"
	"strconv"
	"sync"
)

// indexEntry records one block digest a cloud DP confirmed as cached.
type indexEntry struct {
	key         string
	namespace   string
	confirmedAt int64
}

// dpIndex is the gateway-side view of one DP: the digests the cloud confirmed
// as hit, most recently confirmed first. It is a routing hint built from
// observed feedback, never a mirror of the cloud cache.
type dpIndex struct {
	capacity   int
	order      *list.List
	entries    map[string]*list.Element
	namespaces map[string]int
}

// prefixIndex holds one dpIndex per candidate cluster.
type prefixIndex struct {
	mu              sync.RWMutex
	defaultCapacity int
	perDP           map[string]*dpIndex
}

func newPrefixIndex(defaultCapacity int) *prefixIndex {
	if defaultCapacity <= 0 {
		defaultCapacity = DefaultCapacityBlocks
	}
	return &prefixIndex{
		defaultCapacity: defaultCapacity,
		perDP:           map[string]*dpIndex{},
	}
}

func namespaceKey(model string, blockSize int) string {
	return model + "\x00" + strconv.Itoa(blockSize)
}

func entryKey(model string, blockSize int, digest []byte) string {
	return namespaceKey(model, blockSize) + "\x00" + string(digest)
}

func (index *prefixIndex) dp(name string) *dpIndex {
	cache := index.perDP[name]
	if cache == nil {
		cache = &dpIndex{
			capacity:   index.defaultCapacity,
			order:      list.New(),
			entries:    map[string]*list.Element{},
			namespaces: map[string]int{},
		}
		index.perDP[name] = cache
	}
	return cache
}

func (index *prefixIndex) setCapacity(dp string, capacity int) {
	if capacity <= 0 {
		return
	}
	index.mu.Lock()
	defer index.mu.Unlock()
	cache := index.dp(dp)
	cache.capacity = capacity
	cache.evict()
}

// matched returns how many leading blocks of the chain the DP is expected to
// have cached. The search stops at the first miss because the cloud hit search
// only credits a contiguous prefix, and eviction can leave holes behind.
func (index *prefixIndex) matched(dp, model string, blockSize int, digests [][]byte) int {
	index.mu.RLock()
	defer index.mu.RUnlock()
	cache := index.perDP[dp]
	if cache == nil {
		return 0
	}
	matched := 0
	for position, digest := range digests {
		if cache.entries[entryKey(model, blockSize, digest)] == nil {
			break
		}
		matched = position + 1
	}
	return matched
}

// confirm records the first count blocks as cached on the DP.
func (index *prefixIndex) confirm(dp, model string, blockSize int, digests [][]byte, count int, nowMs int64) {
	if count > len(digests) {
		count = len(digests)
	}
	if count <= 0 {
		return
	}
	index.mu.Lock()
	defer index.mu.Unlock()
	cache := index.dp(dp)
	namespace := namespaceKey(model, blockSize)
	for position := 0; position < count; position++ {
		key := entryKey(model, blockSize, digests[position])
		if element := cache.entries[key]; element != nil {
			element.Value.(*indexEntry).confirmedAt = nowMs
			cache.order.MoveToFront(element)
			continue
		}
		element := cache.order.PushFront(&indexEntry{
			key:         key,
			namespace:   namespace,
			confirmedAt: nowMs,
		})
		cache.entries[key] = element
		cache.namespaces[namespace]++
		cache.evict()
	}
}

// truncate drops entries in [from, to) that were confirmed no later than
// notAfterMs, so a concurrent request that confirmed the same block later
// keeps its entry. It returns the number of removed entries.
func (index *prefixIndex) truncate(dp, model string, blockSize int, digests [][]byte, from, to int, notAfterMs int64) int {
	index.mu.Lock()
	defer index.mu.Unlock()
	cache := index.perDP[dp]
	if cache == nil {
		return 0
	}
	namespace := namespaceKey(model, blockSize)
	removed := 0
	for position := from; position < to && position < len(digests); position++ {
		key := entryKey(model, blockSize, digests[position])
		element := cache.entries[key]
		if element == nil {
			continue
		}
		if element.Value.(*indexEntry).confirmedAt > notAfterMs {
			continue
		}
		delete(cache.entries, key)
		cache.order.Remove(element)
		if cache.namespaces[namespace] > 0 {
			cache.namespaces[namespace]--
		}
		removed++
	}
	return removed
}

// observed reports whether the gateway ever received feedback for this DP in
// the given namespace, which distinguishes "known to hold nothing" from
// "never observed" when exploration picks a candidate.
func (index *prefixIndex) observed(dp, model string, blockSize int) bool {
	index.mu.RLock()
	defer index.mu.RUnlock()
	cache := index.perDP[dp]
	if cache == nil {
		return false
	}
	return cache.namespaces[namespaceKey(model, blockSize)] > 0
}

func (index *prefixIndex) size(dp string) int {
	index.mu.RLock()
	defer index.mu.RUnlock()
	cache := index.perDP[dp]
	if cache == nil {
		return 0
	}
	return len(cache.entries)
}

func (cache *dpIndex) evict() {
	for len(cache.entries) > cache.capacity {
		oldest := cache.order.Back()
		if oldest == nil {
			return
		}
		entry := oldest.Value.(*indexEntry)
		delete(cache.entries, entry.key)
		cache.order.Remove(oldest)
		if cache.namespaces[entry.namespace] > 0 {
			cache.namespaces[entry.namespace]--
		}
	}
}
