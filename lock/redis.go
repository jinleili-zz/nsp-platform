// # Why ClusterClient instead of Redlock multi-node
//
// Redlock is designed for N completely independent Redis instances where
// quorum (N/2+1) is required to grant a lock, providing safety when an
// individual instance fails.
//
// Redis Cluster is a different topology: the entire cluster is a single
// logical Redis. Each key maps to exactly one hash-slot, which is owned by
// one primary node and replicated to its replicas. High-availability is
// achieved through automatic primary-replica failover, not through
// multi-master quorum.
//
// Therefore:
//   - Using Redlock against cluster nodes would be incorrect – those nodes
//     share the same slot space and the same key would only be reachable
//     through the coordinating node anyway.
//   - A single redis.ClusterClient handles topology discovery, slot routing,
//     failover, and connection pooling automatically.
//   - redsync.New(pool) is called with exactly one pool wrapping the
//     ClusterClient, not multiple pools.
//
// # Redis Cluster and database index
//
// Redis Cluster supports only DB 0. RedisOption intentionally omits a DB
// field to prevent misconfiguration.
//
// # Lifecycle
//
// One Lock object carries at most one unfinished acquisition cycle. A cycle
// starts when Acquire or TryAcquire succeeds and ends when Release reports
// that the lock is gone (released, or no longer owned by this token). Every
// cycle owns a lease: a redsync mutex with its own random token plus an
// optional watchdog. Renew and Release always act on the lease captured when
// they are called, never on "whatever the object holds now".
//
// The state mutex protects only two fields (the current lease and the
// in-progress flag). It is never held across a network call or while waiting
// for a goroutine, so acquisition, renewal and shutdown cannot deadlock.
package lock

import (
	"context"
	cryptorand "crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"sync"
	"time"

	"github.com/go-redsync/redsync/v4"
	goredis "github.com/go-redsync/redsync/v4/redis/goredis/v9"
	"github.com/jinleili-zz/nsp-platform/logger"
	"github.com/redis/go-redis/v9"
)

const cleanupTimeout = time.Second

var clusterConnectivityCheck = pingRedisConnectivity

// RedisOption holds configuration for the Redis Cluster client.
type RedisOption struct {
	// Addrs is the list of Redis Cluster node addresses.
	//
	// At least one address is required; go-redis will discover the remaining
	// nodes automatically. Providing all known nodes improves initialisation
	// resilience.
	// Example: strings.Split(os.Getenv("REDIS_ADDR"), ",")
	Addrs []string

	// Username is the Redis ACL username. Leave empty to use password-only auth.
	Username string

	// Password is the Redis AUTH password. Leave empty when no password is set.
	Password string

	// PoolSize is the number of connections per node. Default: 10.
	PoolSize int

	// DialTimeout is the connection establishment timeout. Default: 5s.
	DialTimeout time.Duration

	// ReadTimeout is the per-command read timeout. Default: 3s.
	ReadTimeout time.Duration

	// WriteTimeout is the per-command write timeout. Default: 3s.
	WriteTimeout time.Duration

	// RouteByLatency routes read commands to the lowest-latency node when true.
	// Default: false.
	RouteByLatency bool

	// RouteRandomly routes read commands randomly across primary and replica
	// nodes to distribute read load when true.
	//
	// When both RouteByLatency and RouteRandomly are true, RouteByLatency
	// takes precedence.
	// Default: false.
	RouteRandomly bool
}

// NewRedisClient creates a Client backed by redsync + Redis Cluster.
//
// A Redis PING is performed to validate connectivity before returning.
// Returns an error if opt.Addrs is empty or the cluster is unreachable.
func NewRedisClient(opt RedisOption) (Client, error) {
	clusterOpt, err := newClusterOptions(opt)
	if err != nil {
		return nil, err
	}

	clusterClient := redis.NewClusterClient(clusterOpt)

	// Validate connectivity with a bounded timeout.
	checkCtx, cancel := context.WithTimeout(context.Background(), clusterOpt.DialTimeout)
	defer cancel()
	if err := checkedResult(checkCtx, clusterConnectivityCheck(checkCtx, clusterClient)); err != nil {
		_ = clusterClient.Close()
		return nil, fmt.Errorf("lock: redis cluster unreachable: %w", err)
	}

	return newRedisClient(clusterClient), nil
}

// A socket deadline may fire just before the context timer is scheduled.
func checkedResult(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if deadline, ok := ctx.Deadline(); ok && !time.Now().Before(deadline) {
		return context.DeadlineExceeded
	}
	return translateRedisError(err)
}

