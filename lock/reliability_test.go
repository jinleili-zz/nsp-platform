package lock

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/alicebob/miniredis/v2/server"
	"github.com/go-redsync/redsync/v4"
	rsredis "github.com/go-redsync/redsync/v4/redis"
)

// A Redis expiry must not silently grant the same Lock handle to another
// caller. The previous caller still has a reference to Release.
func TestExpiredHandleCannotReleaseNewOwner(t *testing.T) {
	mr, c := getMiniRedis(t)
	h := c.New("same", WithTTL(600*time.Millisecond), WithWatchdog())
	if err := h.Acquire(t.Context()); err != nil {
		t.Fatal(err)
	}
	mr.FastForward(time.Second)
	waitWatchdog(t, h.(*redisLock).currentLease())
	if err := h.TryAcquire(t.Context()); !errors.Is(err, ErrNotAcquired) {
		t.Fatalf("overlap: %v", err)
	}
	next := c.New("same")
	if err := next.TryAcquire(t.Context()); err != nil {
		t.Fatal(err)
	}
	defer next.Release(t.Context())
	if err := h.Release(t.Context()); !errors.Is(err, ErrLockExpired) {
		t.Fatalf("old owner: %v", err)
	}
	if err := c.New("same").TryAcquire(t.Context()); !errors.Is(err, ErrNotAcquired) {
		t.Fatalf("late release removed successor: %v", err)
	}
}

