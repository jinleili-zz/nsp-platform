// Copyright 2026 NSP Authors. All rights reserved.
// Use of this source code is governed by a MIT-style
// license that can be found in the LICENSE file.

package config

import (
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/fsnotify/fsnotify"
	"github.com/spf13/viper"
)

// defaultDebounceDelay is the quiet window that coalesces a burst of filesystem
// events into one callback invocation. A single save usually produces several
// events (truncate + write, WRITE + CHMOD, or the directory churn of a symlink
// swap); the timer is restarted on each of them and the callbacks run once it
// expires.
const defaultDebounceDelay = 50 * time.Millisecond

// viperLoader implements the Loader interface using spf13/viper as the underlying library.
type viperLoader struct {
	v *viper.Viper // viper instance

	// mu serialises every access to v: viper keeps its state in plain maps, so
	// Load, hot reload and apply() must never overlap on it. It also protects
	// the fields below.
	mu            sync.Mutex
	callbacks     []func(func(any) error) // registered change callbacks
	dispatching   bool                    // only one callback batch may run at a time
	pending       bool                    // a later quiet window ended while a batch was running
	generation    uint64
	debounceTimer *time.Timer       // pending debounce timer, nil when nothing is pending
	watcher       *fsnotify.Watcher // loader-owned watcher, nil until watching has started

	// Overwritten by tests before the first Load.
	newWatcher    func() (*fsnotify.Watcher, error) // creates the watcher
	debounceDelay time.Duration                     // quiet window before callbacks run

	done      chan struct{} // closed by Close; stops the watch loop and callback dispatching
	watchDone chan struct{} // closed by watchLoop once it has returned
	closeOnce sync.Once     // ensures Close is idempotent
	watch     bool          // whether file watching is enabled
}

// newViperLoader creates a new viperLoader instance.
func newViperLoader(opt Option) (*viperLoader, error) {
	v := viper.New()

	// Configure file path
	if opt.ConfigFile != "" {
		v.SetConfigFile(opt.ConfigFile)
	} else {
		if opt.ConfigName == "" {
			return nil, fmt.Errorf("ConfigName must be specified when ConfigFile is empty")
		}
		if len(opt.ConfigPaths) == 0 {
			return nil, fmt.Errorf("ConfigPaths must be specified when ConfigFile is empty")
		}
		v.SetConfigName(opt.ConfigName)
		for _, path := range opt.ConfigPaths {
			v.AddConfigPath(path)
		}
	}

	// Set config type
	if opt.ConfigType != "" {
		v.SetConfigType(opt.ConfigType)
	}

	// Set default values
	for key, value := range opt.Defaults {
		v.SetDefault(key, value)
	}

	// Bind environment variables
	if opt.EnvPrefix != "" {
		v.SetEnvPrefix(opt.EnvPrefix)
		// Replace "." with "_" in key names so that "server.port" maps to "NSP_SERVER_PORT"
		v.SetEnvKeyReplacer(strings.NewReplacer(".", "_"))
		v.AutomaticEnv()
	}

	return &viperLoader{
		v:             v,
		newWatcher:    fsnotify.NewWatcher,
		debounceDelay: defaultDebounceDelay,
		done:          make(chan struct{}),
		watchDone:     make(chan struct{}),
		watch:         opt.Watch,
	}, nil
}

// Load loads the configuration file and unmarshals it into target.
// Each call re-reads the file content.
// Uses UnmarshalExact which returns an error for any unknown fields in the
// config file, preventing typos from being silently ignored.
//
// If Watch is enabled, file watching is started once the first Load succeeds,
// ensuring that viper's internal state is fully initialised before any
// file-change event can fire. If the watcher cannot be started, Load returns
// an error although the configuration itself was read and decoded; the next
// Load tries again. A closed loader still re-reads the configuration, but
// never starts watching again.
func (l *viperLoader) Load(target any) error {
	l.mu.Lock()
	defer l.mu.Unlock()

	if err := l.v.ReadInConfig(); err != nil {
		return fmt.Errorf("failed to read config file: %w", err)
	}
	if err := l.v.UnmarshalExact(target); err != nil {
		return err
	}

	if l.watch && l.watcher == nil && !l.isClosed() {
		if err := l.startWatching(); err != nil {
			return fmt.Errorf("failed to watch config file: %w", err)
		}
	}

	return nil
}

