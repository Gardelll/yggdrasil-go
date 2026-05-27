//go:build redis

package cache

import (
	"os"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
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

