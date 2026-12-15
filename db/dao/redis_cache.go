package dao

import (
	"encoding/json"
	"time"

	"github.com/go-redis/redis/v7"
)

// RedisCache adapts a go-redis client to the cache store used by MySQLDao.
type RedisCache struct {
	Client redis.UniversalClient
}

func NewRedisCache(client redis.UniversalClient) *RedisCache {
	return &RedisCache{Client: client}
}

func (c *RedisCache) Add(tableName string, key interface{}, value interface{}, lifeSpan time.Duration) {
	if c == nil {
		return
	}
	if c.Client == nil {
		return
	}
	data, err := cacheBytes(value)
	if err != nil {
		return
	}
	cacheKey := redisKey(key)
	if err = c.Client.Set(cacheKey, data, lifeSpan).Err(); err == nil {
		_ = c.Client.SAdd(cacheKeysKey(tableName), cacheKey).Err()
	}
}

func (c *RedisCache) Value(key interface{}) (interface{}, bool) {
	if c == nil {
		return nil, false
	}
	return c.Get(key)
}

func (c *RedisCache) IsExist(key interface{}) bool {
	if c == nil {
		return false
	}
	_, ok := c.Get(key)
	return ok
}

// Clear 删除指定表登记的所有缓存键及其索引集合。
func (c *RedisCache) Clear(tableName string) bool {
	if c == nil || c.Client == nil {
		return false
	}
	indexKey := cacheKeysKey(tableName)
	keys, err := c.Client.SMembers(indexKey).Result()
	if err != nil {
		return false
	}
	if len(keys) > 0 {
		if err = c.Client.Del(keys...).Err(); err != nil {
			return false
		}
	}
	return c.Client.Del(indexKey).Err() == nil
}

func (c *RedisCache) Get(key interface{}) (interface{}, bool) {
	if c == nil || c.Client == nil {
		return nil, false
	}
	value, err := c.Client.Get(redisKey(key)).Result()
	if err != nil {
		return nil, false
	}
	return []byte(value), true
}

func (c *RedisCache) Set(key interface{}, value interface{}, duration time.Duration) {
	if c == nil || c.Client == nil {
		return
	}
	data, err := cacheBytes(value)
	if err == nil {
		_ = c.Client.Set(redisKey(key), data, duration).Err()
	}
}

func (c *RedisCache) Range(f func(key, value interface{}) bool) {
	if c == nil || c.Client == nil || f == nil {
		return
	}
	var cursor uint64
	for {
		keys, next, err := c.Client.Scan(cursor, "*", 0).Result()
		if err != nil {
			return
		}
		for _, key := range keys {
			value, _ := c.Get(key)
			if !f(key, value) {
				return
			}
		}
		cursor = next
		if cursor == 0 {
			return
		}
	}
}

func (c *RedisCache) Delete(key interface{}) {
	if c != nil && c.Client != nil {
		_ = c.Client.Del(redisKey(key)).Err()
	}
}

func (c *RedisCache) Close() {
}

func redisKey(key interface{}) string {
	if value, ok := key.(string); ok {
		return value
	}
	return toString(key)
}

func toString(value interface{}) string {
	data, _ := json.Marshal(value)
	return string(data)
}

func cacheBytes(value interface{}) ([]byte, error) {
	if data, ok := value.([]byte); ok {
		return data, nil
	}
	return json.Marshal(value)
}

func cacheKeysKey(tableName string) string {
	return "mgin:dbcache:cacheKey:" + tableName
}
