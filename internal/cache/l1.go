package cache

import (
	"hash/maphash"
	"sync"
	"time"
)

// l1 is an optional in-process tier in front of Valkey. Keys are content
// addressed (they embed table generations), so an entry for a key never
// changes; only the TTL backstop matters. That makes a local copy safe
// without any invalidation protocol.
type l1 struct {
	shards [32]l1shard
	seed   maphash.Seed
	ttl    time.Duration
}

type l1shard struct {
	mu    sync.Mutex
	m     map[string]l1entry
	fifo  []string
	bytes int
	max   int
}

type l1entry struct {
	v  []byte
	at time.Time
}

func newL1(maxBytes int, ttl time.Duration) *l1 {
	c := &l1{seed: maphash.MakeSeed(), ttl: ttl}
	for i := range c.shards {
		c.shards[i] = l1shard{m: map[string]l1entry{}, max: maxBytes / len(c.shards)}
	}
	return c
}

func (c *l1) shard(k string) *l1shard {
	return &c.shards[maphash.String(c.seed, k)%uint64(len(c.shards))]
}

func (c *l1) get(k string) []byte {
	s := c.shard(k)
	s.mu.Lock()
	e, ok := s.m[k]
	s.mu.Unlock()
	if !ok || time.Since(e.at) > c.ttl {
		return nil
	}
	return e.v
}

func (c *l1) put(k string, v []byte) {
	s := c.shard(k)
	if len(v) > s.max/4 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if e, ok := s.m[k]; ok {
		if time.Since(e.at) <= c.ttl {
			return // live: keys never change meaning, nothing to replace
		}
		s.bytes -= len(e.v) + len(k) // expired: refill in place
		delete(s.m, k)
	}
	for s.bytes+len(v) > s.max && len(s.fifo) > 0 {
		old := s.fifo[0]
		s.fifo = s.fifo[1:]
		if e, ok := s.m[old]; ok {
			s.bytes -= len(e.v) + len(old)
			delete(s.m, old)
		}
	}
	s.m[k] = l1entry{v: v, at: time.Now()}
	s.fifo = append(s.fifo, k)
	s.bytes += len(v) + len(k)
}
