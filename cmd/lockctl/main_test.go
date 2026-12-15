// Package main tests for lockctl.
//
// Tests follow sagactl's pattern: render tests inject bytes.Buffer, inspect
// and SCAN tests drive a single-node miniredis instance (cluster protocol is
// not supported by miniredis), and app-level tests inject a fake redisClient
// via the open callback so flag parsing and dispatch can be exercised without
// Redis.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

// ─────────────────────────────────────────────────────────────────────────────
// Test doubles
// ─────────────────────────────────────────────────────────────────────────────

type nopCloser struct{}

func (nopCloser) Close() error { return nil }

// fakeClient is a hand-rolled redisClient for app-level dispatch tests. It
// does not implement SCAN topology; only the keys map is consulted, and
// ScanPrefix filters keys by the given prefix.
type fakeClient struct {
	getErr    error
	ttlErr    error
	keys      map[string]string
	ttls      map[string]time.Duration
	prefixErr error
	opens     int
}

func (f *fakeClient) Get(_ context.Context, key string) *redis.StringCmd {
	cmd := redis.NewStringCmd(ctxBg(), nil)
	if f.getErr != nil {
		cmd.SetErr(f.getErr)
		return cmd
	}
	v, ok := f.keys[key]
	if !ok {
		cmd.SetErr(redis.Nil)
		return cmd
	}
	cmd.SetVal(v)
	return cmd
}

func (f *fakeClient) TTL(_ context.Context, key string) *redis.DurationCmd {
	cmd := redis.NewDurationCmd(ctxBg(), 0, nil)
	if f.ttlErr != nil {
		cmd.SetErr(f.ttlErr)
		return cmd
	}
	ttl, ok := f.ttls[key]
	if !ok {
		cmd.SetVal(-1 * time.Second)
		return cmd
	}
	cmd.SetVal(ttl)
	return cmd
}

func (f *fakeClient) ScanPrefix(_ context.Context, prefix string, limit int) ([]string, error) {
	if f.prefixErr != nil {
		return nil, f.prefixErr
	}
	var keys []string
	for k := range f.keys {
		if strings.HasPrefix(k, prefix) {
			keys = append(keys, k)
		}
		if limit > 0 && len(keys) >= limit {
			break
		}
	}
	return keys, nil
}

func ctxBg() context.Context { return context.Background() }

// newFakeApp wires an app whose open returns the supplied fakeClient, counting
// how many times the opener is invoked (so tests can assert "did not open").
func newFakeApp(out, errOut io.Writer, fc *fakeClient, cfgValidator func(connConfig) error) *app {
	openCalls := 0
	a := &app{
		out: out,
		err: errOut,
		open: func(_ context.Context, cfg connConfig) (redisClient, io.Closer, error) {
			openCalls++
			if cfgValidator != nil {
				if err := cfgValidator(cfg); err != nil {
					return nil, nil, err
				}
			}
			fc.opens = openCalls
			return fc, nopCloser{}, nil
		},
		newContext: func() (context.Context, context.CancelFunc) {
			return context.WithCancel(context.Background())
		},
	}
	return a
}

// ─────────────────────────────────────────────────────────────────────────────
// render tests
// ─────────────────────────────────────────────────────────────────────────────

