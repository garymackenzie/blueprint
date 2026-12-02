package desiredstore

import (
	"container/list"
	"sync"

	"github.com/garymackenzie/blueprint/pkg/desired"
)

// setCache keeps the most recently used parsed revisions. Revisions never
// change, so entries never go stale.
type setCache struct {
	mu    sync.Mutex
	max   int
	order *list.List // of ID, most recent first
	items map[ID]*list.Element
	sets  map[ID]*desired.Set
}

func newSetCache(max int) *setCache {
	return &setCache{max: max, order: list.New(), items: map[ID]*list.Element{}, sets: map[ID]*desired.Set{}}
}

func (c *setCache) get(id ID) *desired.Set {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.items[id]
	if !ok {
		return nil
	}
	c.order.MoveToFront(e)
	return c.sets[id]
}

func (c *setCache) put(id ID, s *desired.Set) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e, ok := c.items[id]; ok {
		c.order.MoveToFront(e)
		return
	}
	c.items[id] = c.order.PushFront(id)
	c.sets[id] = s
	for c.order.Len() > c.max {
		last := c.order.Back()
		old, _ := last.Value.(ID)
		c.order.Remove(last)
		delete(c.items, old)
		delete(c.sets, old)
	}
}
