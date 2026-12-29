package cache

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/meet-bhagdev/valkey-pg/internal/wire"
)

// ---------------- Entry encoding ----------------

func sampleEntry() Entry {
	rowDesc := wire.AppendMsg(nil, 'T', []byte("\x00\x01id\x00\x00\x00\x00\x00\x00\x01\x00\x00\x00\x17\x00\x04\xff\xff\xff\xff\x00\x00"))
	var rows []byte
	rows = wire.AppendMsg(rows, 'D', []byte("\x00\x01\x00\x00\x00\x011"))
	rows = wire.AppendMsg(rows, 'D', []byte("\x00\x01\xff\xff\xff\xff")) // NULL column
	done := wire.AppendMsg(nil, 'C', []byte("SELECT 2\x00"))
	return Entry{RowDesc: rowDesc, Rows: rows, Done: done}
}

func TestEntryRoundTrip(t *testing.T) {
	bin := make([]byte, 256)
	for i := range bin {
		bin[i] = byte(i)
	}
	cases := []Entry{
		sampleEntry(),
		{RowDesc: nil, Rows: sampleEntry().Rows, Done: sampleEntry().Done}, // client never asked for RowDescription
		{Done: wire.AppendMsg(nil, 'C', []byte("SELECT 0\x00"))},           // empty result
		{},
		{RowDesc: bin, Rows: bytes.Repeat(bin, 1000), Done: bin[:1]},
	}
	for i, e := range cases {
		got, ok := Decode(e.Encode())
		if !ok {
			t.Fatalf("case %d: Decode rejected a valid encoding", i)
		}
		if !bytes.Equal(got.RowDesc, e.RowDesc) || !bytes.Equal(got.Rows, e.Rows) || !bytes.Equal(got.Done, e.Done) {
			t.Errorf("case %d: round trip mismatch", i)
		}
		// Empty parts decode as nil so "no RowDesc" is unambiguous.
		if len(e.RowDesc) == 0 && got.RowDesc != nil {
			t.Errorf("case %d: empty RowDesc decoded as %#v", i, got.RowDesc)
		}
	}
}

func TestDecodeRejectsCorrupt(t *testing.T) {
	valid := sampleEntry().Encode()
	for i := 0; i < len(valid); i++ {
		if _, ok := Decode(valid[:i]); ok {
			t.Errorf("prefix %d/%d accepted", i, len(valid))
		}
	}
	wrongVersion := append([]byte{}, valid...)
	wrongVersion[0] = version + 1
	huge := append([]byte{version}, 0xff, 0xff, 0xff, 0xff)
	huge = append(huge, make([]byte, 8)...)
	for name, b := range map[string][]byte{
		"nil":           nil,
		"version only":  {version},
		"12 bytes":      make([]byte, 12),
		"wrong version": wrongVersion,
		"huge length":   huge,
		"plain text":    []byte("not a cache entry at all"),
	} {
		if _, ok := Decode(b); ok {
			t.Errorf("%s accepted", name)
		}
	}
}

// ---------------- l1 ----------------

func shardOf(c *l1, k string) *l1shard { return c.shard(k) }

func checkShard(t *testing.T, s *l1shard, maxKeyLen int) {
	t.Helper()
	sum := 0
	for k, e := range s.m {
		sum += len(k) + len(e.v)
	}
	if sum != s.bytes {
		t.Fatalf("shard accounting %d, entries total %d", s.bytes, sum)
	}
	if len(s.fifo) != len(s.m) {
		t.Fatalf("fifo has %d keys, map %d", len(s.fifo), len(s.m))
	}
	// The eviction loop checks value bytes only, so a shard can exceed its
	// budget by at most one key.
	if s.bytes > s.max+maxKeyLen {
		t.Fatalf("shard holds %d bytes, budget %d", s.bytes, s.max)
	}
}

func TestL1EvictionWithinBudget(t *testing.T) {
	const budget = 32 * 4096
	c := newL1(budget, time.Hour)
	keyLen := len("valkey-pg:") + 64
	for i := 0; i < 20000; i++ {
		k := fmt.Sprintf("valkey-pg:%064d", i)
		v := bytes.Repeat([]byte{byte(i)}, 1+i%900)
		c.put(k, v)
		s := shardOf(c, k)
		s.mu.Lock()
		checkShard(t, s, keyLen)
		s.mu.Unlock()
	}
	total := 0
	for i := range c.shards {
		total += c.shards[i].bytes
	}
	if total > budget+len(c.shards)*keyLen {
		t.Errorf("l1 holds %d bytes, budget %d", total, budget)
	}
	// FIFO: the newest key is present, the oldest long gone.
	if c.get(fmt.Sprintf("valkey-pg:%064d", 19999)) == nil {
		t.Error("newest entry evicted")
	}
	if c.get(fmt.Sprintf("valkey-pg:%064d", 0)) != nil {
		t.Error("oldest entry survived 20000 inserts")
	}
}

