//go:build redis

package cache

import (
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/alicebob/miniredis/v2/server"
	"github.com/redis/go-redis/v9"
)

// miniRedis is the in-process Redis server shared by all redis-backed tests.
// Using miniredis avoids requiring a real Redis instance in CI while still
// exercising the real go-redis client paths.
var miniRedis *miniredis.Miniredis

func TestMain(m *testing.M) {
	mr, err := miniredis.Run()
	if err != nil {
		panic("failed to start miniredis: " + err.Error())
	}
	miniRedis = mr
	code := m.Run()
	mr.Close()
	os.Exit(code)
}

func getRedisConfig() *Config {
	return &Config{
		Driver:        "redis",
		RedisAddress:  miniRedis.Addr(),
		RedisPassword: "",
		RedisDB:       0,
		RedisPrefix:   "ygg_test:",
	}
}

func TestRedisCache(t *testing.T) {
	cfg := getRedisConfig()
	c := NewCache[string](cfg, "test_basic", 100)
	// Clean up
	defer c.Remove("key1")
	testCacheBasic(t, c, "redis")
}

func TestRedisCacheTTL(t *testing.T) {
	cfg := getRedisConfig()
	c := NewCache[string](cfg, "test_ttl", 100)
	// miniredis does not auto-expire keys, so we cannot reuse testCacheTTL's
	// time.Sleep based check. Drive expiry manually via FastForward.
	_ = c.Set("ttl_key", "ttl_val", 50*time.Millisecond)
	v, ok := c.Get("ttl_key")
	if !ok || v != "ttl_val" {
		t.Errorf("[redis] TTL: expected value before expiry")
	}
	miniRedis.FastForward(100 * time.Millisecond)
	if _, ok := c.Get("ttl_key"); ok {
		t.Errorf("[redis] TTL: expected miss after expiry")
	}
}

func TestRedisIndexedCache(t *testing.T) {
	cfg := getRedisConfig()
	c := NewIndexedCache[string](cfg, "test_idx", 100)
	// Clean up
	defer func() {
		c.RemoveByIndex("group1")
		c.RemoveByIndex("group2")
	}()
	testIndexedCacheBasic(t, c, "redis_indexed")
}

func TestRedisIndexedCacheReplace(t *testing.T) {
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	c := &typedIndexedCache[string]{raw: newRedisRawIndexedCache(client, "replace_test:")}
	testIndexedCacheReplace(t, c, mr.FastForward)
}

// TestRedisIndexedCacheRemoveClearsIndex is the regression test for the bug
// where redisRawIndexedCache.Remove only DEL'd the data key and left a stale
// member in the index set, causing GetByIndex to return ghost keys.
func TestRedisIndexedCacheRemoveClearsIndex(t *testing.T) {
	cfg := getRedisConfig()
	c := NewIndexedCache[string](cfg, "test_idx_remove", 100)
	defer func() {
		c.RemoveByIndex("profile1")
	}()
	testIndexedCacheRemoveClearsIndex(t, c, "redis_indexed")
}

func TestRedisRemoveWithErrorPreservesFailedRevocationForRetry(t *testing.T) {
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	c := newRedisRawIndexedCache(client, "remove_test:")
	const key, index = "session", "profile"
	if err := c.SetRawWithIndex(key, []byte("value"), time.Minute, index); err != nil {
		t.Fatal(err)
	}
	mr.Server().SetPreHook(func(peer *server.Peer, cmd string, args ...string) bool {
		if strings.EqualFold(cmd, "del") && slices.Contains(args, c.key(key)) {
			peer.WriteError("ERR synthetic delete failure")
			return true
		}
		return false
	})
	if removed, err := c.RemoveWithError(key); removed || err == nil {
		t.Fatalf("RemoveWithError returned (%t, %v), want a deletion error", removed, err)
	}
	if !mr.Exists(c.key(key)) || !mr.Exists(c.metaKey(key)) || !slices.Contains(c.GetByIndex(index), key) {
		t.Fatal("the failed removal discarded the key or its index")
	}

	mr.Server().SetPreHook(func(peer *server.Peer, cmd string, args ...string) bool {
		if strings.EqualFold(cmd, "srem") {
			peer.WriteError("ERR synthetic index cleanup failure")
			return true
		}
		return false
	})
	if removed, err := c.RemoveWithError(key); !removed || err == nil {
		t.Fatalf("RemoveWithError returned (%t, %v), want deleted with cleanup error", removed, err)
	}
	if mr.Exists(c.key(key)) || !mr.Exists(c.metaKey(key)) {
		t.Fatal("the session must be revoked while metadata remains available for retry")
	}

	mr.Server().SetPreHook(nil)
	if removed, err := c.RemoveWithError(key); removed || err != nil {
		t.Fatalf("retry returned (%t, %v), want already revoked", removed, err)
	}
	if mr.Exists(c.metaKey(key)) || mr.Exists(c.idxKey(index)) {
		t.Fatal("retry left stale index data")
	}
}