// redsync can wrap a closed pool in a per-node error. Client shutdown is
// part of the SDK contract, so keep the driver sentinel out of the chain.
func translateRedisError(err error) error {
	if errors.Is(err, redis.ErrClosed) {
		return ErrClientClosed
	}
	return err
}

type redisPinger interface {
	Ping(ctx context.Context) *redis.StatusCmd
}

func pingRedisConnectivity(ctx context.Context, client redisPinger) error {
	return client.Ping(ctx).Err()
}

func newClusterOptions(opt RedisOption) (*redis.ClusterOptions, error) {
	if len(opt.Addrs) == 0 {
		return nil, fmt.Errorf("lock: RedisOption.Addrs must not be empty")
	}

	if opt.PoolSize == 0 {
		opt.PoolSize = 10
	}
	if opt.DialTimeout == 0 {
		opt.DialTimeout = 5 * time.Second
	}
	if opt.ReadTimeout == 0 {
		opt.ReadTimeout = 3 * time.Second
	}
	if opt.WriteTimeout == 0 {
		opt.WriteTimeout = 3 * time.Second
	}

	return &redis.ClusterOptions{
		Addrs:          opt.Addrs,
		Username:       opt.Username,
		Password:       opt.Password,
		PoolSize:       opt.PoolSize,
		DialTimeout:    opt.DialTimeout,
		ReadTimeout:    opt.ReadTimeout,
		WriteTimeout:   opt.WriteTimeout,
		RouteByLatency: opt.RouteByLatency,
		RouteRandomly:  opt.RouteRandomly,
		// Make command I/O, pool waits and dials honour the caller's context
		// deadline. The socket read/write timeouts stay in effect as the upper
		// bound (go-redis uses whichever deadline is earlier).
		ContextTimeoutEnabled: true,
	}, nil
}

type redisClient struct {
	rs        *redsync.Redsync
	closer    io.Closer
	ctx       context.Context
	cancelCtx context.CancelFunc
	closeOnce sync.Once
	closeErr  error
}

func newRedisClient(rdb redis.UniversalClient) *redisClient {
	ctx, cancel := context.WithCancel(context.Background())
	return &redisClient{rs: redsync.New(goredis.NewPool(rdb)), closer: rdb, ctx: ctx, cancelCtx: cancel}
}

// New creates a named distributed Lock.
//
// Applies defaultLockOption first, then each option in opts in order.
func (c *redisClient) New(name string, opts ...func(*LockOption)) Lock {
	opt := defaultLockOption()
	for _, fn := range opts {
		fn(&opt)
	}

	// Build redsync options from LockOption. The number of tries is applied
	// per acquisition cycle, so Acquire and TryAcquire never affect each other.
	rsOpts := []redsync.Option{
		redsync.WithExpiry(opt.TTL),
		redsync.WithRetryDelayFunc(retryDelayFunc(opt.RetryDelay)),
	}

	return &redisLock{
		name:   name,
		opt:    opt,
		client: c,
		rsOpts: rsOpts,
	}
}

// retryDelayFunc returns the wait before the given retry. A non-positive
// RetryDelay means "no wait"; jitter is only drawn from a positive range,
// which keeps rand.Int63n from panicking on 0 or 1ns delays.
func retryDelayFunc(delay time.Duration) func(tries int) time.Duration {
	return func(int) time.Duration {
		if delay <= 0 {
			return 0
		}
		jitter := time.Duration(0)
		if half := delay / 2; half > 0 {
			jitter = time.Duration(rand.Int63n(int64(half)))
		}
		return delay + min(jitter, time.Duration(1<<63-1)-delay)
	}
}

// Close releases the underlying Redis connection pool.
//
// Watchdogs of locks created by this client stop as soon as Close is called,
// so locks are no longer renewed from that moment. Release every lock before
// closing the client; keys of locks that are still held expire by TTL.
func (c *redisClient) Close() error {
	c.closeOnce.Do(func() {
		c.cancelCtx()
		c.closeErr = translateRedisError(c.closer.Close())
	})
	return c.closeErr
}

// A canceled SET may already have reached Redis. The cleanup always compares
// this attempt's unique token and never delays the caller past its deadline.
func discard(mu redisMutex, pending <-chan error) {
	go func() {
		if pending != nil {
			<-pending
		}
		ctx, cancel := context.WithTimeout(context.Background(), cleanupTimeout)
		defer cancel()
		_, _ = mu.UnlockContext(ctx)
	}()
}

