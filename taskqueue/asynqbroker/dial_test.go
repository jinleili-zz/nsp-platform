package asynqbroker

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/hibiken/asynq"
	"github.com/jinleili-zz/nsp-platform/logger"
	"github.com/redis/go-redis/v9"
)

func TestPublishDialBudget(t *testing.T) {
	for _, budget := range []time.Duration{0, 250 * time.Millisecond, 7 * time.Second} {
		want := budget
		if budget == 0 {
			want = 3 * time.Second
		}
		single := asynq.RedisClientOpt{DialTimeout: budget}
		cluster := asynq.RedisClusterClientOpt{DialTimeout: budget}
		for _, opt := range []asynq.RedisConnOpt{single, &single, cluster, &cluster} {
			c := withDialPolicy(opt, BrokerConfig{}).MakeRedisClient().(redis.UniversalClient)
			var got time.Duration
			switch client := c.(type) {
			case *redis.Client:
				got = client.Options().DialTimeout
			case *redis.ClusterClient:
				got = client.Options().DialTimeout
			}
			_ = c.Close()
			if got != want {
				t.Errorf("%T: dial budget = %v, want %v", opt, got, want)
			}
		}
		if single.DialTimeout != budget || cluster.DialTimeout != budget {
			t.Fatal("mutated caller's dial budget")
		}
	}
}

type customConnOpt struct{ asynq.RedisClientOpt }

func TestPublishDialBypass(t *testing.T) {
	for _, opt := range []asynq.RedisConnOpt{
		&asynq.RedisClientOpt{Network: "unix"},
		&asynq.RedisClientOpt{Addr: "/socket"},
		&asynq.RedisClientOpt{TLSConfig: &tls.Config{}},
		&asynq.RedisClusterClientOpt{TLSConfig: &tls.Config{}},
		&asynq.RedisClientOpt{DialTimeout: -1},
		&asynq.RedisClusterClientOpt{DialTimeout: -1},
		&asynq.RedisFailoverClientOpt{},
		&customConnOpt{},
	} {
		if got := withDialPolicy(opt, BrokerConfig{}); got != opt {
			t.Errorf("%T was replaced, want original options", opt)
		}
	}
}

func TestPublishDialDisabled(t *testing.T) {
	cfg := BrokerConfig{DialAttemptTimeout: -1}
	for _, opt := range []asynq.RedisConnOpt{&asynq.RedisClientOpt{}, &asynq.RedisClusterClientOpt{}} {
		if withDialPolicy(opt, cfg) != opt {
			t.Errorf("disabled: %T was replaced", opt)
		}
	}
}

func TestPublishDialPreservesCustomResolver(t *testing.T) {
	resolver := &net.Resolver{Dial: func(context.Context, string, string) (net.Conn, error) { panic("unexpected DNS query") }}

	opt := &asynq.RedisClusterClientOpt{}
	if dialPolicyForResolver(opt, BrokerConfig{}, resolver) != opt {
		t.Error("expected to retain custom DNS handling")
	}
}

func TestPublishDialUnsupportedWarning(t *testing.T) {
	initAsynqbrokerTestLogger(t)
	log := captureAsynqbrokerLogOutput(t, func() {
		b := NewBrokerWithConfig(asynq.RedisClientOpt{Network: "unix"}, BrokerConfig{DialAttemptTimeout: time.Second})
		defer b.Close()
		_ = logger.Sync()
	})
	if !strings.Contains(log, "publish dial policy skipped") {
		t.Errorf("missing warning in %q", log)
	}
}