func TestRedisDeadlines(t *testing.T) {
	for _, kind := range []string{"Acquire", "TryAcquire", "PING"} {
		t.Run(kind, func(t *testing.T) {
			mr := miniredis.RunT(t)
			mr.Server().SetPreHook(func(_ *server.Peer, cmd string, _ ...string) bool {
				if cmd == "SET" || (cmd == "PING" && kind == "PING") {
					time.Sleep(180 * time.Millisecond)
				}
				return false
			})
			start := time.Now()
			c, err := NewStandaloneRedisClient(StandaloneRedisOption{Addr: mr.Addr(), DialTimeout: 40 * time.Millisecond})
			if c != nil {
				defer c.Close()
			}
			if kind == "PING" {
				if err == nil || time.Since(start) > 150*time.Millisecond {
					t.Fatalf("PING returned %v after %v", err, time.Since(start))
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			l := c.New("timed", WithRetryCount(1), WithWatchdog(), WithTTL(time.Second))
			acquire := l.Acquire
			if kind == "TryAcquire" {
				acquire = l.TryAcquire
			}
			start = time.Now()
			ctx, cancel := context.WithTimeout(t.Context(), 40*time.Millisecond)
			defer cancel()
			err = acquire(ctx)
			if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > 150*time.Millisecond {
				t.Fatalf("lock returned %v after %v", err, time.Since(start))
			}
		})
	}
}

func TestAcquireKeepsRetryBudgetAfterTryAcquire(t *testing.T) {
	mr, c := getMiniRedis(t)
	l := c.New("x", WithRetryDelay(time.Millisecond*10), WithRetryCount(40))
	b := c.New("x")
	ctx := context.Background()
	if err := l.TryAcquire(ctx); err != nil {
		t.Fatal(err)
	}
	if err := l.Release(ctx); err != nil {
		t.Fatal(err)
	}
	if err := b.Acquire(ctx); err != nil {
		t.Fatal(err)
	}
	attempted := make(chan struct{}, 1)
	mr.Server().SetPreHook(func(_ *server.Peer, cmd string, _ ...string) bool {
		if cmd == "SET" {
			select {
			case attempted <- struct{}{}:
			default:
			}
		}
		return false
	})
	done := make(chan error, 1)
	go func() { done <- l.Acquire(ctx) }()
	select {
	case <-attempted:
	case <-time.After(time.Second):
		t.Fatal("no acquisition attempt")
	}
	if err := b.Release(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatalf("Acquire after TryAcquire returned %v despite retry budget", err)
	}
	if err := l.Release(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestRetryDelayBoundaries(t *testing.T) {
	_, c := getMiniRedis(t)
	if err := c.New("busy").Acquire(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, delay := range []time.Duration{-1, 0, time.Nanosecond} {
		l := c.New("busy", WithRetryCount(2), WithRetryDelay(delay))
		if err := l.Acquire(t.Context()); !errors.Is(err, ErrNotAcquired) {
			t.Fatalf("delay=%v: %v", delay, err)
		}
	}
}

func TestAcquirePreservesRedisFailure(t *testing.T) {
	mr, c := getMiniRedis(t)
	mr.SetError("ERR backend offline")
	l := c.New("backend", WithRetryCount(1))
	for _, call := range []func(context.Context) error{l.Acquire, l.TryAcquire} {
		if err := call(t.Context()); err == nil || errors.Is(err, ErrNotAcquired) || !strings.Contains(err.Error(), "backend offline") {
			t.Fatalf("expected original Redis failure, got %v", err)
		}
	}
}

func waitWatchdog(t *testing.T, ls *lease) {
	t.Helper()
	select {
	case <-ls.wdDone:
	case <-time.After(2 * time.Second):
		t.Fatal("watchdog still running")
	}
}

func TestConcurrentTryAndRenew(t *testing.T) {
	mr, c := getMiniRedis(t)
	l := c.New("concurrent", WithWatchdog(), WithTTL(600*time.Millisecond))
	start := make(chan struct{})
	var wg sync.WaitGroup
	results := make(chan error, 8)
	for range cap(results) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			results <- l.TryAcquire(t.Context())
		}()
	}
	close(start)
	wg.Wait()
	close(results)
	winners := 0
	for err := range results {
		if err == nil {
			winners++
		} else if !errors.Is(err, ErrNotAcquired) {
			t.Fatal(err)
		}
	}
	if winners != 1 {
		t.Fatalf("acquired %d leases on one handle", winners)
	}
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 5 {
				if err := l.Renew(t.Context()); err != nil {
					t.Error(err)
				}
			}
		}()
	}
	wg.Wait()
	mr.FastForward(400 * time.Millisecond)
	waitForTTL(t, mr, "concurrent", 550*time.Millisecond)
	ls := l.(*redisLock).currentLease()
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	waitWatchdog(t, ls)
	mr.FastForward(time.Second)
	if mr.Exists("concurrent") {
		t.Fatal("lease renewed after Close")
	}
}

type stalledExtension struct {
	fakeMutex
	entered chan struct{}
	unblock chan struct{}
}

func (m *stalledExtension) ExtendContext(context.Context) (bool, error) {
	close(m.entered)
	<-m.unblock
	return true, nil
}

func TestReleaseDeadlineDuringWatchdogRenewal(t *testing.T) {
	_, c := getMiniRedis(t)
	// The final TryAcquire uses a real Redis round trip with a per-attempt
	// budget of 5% of TTL. Keep that independent of the 25ms Release test.
	l := c.New("blocked", WithWatchdog(), WithTTL(1500*time.Millisecond)).(*redisLock)
	m := &stalledExtension{fakeMutex: fakeMutex{unlockOK: true}, entered: make(chan struct{}), unblock: make(chan struct{})}
	ls := l.adopt(m)
	select {
	case <-m.entered:
	case <-time.After(3 * time.Second):
		close(m.unblock)
		t.Fatal("watchdog didn't renew")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Millisecond)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- l.Release(ctx) }()
	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("Release: %v", err)
		}
	case <-time.After(time.Second):
		t.Error("Release deadlocked behind watchdog")
	}
	if err := l.TryAcquire(t.Context()); !errors.Is(err, ErrNotAcquired) {
		t.Errorf("replaced stalled lease: %v", err)
	}
	close(m.unblock)
	waitWatchdog(t, ls)
	if err := l.Release(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := l.TryAcquire(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := l.Release(t.Context()); err != nil {
		t.Fatal(err)
	}
}

// Simulate a SET acknowledged after cancellation. A token-specific unlock
// must follow even though the caller has already returned.
type latePool struct {
	set      chan string
	released chan string
}

type lateConn struct {
	rsredis.Conn
	ctx  context.Context
	pool *latePool
}

func (p *latePool) Get(ctx context.Context) (rsredis.Conn, error) {
	return &lateConn{ctx: ctx, pool: p}, nil
}
func (c *lateConn) SetNX(name, value string, ttl time.Duration) (bool, error) {
	c.pool.set <- value
	<-c.ctx.Done()
	return true, nil
}
func (c *lateConn) Close() error { return nil }
func (c *lateConn) Eval(_ *rsredis.Script, args ...interface{}) (interface{}, error) {
	if c.ctx.Err() == nil {
		c.pool.released <- args[1].(string)
	}
	return int64(1), nil
}

func TestLateSetCleanup(t *testing.T) {
	pool := &latePool{set: make(chan string, 1), released: make(chan string, 1)}
	client := &redisClient{rs: redsync.New(pool), ctx: t.Context()}
	l := client.New("late", WithWatchdog()).(*redisLock)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- l.TryAcquire(ctx) }()
	var token string
	select {
	case token = <-pool.set:
	case <-time.After(time.Second):
		t.Fatal("no SET")
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) || l.currentLease() != nil {
		t.Fatalf("late lease accepted: %v", err)
	}
	select {
	case got := <-pool.released:
		if token == "" || got != token {
			t.Fatal("incorrect cleanup token")
		}
	case <-time.After(time.Second):
		t.Fatal("no cleanup")
	}
}