type redisMutex interface {
	LockContext(ctx context.Context) error
	UnlockContext(ctx context.Context) (bool, error)
	ExtendContext(ctx context.Context) (bool, error)
}

// isContention reports whether err is redsync's "another holder has the
// lock" outcome, as opposed to a failure to talk to Redis.
func isContention(err error) bool {
	var taken *redsync.ErrTaken
	return errors.As(err, &taken) || errors.Is(err, redsync.ErrFailed)
}

// redisLock implements Lock using a redsync.Mutex.
type redisLock struct {
	name   string     // immutable, returned by Name
	opt    LockOption // options supplied at creation time
	client *redisClient
	rsOpts []redsync.Option

	stateMu   sync.Mutex // protects lease and acquiring; never held across I/O or waits
	lease     *lease     // non-nil while an acquisition cycle is unfinished
	acquiring bool       // an Acquire or TryAcquire call is in flight
}

// lease is one acquisition cycle. Its mutex carries a token that no other
// lease or holder shares, so a stale goroutine can never act on a newer cycle.
type lease struct {
	mu redisMutex

	// gate serialises renewals. redsync.Mutex updates its validity while
	// extending and must not be extended concurrently.
	gate chan struct{}

	// Closing the client interrupts gate waits. Release and lease loss only
	// cancel stopCtx, so the caller can still retry an unconfirmed release.
	clientCtx  context.Context
	stopCtx    context.Context
	stopCancel context.CancelFunc
	wdDone     chan struct{}
}

// Acquire blocks until the lock is obtained or ctx is done.
//
// Returns ErrNotAcquired if this Lock object still has an unfinished
// acquisition cycle (held, or another Acquire is in progress).
func (l *redisLock) Acquire(ctx context.Context) error {
	return l.acquire(ctx, max(1, l.opt.RetryCount))
}

// TryAcquire attempts to obtain the lock without blocking.
//
// It uses the same per-cycle mutex as Acquire with a single try, so it never
// changes the retry budget of later Acquire calls on this object.
func (l *redisLock) TryAcquire(ctx context.Context) error {
	return l.acquire(ctx, 1)
}

func (l *redisLock) acquire(ctx context.Context, tries int) error {
	if ctx == nil {
		ctx = context.Background()
	}
	// A finished context must not issue any command: with a warm pool the
	// write could otherwise succeed and hand out a lock nobody asked for.
	if l.client.ctx.Err() != nil {
		return checkedResult(ctx, ErrClientClosed)
	}
	if err := checkedResult(ctx, nil); err != nil {
		return err
	}
	if !l.beginCycle() {
		return ErrNotAcquired
	}
	defer l.endCycle()

	mu, err := l.newMutex(tries)
	if err != nil {
		return err
	}

	// The attempt runs separately so that Acquire can return at the caller's
	// deadline even while a SET NX is still waiting for Redis.
	// Stop redsync's retry timer on client shutdown as well.
	attemptCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	res := make(chan error, 1)
	go func() { res <- mu.LockContext(attemptCtx) }()

	select {
	case err := <-res:
		if cause := checkedResult(ctx, nil); cause != nil {
			discard(mu, nil)
			return cause
		}
		if err != nil {
			return l.acquireError(ctx, err)
		}
		if l.client.ctx.Err() != nil {
			discard(mu, nil)
			return checkedResult(ctx, ErrClientClosed)
		}
		l.adopt(mu)
		return nil
	case <-l.client.ctx.Done():
		discard(mu, res)
		return checkedResult(ctx, ErrClientClosed)
	case <-ctx.Done():
		discard(mu, res)
		return ctx.Err()
	}
}

// acquireError maps a failed attempt to the package's error contract:
// the caller's context error first, then real contention, then the backend
// failure with its error chain intact.
func (l *redisLock) acquireError(ctx context.Context, err error) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	if isContention(err) {
		return ErrNotAcquired
	}
	return fmt.Errorf("lock: acquire %q: %w", l.name, translateRedisError(err))
}

// newMutex creates the token-bound mutex of one acquisition cycle.
//
// The token is generated here and pinned with WithValue so that the key can
// be released by token even when the acquisition never reports success.
func (l *redisLock) newMutex(tries int) (redisMutex, error) {
	token, err := newToken()
	if err != nil {
		return nil, fmt.Errorf("lock: generate token for %q: %w", l.name, err)
	}
	opts := make([]redsync.Option, 0, len(l.rsOpts)+3)
	opts = append(opts, l.rsOpts...)
	opts = append(opts,
		redsync.WithTries(tries),
		redsync.WithValue(token),
		redsync.WithGenValueFunc(func() (string, error) { return token, nil }),
	)
	return l.client.rs.NewMutex(l.name, opts...), nil
}