func TestL1RejectsLargeValues(t *testing.T) {
	c := newL1(32*1024, time.Hour) // 1 KiB per shard: values over 256 B are skipped
	c.put("small", make([]byte, 256))
	c.put("large", make([]byte, 257))
	if c.get("small") == nil {
		t.Error("value at the limit not stored")
	}
	if c.get("large") != nil {
		t.Error("value over max/4 stored")
	}
	tiny := newL1(16, time.Hour) // 0 bytes per shard
	tiny.put("k", []byte("v"))
	if tiny.get("k") != nil {
		t.Error("zero-budget l1 stored a value")
	}
}

func TestL1TTL(t *testing.T) {
	c := newL1(1<<20, time.Minute)
	c.put("k", []byte("v1"))
	if string(c.get("k")) != "v1" {
		t.Fatal("fresh entry missing")
	}
	s := shardOf(c, "k")
	s.mu.Lock()
	e := s.m["k"]
	e.at = time.Now().Add(-time.Minute - time.Millisecond)
	s.m["k"] = e
	s.mu.Unlock()
	if c.get("k") != nil {
		t.Error("entry older than TTL served")
	}
}

func TestL1NeverReplacesLiveKey(t *testing.T) {
	c := newL1(1<<20, time.Hour)
	c.put("k", []byte("first"))
	c.put("k", []byte("second-and-longer"))
	if string(c.get("k")) != "first" {
		t.Errorf("live key replaced: %q", c.get("k"))
	}
	s := shardOf(c, "k")
	s.mu.Lock()
	checkShard(t, s, 1)
	s.mu.Unlock()
}

// Keys are content addressed, so a key for a table that doesn't change stays
// the hottest key in the system. Once its l1 entry passes the TTL, get()
// misses but put() refuses to overwrite it, so that key never hits l1 again
// until FIFO pressure happens to evict it.
func TestRegression_L1ExpiredKeyNeverRefilled(t *testing.T) {
	c := newL1(1<<20, time.Minute)
	c.put("k", []byte("v"))
	s := shardOf(c, "k")
	s.mu.Lock()
	e := s.m["k"]
	e.at = time.Now().Add(-2 * time.Minute)
	s.m["k"] = e
	s.mu.Unlock()

	c.put("k", []byte("v")) // refill after a Valkey hit or a new fill
	if c.get("k") == nil {
		t.Error("expired l1 entry was not refreshed by put; the key misses l1 until evicted")
	}
}

func TestL1Concurrent(t *testing.T) {
	c := newL1(64*1024, time.Hour)
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 5000; i++ {
				k := fmt.Sprintf("k%d", (g*7919+i)%3000)
				c.put(k, []byte(k))
				if v := c.get(k); v != nil && string(v) != k {
					t.Errorf("get(%s) = %s", k, v)
					return
				}
			}
		}(g)
	}
	wg.Wait()
	for i := range c.shards {
		checkShard(t, &c.shards[i], 8)
	}
}

// ---------------- against the local Valkey ----------------

const keyPrefix = "valkeypgtest:unit:"

func localCache(t *testing.T, l1Bytes int) (*Cache, func(string) string) {
	t.Helper()
	pw, err := os.ReadFile("/tmp/valkey-pg-local/vpass")
	if err != nil {
		t.Skipf("no local Valkey password: %v", err)
	}
	c, err := New(Config{Addr: "127.0.0.1:56379", Password: strings.TrimSpace(string(pw)), TTL: 30 * time.Second, MaxValue: 1 << 20, L1Bytes: l1Bytes})
	if err != nil {
		t.Skipf("local Valkey unavailable: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := c.Ping(ctx); err != nil {
		c.Close()
		t.Skipf("local Valkey unavailable: %v", err)
	}
	var rnd [6]byte
	_, _ = rand.Read(rnd[:])
	base := keyPrefix + hex.EncodeToString(rnd[:]) + ":"
	var mu sync.Mutex
	var used []string
	t.Cleanup(func() {
		mu.Lock()
		defer mu.Unlock()
		if len(used) > 0 {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			if err := c.c.Do(ctx, c.c.B().Del().Key(used...).Build()).Error(); err != nil {
				t.Errorf("cleanup: %v", err)
			}
		}
		c.Close()
	})
	return c, func(name string) string {
		k := base + name
		mu.Lock()
		used = append(used, k)
		mu.Unlock()
		return k
	}
}

func setSync(t *testing.T, c *Cache, key string, val []byte) {
	t.Helper()
	done := make(chan error, 1)
	c.SetAsync(key, val, func(err error) { done <- err })
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("SetAsync(%s): %v", key, err)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("SetAsync(%s) never completed", key)
	}
}

func binaryValue(n int) []byte {
	v := make([]byte, n)
	for i := range v {
		v[i] = byte(i * 7)
	}
	copy(v, "\x00\r\n$-1\r\n*2\r\n") // RESP-looking bytes must survive intact
	return v
}

