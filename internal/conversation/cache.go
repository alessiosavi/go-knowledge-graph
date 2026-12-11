package conversation

import (
	"container/list"
	"context"
	"fmt"
	"slices"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sync/singleflight"
)

// Cache stores decoded, immutable replay projections. The underlying store
// remains the authority for access, expiry and conversation revision.
type Cache struct {
	ConversationStore
	mu                          sync.Mutex
	entries                     map[replayKey]*list.Element
	lru                         list.List
	flights                     singleflight.Group
	generation                  uint64
	maxEntries, maxBytes, bytes int
}

type replayKey struct {
	id string
	Head
}

type cacheEntry struct {
	key    replayKey
	replay Replay
	bytes  int
}

func NewCache(store ConversationStore, maxEntries, maxBytes int) *Cache {
	cache := &Cache{
		ConversationStore: store,
		entries:           make(map[replayKey]*list.Element),
		maxEntries:        maxEntries, maxBytes: maxBytes,
	}
	if source, ok := store.(interface{ onMaintenanceDelete(func(string)) }); ok {
		source.onMaintenanceDelete(cache.invalidate)
	}
	return cache
}

func (c *Cache) Replay(ctx context.Context, access Access, id string) (Replay, error) {
	head, err := c.Head(ctx, access, id)
	if err != nil {
		return Replay{}, err
	}
	key := replayKey{id, head}
	if hit, ok := c.get(key); ok {
		return cloneReplay(hit), nil
	}
	loaded := c.flights.DoChan(fmt.Sprintf("%q:%q:%d", id, head.ConversationID, head.Revision), func() (any, error) {
		if hit, ok := c.get(key); ok {
			return hit, nil
		}
		c.mu.Lock()
		generation := c.generation
		c.mu.Unlock()
		// A coalesced read must survive the cancellation of its first waiter.
		loadCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		replay, err := c.ConversationStore.Replay(loadCtx, access, id)
		if err != nil {
			return Replay{}, err
		}
		current, err := c.Head(loadCtx, access, id)
		if err != nil {
			return Replay{}, err
		}
		// Do not admit a load invalidated between the revision check and
		// cache insertion. Adapter reads run outside the cache lock.
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.generation == generation && current == replay.Head {
			c.add(replayKey{id, current}, replay)
		}
		return replay, nil
	})
	select {
	case <-ctx.Done():
		return Replay{}, ctx.Err()
	case result := <-loaded:
		if result.Err != nil {
			return Replay{}, result.Err
		}
		return cloneReplay(result.Val.(Replay)), nil
	}
}

func (c *Cache) get(key replayKey) (Replay, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	el := c.entries[key]
	if el == nil {
		return Replay{}, false
	}
	c.lru.MoveToFront(el)
	return el.Value.(cacheEntry).replay, true
}

func (c *Cache) add(key replayKey, value Replay) {
	bytes := int(unsafe.Sizeof(cacheEntry{})) + len(key.id) + len(key.ConversationID) + len(key.Domain) + len(key.User) +
		stringsBytes(value.AuthorizationScope) + checkpointBytes(value.Checkpoint) + cap(value.Turns)*int(unsafe.Sizeof(Turn{}))
	for _, turn := range value.Turns {
		bytes += turnBytes(turn)
	}
	if c.maxEntries <= 0 || bytes > c.maxBytes {
		return
	}
	if el := c.entries[key]; el != nil {
		c.remove(el)
	}
	for c.lru.Len() >= c.maxEntries || bytes > c.maxBytes-c.bytes {
		c.remove(c.lru.Back())
	}
	c.entries[key] = c.lru.PushFront(cacheEntry{key, value, bytes})
	c.bytes += bytes
}

func (c *Cache) remove(el *list.Element) {
	entry := c.lru.Remove(el).(cacheEntry)
	delete(c.entries, entry.key)
	c.bytes -= entry.bytes
}

func (c *Cache) invalidate(conversationID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.generation++
	if conversationID == "" {
		clear(c.entries)
		c.lru.Init()
		c.bytes = 0
		return
	}
	for key, el := range c.entries {
		if key.ConversationID == conversationID {
			c.remove(el)
		}
	}
}

func (c *Cache) Append(ctx context.Context, record ResponseRecord) error {
	err := c.ConversationStore.Append(ctx, record)
	if err == nil {
		c.invalidate(record.ConversationID)
	}
	return err
}

func (c *Cache) SaveCheckpoint(ctx context.Context, conversationID, id string, checkpoint Checkpoint) error {
	err := c.ConversationStore.SaveCheckpoint(ctx, conversationID, id, checkpoint)
	if err == nil {
		c.invalidate(conversationID)
	}
	return err
}

func (c *Cache) Delete(ctx context.Context, access Access, id string) error {
	err := c.ConversationStore.Delete(ctx, access, id)
	if err == nil {
		c.invalidate("")
	}
	return err
}

func (c *Cache) DeleteUser(ctx context.Context, principal Principal, user string) error {
	err := c.ConversationStore.DeleteUser(ctx, principal, user)
	if err == nil {
		c.invalidate("")
	}
	return err
}

func (c *Cache) Expire(ctx context.Context, idleBefore time.Time) (int, error) {
	count, err := c.ConversationStore.Expire(ctx, idleBefore)
	if count > 0 {
		c.invalidate("")
	}
	return count, err
}

func cloneReplay(replay Replay) Replay {
	replay.AuthorizationScope = slices.Clone(replay.AuthorizationScope)
	replay.Checkpoint = cloneCheckpoint(replay.Checkpoint)
	replay.Turns = slices.Clone(replay.Turns)
	for i, turn := range replay.Turns {
		replay.Turns[i] = cloneTurn(turn)
	}
	return replay
}
