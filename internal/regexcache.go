package internal

import (
	"container/list"
	"regexp"
	"sync"
)

// regexCacheSize caps how many compiled patterns are kept. Search text comes
// from public requests, so the cache has to be bounded: once it is full, the
// least recently used pattern is evicted.
const regexCacheSize = 256

// patternCache is shared by the graph handlers and the SQL regexp() function,
// which SQLite calls once per candidate row. Without it every row would
// recompile the same pattern.
var patternCache = newRegexCache(regexCacheSize)

// regexCache is a fixed-size, concurrency-safe LRU cache of compiled regexes.
type regexCache struct {
	mu       sync.Mutex
	capacity int
	order    *list.List // front = most recently used
	items    map[string]*list.Element
}

type regexCacheEntry struct {
	pattern string
	re      *regexp.Regexp
}

func newRegexCache(capacity int) *regexCache {
	return &regexCache{
		capacity: capacity,
		order:    list.New(),
		items:    make(map[string]*list.Element, capacity),
	}
}

// get returns the compiled regex for pattern, compiling and caching it on a miss.
func (c *regexCache) get(pattern string) (*regexp.Regexp, error) {
	c.mu.Lock()
	if el, ok := c.items[pattern]; ok {
		c.order.MoveToFront(el)
		re := el.Value.(*regexCacheEntry).re
		c.mu.Unlock()
		return re, nil
	}
	c.mu.Unlock()

	// Compile outside the lock so a slow compile doesn't block other lookups.
	re, err := regexp.Compile(pattern)
	if err != nil {
		return nil, err
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.items[pattern]; ok { // another goroutine added it meanwhile
		c.order.MoveToFront(el)
		return el.Value.(*regexCacheEntry).re, nil
	}
	c.items[pattern] = c.order.PushFront(&regexCacheEntry{pattern: pattern, re: re})
	if c.order.Len() > c.capacity {
		oldest := c.order.Back()
		c.order.Remove(oldest)
		delete(c.items, oldest.Value.(*regexCacheEntry).pattern)
	}
	return re, nil
}

// len reports how many patterns are cached.
func (c *regexCache) len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.order.Len()
}

// sqlRegexp backs the regexp(pattern, text) SQL function.
func sqlRegexp(pattern, text string) (bool, error) {
	re, err := patternCache.get(pattern)
	if err != nil {
		return false, err
	}
	return re.MatchString(text), nil
}
