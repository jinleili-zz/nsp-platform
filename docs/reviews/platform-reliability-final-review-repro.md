# 平台可靠性独立评审复现用例

配合[独立评审报告](platform-reliability-final-review.md)使用。用例针对本次工作区，依赖分支上的测试辅助函数，不能直接在旧版 `main` 运行。用例只通过 Go overlay 注入，不会加入常规测试集。

在仓库根目录运行下方命令，提前通过环境变量 `TEST_DSN` 指定允许创建临时 schema 的测试 PostgreSQL。每个数据库用例使用独立 schema。HTTP 使用本机临时测试服务，Redis 使用 miniredis。用例会故意制造写入失败、锁等待和服务错误。在评审基线 `80846b5` 上命令应以非零状态结束。在修复版本上应通过，按测试名检查日志。

- `TestAuditEngine` 通过公开引擎入口复现两个 P1。其余 Saga 用例用更少的参与者验证原因和时序。
- `TestAuditCanceledReleaseLosesCycle` 中再次获取用于检查本地状态。已开始下一轮后禁止调用上一轮遗留的释放函数。
- `TestAuditDebounce` 将防抖窗口放大至 120ms，以便观察三个版本之间的时序。
- 锁等待和文件事件测试受环境调度影响。若日志仅显示等待超时或连接错误，应先排查测试前提。

```bash
python3 - <<'PY'
import json, os, pathlib, re, subprocess, tempfile

if not os.environ.get("TEST_DSN"):
    raise SystemExit("请先为隔离测试库配置 TEST_DSN")
root = pathlib.Path.cwd()
doc = (root / "docs/reviews/platform-reliability-final-review-repro.md").read_text()
cases = re.findall(r"^### `([^\n`]+_test\.go)`\n\n```go\n(.*?)^```$", doc, re.M | re.S)
assert len(cases) == 5
with tempfile.TemporaryDirectory() as tmp:
    mapping = {}
    for i, (name, code) in enumerate(cases):
        target = pathlib.Path(tmp, f"{i}_test.go")
        target.write_text(code)
        mapping[str(root / name)] = str(target)
    overlay = pathlib.Path(tmp, "overlay.json")
    overlay.write_text(json.dumps({"Replace": mapping}))
    result = subprocess.run([
        "go", "test", "-race", f"-overlay={overlay}", "-count=3", "-timeout=90s",
        "-v", "-run", "^TestAudit", "./saga", "./lock", "./taskqueue/asynqbroker", "./config",
    ])
    raise SystemExit(result.returncode)
PY
```

## 用例源代码

### `saga/final_audit_test.go`

```go
package saga

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestAuditLostUndo(t *testing.T) {
	s, tx, step := runtimeFixture(t, StepStatusPending)
	execTestSQL(t, s.db, "UPDATE saga_steps SET poll_max_times=1")
	n, m, k := 0, 0, 0
	e := newExecutorWithResponder(s, func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/create":
			n++
			return newJSONResponse(200, `{"code":0,"id":"ok"}`), nil
		case "/state":
			m++
			return nil, errors.New("connection lost")
		case "/undo":
			k++
			return newJSONResponse(200, `{"code":0}`), nil
		}
		panic("unexpected")
	})
	ctx := t.Context()
	st, _ := s.GetStep(ctx, step.ID)
	if err := e.ExecuteAsyncStep(ctx, tx, st, []*Step{st}); err != nil {
		t.Fatal(err)
	}
	p := NewPoller(s, e, nil)
	p.processPollTask(ctx, claimOne(t, s))
	cc := NewCoordinator(s, e, p, nil)
	cc.config.AsyncStepTimeout = 120 * time.Millisecond
	cc.driveTransaction(ctx, tx.ID)
	end, _ := s.GetTransaction(ctx, tx.ID)
	got, _ := s.GetStep(ctx, step.ID)
	t.Logf("create=%d poll=%d undo=%d status=%v step=%v last=%s confirmed=%v", n, m, k, end.Status, got.Status, end.LastError, got.ActionResponse)
	if k != 1 {
		t.Error("accepted action not compensated after transport timeout")
	}
}