func TestPublishDialClusterOptions(t *testing.T) {
	for _, limit := range []time.Duration{0, 400 * time.Millisecond} {
		opt := asynq.RedisClusterClientOpt{
			Addrs: []string{t.Name()}, MaxRedirects: 7,
			Username: t.Name(), Password: t.Name() + "-password",
			ReadTimeout: 4 * time.Second, WriteTimeout: 2 * time.Second,
		}
		wrapped := withDialPolicy(&opt, BrokerConfig{DialAttemptTimeout: limit})
		c := wrapped.MakeRedisClient().(*redis.ClusterClient)
		got := c.Options()
		_ = c.Close()
		if got.Dialer == nil {
			t.Error("cluster nodes have no per-attempt dialer")
		}
		if got.Username != opt.Username || got.Password != opt.Password ||
			got.MaxRedirects != opt.MaxRedirects ||
			got.ReadTimeout != opt.ReadTimeout || got.WriteTimeout != opt.WriteTimeout {
			t.Error("changed cluster settings")
		}
		opt.Addrs[0] = "updated"
		if got.Addrs[0] != t.Name() {
			t.Error("shared the caller's seed slice")
		}
	}
}

func TestPublishDialStandaloneOptions(t *testing.T) {
	opt := asynq.RedisClientOpt{
		Network: "tcp4", Addr: t.Name(), DB: 4, PoolSize: 6,
		Username: t.Name(), Password: t.Name() + "-password",
		ReadTimeout: 2 * time.Second, WriteTimeout: 4 * time.Second,
	}
	c := withDialPolicy(opt, BrokerConfig{}).MakeRedisClient().(*redis.Client)
	got := c.Options()
	_ = c.Close()
	if got.Network != opt.Network || got.Addr != opt.Addr ||
		got.Username != opt.Username || got.Password != opt.Password || got.DB != opt.DB || got.PoolSize != opt.PoolSize ||
		got.ReadTimeout != opt.ReadTimeout || got.WriteTimeout != opt.WriteTimeout {
		t.Error("changed standalone settings")
	}
}

func TestPublishDialAsynqOptionCoverage(t *testing.T) {
	// Review our mappings when asynq adds fields.
	for _, opt := range []asynq.RedisConnOpt{asynq.RedisClientOpt{}, asynq.RedisClusterClientOpt{}} {
		typ := reflect.TypeOf(opt)
		for i := 0; i < typ.NumField(); i++ {
			switch typ.Field(i).Name {
			case "Network", "Addr", "Username", "Password", "DB", "DialTimeout", "ReadTimeout", "WriteTimeout", "PoolSize", "TLSConfig", "Addrs", "MaxRedirects":
			default:
				t.Errorf("unreviewed field %s.%s", typ, typ.Field(i).Name)
			}
		}
	}
}

func TestPublishDialAttemptDeadlines(t *testing.T) {
	for _, tc := range []struct {
		name                string
		limit, parent, want time.Duration
		resolvers           int
	}{
		{"default", 0, 3 * time.Second, time.Second, 2},
		{"override", 100 * time.Millisecond, 3 * time.Second, 100 * time.Millisecond, 2},
		{"parent first", time.Second, 100 * time.Millisecond, 100 * time.Millisecond, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opt := withDialPolicy(asynq.RedisClientOpt{}, BrokerConfig{DialAttemptTimeout: tc.limit}).(*publishConnOpt)
			made := 0
			opt.newResolver = func() *net.Resolver {
				made++
				return &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
					<-ctx.Done()
					return nil, ctx.Err()
				}}
			}
			client := opt.MakeRedisClient().(*redis.Client)
			defer client.Close()
			ctx, cancel := context.WithTimeout(t.Context(), tc.parent)
			defer cancel()
			start := time.Now()
			_, err := client.Options().Dialer(ctx, "tcp", net.JoinHostPort("publisher.invalid.", ""))
			var dnsErr *net.DNSError
			if !errors.As(err, &dnsErr) || !dnsErr.Timeout() {
				t.Fatalf("expected DNS timeout: %v", err)
			}
			if elapsed := time.Since(start); elapsed < tc.want-10*time.Millisecond || elapsed > tc.want+350*time.Millisecond || made != tc.resolvers {
				t.Fatalf("elapsed=%s, resolvers=%d, want %s and %d", elapsed, made, tc.want, tc.resolvers)
			}
		})
	}
}
