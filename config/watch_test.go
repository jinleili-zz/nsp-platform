// Copyright 2026 NSP Authors. All rights reserved.
// Use of this source code is governed by a MIT-style
// license that can be found in the LICENSE file.

package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fsnotify/fsnotify"
)

// Config contents shared by the watch tests. Both decode into AppConfig.
const (
	initialConfig = "server:\n  port: 8080\ndebug: false\n"
	updatedConfig = "server:\n  port: 9000\ndebug: true\n"
)

// Stack frames that identify the goroutines owned by an open loader.
const (
	// The watch loop, the hot reload and the callback dispatch.
	loaderFrame = "config.(*viperLoader)."
	// fsnotify's reader goroutine.
	fsnotifyFrame = "github.com/fsnotify/fsnotify."
)

// Test_Close_ReleasesWatcher is the regression test for the descriptor leak
// behind C01. Close used to do nothing but suppress callbacks: viper's watcher
// stayed alive with its inotify descriptor, so every Loader created with
// Watch=true and loaded once leaked a descriptor for the lifetime of the
// process.
//
// The config file is deliberately left in place for the whole test. Removing it
// made the old watcher exit on its own, which hid the leak.
func Test_Close_ReleasesWatcher(t *testing.T) {
	file := createTempConfigFile(t, "config.yaml", initialConfig)
	before := countInotifyFDs(t)

	// Several loaders on the same file, all open at once. Each one adds exactly
	// one descriptor, which proves that a watcher is really installed for it.
	const rounds = 3
	loaders := make([]Loader, 0, rounds)
	for i := 1; i <= rounds; i++ {
		loader, err := New(Option{ConfigFile: file, Watch: true})
		if err != nil {
			t.Fatalf("New() error = %v", err)
		}
		var cfg AppConfig
		if err := loader.Load(&cfg); err != nil {
			t.Fatalf("Load() error = %v", err)
		}
		loaders = append(loaders, loader)
		assertInotifyDelta(t, before, i)
	}

	// Closed one by one: each Close releases exactly its own descriptor, right
	// away and without the file being removed.
	for i, loader := range loaders {
		loader.Close()
		assertInotifyDelta(t, before, rounds-1-i)
	}

	if _, err := os.Stat(file); err != nil {
		t.Fatalf("config file must still exist: %v", err)
	}
}

// Test_Load_WatchFalse_HoldsNoDescriptor makes sure the opposite direction
// holds as well: with hot reloading disabled nothing is ever allocated to watch
// the file.
func Test_Load_WatchFalse_HoldsNoDescriptor(t *testing.T) {
	file := createTempConfigFile(t, "config.yaml", initialConfig)
	before := countInotifyFDs(t)

	loader, err := New(Option{ConfigFile: file})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	var cfg AppConfig
	if err := loader.Load(&cfg); err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	assertInotifyDelta(t, before, 0)

	loader.Close()
	assertInotifyDelta(t, before, 0)
}

// Test_Close_JoinsWatchGoroutines covers the other half of the C01 leak: the
// watch goroutines used to outlive Close as well. Close now returns only once
// the loader's watch loop and fsnotify's reader goroutine are gone.
func Test_Close_JoinsWatchGoroutines(t *testing.T) {
	file := createTempConfigFile(t, "config.yaml", initialConfig)

	loopBase := goroutinesWith("config.(*viperLoader).watchLoop")
	loaderBase := goroutinesWith(loaderFrame)
	fsnotifyBase := goroutinesWith(fsnotifyFrame)

	const rounds = 3
	for i := 1; i <= rounds; i++ {
		loader := newWatchedLoader(t, file)

		// While it is open the loader owns one watch loop, and fsnotify runs at
		// least one goroutine for it. Both are polled rather than checked once:
		// a goroutine shows up in a dump with its frames only once it blocks.
		waitFor(t, 3*time.Second, "watch goroutines to show up", func() bool {
			return goroutinesWith("config.(*viperLoader).watchLoop") == loopBase+1 &&
				goroutinesWith(fsnotifyFrame) > fsnotifyBase
		})

		// Run a hot reload first, so that a debounce timer has fired on this loader.
		ports := recordChanges(t, loader)
		writeConfig(t, file, updatedConfig)
		if port := nextChange(t, ports); port != 9000 {
			t.Fatalf("round %d: callback observed server.port = %d, want 9000", i, port)
		}

		loader.Close()

		// A goroutine disappears from a dump a little after its last statement,
		// hence a short poll instead of a single check.
		waitFor(t, 3*time.Second, "loader goroutines to exit after Close", func() bool {
			return goroutinesWith(loaderFrame) == loaderBase && goroutinesWith(fsnotifyFrame) == fsnotifyBase
		})
	}
}