func TestAuditLateSuccess(t *testing.T) {
	s, tx, _ := runtimeFixture(t, StepStatusSucceeded)
	execTestSQL(t, s.db, `UPDATE saga_transactions SET current_step=1, timeout_at=clock_timestamp()+interval '300 milliseconds';
 CREATE FUNCTION slow_success() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN PERFORM pg_sleep(0.55); RETURN NEW; END $$;
 CREATE TRIGGER slow_success BEFORE UPDATE OF status ON saga_transactions FOR EACH ROW WHEN (NEW.status='succeeded') EXECUTE FUNCTION slow_success()`)
	ctx := t.Context()
	e := newExecutorWithResponder(s, func(*http.Request) (*http.Response, error) {
		return newJSONResponse(200, `{"code":0}`), nil
	})
	c := NewCoordinator(s, e, nil, nil)
	c.driveTransaction(ctx, tx.ID)
	end, _ := s.GetTransaction(ctx, tx.ID)
	t.Logf("status=%s elapsedAfterDeadline=%s", end.Status, time.Since(*end.TimeoutAt))
	if end.Status == TxStatusSucceeded {
		t.Error("committed after deadline")
	}
}

func TestAuditPersistPermanentError(t *testing.T) {
	s, tx, step := runtimeFixture(t, StepStatusPending)
	execTestSQL(t, s.db, "UPDATE saga_steps SET step_type='sync',max_retry=1")
	calls := 0
	e := newExecutorWithResponder(s, func(r *http.Request) (*http.Response, error) {
		calls++
		return newJSONResponse(200, `{"code":0,"id":"abc","s":"\u0000"}`), nil
	})
	c := NewCoordinator(s, e, nil, nil)
	for range 3 {
		c.driveTransaction(t.Context(), tx.ID)
	}
	end, _ := s.GetTransaction(t.Context(), tx.ID)
	got, _ := s.GetStep(t.Context(), step.ID)
	t.Logf("POST=%d state=%s step=%s retries=%d last=%q", calls, end.Status, got.Status, got.RetryCount, end.LastError)
	if calls > 1 && end.Status == TxStatusRunning && got.RetryCount == 0 {
		t.Error("unbounded replay after unrepresentable response")
	}
}

func TestAuditExpiredLeaseAfterRowWait(t *testing.T) {
	s, tx, step := runtimeFixture(t, StepStatusRunning)
	ctx := t.Context()
	won, err := s.ClaimTransaction(ctx, tx.ID, "old", 250*time.Millisecond)
	if !won || err != nil {
		t.Fatal(err)
	}
	gate, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer gate.Rollback()
	if _, err = gate.Exec("SELECT id FROM saga_transactions FOR UPDATE"); err != nil {
		t.Fatal(err)
	}
	result := make(chan error, 1)
	go func() {
		result <- s.UpdateStepStatus(context.WithValue(ctx, driveKey{}, driveLease{tx.ID, "old"}), step.ID, StepStatusFailed, "expired write")
	}()
	waitRuntime(t, "blocked writer", func() bool {
		var wait bool
		err := gate.QueryRow("SELECT EXISTS(SELECT FROM pg_locks WHERE NOT granted AND pg_backend_pid()=ANY(pg_blocking_pids(pid)))").Scan(&wait)
		return err == nil && wait
	})
	time.Sleep(330 * time.Millisecond)
	gate.Commit()
	err = <-result
	got, _ := s.GetStep(ctx, step.ID)
	t.Logf("expired write=%v step=%v", err, got.Status)
	if err == nil {
		t.Error("stale write succeeded")
	}
}