func newToken() (string, error) {
	b := make([]byte, 16)
	if _, err := cryptorand.Read(b); err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(b), nil
}

// ─────────────────────────────────────────────────────────────────────────────
// Acquisition cycle
// ─────────────────────────────────────────────────────────────────────────────

// beginCycle reserves the object for one acquisition. It fails when the
// object already holds a lease or another acquisition is in flight.
func (l *redisLock) beginCycle() bool {
	l.stateMu.Lock()
	defer l.stateMu.Unlock()
	if l.lease != nil || l.acquiring {
		return false
	}
	l.acquiring = true
	return true
}

func (l *redisLock) endCycle() {
	l.stateMu.Lock()
	l.acquiring = false
	l.stateMu.Unlock()
}

// adopt installs mu as the current lease and starts its watchdog. It runs
// with acquiring set, so no other acquisition can observe a half-built lease.
func (l *redisLock) adopt(mu redisMutex) *lease {
	stopCtx, stopCancel := context.WithCancel(l.client.ctx)
	ls := &lease{
		mu:         mu,
		gate:       make(chan struct{}, 1),
		clientCtx:  l.client.ctx,
		stopCtx:    stopCtx,
		stopCancel: stopCancel,
	}
	l.stateMu.Lock()
	if l.opt.EnableWatchdog {
		ls.wdDone = make(chan struct{})
	}
	l.lease = ls
	l.stateMu.Unlock()

	if ls.wdDone != nil {
		go l.runWatchdog(ls)
	}
	return ls
}

// currentLease returns the lease a Renew or Release call belongs to.
func (l *redisLock) currentLease() *lease {
	l.stateMu.Lock()
	defer l.stateMu.Unlock()
	return l.lease
}

// finishCycle ends ls if it is still the current lease.
func (l *redisLock) finishCycle(ls *lease) {
	l.stateMu.Lock()
	if l.lease == ls {
		l.lease = nil
	}
	l.stateMu.Unlock()
}

// ─────────────────────────────────────────────────────────────────────────────
// Release / Renew
// ─────────────────────────────────────────────────────────────────────────────

func (l *redisLock) activeLease(ctx context.Context) (*lease, error) {
	if l.client.ctx.Err() != nil {
		return nil, checkedResult(ctx, ErrClientClosed)
	}
	ls := l.currentLease()
	if ls == nil {
		return nil, ErrLockExpired
	}
	return ls, nil
}

// Release cancels the renewal loop, then waits for the lease gate with the
// caller's deadline. On transport failure the caller may retry Release.
func (l *redisLock) Release(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	ls, err := l.activeLease(ctx)
	if err != nil {
		return err
	}
	ls.stopCancel()
	if err := ls.enter(ctx); err != nil {
		return err
	}
	defer ls.leave()
	ok, err := ls.mu.UnlockContext(ctx)
	var taken *redsync.ErrTaken
	if errors.Is(err, redsync.ErrLockAlreadyExpired) || errors.As(err, &taken) || (!ok && err == nil) {
		err = ErrLockExpired
	}
	if err == nil || errors.Is(err, ErrLockExpired) {
		// The reply is definitive. A racing cancellation must not turn a
		// completed cycle into an instruction to retry this release.
		l.finishCycle(ls)
		return err
	}
	return checkedResult(ctx, err)
}