// OnChange registers a configuration change callback.
// If Watch=false, registering callbacks does not error but they will never be triggered.
func (l *viperLoader) OnChange(fn func(func(any) error)) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.callbacks = append(l.callbacks, fn)
}

// Close stops file watching and releases the resources it owns: the watcher
// (inotify descriptor and fsnotify's reader goroutine), the watch goroutine and
// any pending debounce timer. It returns once the watch goroutine has exited.
//
// Safe to call multiple times; subsequent calls are no-ops. It may also be
// called from inside an OnChange callback: the watch goroutine never runs
// callbacks itself and Close does not wait for them, so this cannot deadlock.
// Once Close has been called no callback that has not started yet is started,
// so the remaining callbacks of the current change are skipped; a callback
// that is already running, including one that called Close itself, completes.
func (l *viperLoader) Close() {
	l.closeOnce.Do(func() {
		l.mu.Lock()
		// Closing done under the lock makes it atomic with the closed checks
		// in scheduleCallbacks and executeCallbacks.
		close(l.done)
		if l.debounceTimer != nil {
			l.debounceTimer.Stop()
			l.debounceTimer = nil
		}
		started := l.watcher != nil
		l.mu.Unlock()

		if started {
			// Wait for the watch loop to return. It owns the watcher and
			// closes it on its way out.
			<-l.watchDone
		}
	})
}

// isClosed reports whether Close has been called.
// Close closes done under l.mu, so code that must not race with Close (arming
// the debounce timer, starting the watcher) checks this with l.mu held.
func (l *viperLoader) isClosed() bool {
	select {
	case <-l.done:
		return true
	default:
		return false
	}
}

// startWatching creates the fsnotify watcher and launches the watch loop.
// Must be called with l.mu held, before any other goroutine can reach the
// loader: the directory watch is installed before returning, so a change made
// after Load returns cannot be missed.
//
// The loader drives fsnotify itself instead of calling viper.WatchConfig:
// viper creates its watcher inside its own goroutine and never exposes it, so
// there is no way to stop that watcher or release its descriptor.
func (l *viperLoader) startWatching() error {
	configFile := filepath.Clean(l.v.ConfigFileUsed())

	w, err := l.newWatcher()
	if err != nil {
		return err
	}
	// Watch the directory rather than the file. An atomic save (write to a
	// temp file, rename over the original) or a symlink swap replaces the
	// inode, and a watch attached to the file itself would be lost with it.
	if err := w.Add(filepath.Dir(configFile)); err != nil {
		_ = w.Close()
		return err
	}

	l.watcher = w
	// Capture the target before Load returns, including immediate symlink swaps.
	realConfigFile, _ := filepath.EvalSymlinks(configFile)
	go l.watchLoop(w, configFile, realConfigFile)

	return nil
}

