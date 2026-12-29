// Package cache stores encoded query results in Valkey.
//
// A value is the exact wire bytes Postgres sent for one statement's result
// (RowDescription, DataRows, CommandComplete), so a hit is replayed to the
// client byte-for-byte without re-encoding.
package cache

import (
	"context"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"sync/atomic"
	"time"

	"github.com/valkey-io/valkey-go"
)

type Config struct {
	Addr     string
	Username string
	Password string
	TLS      *tls.Config
	TTL      time.Duration
	MaxValue int // bytes; larger results are not cached
	L1Bytes  int // optional in-process tier; 0 = Valkey only
}

type Cache struct {
	c   valkey.Client
	cfg Config
	sem chan struct{}
	l1  *l1

	L1Hits atomic.Int64
}

func New(cfg Config) (*Cache, error) {
	c, err := valkey.NewClient(valkey.ClientOption{
		InitAddress:       []string{cfg.Addr},
		Username:          cfg.Username,
		Password:          cfg.Password,
		TLSConfig:         cfg.TLS,
		ForceSingleClient: true, // cluster-mode-disabled ElastiCache / standalone OSS Valkey
		DisableCache:      true,
		ConnWriteTimeout:  2 * time.Second,
	})
	if err != nil {
		return nil, err
	}
	cc := &Cache{c: c, cfg: cfg, sem: make(chan struct{}, 4096)}
	if cfg.L1Bytes > 0 {
		cc.l1 = newL1(cfg.L1Bytes, cfg.TTL)
	}
	return cc, nil
}

func (c *Cache) MaxValue() int { return c.cfg.MaxValue }

// MGet fetches several keys in one round trip. nil entries are misses.
func (c *Cache) MGet(ctx context.Context, keys []string) ([][]byte, error) {
	if c.l1 != nil {
		out := make([][]byte, len(keys))
		var missIdx []int
		var missKeys []string
		for i, k := range keys {
			if v := c.l1.get(k); v != nil {
				out[i] = v
				c.L1Hits.Add(1)
			} else {
				missIdx = append(missIdx, i)
				missKeys = append(missKeys, k)
			}
		}
		if len(missKeys) == 0 {
			return out, nil
		}
		vals, err := c.mget(ctx, missKeys)
		if err != nil {
			return nil, err
		}
		for j, v := range vals {
			out[missIdx[j]] = v
			if v != nil {
				c.l1.put(missKeys[j], v)
			}
		}
		return out, nil
	}
	return c.mget(ctx, keys)
}

func (c *Cache) mget(ctx context.Context, keys []string) ([][]byte, error) {
	if len(keys) == 1 {
		b, err := c.c.Do(ctx, c.c.B().Get().Key(keys[0]).Build()).AsBytes()
		if valkey.IsValkeyNil(err) {
			return [][]byte{nil}, nil
		}
		if err != nil {
			return nil, err
		}
		return [][]byte{b}, nil
	}
	arr, err := c.c.Do(ctx, c.c.B().Mget().Key(keys...).Build()).ToArray()
	if err != nil {
		return nil, err
	}
	out := make([][]byte, len(keys))
	for i, m := range arr {
		b, err := m.AsBytes()
		if err == nil {
			out[i] = b
		}
	}
	return out, nil
}

// SetAsync stores a value without blocking the session. Bounded concurrency;
// under pressure the write is dropped (it is only a cache fill).
func (c *Cache) SetAsync(key string, val []byte, onDone func(error)) {
	if c.l1 != nil {
		c.l1.put(key, val)
	}
	select {
	case c.sem <- struct{}{}:
	default:
		onDone(errors.New("fill_dropped"))
		return
	}
	go func() {
		defer func() { <-c.sem }()
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		err := c.c.Do(ctx, c.c.B().Set().Key(key).Value(valkey.BinaryString(val)).Ex(c.cfg.TTL).Build()).Error()
		onDone(err)
	}()
}

func (c *Cache) Ping(ctx context.Context) error {
	return c.c.Do(ctx, c.c.B().Ping().Build()).Error()
}

func (c *Cache) Info(ctx context.Context, section string) (string, error) {
	return c.c.Do(ctx, c.c.B().Info().Section(section).Build()).ToString()
}

func (c *Cache) Close() { c.c.Close() }

// ---------------- value encoding ----------------

// Entry is one cached statement result.
type Entry struct {
	RowDesc []byte // encoded 'T' message, or nil if the client never asked for it
	Rows    []byte // concatenated encoded 'D' messages
	Done    []byte // encoded 'C' CommandComplete
}

const version = 1

func (e Entry) Encode() []byte {
	out := make([]byte, 0, 1+12+len(e.RowDesc)+len(e.Rows)+len(e.Done))
	out = append(out, version)
	for _, part := range [][]byte{e.RowDesc, e.Rows, e.Done} {
		out = binary.BigEndian.AppendUint32(out, uint32(len(part)))
		out = append(out, part...)
	}
	return out
}

func Decode(b []byte) (Entry, bool) {
	if len(b) < 13 || b[0] != version {
		return Entry{}, false
	}
	b = b[1:]
	var parts [3][]byte
	for i := range parts {
		if len(b) < 4 {
			return Entry{}, false
		}
		n := int(binary.BigEndian.Uint32(b))
		b = b[4:]
		if len(b) < n {
			return Entry{}, false
		}
		if n > 0 {
			parts[i] = b[:n]
		}
		b = b[n:]
	}
	return Entry{RowDesc: parts[0], Rows: parts[1], Done: parts[2]}, true
}