func TestValkeyMissesAndHits(t *testing.T) {
	c, key := localCache(t, 0)
	ctx := context.Background()

	got, err := c.MGet(ctx, []string{key("absent")})
	if err != nil || len(got) != 1 || got[0] != nil {
		t.Fatalf("single miss: %v %v", got, err)
	}
	got, err = c.MGet(ctx, []string{key("a1"), key("a2"), key("a3")})
	if err != nil || len(got) != 3 || got[0] != nil || got[1] != nil || got[2] != nil {
		t.Fatalf("multi miss: %v %v", got, err)
	}

	v1, v2 := binaryValue(300), sampleEntry().Encode()
	big := binaryValue(900 << 10)
	setSync(t, c, key("v1"), v1)
	setSync(t, c, key("v2"), v2)
	setSync(t, c, key("big"), big)

	got, err = c.MGet(ctx, []string{key("v1")})
	if err != nil || !bytes.Equal(got[0], v1) {
		t.Fatalf("single hit: %v", err)
	}
	keys := []string{key("v2"), key("missing"), key("v1"), key("big")}
	got, err = c.MGet(ctx, keys)
	if err != nil || len(got) != 4 {
		t.Fatalf("multi: %v %v", len(got), err)
	}
	if !bytes.Equal(got[0], v2) || got[1] != nil || !bytes.Equal(got[2], v1) || !bytes.Equal(got[3], big) {
		t.Error("MGet results out of order or corrupted")
	}
	if e, ok := Decode(got[0]); !ok || !bytes.Equal(e.Rows, sampleEntry().Rows) {
		t.Error("entry fetched from Valkey does not decode")
	}

	pttl, err := c.c.Do(ctx, c.c.B().Pttl().Key(key("v1")).Build()).AsInt64()
	if err != nil || pttl <= 0 || pttl > 30000 {
		t.Errorf("fill TTL %dms, want (0, 30000]: %v", pttl, err)
	}
}

func TestValkeyFillDropped(t *testing.T) {
	c, key := localCache(t, 1<<20)
	for i := 0; i < cap(c.sem); i++ {
		c.sem <- struct{}{}
	}
	var got error
	called := false
	c.SetAsync(key("dropped"), []byte("v"), func(err error) { got, called = err, true })
	for i := 0; i < cap(c.sem); i++ {
		<-c.sem
	}
	if !called || got == nil || got.Error() != "fill_dropped" {
		t.Fatalf("saturated SetAsync: called=%v err=%v", called, got)
	}
	vals, err := c.mget(context.Background(), []string{key("dropped")})
	if err != nil || vals[0] != nil {
		t.Errorf("dropped fill reached Valkey: %q %v", vals[0], err)
	}
}

func TestValkeyWithL1(t *testing.T) {
	c, key := localCache(t, 1<<20)
	ctx := context.Background()

	// A fill is visible from l1 immediately, before the Valkey write lands.
	setSync(t, c, key("filled"), []byte("from-fill"))
	got, err := c.MGet(ctx, []string{key("filled")})
	if err != nil || string(got[0]) != "from-fill" || c.L1Hits.Load() != 1 {
		t.Fatalf("l1 hit: %q %v hits=%d", got[0], err, c.L1Hits.Load())
	}

	// A value only in Valkey is fetched once, then served from l1.
	if err := c.c.Do(ctx, c.c.B().Set().Key(key("remote")).Value("from-valkey").Ex(30*time.Second).Build()).Error(); err != nil {
		t.Fatal(err)
	}
	keys := []string{key("missing"), key("remote"), key("filled")}
	got, err = c.MGet(ctx, keys)
	if err != nil || got[0] != nil || string(got[1]) != "from-valkey" || string(got[2]) != "from-fill" {
		t.Fatalf("mixed MGet: %q %v", got, err)
	}
	before := c.L1Hits.Load()
	got, err = c.MGet(ctx, []string{key("remote")})
	if err != nil || string(got[0]) != "from-valkey" || c.L1Hits.Load() != before+1 {
		t.Errorf("Valkey value not promoted to l1: %q hits %d->%d", got[0], before, c.L1Hits.Load())
	}
}

func TestValkeyConcurrent(t *testing.T) {
	c, key := localCache(t, 0)
	ctx := context.Background()
	const n = 64
	keys := make([]string, n)
	for i := range keys {
		keys[i] = key(fmt.Sprintf("c%d", i))
	}
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			done := make(chan error, 1)
			c.SetAsync(keys[i], []byte(keys[i]), func(err error) { done <- err })
			if err := <-done; err != nil {
				t.Errorf("set %d: %v", i, err)
			}
			if _, err := c.MGet(ctx, keys[:1+i%8]); err != nil {
				t.Errorf("mget: %v", err)
			}
		}(i)
	}
	wg.Wait()
	got, err := c.MGet(ctx, keys)
	if err != nil {
		t.Fatal(err)
	}
	for i, v := range got {
		if string(v) != keys[i] {
			t.Errorf("key %d = %q", i, v)
		}
	}
}
