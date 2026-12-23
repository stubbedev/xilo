package server

import (
	"strconv"
	"strings"
	"testing"
)

func TestNarinfoCacheLRU(t *testing.T) {
	c := newNarinfoCache(2 * (narinfoOverhead + 5))
	k := func(i int) narinfoKey {
		return narinfoKey{cacheID: 1, storeHash: strconv.Itoa(i), narHash: "h", pubKey: "k"}
	}
	c.put(k(1), narinfoEnt{body: "one"})
	c.put(k(2), narinfoEnt{body: "two"})
	if v, ok := c.get(k(1)); !ok || v.body != "one" {
		t.Fatal("miss on fresh entry")
	}
	c.put(k(3), narinfoEnt{body: "three"}) // evicts k(2): k(1) was touched more recently
	if _, ok := c.get(k(2)); ok {
		t.Fatal("LRU kept the stale entry")
	}
	if _, ok := c.get(k(1)); !ok {
		t.Fatal("LRU evicted the recently used entry")
	}
	// overwrite in place
	c.put(k(1), narinfoEnt{body: "uno"})
	if v, _ := c.get(k(1)); v.body != "uno" {
		t.Fatal("put did not replace")
	}
	// A body larger than the cache does not stay, and takes nothing with it that
	// the count then misses.
	c.put(k(4), narinfoEnt{body: strings.Repeat("x", 10_000)})
	if c.held != 0 || c.ll.Len() != 0 || len(c.m) != 0 {
		t.Fatalf("after an oversized body the cache holds %d bytes in %d entries", c.held, c.ll.Len())
	}
}

// The cache must never serve a stale body across the two mutation paths that
// change a narinfo without changing the store hash: content upsert (new
// NarHash) and key rotation (new PubKey). Both are part of the key, so the
// old entry is simply unreachable.
func TestNarinfoCacheKeyedOnContentAndKey(t *testing.T) {
	c := newNarinfoCache(narinfoCacheBytes)
	base := narinfoKey{cacheID: 1, storeHash: "s", narHash: "old", pubKey: "k1"}
	c.put(base, narinfoEnt{body: "old-body"})

	repushed := base
	repushed.narHash = "new"
	if _, ok := c.get(repushed); ok {
		t.Fatal("upserted path hit the stale cache entry")
	}
	rotated := base
	rotated.pubKey = "k2"
	if _, ok := c.get(rotated); ok {
		t.Fatal("rotated key hit the stale cache entry")
	}
	if _, ok := c.get(base); !ok {
		t.Fatal("original entry should still resolve for identical inputs")
	}
}
