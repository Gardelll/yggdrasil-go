package cache

import (
	"testing"
	"testing/synctest"
	"time"
)

func TestMemoryCache(t *testing.T) {
	c := NewMemoryCache[string](100)
	testCacheBasic(t, c, "memory")
}

func TestMemoryCacheTTL(t *testing.T) {
	c := NewMemoryCache[string](100)
	testCacheTTL(t, c, "memory")
}

func TestMemoryIndexedCache(t *testing.T) {
	c := NewMemoryIndexedCache[string](100)
	testIndexedCacheBasic(t, c, "memory_indexed")
}

func TestMemoryIndexedCacheRemoveClearsIndex(t *testing.T) {
	c := NewMemoryIndexedCache[string](100)
	testIndexedCacheRemoveClearsIndex(t, c, "memory_indexed")
}

func TestMemoryIndexedCacheReplace(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		testIndexedCacheReplace(t, NewMemoryIndexedCache[string](16), time.Sleep)
	})
}

func testIndexedCacheReplace(t *testing.T, c IndexedCache[string], advance func(time.Duration)) {
	t.Helper()
	const key, index = "replace-me", "profile"
	if err := c.SetWithIndex(key, "old value", 5*time.Second, index); err != nil {
		t.Fatal(err)
	}
	advance(2 * time.Second)
	if replaced, err := c.Replace(key, "new value"); err != nil || !replaced {
		t.Fatalf("Replace returned (%t, %v), want success", replaced, err)
	}
	if value, ok := c.Get(key); !ok || value != "new value" {
		t.Fatalf("Get returned (%q, %t), want the new value", value, ok)
	}
	if members := c.GetByIndex(index); len(members) != 1 || members[0] != key {
		t.Fatalf("replacing the value changed its index: %v", members)
	}
	advance(4 * time.Second)
	if replaced, err := c.Replace(key, "expired"); err != nil || replaced {
		t.Fatalf("Replace after original expiry returned (%t, %v), want a miss", replaced, err)
	}
	if err := c.SetWithIndex(key, "reissued", 0, index); err != nil {
		t.Fatal(err)
	}
	if _, err := c.RemoveByIndex(index); err != nil {
		t.Fatal(err)
	}
	if replaced, err := c.Replace(key, "revoked"); err != nil || replaced {
		t.Fatalf("Replace after revocation returned (%t, %v), want a miss", replaced, err)
	}
	if _, ok := c.Get(key); ok {
		t.Fatal("Replace recreated a revoked key")
	}
}

func TestNewCacheDefault(t *testing.T) {
	// nil config should return memory cache
	c := NewCache[string](nil, "test", 100)
	if c == nil {
		t.Fatal("NewCache returned nil")
	}
	_ = c.Set("k", "v", 0)
	v, ok := c.Get("k")
	if !ok || v != "v" {
		t.Errorf("Expected 'v', got '%s' (ok=%v)", v, ok)
	}
}

func TestNewIndexedCacheDefault(t *testing.T) {
	c := NewIndexedCache[string](nil, "test", 100)
	if c == nil {
		t.Fatal("NewIndexedCache returned nil")
	}
	_ = c.SetWithIndex("k1", "v1", 0, "idx1")
	keys := c.GetByIndex("idx1")
	if len(keys) != 1 || keys[0] != "k1" {
		t.Errorf("Expected [k1], got %v", keys)
	}
}

func testCacheBasic(t *testing.T, c Cache[string], label string) {
	t.Helper()
	// Set and Get
	_ = c.Set("key1", "value1", 0)
	v, ok := c.Get("key1")
	if !ok || v != "value1" {
		t.Errorf("[%s] Get: expected 'value1', got '%s' (ok=%v)", label, v, ok)
	}
	// Get missing
	_, ok = c.Get("missing")
	if ok {
		t.Errorf("[%s] expected miss for 'missing'", label)
	}
	// Remove
	c.Remove("key1")
	_, ok = c.Get("key1")
	if ok {
		t.Errorf("[%s] expected miss after remove", label)
	}
}