// Test_Close_CancelsPendingDebounce checks that Close stops a debounce timer
// that has been armed but has not fired yet.
func Test_Close_CancelsPendingDebounce(t *testing.T) {
	file := createTempConfigFile(t, "config.yaml", initialConfig)
	// A wide window, so that Close certainly lands inside it.
	const delay = 500 * time.Millisecond
	loader := newLoader(t, Option{ConfigFile: file, Watch: true}, delay)

	ports := recordChanges(t, loader)
	writeConfig(t, file, updatedConfig)

	// The write has been seen and the timer is armed: the callback is now pending.
	waitFor(t, 3*time.Second, "debounce timer to be armed", func() bool {
		loader.mu.Lock()
		defer loader.mu.Unlock()
		return loader.debounceTimer != nil
	})

	loader.Close()

	loader.mu.Lock()
	pending := loader.debounceTimer
	loader.mu.Unlock()
	if pending != nil {
		t.Error("Close must drop the pending debounce timer")
	}

	// Well after the moment the timer was armed for: the callback must never run.
	assertNoChange(t, ports, 2*delay)
}

// Test_Close_InsideCallback covers calling Close from an OnChange callback.
// Close waits for the watch goroutine to release the descriptor, so it would
// deadlock if that goroutine ever waited for a callback to return.
func Test_Close_InsideCallback(t *testing.T) {
	file := createTempConfigFile(t, "config.yaml", initialConfig)
	before := countInotifyFDs(t)
	loader := loadWithoutCleanup(t, Option{ConfigFile: file, Watch: true}, defaultDebounceDelay)

	closed := make(chan int, 1)
	loader.OnChange(func(apply func(any) error) {
		// apply takes the same lock as Close; both must work from a callback.
		var cfg AppConfig
		if err := apply(&cfg); err != nil {
			t.Errorf("apply in callback error = %v", err)
		}
		loader.Close()
		closed <- cfg.Server.Port
	})

	writeConfig(t, file, updatedConfig)
	select {
	case port := <-closed:
		if port != 9000 {
			t.Errorf("callback observed server.port = %d, want 9000", port)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Close() called inside an OnChange callback did not return")
	}

	// The file is no longer watched.
	writeConfig(t, file, initialConfig)
	select {
	case <-closed:
		t.Fatal("callback dispatched after Close()")
	case <-time.After(300 * time.Millisecond):
	}

	// Close returned, so the descriptor has already been released.
	assertInotifyDelta(t, before, 0)

	// Closing again is a no-op.
	loader.Close()
	assertInotifyDelta(t, before, 0)
}

// Test_Close_InsideCallback_SkipsRemainingCallbacks checks the callback
// semantics around Close: once Close has been called, a callback that has not
// started yet is not started, even for the change that is being dispatched.
func Test_Close_InsideCallback_SkipsRemainingCallbacks(t *testing.T) {
	file := createTempConfigFile(t, "config.yaml", initialConfig)
	loader := loadWithoutCleanup(t, Option{ConfigFile: file, Watch: true}, defaultDebounceDelay)

	first := make(chan struct{}, 1)
	second := make(chan struct{}, 1)
	loader.OnChange(func(apply func(any) error) {
		loader.Close()
		first <- struct{}{}
	})
	loader.OnChange(func(apply func(any) error) {
		second <- struct{}{}
	})

	writeConfig(t, file, updatedConfig)
	select {
	case <-first:
	case <-time.After(3 * time.Second):
		t.Fatal("Close() called inside an OnChange callback did not return")
	}

	// The second callback belongs to the same change, but had not started when
	// Close was called.
	select {
	case <-second:
		t.Fatal("callback started after Close() was called")
	case <-time.After(300 * time.Millisecond):
	}

	// Nor is it started for later changes.
	writeConfig(t, file, initialConfig)
	select {
	case <-second:
		t.Fatal("callback started after Close()")
	case <-time.After(300 * time.Millisecond):
	}
}

// Test_Close_Concurrent calls Close from several goroutines at once. Every
// caller must return, and only after the descriptor has been released.
func Test_Close_Concurrent(t *testing.T) {
	file := createTempConfigFile(t, "config.yaml", initialConfig)
	before := countInotifyFDs(t)
	loader := newWatchedLoader(t, file)

	const callers = 8
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			loader.Close()
		}()
	}

	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()

	close(start)
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("Close() did not return from all callers")
	}
	assertInotifyDelta(t, before, 0)
}