func (ls *lease) enter(ctx context.Context) error {
	select {
	case ls.gate <- struct{}{}:
		if err := checkedResult(ctx, nil); err != nil {
			ls.leave()
			return err
		}
		if ls.clientCtx.Err() != nil {
			ls.leave()
			return checkedResult(ctx, ErrClientClosed)
		}
		return nil
	case <-ls.clientCtx.Done():
		return checkedResult(ctx, ErrClientClosed)
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (ls *lease) leave() { <-ls.gate }

func (l *redisLock) Renew(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	ls, err := l.activeLease(ctx)
	if err != nil {
		return err
	}
	err, _ = ls.renew(ctx)
	return err
}

func (ls *lease) renew(ctx context.Context) (error, bool) {
	if err := ls.enter(ctx); err != nil {
		return err, false
	}
	defer ls.leave()
	if ls.stopCtx.Err() != nil {
		if ls.clientCtx.Err() != nil {
			return checkedResult(ctx, ErrClientClosed), false
		}
		return ErrLockExpired, true
	}
	ok, err := ls.mu.ExtendContext(ctx)
	var taken *redsync.ErrTaken
	if errors.Is(err, redsync.ErrExtendFailed) || errors.Is(err, redsync.ErrLockAlreadyExpired) || errors.As(err, &taken) || (!ok && err == nil) {
		ls.stopCancel()
		return ErrLockExpired, true
	}
	if err != nil {
		if timed, ok := ls.mu.(interface{ Until() time.Time }); ok && !time.Now().Before(timed.Until()) {
			ls.stopCancel()
			return checkedResult(ctx, err), true
		}
	}
	return checkedResult(ctx, err), false
}

func (l *redisLock) Name() string { return l.name }

// Each watchdog captures a single lease. Client.Close and Release both
// cancel its context, including an in-flight extension.
func (l *redisLock) runWatchdog(ls *lease) {
	defer close(ls.wdDone)
	interval := watchdogInterval(l.opt.TTL)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ls.stopCtx.Done():
			return
		case <-ticker.C:
			ctx, cancel := context.WithTimeout(ls.stopCtx, interval)
			err, lost := ls.renew(ctx)
			cancel()
			if lost {
				logger.Warn(fmt.Sprintf("lock watchdog: lease lost: name=%s err=%v", l.name, err))
				return
			}
			if err != nil && ls.stopCtx.Err() == nil {
				logger.Warn(fmt.Sprintf("lock watchdog: renew failed: name=%s err=%v", l.name, err))
			}
		}
	}
}

func watchdogInterval(ttl time.Duration) time.Duration { return max(time.Millisecond, ttl/3) }

// Standalone Redis client (single-node, for development and demo use)
// ─────────────────────────────────────────────────────────────────────────────

// StandaloneRedisOption holds configuration for a single-node Redis client.
//
// Intended for local development and demo scenarios where a Redis Cluster is
// not available. For production use, prefer NewRedisClient with a Redis
// Cluster.
type StandaloneRedisOption struct {
	// Addr is the Redis server address, e.g. os.Getenv("REDIS_ADDR").
	Addr string

	// Username is the Redis ACL username. Leave empty to use password-only auth.
	Username string

	// Password is the Redis AUTH password. Leave empty when no password is set.
	Password string

	// PoolSize is the size of the connection pool. Default: 10.
	PoolSize int

	// DialTimeout is the connection establishment timeout. Default: 5s.
	DialTimeout time.Duration

	// ReadTimeout is the per-command read timeout. Default: 3s.
	ReadTimeout time.Duration

	// WriteTimeout is the per-command write timeout. Default: 3s.
	WriteTimeout time.Duration
}

// NewStandaloneRedisClient creates a Client backed by redsync + a single Redis
// node. A Ping is performed to validate connectivity before returning.
//
// Use this for local development and demos only. For production, use
// NewRedisClient which connects to a Redis Cluster.
func NewStandaloneRedisClient(opt StandaloneRedisOption) (Client, error) {
	redisOpt, err := newStandaloneOptions(opt)
	if err != nil {
		return nil, err
	}

	rdb := redis.NewClient(redisOpt)

	// Validate connectivity with a bounded timeout.
	checkCtx, cancel := context.WithTimeout(context.Background(), redisOpt.DialTimeout)
	defer cancel()
	if err := checkedResult(checkCtx, rdb.Ping(checkCtx).Err()); err != nil {
		_ = rdb.Close()
		return nil, fmt.Errorf("lock: redis unreachable: %w", err)
	}

	return newRedisClient(rdb), nil
}

func newStandaloneOptions(opt StandaloneRedisOption) (*redis.Options, error) {
	if opt.Addr == "" {
		return nil, fmt.Errorf("lock: StandaloneRedisOption.Addr must not be empty")
	}

	if opt.PoolSize == 0 {
		opt.PoolSize = 10
	}
	if opt.DialTimeout == 0 {
		opt.DialTimeout = 5 * time.Second
	}
	if opt.ReadTimeout == 0 {
		opt.ReadTimeout = 3 * time.Second
	}
	if opt.WriteTimeout == 0 {
		opt.WriteTimeout = 3 * time.Second
	}

	return &redis.Options{
		Addr:         opt.Addr,
		Username:     opt.Username,
		Password:     opt.Password,
		PoolSize:     opt.PoolSize,
		DialTimeout:  opt.DialTimeout,
		ReadTimeout:  opt.ReadTimeout,
		WriteTimeout: opt.WriteTimeout,
		// See newClusterOptions.
		ContextTimeoutEnabled: true,
	}, nil
}