func TestAuditLongPollOwner(t *testing.T) {
	s, _, _ := runtimeFixture(t, StepStatusPolling)
	_, err := s.AcquirePollTasks(t.Context(), strings.Repeat("p", 65), 1)
	if err != nil {
		t.Error(fmt.Errorf("long owner: %w", err))
	}
}

func TestAuditBlockedTerminalCAS(t *testing.T) {
	s, tx, _ := runtimeFixture(t, StepStatusSucceeded)
	ctx := t.Context()
	c := NewCoordinator(s, nil, nil, nil)
	deadline := time.Now().Add(280 * time.Millisecond)
	execTestSQL(t, s.db, "UPDATE saga_transactions SET current_step=1, timeout_at=$1", deadline)
	end, _ := s.GetTransaction(ctx, tx.ID)
	steps, _ := s.GetSteps(ctx, tx.ID)
	ok, err := s.ClaimTransaction(ctx, tx.ID, "old", time.Minute)
	if err != nil || !ok {
		t.Fatal(err)
	}
	gate, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer gate.Rollback()
	if _, err = gate.Exec("SELECT id FROM saga_transactions FOR UPDATE"); err != nil {
		t.Fatal(err)
	}
	done := make(chan bool, 1)
	go func() {
		done <- c.executeNextStep(context.WithValue(ctx, driveKey{}, driveLease{tx.ID, "old"}), end, steps)
	}()
	waitRuntime(t, "blocked CAS", func() bool {
		var wait bool
		err := gate.QueryRow("SELECT EXISTS(SELECT FROM pg_locks WHERE NOT granted AND pg_backend_pid()=ANY(pg_blocking_pids(pid)))").Scan(&wait)
		return err == nil && wait
	})
	time.Sleep(time.Until(deadline) + 160*time.Millisecond)
	gate.Commit()
	<-done
	end, _ = s.GetTransaction(ctx, tx.ID)
	t.Logf("state=%v deadline=%v finished=%v", end.Status, deadline, end.FinishedAt)
	if end.Status == TxStatusSucceeded {
		t.Error("late terminal CAS")
	}
}
```

### `lock/final_audit_test.go`

```go
package lock

import (
	"context"
	"testing"

	"github.com/alicebob/miniredis/v2/server"
)