// watchLoop is the goroutine that owns the watcher. Its event handling mirrors
// viper.WatchConfig.
//
// The loop only reloads the configuration and arms the debounce timer; it never
// runs callbacks itself. Close therefore never depends on the goroutine a
// callback runs on, which is what makes Close safe to call from a callback.
func (l *viperLoader) watchLoop(w *fsnotify.Watcher, configFile, realConfigFile string) {
	defer close(l.watchDone)
	// Closing the watcher releases the inotify descriptor and joins fsnotify's
	// reader goroutine, whichever way the loop ends.
	defer func() { _ = w.Close() }()

	for {
		select {
		case event, ok := <-w.Events:
			if !ok { // watcher closed
				return
			}
			currentConfigFile, _ := filepath.EvalSymlinks(configFile)
			isConfigFile := filepath.Clean(event.Name) == configFile
			switch {
			case (isConfigFile && (event.Has(fsnotify.Write) || event.Has(fsnotify.Create))) ||
				(currentConfigFile != "" && currentConfigFile != realConfigFile):
				// The config file was modified or (re)created, or the real
				// file behind it changed.
				realConfigFile = currentConfigFile
				l.reload()
				l.scheduleCallbacks()
			case isConfigFile && event.Has(fsnotify.Remove):
				// Nothing is left to reload from. As in viper.WatchConfig,
				// watching ends here and is not resumed if the file reappears.
				return
			}
		case <-w.Errors:
			// Either an error was reported (e.g. the kernel event queue
			// overflowed) or the watcher was closed. Both end watching, as in
			// viper.WatchConfig.
			return
		case <-l.done:
			return
		}
	}
}

// reload re-reads the config file into viper's memory. It runs on the watch
// goroutine and takes the same lock as Load and apply, so viper's state is
// never read and written at the same time.
func (l *viperLoader) reload() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.isClosed() {
		return
	}
	// As in viper.WatchConfig, a failed re-read (typically a file observed in
	// the middle of being written) neither stops watching nor skips the
	// callbacks: viper keeps the last successfully loaded configuration, which
	// is what apply() then hands to them.
	_ = l.v.ReadInConfig()
}

// scheduleCallbacks (re)arms the debounce timer, so that a burst of events
// results in a single callback invocation.
// fsnotify on Linux may fire multiple events for a single file write (e.g., WRITE + CHMOD,
// or multiple WRITE events).
func (l *viperLoader) scheduleCallbacks() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.isClosed() {
		return
	}
	if l.debounceTimer != nil {
		l.debounceTimer.Stop()
	}
	l.generation++
	generation := l.generation
	l.debounceTimer = time.AfterFunc(l.debounceDelay, func() {
		l.mu.Lock()
		if generation != l.generation || l.isClosed() {
			l.mu.Unlock()
			return
		}
		l.debounceTimer = nil
		if l.dispatching {
			l.pending = true
			l.mu.Unlock()
			return
		}
		l.dispatching = true
		for {
			l.mu.Unlock()
			l.executeCallbacks()
			l.mu.Lock()
			if !l.pending || l.isClosed() {
				break
			}
			l.pending = false
		}
		l.dispatching = false
		l.mu.Unlock()
	})
}

// executeCallbacks invokes all registered callbacks with the current configuration.
// It runs on the debounce timer's goroutine.
func (l *viperLoader) executeCallbacks() {
	l.mu.Lock()

	// applyFn is provided to each callback so that it can deserialize the
	// latest in-memory configuration. Uses UnmarshalExact to maintain the
	// same strict behaviour as Load (unknown fields cause an error). It takes
	// the lock because callbacks run outside it, concurrently with Load and
	// hot reload.
	applyFn := func(target any) error {
		l.mu.Lock()
		defer l.mu.Unlock()
		return l.v.UnmarshalExact(target)
	}

	// Copy callbacks to avoid holding lock during execution
	callbacks := make([]func(func(any) error), len(l.callbacks))
	copy(callbacks, l.callbacks)
	l.mu.Unlock()

	// Execute callbacks in registration order.
	// Individual callback panics are recovered to ensure subsequent callbacks execute.
	for _, cb := range callbacks {
		// Checked before every callback rather than once per batch: once Close
		// has been called, possibly by an earlier callback, none of the
		// remaining callbacks may start.
		if l.isClosed() {
			return
		}
		func() {
			defer func() {
				if r := recover(); r != nil {
					// Log panic but continue executing remaining callbacks.
					// Cannot use logger here to avoid dependency cycle.
					fmt.Printf("config callback panic recovered: %v\n", r)
				}
			}()
			cb(applyFn)
		}()
	}
}
