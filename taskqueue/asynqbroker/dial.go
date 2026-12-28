package asynqbroker

import (
	"context"
	"errors"
	"net"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/hibiken/asynq"
	"github.com/redis/go-redis/v9"
)

const (
	defaultDialBudget  = 3 * time.Second
	defaultDialAttempt = time.Second
)

// Keep asynq.NewClient responsible for the lifetime of the publisher's client.
type publishConnOpt struct {
	client      func(redis.DialHook) redis.UniversalClient
	limit       time.Duration
	newResolver func() *net.Resolver
}

func withDialPolicy(opt asynq.RedisConnOpt, cfg BrokerConfig) asynq.RedisConnOpt {
	return dialPolicyForResolver(opt, cfg, net.DefaultResolver)
}

func dialPolicyForResolver(opt asynq.RedisConnOpt, cfg BrokerConfig, r *net.Resolver) asynq.RedisConnOpt {
	limit := cfg.DialAttemptTimeout
	if limit < 0 {
		return opt
	}
	client := tcpClientFactory(opt)
	if r.Dial != nil || client == nil {
		if limit > 0 {
			resolveRuntimeLogger(cfg.Logger).Warn("publish dial policy skipped for unsupported Redis or DNS configuration")
		}
		return opt
	}
	if limit == 0 {
		limit = defaultDialAttempt
	}
	preferGo, strict := r.PreferGo, r.StrictErrors
	return &publishConnOpt{
		client: client,
		limit:  limit,
		newResolver: func() *net.Resolver {
			return &net.Resolver{PreferGo: preferGo, StrictErrors: strict}
		},
	}
}

func dialBudget(d time.Duration) time.Duration {
	if d == 0 {
		return defaultDialBudget
	}
	return d
}

// Mirror asynq's two plain TCP factories. Its public options don't expose Dialer.
func tcpClientFactory(opt asynq.RedisConnOpt) func(redis.DialHook) redis.UniversalClient {
	switch o := opt.(type) {
	case *asynq.RedisClientOpt:
		if o != nil {
			return tcpClientFactory(*o)
		}
	case *asynq.RedisClusterClientOpt:
		if o != nil {
			return tcpClientFactory(*o)
		}
	case asynq.RedisClientOpt:
		switch o.Network {
		case "":
			if strings.HasPrefix(o.Addr, "/") {
				return nil
			}
		case "tcp", "tcp4", "tcp6":
		default:
			return nil
		}
		if o.TLSConfig != nil || o.DialTimeout < 0 {
			return nil
		}
		return func(dial redis.DialHook) redis.UniversalClient {
			return redis.NewClient(&redis.Options{
				Network:      o.Network,
				Addr:         o.Addr,
				DB:           o.DB,
				PoolSize:     o.PoolSize,
				Username:     o.Username,
				Password:     o.Password,
				ReadTimeout:  o.ReadTimeout,
				WriteTimeout: o.WriteTimeout,
				DialTimeout:  dialBudget(o.DialTimeout),
				Dialer:       dial,
			})
		}
	case asynq.RedisClusterClientOpt:
		if o.TLSConfig != nil || o.DialTimeout < 0 {
			return nil
		}
		return func(dial redis.DialHook) redis.UniversalClient {
			return redis.NewClusterClient(&redis.ClusterOptions{
				Addrs:        slices.Clone(o.Addrs),
				MaxRedirects: o.MaxRedirects,
				Username:     o.Username,
				Password:     o.Password,
				ReadTimeout:  o.ReadTimeout,
				WriteTimeout: o.WriteTimeout,
				DialTimeout:  dialBudget(o.DialTimeout),
				Dialer:       dial,
			})
		}
	}
	return nil
}

func (o *publishConnOpt) MakeRedisClient() any {
	d := &publishDialer{opt: o, resolver: o.newResolver(), created: time.Now()}
	return o.client(d.dial)
}

// Go may keep a shared lookup alive after all concurrent waiters time out.
// The next pool attempt needs a resolver that can issue a fresh DNS query.
type publishDialer struct {
	opt      *publishConnOpt
	mu       sync.Mutex
	resolver *net.Resolver
	created  time.Time
}

func (d *publishDialer) dial(ctx context.Context, network, addr string) (net.Conn, error) {
	d.mu.Lock()
	current := d.resolver
	d.mu.Unlock()

	attempt, cancel := context.WithTimeout(ctx, d.opt.limit)
	defer cancel()
	dialer := net.Dialer{Resolver: current, KeepAlive: 5 * time.Minute}
	conn, err := dialer.DialContext(attempt, network, addr)
	var dnsErr *net.DNSError
	if err != nil && errors.As(err, &dnsErr) && dnsErr.Timeout() {
		// Only one waiter replaces this generation. Bound churn across hosts.
		d.mu.Lock()
		if ctx.Err() == nil && d.resolver == current && time.Since(d.created) >= d.opt.limit {
			d.resolver = d.opt.newResolver()
			d.created = time.Now()
		}
		d.mu.Unlock()
	}
	return conn, err
}