func TestAcquireReportsFinalRetryOutcome(t *testing.T) {
	for _, finalBackendError := range []bool{true, false} {
		mr, c := getMiniRedis(t)
		if err := mr.Set("mixed", "other-owner"); err != nil {
			t.Fatal(err)
		}
		var attempts atomic.Int32
		mr.Server().SetPreHook(func(peer *server.Peer, cmd string, _ ...string) bool {
			if cmd == "SET" && (attempts.Add(1) == 2) == finalBackendError {
				peer.WriteError("ERR backend unavailable")
				return true
			}
			return false
		})
		err := c.New("mixed", WithRetryCount(2), WithRetryDelay(0)).Acquire(t.Context())
		if attempts.Load() != 2 || err == nil || errors.Is(err, ErrNotAcquired) == finalBackendError || strings.Contains(err.Error(), "backend unavailable") != finalBackendError {
			t.Fatalf("final backend failure=%v, attempts=%d, err=%v", finalBackendError, attempts.Load(), err)
		}
	}
}

type cancelOnUnlock struct {
	fakeMutex
	cancel context.CancelFunc
}

func (m *cancelOnUnlock) UnlockContext(ctx context.Context) (bool, error) {
	m.cancel()
	return m.fakeMutex.UnlockContext(ctx)
}

func TestReleaseResultDuringCancellation(t *testing.T) {
	_, c := getMiniRedis(t)
	for _, tc := range []struct {
		name        string
		ok          bool
		reply, want error
	}{
		{"confirmed", true, nil, nil},
		{"expired", false, redsync.ErrLockAlreadyExpired, ErrLockExpired},
		{"unconfirmed", false, errors.New("connection lost"), context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			l := c.New(tc.name).(*redisLock)
			m := &cancelOnUnlock{fakeMutex: fakeMutex{unlockOK: tc.ok, unlockErr: tc.reply}, cancel: cancel}
			ls := l.adopt(m)
			if err := l.Release(ctx); !errors.Is(err, tc.want) {
				t.Fatalf("got %v, want %v", err, tc.want)
			}
			if tc.want == context.Canceled {
				if l.currentLease() != ls {
					t.Fatal("lost unconfirmed lease")
				}
				m.unlockOK, m.unlockErr = true, nil
				if err := l.Release(t.Context()); err != nil {
					t.Fatal(err)
				}
			}
			if l.currentLease() != nil {
				t.Fatal("confirmed release retained the lease")
			}
		})
	}
}