// Test_Close_BeforeLoad checks a loader that is closed before its first Load.
// The load itself still works, but it must not start a watcher that nobody
// could stop any more.
func Test_Close_BeforeLoad(t *testing.T) {
	file := createTempConfigFile(t, "config.yaml", initialConfig)
	before := countInotifyFDs(t)

	loader, err := New(Option{ConfigFile: file, Watch: true})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	loader.Close()

	var cfg AppConfig
	if err := loader.Load(&cfg); err != nil {
		t.Fatalf("Load() after Close error = %v", err)
	}
	if cfg.Server.Port != 8080 {
		t.Errorf("Server.Port = %d, want 8080", cfg.Server.Port)
	}

	ports := recordChanges(t, loader)
	writeConfig(t, file, updatedConfig)
	assertNoChange(t, ports, 300*time.Millisecond)

	assertInotifyDelta(t, before, 0)
}

// Test_Load_WatchStartFailure checks what happens when hot reloading is
// requested but the watcher cannot be started. Load reports the failure
// instead of silently leaving the file unwatched, leaks nothing, and the next
// Load tries again.
func Test_Load_WatchStartFailure(t *testing.T) {
	errNoWatcher := errors.New("inotify instances exhausted")

	tests := []struct {
		name       string
		newWatcher func() (*fsnotify.Watcher, error)
		want       error
	}{
		{
			name: "watcher cannot be created",
			newWatcher: func() (*fsnotify.Watcher, error) {
				return nil, errNoWatcher
			},
			want: errNoWatcher,
		},
		{
			name: "directory cannot be watched",
			newWatcher: func() (*fsnotify.Watcher, error) {
				w, err := fsnotify.NewWatcher()
				if err != nil {
					return nil, err
				}
				// Every Add on a closed watcher fails with fsnotify.ErrClosed.
				_ = w.Close()
				return w, nil
			},
			want: fsnotify.ErrClosed,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			file := createTempConfigFile(t, "config.yaml", initialConfig)
			before := countInotifyFDs(t)

			loader, err := newViperLoader(Option{ConfigFile: file, Watch: true})
			if err != nil {
				t.Fatalf("newViperLoader() error = %v", err)
			}
			t.Cleanup(loader.Close)
			loader.newWatcher = tc.newWatcher

			var cfg AppConfig
			if err := loader.Load(&cfg); !errors.Is(err, tc.want) {
				t.Fatalf("Load() error = %v, want %v", err, tc.want)
			}
			// The failed attempt must not leave a descriptor behind.
			assertInotifyDelta(t, before, 0)

			// Once a watcher can be created, the next Load starts watching.
			loader.newWatcher = fsnotify.NewWatcher
			if err := loader.Load(&cfg); err != nil {
				t.Fatalf("second Load() error = %v", err)
			}
			assertInotifyDelta(t, before, 1)

			ports := recordChanges(t, loader)
			writeConfig(t, file, updatedConfig)
			if port := nextChange(t, ports); port != 9000 {
				t.Errorf("callback observed server.port = %d, want 9000", port)
			}
		})
	}
}

// Test_OnChange_Debounce checks that a burst of file events results in a
// single callback invocation, run after a quiet window.
func Test_OnChange_Debounce(t *testing.T) {
	file := createTempConfigFile(t, "config.yaml", initialConfig)
	// A wide window keeps the burst well inside it even on a slow machine.
	const delay = 300 * time.Millisecond
	loader := newLoader(t, Option{ConfigFile: file, Watch: true}, delay)
	ports := recordChanges(t, loader)

	// Each in-place write yields several events on its own.
	const writes = 10
	for i := 1; i <= writes; i++ {
		writeConfig(t, file, fmt.Sprintf("server:\n  port: %d\n", 8000+i))
	}

	// Trailing debounce: nothing runs before the window has elapsed since the
	// last event.
	assertNoChange(t, ports, delay/2)

	// The whole burst collapses into one callback, which sees the final content.
	if port := nextChange(t, ports); port != 8000+writes {
		t.Errorf("callback observed server.port = %d, want %d", port, 8000+writes)
	}
	assertNoChange(t, ports, 2*delay)
}

