//go:build redis

package cache

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/redis/go-redis/v9"
)

// redisRawIndexedCache implements RawIndexedCache backed by Redis.
type redisRawIndexedCache struct {
	client     redis.Cmdable
	prefix     string
	idxPrefix  string
	metaPrefix string
}

func newRedisRawIndexedCache(client redis.Cmdable, prefix string) *redisRawIndexedCache {
	return &redisRawIndexedCache{
		client:     client,
		prefix:     prefix,
		idxPrefix:  prefix + "idx:",
		metaPrefix: prefix + "meta:",
	}
}

func (r *redisRawIndexedCache) key(k string) string {
	return r.prefix + k
}

func (r *redisRawIndexedCache) idxKey(indexKey string) string {
	return r.idxPrefix + indexKey
}

// metaKey stores the reverse mapping key -> indexKey so Remove can clean up
// the index set without scanning. Without it, Remove would only DEL the data
// key and leave stale members in the index set, causing GetByIndex to return
// ghost keys.
func (r *redisRawIndexedCache) metaKey(k string) string {
	return r.metaPrefix + k
}

func (r *redisRawIndexedCache) GetRaw(key string) ([]byte, bool) {
	ctx := context.Background()
	data, err := r.client.Get(ctx, r.key(key)).Bytes()
	if err != nil {
		return nil, false
	}
	return data, true
}

func (r *redisRawIndexedCache) SetRaw(key string, data []byte, ttl time.Duration) error {
	return r.SetRawWithIndex(key, data, ttl, "")
}

func (r *redisRawIndexedCache) SetRawWithIndex(key string, data []byte, ttl time.Duration, indexKey string) error {
	ctx := context.Background()
	// 如果同一 key 之前曾被加入到另一个 indexKey 下，必须先把旧 set 里的
	// 成员移除，否则 GetByIndex(旧值) 会返回 ghost，RemoveByIndex(旧值) 还会
	// 把 key 的数据删掉造成跨索引误删。MemoryIndexedCache 已经做了清理，
	// 这里补齐 Redis 后端的等价行为。
	prevIndex, err := r.client.Get(ctx, r.metaKey(key)).Result()
	if err != nil && !errors.Is(err, redis.Nil) {
		return fmt.Errorf("read previous cache index for entry: %w", err)
	}
	pipe := r.client.Pipeline()
	if prevIndex != "" && prevIndex != indexKey {
		pipe.SRem(ctx, r.idxKey(prevIndex), key)
	}
	pipe.Set(ctx, r.key(key), data, ttl)
	if indexKey != "" {
		pipe.SAdd(ctx, r.idxKey(indexKey), key)
		// Persist the reverse mapping so Remove(key) can locate the index set.
		// TTL mirrors the data key so meta keys do not leak when the data expires.
		pipe.Set(ctx, r.metaKey(key), indexKey, ttl)
		// Do not set TTL on the index set itself — individual data keys have their own TTL.
		// The index set is cleaned up via RemoveByIndex or when all members are expired.
	} else if prevIndex != "" {
		// 从有索引退化到无索引时也要清掉 meta，否则后续 Remove 会按旧 index 操作。
		pipe.Del(ctx, r.metaKey(key))
	}
	_, err = pipe.Exec(ctx)
	return err
}

func (r *redisRawIndexedCache) ReplaceRaw(key string, data []byte) (bool, error) {
	return r.client.SetXX(context.Background(), r.key(key), data, redis.KeepTTL).Result()
}

func (r *redisRawIndexedCache) Remove(key string) bool {
	removed, _ := r.RemoveWithError(key)
	return removed
}

func (r *redisRawIndexedCache) RemoveWithError(key string) (bool, error) {
	ctx := context.Background()
	indexKey, err := r.client.Get(ctx, r.metaKey(key)).Result()
	if err != nil && !errors.Is(err, redis.Nil) {
		return false, fmt.Errorf("read cache index for entry: %w", err)
	}
	deleted, err := r.client.Del(ctx, r.key(key)).Result()
	if err != nil {
		return false, fmt.Errorf("delete cache entry: %w", err)
	}
	removed := deleted > 0
	if indexKey == "" {
		return removed, nil
	}
	// Keep the reverse mapping if SREM fails so a retry can finish the cleanup.
	if err := r.client.SRem(ctx, r.idxKey(indexKey), key).Err(); err != nil {
		return removed, fmt.Errorf("remove cache index member: %w", err)
	}
	if err := r.client.Del(ctx, r.metaKey(key)).Err(); err != nil {
		return removed, fmt.Errorf("delete cache index metadata: %w", err)
	}
	return removed, nil
}

func (r *redisRawIndexedCache) RemoveByIndex(indexKey string) ([]string, error) {
	ctx := context.Background()
	index := r.idxKey(indexKey)
	members, err := r.client.SMembers(ctx, index).Result()
	if err != nil {
		return nil, fmt.Errorf("read cache index: %w", err)
	}
	if len(members) == 0 {
		return nil, nil
	}

	// Pipeline single-key deletes so Redis Cluster can route each key separately.
	// Preserve the index until deletion succeeds so a failed operation can be retried.
	pipe := r.client.Pipeline()
	for _, member := range members {
		pipe.Del(ctx, r.key(member))
	}
	if _, err := pipe.Exec(ctx); err != nil {
		return nil, fmt.Errorf("delete indexed cache entries: %w", err)
	}
	for _, member := range members {
		pipe.Del(ctx, r.metaKey(member))
	}
	if _, err := pipe.Exec(ctx); err != nil {
		return nil, fmt.Errorf("delete indexed cache metadata: %w", err)
	}
	// Leave members added after the snapshot in the index for future revocation.
	if err := r.client.SRem(ctx, index, members).Err(); err != nil {
		return nil, fmt.Errorf("remove cache index members: %w", err)
	}
	return members, nil
}

func (r *redisRawIndexedCache) GetByIndex(indexKey string) []string {
	ctx := context.Background()
	members, err := r.client.SMembers(ctx, r.idxKey(indexKey)).Result()
	if err != nil {
		return nil
	}
	return members
}
