package ai

import (
	"container/list"
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"sync"
	"time"
)

// Cache 记住最近的回答:终端先预检、再执行,同一条语句不该问两次模型,
// 两次的回答也不该不一样(模型的回答不是确定的)。按条数与时长淘汰。
type Cache[V any] struct {
	mu    sync.Mutex
	ttl   time.Duration
	max   int
	items map[string]*list.Element
	order *list.List // 前面是最新的
	now   func() time.Time
}

type cacheEntry[V any] struct {
	key string
	at  time.Time
	v   V
}

// NewCache 建一个最多 max 条、每条活 ttl 的缓存。
func NewCache[V any](max int, ttl time.Duration) *Cache[V] {
	return &Cache[V]{ttl: ttl, max: max, items: map[string]*list.Element{}, order: list.New(), now: time.Now}
}

// Key 把组成部分拼成一个缓存键(取摘要,不把 SQL 原文留在内存的键里)。
func Key(parts ...string) string {
	h := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return hex.EncodeToString(h[:])
}

func (c *Cache[V]) Get(key string) (V, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	var zero V
	el, ok := c.items[key]
	if !ok {
		return zero, false
	}
	e := el.Value.(*cacheEntry[V])
	if c.now().Sub(e.at) > c.ttl {
		c.order.Remove(el)
		delete(c.items, key)
		return zero, false
	}
	return e.v, true
}

func (c *Cache[V]) Put(key string, v V) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.items[key]; ok {
		c.order.Remove(el)
	}
	c.items[key] = c.order.PushFront(&cacheEntry[V]{key: key, at: c.now(), v: v})
	for c.order.Len() > c.max {
		last := c.order.Back()
		c.order.Remove(last)
		delete(c.items, last.Value.(*cacheEntry[V]).key)
	}
}

// Clear 清空:设置一改,旧回答就不作数了。
func (c *Cache[V]) Clear() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.items = map[string]*list.Element{}
	c.order.Init()
}