// Test_OnChange_AtomicReplace covers saves that replace the file instead of
// writing it in place, as editors and deployment tools do.
func Test_OnChange_AtomicReplace(t *testing.T) {
	file := createTempConfigFile(t, "config.yaml", initialConfig)
	loader := newWatchedLoader(t, file)
	ports := recordChanges(t, loader)

	// Renaming a temporary file over the original replaces the inode, so this
	// is reported as a Create event for the watched directory.
	tmp := file + ".tmp"
	writeConfig(t, tmp, updatedConfig)
	if err := os.Rename(tmp, file); err != nil {
		t.Fatalf("rename over config file: %v", err)
	}
	if port := nextChange(t, ports); port != 9000 {
		t.Errorf("callback observed server.port = %d, want 9000", port)
	}

	// A temporary file that is never moved into place is not a change of the
	// configuration.
	writeConfig(t, tmp, initialConfig)
	assertNoChange(t, ports, 300*time.Millisecond)
}

// Test_OnChange_SymlinkSwap covers how Kubernetes rolls out ConfigMap and
// Secret volumes. The config file is never written; the symlink in front of it
// is switched to a new version directory. Such a swap must count as a change.
func Test_OnChange_SymlinkSwap(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("creating symbolic links needs a privilege that tests cannot rely on")
	}
	dir := t.TempDir()
	// The layout of a mounted volume: config.yaml points into ..data, which is
	// itself a symlink to the current version directory.
	dataLink := filepath.Join(dir, "..data")
	file := filepath.Join(dir, "config.yaml")
	writeConfig(t, filepath.Join(dir, "..v1", "config.yaml"), initialConfig)
	mustSymlink(t, filepath.Join(dir, "..v1"), dataLink)
	mustSymlink(t, filepath.Join("..data", "config.yaml"), file)

	loader := newWatchedLoader(t, file)
	ports := recordChanges(t, loader)

	// The rollout: fill a new version directory, point a temporary symlink at
	// it and rename that over ..data.
	writeConfig(t, filepath.Join(dir, "..v2", "config.yaml"), updatedConfig)
	tmpLink := filepath.Join(dir, "..data_tmp")
	mustSymlink(t, filepath.Join(dir, "..v2"), tmpLink)
	if err := os.Rename(tmpLink, dataLink); err != nil {
		t.Fatalf("rename over ..data: %v", err)
	}

	if port := nextChange(t, ports); port != 9000 {
		t.Errorf("callback observed server.port = %d, want 9000: the symlink swap must be picked up", port)
	}
	// The swap is a burst of directory events, but the real path of the config
	// file changes only once, so there is a single callback.
	assertNoChange(t, ports, 300*time.Millisecond)

	var cfg AppConfig
	if err := loader.Load(&cfg); err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if cfg.Server.Port != 9000 {
		t.Errorf("Server.Port = %d, want 9000", cfg.Server.Port)
	}
}

// Test_OnChange_ConfigPaths covers Option.ConfigName + Option.ConfigPaths: the
// watcher must be attached to the file viper actually resolved, and to nothing
// else.
func Test_OnChange_ConfigPaths(t *testing.T) {
	dir := t.TempDir()
	first := filepath.Join(dir, "first")
	second := filepath.Join(dir, "second")
	file := filepath.Join(second, "config.yaml")
	writeConfig(t, file, initialConfig)

	loader := newLoader(t, Option{
		ConfigName:  "config",
		ConfigPaths: []string{first, second},
		Watch:       true,
	}, defaultDebounceDelay)
	ports := recordChanges(t, loader)

	// The first search path is only consulted until a file is found. A file
	// appearing there later does not change the loaded configuration.
	writeConfig(t, filepath.Join(first, "config.yaml"), "server:\n  port: 7000\n")
	assertNoChange(t, ports, 300*time.Millisecond)

	// Other files in the watched directory are not the configuration.
	writeConfig(t, filepath.Join(second, "other.yaml"), "server:\n  port: 7000\n")
	writeConfig(t, filepath.Join(second, "config.json"), `{"server":{"port":7000}}`)
	assertNoChange(t, ports, 300*time.Millisecond)

	writeConfig(t, file, updatedConfig)
	if port := nextChange(t, ports); port != 9000 {
		t.Errorf("callback observed server.port = %d, want 9000", port)
	}
}