func TestAuditCanceledReleaseLosesCycle(t *testing.T) {
	mr, c := getMiniRedis(t)
	l := c.New("held")
	for i := 0; i < 2; i++ {
		if err := l.Acquire(t.Context()); err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			if err := l.Release(t.Context()); err != nil {
				t.Fatal(err)
			}
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	mr.Server().SetPreHook(func(_ *server.Peer, cmd string, _ ...string) bool {
		if cmd == "EVALSHA" {
			cancel()
		}
		return false
	})
	err := l.Release(ctx)
	firstGone := !mr.Exists("held")
	err2 := l.TryAcquire(t.Context())
	err3 := l.Release(t.Context())
	t.Logf("release=%v oldGone=%v reacquire=%v retryRelease=%v finalExists=%v", err, firstGone, err2, err3, mr.Exists("held"))
	if err != nil && firstGone && err2 == nil {
		t.Error("release reported retryable outcome but dropped handle")
	}
}
```

### `config/final_audit_test.go`

```go
package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestAuditDebounce(t *testing.T) {
	f := filepath.Join(t.TempDir(), "test.yaml")
	write := func(v string) {
		if err := os.WriteFile(f, []byte("key: "+v+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("0")
	l, err := newViperLoader(Option{Watch: true, ConfigFile: f})
	if err != nil {
		t.Fatal(err)
	}
	l.debounceDelay = 120 * time.Millisecond
	defer l.Close()
	type C struct{ Key int }
	if err = l.Load(&C{}); err != nil {
		t.Fatal(err)
	}
	events := make(chan int, 10)
	release := make(chan struct{})
	l.OnChange(func(apply func(any) error) {
		var c C
		apply(&c)
		events <- c.Key
		if c.Key == 1 {
			<-release
		}
	})
	write("1")
	select {
	case <-events:
	case <-time.After(time.Second):
		t.Fatal("no callback")
	}
	write("2")
	waitFor(t, time.Second, "pending", func() bool { l.mu.Lock(); defer l.mu.Unlock(); return l.pending })
	write("3")
	waitFor(t, time.Second, "third ready", func() bool { l.mu.Lock(); defer l.mu.Unlock(); return l.debounceTimer != nil && l.v.GetInt("key") == 3 })
	close(release)
	time.Sleep(300 * time.Millisecond)
	t.Logf("queued callbacks=%d", len(events))
	if len(events) != 1 {
		t.Error("latest version dispatched more than once")
	}
	for len(events) > 0 {
		t.Log(<-events)
	}
}
```

### `taskqueue/asynqbroker/final_audit_test.go`

```go
package asynqbroker

import (
	"bytes"
	"context"
	"testing"
)

func TestAuditRawNull(t *testing.T) {
	raw := []byte(`{"_v":1,"_smpl":false,"payload":null,"result":"important"}`)
	msg := wrapWithTrace(context.Background(), raw, nil, nil)
	payload, _, _, _ := unwrapEnvelope(msg)
	t.Logf("raw=%s decoded=%s", raw, payload)
	if !bytes.Equal(payload, raw) {
		t.Error("lost raw data")
	}
}
```

### `saga/final_engine_test.go`

```go
package saga

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestAuditEngine(t *testing.T) {
	for _, kind := range []StepType{StepTypeAsync, StepTypeSync} {
		t.Run(string(kind), func(t *testing.T) {
			var create, poll, undo atomic.Int32
			svc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/create":
					create.Add(1)
					if kind == StepTypeSync {
						fmt.Fprint(w, `{"code":0,"id":"abc","s":"\u0000"}`)
						return
					}
					fmt.Fprint(w, `{"code":0,"id":"abc"}`)
				case "/state":
					poll.Add(1)
					http.Error(w, "unavailable", http.StatusServiceUnavailable)
				case "/undo":
					undo.Add(1)
					fmt.Fprint(w, `{"code":0}`)
				default:
					http.NotFound(w, r)
				}
			}))
			defer svc.Close()
			e := newTestEngine(t, "audit")
			ctx := t.Context()
			if err := e.Start(ctx); err != nil {
				t.Fatal(err)
			}
			defer e.Stop()
			def, err := NewSaga("audit").AddStep(Step{
				Name: "create", Type: kind, MaxRetry: 1,
				ActionURL: svc.URL + "/create", ActionMethod: "POST",
				PollURL: svc.URL + "/state", PollSuccessPath: "$.status", PollSuccessValue: "done", PollIntervalSec: 1, PollMaxTimes: 1,
				CompensateURL: svc.URL + "/undo", CompensateMethod: "POST",
			}).Build()
			if err != nil {
				t.Fatal(err)
			}
			id, err := e.Submit(ctx, def)
			if err != nil {
				t.Fatal(err)
			}
			until := time.Now().Add(5 * time.Second)
			var st *TransactionStatus
			for {
				st, err = e.Query(ctx, id)
				if err != nil || st == nil {
					t.Fatalf("query: %v", err)
				}
				if st.Status == "failed" || st.Status == "succeeded" || create.Load() >= 3 || time.Now().After(until) {
					break
				}
				time.Sleep(50 * time.Millisecond)
			}
			t.Logf("engine %v create=%d poll=%d undo=%d status=%s last=%q", kind, create.Load(), poll.Load(), undo.Load(), st.Status, st.LastError)
			if kind == StepTypeAsync && (st.Status != "failed" || undo.Load() != 1 || poll.Load() != 1) {
				t.Error("expected one compensation after inconclusive final poll")
			}
			if kind == StepTypeSync && create.Load() >= 3 && st.Status == "running" {
				t.Error("replayed an accepted action on successive scans")
			}
		})
	}
}
```
