package conversation

import (
	"container/list"
	"hash/maphash"
	"time"
)

const overflowFenceBuckets = 4096

// shortFences protects first turns that have entered the handler but have not
// reserved a user yet. Memory holds its lock for all accesses.
type shortFences struct {
	window   time.Duration
	capacity int
	entries  map[userBinding]*list.Element
	order    list.List // Oldest forget first. Refreshes go to the back.
	seed     maphash.Seed
	overflow map[uint64]time.Time
}

type shortFence struct {
	key userBinding
	at  time.Time
}

func newShortFences(capacity int, window time.Duration) shortFences {
	return shortFences{
		window:   window,
		capacity: capacity,
		entries:  make(map[userBinding]*list.Element),
		seed:     maphash.MakeSeed(),
		overflow: make(map[uint64]time.Time),
	}
}

func (f *shortFences) add(key userBinding, now time.Time) {
	f.expireEntries(now)
	entry := shortFence{key, now}
	if existing := f.entries[key]; existing != nil {
		existing.Value = entry
		f.order.MoveToBack(existing)
		return
	}
	if len(f.entries) < f.capacity {
		f.entries[key] = f.order.PushBack(entry)
		return
	}
	// Preserve every live fence at capacity. A bucket can conservatively
	// fence other users of the principal, or principals that hash to it.
	f.overflow[f.bucket(key.principal)] = now
}

func (f *shortFences) blocks(key userBinding, started, now time.Time) bool {
	f.expireEntries(now)
	if el := f.entries[key]; el != nil && !started.After(el.Value.(shortFence).at) {
		return true
	}
	if len(f.overflow) == 0 {
		return false
	}
	bucket := f.bucket(key.principal)
	at, found := f.overflow[bucket]
	if found && now.Sub(at) >= f.window {
		delete(f.overflow, bucket)
		return false
	}
	return found && !started.After(at)
}

func (f *shortFences) bucket(principal Principal) uint64 {
	return maphash.Comparable(f.seed, principal) % overflowFenceBuckets
}

func (f *shortFences) expire(now time.Time) {
	f.expireEntries(now)
	for bucket, at := range f.overflow {
		if now.Sub(at) >= f.window {
			delete(f.overflow, bucket)
		}
	}
}

func (f *shortFences) expireEntries(now time.Time) {
	for el := f.order.Front(); el != nil; el = f.order.Front() {
		entry := el.Value.(shortFence)
		if now.Sub(entry.at) < f.window {
			return
		}
		delete(f.entries, entry.key)
		f.order.Remove(el)
	}
}
