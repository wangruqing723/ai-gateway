package proxy

import (
	"container/list"
	"crypto/sha256"
	"sync"
	"time"

	"ai-gateway/internal/config"
	"ai-gateway/internal/converter"
)

const (
	reasoningOriginLimit         = 16384
	reasoningOriginTTL           = 24 * time.Hour
	maxReasoningItemsPerResponse = 256
)

type reasoningDigest [sha256.Size]byte

// ReasoningOrigins 由单个网关实例持有。只存密文和提供商身份的摘要，不存密文、请求或凭据。
// 零值可用；按观察时间淘汰，客户端重放不会续期。
type ReasoningOrigins struct {
	mu      sync.RWMutex
	entries map[reasoningDigest]*list.Element
	order   list.List
}

type reasoningEntry struct {
	content, source reasoningDigest
	expires         time.Time
}

// 不依赖客户端传来的 item id、模型名或上一次路由。更换上游地址后旧来源不再匹配。
func reasoningSource(p *config.Provider) reasoningDigest {
	return sha256.Sum256([]byte(p.Name + "\x00" + p.BaseURL + "\x00" + p.AuthType))
}

// Filter 在分词预算之前和普通请求构建时使用同一规则，未识别的密文在 smart 下移除。
func (c *ReasoningOrigins) Filter(body map[string]any, p *config.Provider, policy string) {
	if p.Format != "openai-responses" {
		return
	}
	switch policy {
	case config.EncryptedContentStrip:
		converter.StripResponsesEncryptedContent(body)
	case config.EncryptedContentSmart:
		source, now := reasoningSource(p), time.Now()
		converter.FilterResponsesEncryptedContent(body, func(content string) bool {
			if c == nil || p.Name == "" {
				return false
			}
			digest := sha256.Sum256([]byte(content))
			c.mu.RLock()
			defer c.mu.RUnlock()
			elem := c.entries[digest]
			if elem == nil {
				return false
			}
			entry := elem.Value.(*reasoningEntry)
			return entry.source == source && now.Before(entry.expires)
		})
	}
}

// 流式 item.done 与 completed.output 经常包含相同项。每次尝试独立收集、去重，
// 只有成功交付的响应才发布来源，避免失败重试和未完成的流污染后续判断。
type reasoningBatch map[reasoningDigest]struct{}

func (b *reasoningBatch) add(raw any) {
	item, _ := raw.(map[string]any)
	content, _ := item["encrypted_content"].(string)
	if item["type"] != "reasoning" || content == "" || len(*b) >= maxReasoningItemsPerResponse {
		return
	}
	if *b == nil {
		*b = make(reasoningBatch)
	}
	(*b)[sha256.Sum256([]byte(content))] = struct{}{}
}

func (b *reasoningBatch) collect(response map[string]any) {
	output, _ := response["output"].([]any)
	for _, item := range output {
		b.add(item)
	}
}

func (c *ReasoningOrigins) remember(source reasoningDigest, batch reasoningBatch, now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.entries = make(map[reasoningDigest]*list.Element)
	}
	for content := range batch {
		entry := &reasoningEntry{content: content, source: source, expires: now.Add(reasoningOriginTTL)}
		if prev := c.entries[content]; prev != nil {
			old := c.order.Remove(prev).(*reasoningEntry)
			// 不同提供商返回同一密文，无法唯一归属，按未知处理。
			if now.Before(old.expires) && old.source != source {
				entry.source = reasoningDigest{}
			}
		}
		c.entries[content] = c.order.PushBack(entry)
	}
	for front := c.order.Front(); front != nil; front = c.order.Front() {
		entry := front.Value.(*reasoningEntry)
		if len(c.entries) <= reasoningOriginLimit && now.Before(entry.expires) {
			break
		}
		delete(c.entries, entry.content)
		c.order.Remove(front)
	}
}