func TestRenderShow_Table(t *testing.T) {
	var buf bytes.Buffer
	status := lockStatus{
		Key:    "order:pay:ORD-1",
		Exists: true,
		Value:  "token-abc",
		TTL:    6800 * time.Millisecond,
	}
	if err := renderShow(&buf, status, "table"); err != nil {
		t.Fatalf("renderShow: %v", err)
	}

	out := buf.String()
	for _, want := range []string{
		"lock: order:pay:ORD-1",
		"exists: true",
		"value:  token-abc",
		"ttl:    6.8s",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
}

func TestRenderShow_JSON(t *testing.T) {
	var buf bytes.Buffer
	status := lockStatus{
		Key:      "k1",
		Exists:   true,
		Value:    "v1",
		TTL:      2 * time.Second,
		TTLHuman: "2s",
	}
	if err := renderShow(&buf, status, "json"); err != nil {
		t.Fatalf("renderShow: %v", err)
	}

	var got lockStatus
	if err := json.Unmarshal(buf.Bytes(), &got); err != nil {
		t.Fatalf("invalid JSON %q: %v", buf.String(), err)
	}
	if got.Key != "k1" || got.Value != "v1" || !got.Exists {
		t.Errorf("unexpected JSON: %+v", got)
	}
}

func TestRenderShow_NotFound(t *testing.T) {
	var buf bytes.Buffer
	status := lockStatus{Key: "missing", Exists: false}
	if err := renderShow(&buf, status, "table"); err != nil {
		t.Fatalf("renderShow: %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, "exists: false") {
		t.Errorf("expected exists: false in:\n%s", out)
	}
	if !strings.Contains(out, "value:  -") || !strings.Contains(out, "ttl:    -") {
		t.Errorf("expected placeholders for missing key in:\n%s", out)
	}
}

func TestRenderList_Table(t *testing.T) {
	var buf bytes.Buffer
	statuses := []lockStatus{
		{Key: "lk:a", Exists: true, Value: "va", TTL: 5 * time.Second},
		{Key: "lk:b", Exists: false},
	}
	if err := renderList(&buf, "lk:", 20, statuses, false, "table"); err != nil {
		t.Fatalf("renderList: %v", err)
	}
	out := buf.String()
	// tabwriter collapses tabs to spaces; assert on column content only.
	for _, want := range []string{
		"locks (prefix=lk:, limit=20):",
		"KEY", "EXISTS", "TTL",
		"lk:a", "true", "5s",
		"lk:b", "false", "-",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
}

func TestRenderList_JSON_EmptyArray(t *testing.T) {
	var buf bytes.Buffer
	if err := renderList(&buf, "lk:", 20, nil, false, "json"); err != nil {
		t.Fatalf("renderList: %v", err)
	}
	var got []lockStatus
	if err := json.Unmarshal(buf.Bytes(), &got); err != nil {
		t.Fatalf("invalid JSON %q: %v", buf.String(), err)
	}
	if len(got) != 0 {
		t.Errorf("expected empty array, got %d items", len(got))
	}
}

func TestRenderList_Empty(t *testing.T) {
	var buf bytes.Buffer
	if err := renderList(&buf, "lk:", 20, nil, false, "table"); err != nil {
		t.Fatalf("renderList: %v", err)
	}
	if !strings.Contains(buf.String(), "no locks found") {
		t.Errorf("expected 'no locks found', got:\n%s", buf.String())
	}
}

func TestRenderList_Truncated(t *testing.T) {
	var buf bytes.Buffer
	statuses := []lockStatus{{Key: "k1", Exists: true}}
	if err := renderList(&buf, "", 1, statuses, true, "table"); err != nil {
		t.Fatalf("renderList: %v", err)
	}
	if !strings.Contains(buf.String(), "output truncated to 1 results") {
		t.Errorf("expected truncation notice in:\n%s", buf.String())
	}
}

// ─────────────────────────────────────────────────────────────────────────────
// Inspect + standalone client tests backed by miniredis
// ─────────────────────────────────────────────────────────────────────────────

func startMiniredis(t *testing.T) (*miniredis.Miniredis, *standaloneClient) {
	t.Helper()
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	return mr, &standaloneClient{client: rdb}
}

func TestInspect_Found(t *testing.T) {
	mr, c := startMiniredis(t)
	mr.Set("lock:k1", "token-xyz")
	mr.SetTTL("lock:k1", 7*time.Second)

	status, err := Inspect(context.Background(), c, "lock:k1")
	if err != nil {
		t.Fatalf("Inspect: %v", err)
	}
	if !status.Exists || status.Value != "token-xyz" {
		t.Errorf("unexpected status: %+v", status)
	}
	if status.TTL <= 0 {
		t.Errorf("expected positive TTL, got %v", status.TTL)
	}
}

func TestInspect_NotFound(t *testing.T) {
	_, c := startMiniredis(t)
	status, err := Inspect(context.Background(), c, "nope")
	if err != nil {
		t.Fatalf("Inspect: %v", err)
	}
	if status.Exists {
		t.Errorf("expected Exists=false, got %+v", status)
	}
}

func TestStandaloneClient_GetTTL(t *testing.T) {
	mr, c := startMiniredis(t)
	mr.Set("foo", "bar")
	mr.SetTTL("foo", 3*time.Second)

	val, err := c.Get(context.Background(), "foo").Result()
	if err != nil || val != "bar" {
		t.Fatalf("Get = %q, err = %v", val, err)
	}
	ttl, err := c.TTL(context.Background(), "foo").Result()
	if err != nil || ttl <= 0 {
		t.Fatalf("TTL = %v, err = %v", ttl, err)
	}
}

// ─────────────────────────────────────────────────────────────────────────────
// scanNode + ScanPrefix tests
// ─────────────────────────────────────────────────────────────────────────────

func TestScanNode_Basic(t *testing.T) {
	mr, c := startMiniredis(t)
	for _, k := range []string{"pfx:a", "pfx:b", "pfx:c", "other:1"} {
		mr.Set(k, "v")
	}

	seen := map[string]struct{}{}
	keys, truncated, err := scanNode(context.Background(), c.client, "pfx:", 0, seen)
	if err != nil {
		t.Fatalf("scanNode: %v", err)
	}
	if truncated {
		t.Errorf("did not expect truncation")
	}
	if len(keys) != 3 {
		t.Errorf("expected 3 keys, got %d: %v", len(keys), keys)
	}
}

func TestScanNode_Limit(t *testing.T) {
	mr, c := startMiniredis(t)
	for i := 0; i < 10; i++ {
		mr.Set(fmt.Sprintf("pfx:%d", i), "v")
	}
	seen := map[string]struct{}{}
	keys, truncated, err := scanNode(context.Background(), c.client, "pfx:", 3, seen)
	if err != nil {
		t.Fatalf("scanNode: %v", err)
	}
	if !truncated {
		t.Errorf("expected truncation when limit reached")
	}
	if len(keys) != 3 {
		t.Errorf("expected 3 keys, got %d", len(keys))
	}
}

func TestScanNode_Empty(t *testing.T) {
	_, c := startMiniredis(t)
	keys, truncated, err := scanNode(context.Background(), c.client, "missing:", 0, map[string]struct{}{})
	if err != nil {
		t.Fatalf("scanNode: %v", err)
	}
	if truncated || len(keys) != 0 {
		t.Errorf("expected empty result, got %v / truncated=%v", keys, truncated)
	}
}

func TestStandaloneScanPrefix(t *testing.T) {
	mr, c := startMiniredis(t)
	for _, k := range []string{"lock:a", "lock:b", "ignore:c"} {
		mr.Set(k, "v")
	}
	keys, err := c.ScanPrefix(context.Background(), "lock:", 0)
	if err != nil {
		t.Fatalf("ScanPrefix: %v", err)
	}
	if len(keys) != 2 {
		t.Errorf("expected 2 keys, got %d: %v", len(keys), keys)
	}
}

func TestStandaloneScanPrefix_Limit(t *testing.T) {
	mr, c := startMiniredis(t)
	for i := 0; i < 20; i++ {
		mr.Set(fmt.Sprintf("lock:%d", i), "v")
	}
	keys, err := c.ScanPrefix(context.Background(), "lock:", 5)
	if err != nil {
		t.Fatalf("ScanPrefix: %v", err)
	}
	if len(keys) != 5 {
		t.Errorf("expected 5 keys, got %d", len(keys))
	}
}

// ─────────────────────────────────────────────────────────────────────────────
// App dispatch tests
// ─────────────────────────────────────────────────────────────────────────────

func TestAppRun_Show(t *testing.T) {
	var out bytes.Buffer
	fc := &fakeClient{
		keys: map[string]string{"lock:k1": "token"},
		ttls: map[string]time.Duration{"lock:k1": 5 * time.Second},
	}
	a := newFakeApp(&out, io.Discard, fc, func(cfg connConfig) error {
		if cfg.Addr != "localhost:6379" {
			return fmt.Errorf("unexpected addr %q", cfg.Addr)
		}
		return nil
	})

	if err := a.run([]string{"--addr", "localhost:6379", "show", "lock:k1"}); err != nil {
		t.Fatalf("run: %v", err)
	}
	if fc.opens != 1 {
		t.Errorf("expected opener to be called once, got %d", fc.opens)
	}
	if !strings.Contains(out.String(), "value:  token") {
		t.Errorf("expected value in output:\n%s", out.String())
	}
}

func TestAppRun_ShowJSON(t *testing.T) {
	var out bytes.Buffer
	fc := &fakeClient{
		keys: map[string]string{"lock:k1": "token"},
		ttls: map[string]time.Duration{"lock:k1": 5 * time.Second},
	}
	a := newFakeApp(&out, io.Discard, fc, nil)

	if err := a.run([]string{"--addr", "x", "show", "lock:k1", "--output", "json"}); err != nil {
		t.Fatalf("run: %v", err)
	}
	var got lockStatus
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatalf("invalid JSON %q: %v", out.String(), err)
	}
	if got.Key != "lock:k1" {
		t.Errorf("unexpected key %q", got.Key)
	}
}

func TestAppRun_List(t *testing.T) {
	var out bytes.Buffer
	fc := &fakeClient{
		keys: map[string]string{"lk:a": "1", "lk:b": "2", "other": "x"},
		ttls: map[string]time.Duration{"lk:a": time.Second, "lk:b": 2 * time.Second},
	}
	a := newFakeApp(&out, io.Discard, fc, nil)

	if err := a.run([]string{"--addr", "x", "list", "--prefix", "lk:"}); err != nil {
		t.Fatalf("run: %v", err)
	}
	s := out.String()
	if !strings.Contains(s, "lk:a") || !strings.Contains(s, "lk:b") {
		t.Errorf("expected both keys in:\n%s", s)
	}
	if strings.Contains(s, "other") {
		t.Errorf("prefix filter leaked; output:\n%s", s)
	}
}

func TestAppRun_ListLimit(t *testing.T) {
	var out bytes.Buffer
	keys := map[string]string{}
	ttls := map[string]time.Duration{}
	for i := 0; i < 10; i++ {
		k := fmt.Sprintf("lk:%d", i)
		keys[k] = "v"
		ttls[k] = time.Second
	}
	fc := &fakeClient{keys: keys, ttls: ttls}
	a := newFakeApp(&out, io.Discard, fc, nil)

	if err := a.run([]string{"--addr", "x", "list", "--prefix", "lk:", "--limit", "3"}); err != nil {
		t.Fatalf("run: %v", err)
	}
	if !strings.Contains(out.String(), "output truncated to 3 results") {
		t.Errorf("expected truncation notice:\n%s", out.String())
	}
}

func TestAppRun_BadArgs(t *testing.T) {
	var out bytes.Buffer
	fc := &fakeClient{}
	a := newFakeApp(&out, io.Discard, fc, nil)

	if err := a.run([]string{"--addr", "x", "show"}); err == nil {
		t.Errorf("expected error for missing key")
	}
	if fc.opens != 0 {
		t.Errorf("opener should not be called on arg error, got %d", fc.opens)
	}
}

func TestAppRun_UnknownSubcommand(t *testing.T) {
	var out bytes.Buffer
	fc := &fakeClient{}
	a := newFakeApp(&out, io.Discard, fc, nil)

	err := a.run([]string{"--addr", "x", "frobnicate"})
	if err == nil || !strings.Contains(err.Error(), "unknown subcommand") {
		t.Errorf("expected unknown-subcommand error, got %v", err)
	}
}

func TestAppRun_HelpDoesNotOpenRedis(t *testing.T) {
	var out, errOut bytes.Buffer
	fc := &fakeClient{}
	a := newFakeApp(&out, &errOut, fc, nil)

	if err := a.run([]string{"help"}); err != nil {
		t.Fatalf("run help: %v", err)
	}
	if fc.opens != 0 {
		t.Errorf("help must not open redis, got %d opens", fc.opens)
	}
	if !strings.Contains(errOut.String(), "usage:") {
		t.Errorf("expected usage in stderr:\n%s", errOut.String())
	}
}

func TestAppRun_MissingAddr(t *testing.T) {
	var out bytes.Buffer
	fc := &fakeClient{}
	a := newFakeApp(&out, io.Discard, fc, nil)

	// t.Setenv would affect REDIS_ADDR; clear to make test deterministic
	t.Setenv("REDIS_ADDR", "")
	t.Setenv("REDIS_ADDRS", "")

	err := a.run([]string{"show", "k"})
	if err == nil || !strings.Contains(err.Error(), "required") {
		t.Errorf("expected required-addr error, got %v", err)
	}
}

func TestAppRun_ClusterMode(t *testing.T) {
	var out bytes.Buffer
	fc := &fakeClient{
		keys: map[string]string{"lock:k": "v"},
		ttls: map[string]time.Duration{"lock:k": 2 * time.Second},
	}
	var seenCfg connConfig
	a := &app{
		out: &out,
		err: io.Discard,
		open: func(_ context.Context, cfg connConfig) (redisClient, io.Closer, error) {
			seenCfg = cfg
			return fc, nopCloser{}, nil
		},
		newContext: func() (context.Context, context.CancelFunc) {
			return context.WithCancel(context.Background())
		},
	}

	if err := a.run([]string{"--mode", "cluster", "--addrs", "a,b,c", "show", "lock:k"}); err != nil {
		t.Fatalf("run: %v", err)
	}
	if seenCfg.Mode != "cluster" {
		t.Errorf("mode = %q", seenCfg.Mode)
	}
	if len(seenCfg.Addrs) != 3 || seenCfg.Addrs[0] != "a" {
		t.Errorf("addrs = %v", seenCfg.Addrs)
	}
}

func TestAppRun_EnvFallback(t *testing.T) {
	t.Setenv("REDIS_ADDR", "env-host:6379")
	t.Setenv("REDIS_PASSWORD", "secret")

	var out bytes.Buffer
	fc := &fakeClient{keys: map[string]string{"k": "v"}, ttls: map[string]time.Duration{"k": time.Second}}
	var seenCfg connConfig
	a := &app{
		out: &out,
		err: io.Discard,
		open: func(_ context.Context, cfg connConfig) (redisClient, io.Closer, error) {
			seenCfg = cfg
			return fc, nopCloser{}, nil
		},
		newContext: func() (context.Context, context.CancelFunc) {
			return context.WithCancel(context.Background())
		},
	}

	if err := a.run([]string{"show", "k"}); err != nil {
		t.Fatalf("run: %v", err)
	}
	if seenCfg.Addr != "env-host:6379" {
		t.Errorf("addr from env = %q", seenCfg.Addr)
	}
	if seenCfg.Password != "secret" {
		t.Errorf("password from env = %q", seenCfg.Password)
	}
}

// ─────────────────────────────────────────────────────────────────────────────
// Watch tests
// ─────────────────────────────────────────────────────────────────────────────

func TestAppRun_Watch_CancelExits(t *testing.T) {
	var out bytes.Buffer
	fc := &fakeClient{keys: map[string]string{"k": "v"}, ttls: map[string]time.Duration{"k": time.Second}}

	ctx, cancel := context.WithCancel(context.Background())
	a := &app{
		out: &out,
		err: io.Discard,
		open: func(_ context.Context, _ connConfig) (redisClient, io.Closer, error) {
			return fc, nopCloser{}, nil
		},
		newContext: func() (context.Context, context.CancelFunc) {
			return ctx, cancel
		},
	}

	// Cancel after the first refresh starts; execWatch should exit cleanly.
	go func() {
		time.Sleep(50 * time.Millisecond)
		cancel()
	}()

	done := make(chan error, 1)
	go func() {
		done <- a.run([]string{"--addr", "x", "watch", "k", "--interval", "10ms"})
	}()

	select {
	case err := <-done:
		if err != nil {
			t.Errorf("watch returned error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("watch did not exit after context cancel")
	}
}

func TestExecWatch_AbortsAfterRepeatedErrors(t *testing.T) {
	var out, errOut bytes.Buffer
	fc := &fakeClient{prefixErr: errors.New("scan boom")}

	a := &app{
		out: &out,
		err: &errOut,
		open: func(_ context.Context, _ connConfig) (redisClient, io.Closer, error) {
			return fc, nopCloser{}, nil
		},
		newContext: func() (context.Context, context.CancelFunc) {
			return context.WithCancel(context.Background())
		},
	}

	err := a.run([]string{"--addr", "x", "watch", "--prefix", "lk:", "--interval", "5ms"})
	if err == nil {
		t.Fatalf("expected error after repeated failures")
	}
	if !strings.Contains(err.Error(), "consecutive") {
		t.Errorf("unexpected error: %v", err)
	}
}

// ─────────────────────────────────────────────────────────────────────────────
// Output-validation tests
// ─────────────────────────────────────────────────────────────────────────────

func TestValidateOutput(t *testing.T) {
	for _, ok := range []string{"table", "json"} {
		if err := validateOutput(ok); err != nil {
			t.Errorf("validateOutput(%q) = %v", ok, err)
		}
	}
	if err := validateOutput("yaml"); err == nil {
		t.Errorf("validateOutput(yaml) should fail")
	}
}

func TestSplitCSV(t *testing.T) {
	cases := []struct {
		in   string
		want []string
	}{
		{"", nil},
		{"a", []string{"a"}},
		{"a,b,c", []string{"a", "b", "c"}},
		{" a , b ,", []string{"a", "b"}},
	}
	for _, c := range cases {
		got := splitCSV(c.in)
		if len(got) != len(c.want) {
			t.Errorf("splitCSV(%q) = %v, want %v", c.in, got, c.want)
			continue
		}
		for i := range got {
			if got[i] != c.want[i] {
				t.Errorf("splitCSV(%q)[%d] = %q, want %q", c.in, i, got[i], c.want[i])
			}
		}
	}
}

func TestConnConfig_Validate(t *testing.T) {
	if err := (connConfig{Mode: "standalone"}).validate(); err == nil {
		t.Errorf("standalone without addr should fail")
	}
	if err := (connConfig{Mode: "standalone", Addr: "x"}).validate(); err != nil {
		t.Errorf("standalone with addr: %v", err)
	}
	if err := (connConfig{Mode: "cluster"}).validate(); err == nil {
		t.Errorf("cluster without addrs should fail")
	}
	if err := (connConfig{Mode: "cluster", Addrs: []string{"a"}}).validate(); err != nil {
		t.Errorf("cluster with addrs: %v", err)
	}
	if err := (connConfig{Mode: "weird"}).validate(); err == nil {
		t.Errorf("unknown mode should fail")
	}
}

// Make sure flag.ErrHelp surfaces as nil via run.
func TestAppRun_HelpFlag(t *testing.T) {
	var out, errOut bytes.Buffer
	fc := &fakeClient{}
	a := newFakeApp(&out, &errOut, fc, nil)
	if err := a.run([]string{"-h"}); err != nil {
		t.Errorf("help flag should not return error, got %v", err)
	}
	if fc.opens != 0 {
		t.Errorf("help flag should not open redis, got %d opens", fc.opens)
	}
}

var _ = flag.ContinueOnError // keep flag import even if unused
