package main

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/redis/go-redis/v9"
)

// lockStatus is the projected state of a single distributed-lock Redis key.
type lockStatus struct {
	Key      string        `json:"key"`
	Exists   bool          `json:"exists"`
	Value    string        `json:"value,omitempty"`
	TTL      time.Duration `json:"ttl"`
	TTLHuman string        `json:"ttl_human,omitempty"`
}

// Inspect reads the value and remaining TTL of a single key.
//
// A missing key returns a lockStatus with Exists=false and no error, matching
// the CLI's read-only semantics (key-not-found is a result, not a failure).
func Inspect(ctx context.Context, c redisClient, key string) (lockStatus, error) {
	status := lockStatus{Key: key}

	val, err := c.Get(ctx, key).Result()
	if err != nil {
		if errors.Is(err, redis.Nil) {
			return status, nil
		}
		return status, fmt.Errorf("get key %q: %w", key, err)
	}

	status.Exists = true
	status.Value = val

	ttl, err := c.TTL(ctx, key).Result()
	if err != nil {
		return status, fmt.Errorf("ttl key %q: %w", key, err)
	}
	status.TTL = ttl
	status.TTLHuman = formatTTL(ttl, true)
	return status, nil
}