func testCacheTTL(t *testing.T, c Cache[string], label string) {
	t.Helper()
	_ = c.Set("ttl_key", "ttl_val", 50*time.Millisecond)
	v, ok := c.Get("ttl_key")
	if !ok || v != "ttl_val" {
		t.Errorf("[%s] TTL: expected value before expiry", label)
	}
	time.Sleep(100 * time.Millisecond)
	_, ok = c.Get("ttl_key")
	if ok {
		t.Errorf("[%s] TTL: expected miss after expiry", label)
	}
}

func testIndexedCacheBasic(t *testing.T, c IndexedCache[string], label string) {
	t.Helper()
	// SetWithIndex
	_ = c.SetWithIndex("a1", "v1", 0, "group1")
	_ = c.SetWithIndex("a2", "v2", 0, "group1")
	_ = c.SetWithIndex("b1", "v3", 0, "group2")

	// GetByIndex
	keys := c.GetByIndex("group1")
	if len(keys) != 2 {
		t.Errorf("[%s] expected 2 keys in group1, got %d", label, len(keys))
	}

	// RemoveByIndex
	removed, err := c.RemoveByIndex("group1")
	if err != nil {
		t.Fatalf("[%s] RemoveByIndex failed: %v", label, err)
	}
	if len(removed) != 2 {
		t.Errorf("[%s] expected 2 removed, got %d", label, len(removed))
	}
	_, ok := c.Get("a1")
	if ok {
		t.Errorf("[%s] expected miss for a1 after RemoveByIndex", label)
	}
	// group2 unaffected
	v, ok := c.Get("b1")
	if !ok || v != "v3" {
		t.Errorf("[%s] expected group2 key to survive", label)
	}
}

// testIndexedCacheRemoveClearsIndex asserts the contract that after Remove(key)
// the indexed key is no longer reported by GetByIndex. This guards against the
// backend leaving ghost members in the index set, which previously caused
// TokenService.UpdateProfile to loop over phantom tokens.
func testIndexedCacheRemoveClearsIndex(t *testing.T, c IndexedCache[string], label string) {
	t.Helper()
	_ = c.SetWithIndex("token-A", "vA", 0, "profile1")
	_ = c.SetWithIndex("token-B", "vB", 0, "profile1")

	keys := c.GetByIndex("profile1")
	if len(keys) != 2 {
		t.Fatalf("[%s] expected 2 keys before Remove, got %d (%v)", label, len(keys), keys)
	}

	if !c.Remove("token-A") {
		t.Fatalf("[%s] Remove returned false for existing key", label)
	}

	// Data key gone.
	if _, ok := c.Get("token-A"); ok {
		t.Errorf("[%s] expected miss for removed key", label)
	}

	// Index set must no longer contain the removed key.
	after := c.GetByIndex("profile1")
	for _, k := range after {
		if k == "token-A" {
			t.Errorf("[%s] index still contains removed key (ghost member): %v", label, after)
			break
		}
	}
	if len(after) != 1 || after[0] != "token-B" {
		t.Errorf("[%s] expected index to contain only [token-B], got %v", label, after)
	}

	// Sibling key still works end-to-end.
	if v, ok := c.Get("token-B"); !ok || v != "vB" {
		t.Errorf("[%s] expected sibling key to survive (got %q ok=%v)", label, v, ok)
	}
}

func TestMemoryIndexedCacheEvictionCleansIndex(t *testing.T) {
	c := NewMemoryIndexedCache[string](2)
	_ = c.SetWithIndex("k1", "v1", 0, "idx1")
	_ = c.SetWithIndex("k2", "v2", 0, "idx1")
	_ = c.SetWithIndex("k3", "v3", 0, "idx2") // evicts k1

	if _, ok := c.Get("k1"); ok {
		t.Fatal("expected k1 to be evicted")
	}
	keys := c.GetByIndex("idx1")
	if len(keys) != 1 || keys[0] != "k2" {
		t.Fatalf("expected idx1 to contain only [k2] after LRU eviction, got %v", keys)
	}
}
