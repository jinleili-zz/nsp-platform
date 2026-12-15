package config

import (
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"
)

func TestWatchSerializesBatches(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	write := func(contents string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(contents), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(`{"key":0}`)
	l, err := New(Option{ConfigFile: path, Watch: true})
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	var cfg struct{ Key int }
	if err := l.Load(&cfg); err != nil {
		t.Fatal(err)
	}
	events := make(chan int, 4)
	unblock := make(chan struct{})
	l.OnChange(func(apply func(any) error) {
		var snapshot struct{ Key int }
		if err := apply(&snapshot); err != nil {
			t.Error(err)
			return
		}
		events <- snapshot.Key
		if snapshot.Key == 1 {
			<-unblock
		}
	})
	write(`{"key":1}`)
	select {
	case v := <-events:
		if v != 1 {
			t.Fatalf("first callback read %d", v)
		}
	case <-time.After(2 * time.Second):
		close(unblock)
		t.Fatal("first callback did not start")
	}
	write(`{"key":2}`)
	select {
	case <-events:
		close(unblock)
		t.Fatal("callback batches overlapped")
	case <-time.After(200 * time.Millisecond):
		close(unblock)
	}
	select {
	case v := <-events:
		if v != 2 {
			t.Fatalf("second callback read %d", v)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("second callback did not start")
	}
}

func TestReloadSupersedesPendingBatch(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings.json")
	synctest.Test(t, func(t *testing.T) {
		// Drive the same reload path as fsnotify with a deterministic clock.
		l, err := newViperLoader(Option{ConfigFile: path})
		if err != nil {
			t.Fatal(err)
		}
		defer l.Close()
		events := make(chan int, 4)
		resume := make(chan struct{})
		l.OnChange(func(apply func(any) error) {
			var cfg struct{ Key int }
			if err := apply(&cfg); err != nil {
				t.Error(err)
				return
			}
			events <- cfg.Key
			if cfg.Key == 1 {
				<-resume
			}
		})
		load := func(contents string) {
			t.Helper()
			if err := os.WriteFile(path, []byte(contents), 0600); err != nil {
				t.Fatal(err)
			}
			l.reload()
		}
		load(`{"key":1}`)
		time.Sleep(l.debounceDelay)
		synctest.Wait()
		if len(events) != 1 || <-events != 1 {
			t.Fatal("first batch did not start")
		}
		load(`{"key":2}`)
		time.Sleep(l.debounceDelay)
		synctest.Wait()
		if !l.pending {
			t.Fatal("second batch did not queue")
		}
		load(`{"key":3}`)
		close(resume)
		synctest.Wait()
		if len(events) != 0 {
			t.Fatal("stale pending batch dispatched early")
		}
		time.Sleep(2 * l.debounceDelay)
		synctest.Wait()
		if len(events) != 1 || <-events != 3 {
			t.Fatal("expected one callback with the latest configuration")
		}
	})
}