// Test_OnChange_ApplyIsStrict checks that hot reload keeps the strict decoding
// of Load: the apply function handed to a callback rejects unknown keys.
func Test_OnChange_ApplyIsStrict(t *testing.T) {
	file := createTempConfigFile(t, "config.yaml", initialConfig)
	loader := newWatchedLoader(t, file)

	errs := make(chan error, 1)
	loader.OnChange(func(apply func(any) error) {
		var cfg AppConfig
		errs <- apply(&cfg)
	})

	// A key that AppConfig does not declare.
	content := "server:\n  port: 9000\n  unknown_field: oops\ndebug: true\n"
	writeConfig(t, file, content)

	select {
	case err := <-errs:
		if err == nil {
			t.Fatal("apply in callback should reject unknown fields")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("OnChange callback was not triggered within 3 seconds")
	}

	// Load applies the same rule to the same content.
	var cfg AppConfig
	if err := loader.Load(&cfg); err == nil {
		t.Fatal("Load() should return error for unknown fields")
	}
}

// Test_Concurrent_LoadAndHotReload exercises the sharing of viper's state
// between Load (caller goroutine), the hot reload (watch goroutine) and apply
// (callback goroutine). Viper keeps its state in plain maps, so these are only
// safe together when serialised; the race detector reports otherwise.
func Test_Concurrent_LoadAndHotReload(t *testing.T) {
	file := createTempConfigFile(t, "config.yaml", initialConfig)
	loader := newLoader(t, Option{ConfigFile: file, Watch: true}, 10*time.Millisecond)

	var callbacks atomic.Int32
	onChange := func(apply func(any) error) {
		var cfg AppConfig
		// The file is rewritten in place, so a reload may catch it half-written.
		_ = apply(&cfg)
		callbacks.Add(1)
	}
	loader.OnChange(onChange)

	stop := make(chan struct{})
	var wg sync.WaitGroup

	// Explicit loads racing with the hot reloads.
	var loads atomic.Int32
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			var cfg AppConfig
			// A half-written file may fail to decode; that is not a loader error.
			_ = loader.Load(&cfg)
			loads.Add(1)
		}
	}()

	// Callbacks registered while callbacks are being dispatched.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 25; i++ {
			loader.OnChange(onChange)
			time.Sleep(2 * time.Millisecond)
		}
	}()

	// Drive the hot reloads, spaced wider than the debounce window so that
	// each change is dispatched.
	const changes = 25
	for i := 1; i <= changes; i++ {
		writeConfig(t, file, fmt.Sprintf("server:\n  port: %d\n", 8000+i))
		time.Sleep(20 * time.Millisecond)
	}
	close(stop)
	wg.Wait()

	if loads.Load() == 0 {
		t.Fatal("no Load ran concurrently with the hot reloads")
	}
	if got := callbacks.Load(); got == 0 {
		t.Fatal("no hot reload was dispatched while Load was running")
	}
}

// Test_Watch_ConfigFileRemoved pins the behaviour for a deleted config file,
// which is the same as with viper.WatchConfig: watching ends by itself, so the
// descriptor is released even before Close, and Close stays a no-op.
func Test_Watch_ConfigFileRemoved(t *testing.T) {
	file := createTempConfigFile(t, "config.yaml", initialConfig)
	before := countInotifyFDs(t)
	loader := newWatchedLoader(t, file)
	ports := recordChanges(t, loader)

	if err := os.Remove(file); err != nil {
		t.Fatalf("remove config file: %v", err)
	}

	waitFor(t, 3*time.Second, "watching to end after the config file was removed", func() bool {
		return countInotifyFDs(t) == before && goroutinesWith(loaderFrame) == 0
	})

	loader.Close()
	assertInotifyDelta(t, before, 0)
	assertNoChange(t, ports, 300*time.Millisecond)
}

// Test_OnChange_RelativeConfigFile covers a config file given as a bare file
// name, which resolves against the working directory.
func Test_OnChange_RelativeConfigFile(t *testing.T) {
	t.Chdir(t.TempDir())
	const file = "config.yaml"
	writeConfig(t, file, initialConfig)

	loader := newWatchedLoader(t, file)
	ports := recordChanges(t, loader)

	writeConfig(t, file, updatedConfig)
	if port := nextChange(t, ports); port != 9000 {
		t.Errorf("callback observed server.port = %d, want 9000", port)
	}
}

// loadWithoutCleanup creates a loader with the given debounce delay and
// performs its first Load, which starts the watcher when Watch is enabled.
// The caller is responsible for closing it.
func loadWithoutCleanup(t *testing.T, opt Option, debounceDelay time.Duration) *viperLoader {
	t.Helper()

	loader, err := newViperLoader(opt)
	if err != nil {
		t.Fatalf("newViperLoader() error = %v", err)
	}
	loader.debounceDelay = debounceDelay

	var cfg AppConfig
	if err := loader.Load(&cfg); err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	return loader
}

