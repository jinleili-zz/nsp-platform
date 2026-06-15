package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
)

// errStopScan is a sentinel returned from scanNode to break out of
// ClusterClient.ForEachMaster early once the result limit is reached.
var errStopScan = errors.New("stop scan")

// redisClient abstracts the read-only commands lockctl needs.
//
// ScanPrefix encodes the business-level "scan matching keys across the whole
// deployment" intent. The standalone implementation is a single SCAN loop; the
// cluster implementation walks every master so that callers do not have to know
// the topology.
type redisClient interface {
	Get(ctx context.Context, key string) *redis.StringCmd
	TTL(ctx context.Context, key string) *redis.DurationCmd
	ScanPrefix(ctx context.Context, prefix string, limit int) ([]string, error)
}

// scanner is the per-node SCAN surface used by scanNode. Both *redis.Client
// and *redis.ClusterClient satisfy it, but the cluster helper invokes it on
// individual master *redis.Client handles obtained from ForEachMaster.
type scanner interface {
	Scan(ctx context.Context, cursor uint64, match string, count int64) *redis.ScanCmd
}

// scanNode walks a single Redis node's keyspace for keys starting with prefix.
//
// The seen set deduplicates results across nodes; it is shared by the caller.
// The returned truncated flag is true when the limit was reached mid-scan, in
// which case the caller should stop visiting further nodes.
func scanNode(ctx context.Context, sc scanner, prefix string, limit int, seen map[string]struct{}) (keys []string, truncated bool, err error) {
	match := prefix + "*"
	const batchSize = int64(100)
	var cursor uint64

	for {
		if err := ctx.Err(); err != nil {
			return keys, false, err
		}

		batch, next, err := sc.Scan(ctx, cursor, match, batchSize).Result()
		if err != nil {
			return keys, false, err
		}

		for _, k := range batch {
			if _, dup := seen[k]; dup {
				continue
			}
			seen[k] = struct{}{}
			keys = append(keys, k)
			if limit > 0 && len(keys) >= limit {
				return keys, true, nil
			}
		}

		if next == 0 {
			return keys, false, nil
		}
		cursor = next
	}
}

// ─────────────────────────────────────────────────────────────────────────────
// Standalone implementation
// ─────────────────────────────────────────────────────────────────────────────

type standaloneClient struct {
	client *redis.Client
}

func (c *standaloneClient) Get(ctx context.Context, key string) *redis.StringCmd {
	return c.client.Get(ctx, key)
}

func (c *standaloneClient) TTL(ctx context.Context, key string) *redis.DurationCmd {
	return c.client.TTL(ctx, key)
}

func (c *standaloneClient) ScanPrefix(ctx context.Context, prefix string, limit int) ([]string, error) {
	seen := make(map[string]struct{})
	keys, _, err := scanNode(ctx, c.client, prefix, limit, seen)
	return keys, err
}

// ─────────────────────────────────────────────────────────────────────────────
// Cluster implementation
// ─────────────────────────────────────────────────────────────────────────────

type clusterClient struct {
	client *redis.ClusterClient
}

func (c *clusterClient) Get(ctx context.Context, key string) *redis.StringCmd {
	return c.client.Get(ctx, key)
}

func (c *clusterClient) TTL(ctx context.Context, key string) *redis.DurationCmd {
	return c.client.TTL(ctx, key)
}

// ScanPrefix iterates every master in the cluster. SCAN is a per-node command
// in Redis Cluster; running it on the coordinating node alone would miss keys
// whose hash slots live on other masters.
func (c *clusterClient) ScanPrefix(ctx context.Context, prefix string, limit int) ([]string, error) {
	seen := make(map[string]struct{})
	var keys []string

	err := c.client.ForEachMaster(ctx, func(ctx context.Context, node *redis.Client) error {
		remaining := limit - len(keys)
		if limit > 0 && remaining <= 0 {
			return errStopScan
		}
		nodeKeys, truncated, err := scanNode(ctx, node, prefix, remaining, seen)
		if err != nil {
			return err
		}
		keys = append(keys, nodeKeys...)
		if truncated {
			return errStopScan
		}
		return nil
	})

	if err != nil && !errors.Is(err, errStopScan) {
		return nil, err
	}
	return keys, nil
}

// ─────────────────────────────────────────────────────────────────────────────
// connConfig and factories
// ─────────────────────────────────────────────────────────────────────────────

// connConfig captures the connection flags parsed from the root FlagSet.
//
// Defaults intentionally match the lock package's defaults (5s dial, 3s read,
// 3s write) so that lockctl behaves like the application's own clients.
type connConfig struct {
	Mode         string
	Addrs        []string
	Addr         string
	Username     string
	Password     string
	DialTimeout  time.Duration
	ReadTimeout  time.Duration
	WriteTimeout time.Duration
}

func (cfg connConfig) validate() error {
	switch cfg.Mode {
	case "cluster":
		if len(cfg.Addrs) == 0 {
			return errors.New("--addrs (or REDIS_ADDRS) is required in cluster mode")
		}
	case "standalone":
		if cfg.Addr == "" {
			return errors.New("--addr (or REDIS_ADDR) is required in standalone mode")
		}
	default:
		return fmt.Errorf("invalid --mode %q (expected cluster or standalone)", cfg.Mode)
	}
	return nil
}

func openRedisClient(ctx context.Context, cfg connConfig) (redisClient, io.Closer, error) {
	if err := cfg.validate(); err != nil {
		return nil, nil, err
	}

	switch cfg.Mode {
	case "cluster":
		c := redis.NewClusterClient(&redis.ClusterOptions{
			Addrs:        cfg.Addrs,
			Username:     cfg.Username,
			Password:     cfg.Password,
			DialTimeout:  cfg.DialTimeout,
			ReadTimeout:  cfg.ReadTimeout,
			WriteTimeout: cfg.WriteTimeout,
		})
		if err := c.Ping(ctx).Err(); err != nil {
			_ = c.Close()
			return nil, nil, fmt.Errorf("redis cluster unreachable: %w", err)
		}
		return &clusterClient{client: c}, c, nil
	default:
		c := redis.NewClient(&redis.Options{
			Addr:         cfg.Addr,
			Username:     cfg.Username,
			Password:     cfg.Password,
			DialTimeout:  cfg.DialTimeout,
			ReadTimeout:  cfg.ReadTimeout,
			WriteTimeout: cfg.WriteTimeout,
		})
		if err := c.Ping(ctx).Err(); err != nil {
			_ = c.Close()
			return nil, nil, fmt.Errorf("redis unreachable: %w", err)
		}
		return &standaloneClient{client: c}, c, nil
	}
}

// splitCSV parses a comma-separated flag value (e.g. --addrs a,b,c) into
// trimmed, non-empty tokens.
func splitCSV(s string) []string {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil
	}
	parts := strings.Split(s, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

// envOr returns the first non-empty value: the explicit flag value, then the
// named environment variable, then the fallback.
func envOr(flagValue, envName, fallback string) string {
	if strings.TrimSpace(flagValue) != "" {
		return flagValue
	}
	if v := strings.TrimSpace(os.Getenv(envName)); v != "" {
		return v
	}
	return fallback
}
