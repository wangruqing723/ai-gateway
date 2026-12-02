package converter

import (
	"container/list"
	"sync"
	"time"
)

// GeminiThoughtSignatureBypass 是跨厂商历史缺少原始思维签名时的官方兼容哨兵。
const GeminiThoughtSignatureBypass = "context_engineering_is_the_way_to_go"

const (
	thoughtSignatureMaxEntries = 4096
	thoughtSignatureTTL        = 2 * time.Hour
)

type thoughtSignatureEntry struct {
	id, signature string
	expires       time.Time
}

type thoughtSignatureCache struct {
	mu      sync.Mutex
	entries map[string]*list.Element
	lru     *list.List
	now     func() time.Time
}

func newThoughtSignatureCache() *thoughtSignatureCache {
	return &thoughtSignatureCache{entries: make(map[string]*list.Element), lru: list.New(), now: time.Now}
}

var defaultThoughtSigCache = newThoughtSignatureCache()

// RememberThoughtSignature 缓存客户端调用标识对应的 Gemini 原始签名。
func RememberThoughtSignature(callID, sig string) {
	if callID == "" || sig == "" {
		return
	}
	c := defaultThoughtSigCache
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	if elem := c.entries[callID]; elem != nil {
		entry := elem.Value.(*thoughtSignatureEntry)
		entry.signature, entry.expires = sig, now.Add(thoughtSignatureTTL)
		c.lru.MoveToBack(elem)
	} else {
		entry := &thoughtSignatureEntry{id: callID, signature: sig, expires: now.Add(thoughtSignatureTTL)}
		c.entries[callID] = c.lru.PushBack(entry)
	}
	c.evict(now)
}

// LookupThoughtSignature 查找未过期签名，命中时更新 LRU 次序但不延长 TTL。
func LookupThoughtSignature(callID string) (string, bool) {
	c := defaultThoughtSigCache
	c.mu.Lock()
	defer c.mu.Unlock()
	elem := c.entries[callID]
	if elem == nil {
		return "", false
	}
	entry := elem.Value.(*thoughtSignatureEntry)
	if !c.now().Before(entry.expires) {
		c.remove(elem)
		return "", false
	}
	c.lru.MoveToBack(elem)
	return entry.signature, true
}

func (c *thoughtSignatureCache) evict(now time.Time) {
	for elem := c.lru.Front(); elem != nil; {
		next := elem.Next()
		if !now.Before(elem.Value.(*thoughtSignatureEntry).expires) {
			c.remove(elem)
		}
		elem = next
	}
	for c.lru.Len() > thoughtSignatureMaxEntries {
		c.remove(c.lru.Front())
	}
}

func (c *thoughtSignatureCache) remove(elem *list.Element) {
	delete(c.entries, elem.Value.(*thoughtSignatureEntry).id)
	c.lru.Remove(elem)
}

func resetThoughtSignatureCacheForTest() {
	defaultThoughtSigCache = newThoughtSignatureCache()
}