// newLoader is loadWithoutCleanup for loaders that are closed when the test
// ends. It is not meant for tests that call Close from inside a callback: a
// Close that deadlocks must fail the test instead of hanging in the cleanup.
func newLoader(t *testing.T, opt Option, debounceDelay time.Duration) *viperLoader {
	t.Helper()

	loader := loadWithoutCleanup(t, opt, debounceDelay)
	t.Cleanup(loader.Close)
	return loader
}

// newWatchedLoader creates a loader for file with hot reloading enabled and
// the default debounce delay.
func newWatchedLoader(t *testing.T, file string) *viperLoader {
	t.Helper()

	return newLoader(t, Option{ConfigFile: file, Watch: true}, defaultDebounceDelay)
}

// recordChanges registers a callback that applies the latest configuration and
// reports the server.port it observed on the returned channel.
func recordChanges(t *testing.T, loader Loader) <-chan int {
	t.Helper()

	ports := make(chan int, 16)
	loader.OnChange(func(apply func(any) error) {
		var cfg AppConfig
		if err := apply(&cfg); err != nil {
			t.Errorf("apply in callback error = %v", err)
			return
		}
		ports <- cfg.Server.Port
	})
	return ports
}

// nextChange waits for the next callback and returns the server.port it observed.
func nextChange(t *testing.T, ports <-chan int) int {
	t.Helper()

	select {
	case port := <-ports:
		return port
	case <-time.After(3 * time.Second):
		t.Fatal("OnChange callback was not triggered within 3 seconds")
		return 0
	}
}

// assertNoChange fails the test if a callback arrives within d.
func assertNoChange(t *testing.T, ports <-chan int, d time.Duration) {
	t.Helper()

	select {
	case port := <-ports:
		t.Fatalf("unexpected OnChange callback (server.port = %d)", port)
	case <-time.After(d):
	}
}

// writeConfig replaces the content of a config file, creating its directory if needed.
func writeConfig(t *testing.T, file, content string) {
	t.Helper()

	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		t.Fatalf("failed to create directory of %s: %v", file, err)
	}
	if err := os.WriteFile(file, []byte(content), 0o644); err != nil {
		t.Fatalf("failed to write %s: %v", file, err)
	}
}

// mustSymlink creates a symbolic link.
func mustSymlink(t *testing.T, target, link string) {
	t.Helper()

	if err := os.Symlink(target, link); err != nil {
		t.Fatalf("failed to create symlink %s: %v", link, err)
	}
}

// waitFor polls cond until it holds and fails the test if that takes longer than timeout.
func waitFor(t *testing.T, timeout time.Duration, what string, cond func() bool) {
	t.Helper()

	deadline := time.Now().Add(timeout)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// countInotifyFDs returns how many inotify descriptors the test process holds.
// The count is read from /proc, so the check only runs on Linux.
func countInotifyFDs(t *testing.T) int {
	t.Helper()

	entries, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Skipf("inotify descriptors cannot be counted without /proc: %v", err)
	}
	n := 0
	for _, entry := range entries {
		target, err := os.Readlink("/proc/self/fd/" + entry.Name())
		if err != nil {
			continue // descriptor closed while scanning
		}
		if strings.Contains(target, "inotify") {
			n++
		}
	}
	return n
}

// assertInotifyDelta checks that the number of inotify descriptors held by the
// process differs from baseline by want.
func assertInotifyDelta(t *testing.T, baseline, want int) {
	t.Helper()

	if got := countInotifyFDs(t) - baseline; got != want {
		t.Errorf("inotify descriptors held = %d, want %d (baseline %d)", baseline+got, baseline+want, baseline)
	}
}

// goroutinesWith returns how many goroutines have a stack frame containing frame.
func goroutinesWith(frame string) int {
	n := 0
	for _, stack := range strings.Split(goroutineStacks(), "\n\n") {
		if strings.Contains(stack, frame) {
			n++
		}
	}
	return n
}

// goroutineStacks returns a dump of all goroutine stacks.
func goroutineStacks() string {
	buf := make([]byte, 64<<10)
	for {
		n := runtime.Stack(buf, true)
		if n < len(buf) {
			return string(buf[:n])
		}
		buf = make([]byte, 2*len(buf))
	}
}