func TestRedisRemoveByIndexUsesClusterSafeDeletes(t *testing.T) {
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	c := newRedisRawIndexedCache(client, "cluster_test:")
	for _, key := range []string{"first", "second"} {
		if err := c.SetRawWithIndex(key, []byte(key), time.Minute, "profile"); err != nil {
			t.Fatal(err)
		}
	}
	var addOnce sync.Once
	mr.Server().SetPreHook(func(peer *server.Peer, cmd string, args ...string) bool {
		if !strings.EqualFold(cmd, "del") {
			return false
		}
		if len(args) > 1 {
			peer.WriteError("CROSSSLOT Keys in request don't hash to the same slot")
			return true
		}
		// Model a session being added after SMEMBERS returned its snapshot.
		addOnce.Do(func() {
			if err := mr.Set(c.key("new"), "new"); err != nil {
				t.Error(err)
			}
			if err := mr.Set(c.metaKey("new"), "profile"); err != nil {
				t.Error(err)
			}
			if _, err := mr.SAdd(c.idxKey("profile"), "new"); err != nil {
				t.Error(err)
			}
		})
		return false
	})

	removed, err := c.RemoveByIndex("profile")
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(removed)
	if !slices.Equal(removed, []string{"first", "second"}) {
		t.Fatalf("removed = %v, want both indexed keys", removed)
	}
	for _, member := range removed {
		if mr.Exists(c.key(member)) || mr.Exists(c.metaKey(member)) {
			t.Errorf("data or metadata for %q survived revocation", member)
		}
	}
	if members := c.GetByIndex("profile"); !slices.Equal(members, []string{"new"}) || !mr.Exists(c.key("new")) {
		t.Errorf("concurrent session was removed or lost its index, members = %v", members)
	}
}

func TestRedisRemoveByIndexCanRetryAfterDeleteFailure(t *testing.T) {
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	c := newRedisRawIndexedCache(client, "retry_test:")
	for _, key := range []string{"first", "second"} {
		if err := c.SetRawWithIndex(key, []byte(key), time.Minute, "profile"); err != nil {
			t.Fatal(err)
		}
	}
	mr.Server().SetPreHook(func(peer *server.Peer, cmd string, args ...string) bool {
		if strings.EqualFold(cmd, "del") && slices.Contains(args, c.key("second")) {
			peer.WriteError("ERR synthetic delete failure")
			return true
		}
		return false
	})
	if _, err := c.RemoveByIndex("profile"); err == nil {
		t.Fatal("expected failed revocation to return an error")
	}
	if !mr.Exists(c.key("second")) || !mr.Exists(c.metaKey("second")) || !slices.Contains(c.GetByIndex("profile"), "second") {
		t.Fatal("an undeleted entry lost its index or metadata, which prevents retrying")
	}

	mr.Server().SetPreHook(nil)
	if _, err := c.RemoveByIndex("profile"); err != nil {
		t.Fatalf("retry: %v", err)
	}
	if mr.Exists(c.key("second")) || mr.Exists(c.metaKey("second")) || mr.Exists(c.idxKey("profile")) {
		t.Fatal("retry left the token or its index behind")
	}
}

type testStruct struct {
	Name  string `json:"name"`
	Value int    `json:"value"`
}

func TestRedisCacheStruct(t *testing.T) {
	cfg := getRedisConfig()
	c := NewCache[*testStruct](cfg, "test_struct", 100)
	defer c.Remove("s1")

	orig := &testStruct{Name: "test", Value: 42}
	_ = c.Set("s1", orig, 0)

	got, ok := c.Get("s1")
	if !ok {
		t.Fatal("expected hit")
	}
	if got.Name != "test" || got.Value != 42 {
		t.Errorf("expected {test, 42}, got {%s, %d}", got.Name, got.Value)
	}
}

func TestRedisCacheTTLExpiry(t *testing.T) {
	cfg := getRedisConfig()
	c := NewCache[string](cfg, "test_ttl_exp", 100)

	_ = c.Set("exp_key", "exp_val", 100*time.Millisecond)
	v, ok := c.Get("exp_key")
	if !ok || v != "exp_val" {
		t.Errorf("expected value before expiry")
	}
	// miniredis does not auto-advance time; fast-forward instead of sleeping.
	miniRedis.FastForward(200 * time.Millisecond)
	_, ok = c.Get("exp_key")
	if ok {
		t.Errorf("expected miss after TTL expiry")
	}
}
