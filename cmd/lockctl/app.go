package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"sort"
	"strings"
	"syscall"
	"time"
)

const (
	defaultListLimit     = 100
	defaultWatchInterval = 3 * time.Second
)

type app struct {
	out        io.Writer
	err        io.Writer
	open       func(context.Context, connConfig) (redisClient, io.Closer, error)
	newContext func() (context.Context, context.CancelFunc)
}

func newApp(out, err io.Writer, opener func(context.Context, connConfig) (redisClient, io.Closer, error)) *app {
	if opener == nil {
		opener = openRedisClient
	}
	return &app{
		out:  out,
		err:  err,
		open: opener,
		newContext: func() (context.Context, context.CancelFunc) {
			return signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		},
	}
}

func (a *app) run(args []string) error {
	cfg, sub, subArgs, err := a.parseRootArgs(args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			a.printRootUsage()
			return nil
		}
		return err
	}

	switch sub {
	case "help":
		a.printRootUsage()
		return nil
	case "show":
		key, output, err := a.parseShowArgs(subArgs)
		if err != nil {
			return err
		}
		return a.withRedis(cfg, func(ctx context.Context, c redisClient) error {
			return a.execShow(ctx, c, key, output)
		})
	case "list":
		prefix, limit, output, err := a.parseListArgs(subArgs)
		if err != nil {
			return err
		}
		return a.withRedis(cfg, func(ctx context.Context, c redisClient) error {
			return a.execList(ctx, c, prefix, limit, output)
		})
	case "watch":
		params, err := a.parseWatchArgs(subArgs)
		if err != nil {
			return err
		}
		return a.withRedis(cfg, func(ctx context.Context, c redisClient) error {
			return a.execWatch(ctx, c, params)
		})
	default:
		a.printRootUsage()
		return fmt.Errorf("unknown subcommand %q", sub)
	}
}

func (a *app) withRedis(cfg connConfig, fn func(ctx context.Context, c redisClient) error) error {
	// Validate connection config before asking the opener to do anything.
	// This keeps error messages consistent across the real opener and any
	// test-injected opener, and it ensures tests never observe an open
	// attempt for an invalid configuration.
	if err := cfg.validate(); err != nil {
		return err
	}

	ctx, cancel := a.newContext()
	defer cancel()

	c, closer, err := a.open(ctx, cfg)
	if err != nil {
		return err
	}
	if closer != nil {
		defer closer.Close()
	}
	return fn(ctx, c)
}

// intermixArgs reorders args so that every flag (and its value, when the flag
// is registered on fs) appears before positional args.
//
// The standard library `flag` package stops at the first non-flag token, so
// without reordering `show KEY --output json` would treat `--output` as a
// positional argument. This helper lets users write flags before or after the
// positional key, matching the examples in the design doc.
func intermixArgs(fs *flag.FlagSet, args []string) []string {
	var flags, positional []string
	i := 0
	for i < len(args) {
		a := args[i]
		if a == "--" {
			positional = append(positional, args[i+1:]...)
			break
		}
		name, isFlag := flagTokenName(a)
		if isFlag {
			f := fs.Lookup(name)
			if f == nil {
				// Unknown token starting with "-": leave it where it is so
				// flag.Parse reports the proper "flag not defined" error.
				positional = append(positional, a)
				i++
				continue
			}
			flags = append(flags, a)
			if !strings.Contains(a, "=") && !isBoolValue(f.Value) && i+1 < len(args) {
				flags = append(flags, args[i+1])
				i += 2
				continue
			}
			i++
			continue
		}
		positional = append(positional, a)
		i++
	}
	return append(flags, positional...)
}

func flagTokenName(arg string) (string, bool) {
	if len(arg) < 2 || arg[0] != '-' {
		return "", false
	}
	name := strings.TrimLeft(arg, "-")
	if eq := strings.IndexByte(name, '='); eq >= 0 {
		name = name[:eq]
	}
	if name == "" {
		return "", false
	}
	return name, true
}

func isBoolValue(v flag.Value) bool {
	type boolFlag interface{ IsBoolFlag() bool }
	bf, ok := v.(boolFlag)
	return ok && bf.IsBoolFlag()
}

// parseRootArgs parses global connection flags that appear before the
// subcommand. The standard library `flag` package stops at the first non-flag
// argument, so users must put global flags first:
//
//	lockctl --mode cluster --addrs ... show KEY --output json
func (a *app) parseRootArgs(args []string) (cfg connConfig, sub string, subArgs []string, err error) {
	root := flag.NewFlagSet("lockctl", flag.ContinueOnError)
	root.SetOutput(a.err)

	mode := root.String("mode", "standalone", "redis mode: cluster or standalone")
	addrs := root.String("addrs", "", "comma-separated cluster node addresses (env REDIS_ADDRS)")
	addr := root.String("addr", "", "standalone redis address (env REDIS_ADDR)")
	username := root.String("username", "", "redis ACL username (env REDIS_USERNAME)")
	password := root.String("password", "", "redis AUTH password (env REDIS_PASSWORD)")
	dialTimeout := root.Duration("dial-timeout", 5*time.Second, "dial timeout")
	readTimeout := root.Duration("read-timeout", 3*time.Second, "read timeout")
	writeTimeout := root.Duration("write-timeout", 3*time.Second, "write timeout")

	if err := root.Parse(args); err != nil {
		return connConfig{}, "", nil, err
	}

	rest := root.Args()
	if len(rest) == 0 {
		a.printRootUsage()
		return connConfig{}, "", nil, errors.New("missing subcommand")
	}

	cfg = connConfig{
		Mode:         *mode,
		Addrs:        splitCSV(envOr(*addrs, "REDIS_ADDRS", "")),
		Addr:         envOr(*addr, "REDIS_ADDR", ""),
		Username:     envOr(*username, "REDIS_USERNAME", ""),
		Password:     envOr(*password, "REDIS_PASSWORD", ""),
		DialTimeout:  *dialTimeout,
		ReadTimeout:  *readTimeout,
		WriteTimeout: *writeTimeout,
	}
	return cfg, rest[0], rest[1:], nil
}

func validateOutput(s string) error {
	switch s {
	case "table", "json":
		return nil
	default:
		return fmt.Errorf("invalid --output %q (expected table or json)", s)
	}
}

func (a *app) parseShowArgs(args []string) (key, output string, err error) {
	fs := flag.NewFlagSet("show", flag.ContinueOnError)
	fs.SetOutput(a.err)
	out := fs.String("output", "table", "output format: table or json")

	if err := fs.Parse(intermixArgs(fs, args)); err != nil {
		return "", "", err
	}
	if err := validateOutput(*out); err != nil {
		return "", "", err
	}
	if fs.NArg() != 1 {
		return "", "", errors.New("show requires exactly one key")
	}
	return fs.Arg(0), *out, nil
}

func (a *app) parseListArgs(args []string) (prefix string, limit int, output string, err error) {
	fs := flag.NewFlagSet("list", flag.ContinueOnError)
	fs.SetOutput(a.err)
	p := fs.String("prefix", "", "key prefix to scan")
	l := fs.Int("limit", defaultListLimit, "maximum number of keys to return")
	o := fs.String("output", "table", "output format: table or json")

	if err := fs.Parse(intermixArgs(fs, args)); err != nil {
		return "", 0, "", err
	}
	if err := validateOutput(*o); err != nil {
		return "", 0, "", err
	}
	if *l <= 0 {
		return "", 0, "", errors.New("--limit must be positive")
	}
	return *p, *l, *o, nil
}

type watchParams struct {
	key      string // single-key mode
	prefix   string // list mode (mutually exclusive with key)
	listMode bool
	interval time.Duration
	output   string
}

func (a *app) parseWatchArgs(args []string) (watchParams, error) {
	fs := flag.NewFlagSet("watch", flag.ContinueOnError)
	fs.SetOutput(a.err)
	prefix := fs.String("prefix", "", "watch a list of matching keys instead of a single key")
	interval := fs.Duration("interval", defaultWatchInterval, "refresh interval")
	output := fs.String("output", "table", "output format: table or json")

	if err := fs.Parse(intermixArgs(fs, args)); err != nil {
		return watchParams{}, err
	}
	if err := validateOutput(*output); err != nil {
		return watchParams{}, err
	}
	if *interval <= 0 {
		return watchParams{}, errors.New("--interval must be positive")
	}

	params := watchParams{
		prefix:   *prefix,
		interval: *interval,
		output:   *output,
	}

	if strings.TrimSpace(*prefix) != "" {
		params.listMode = true
		if fs.NArg() != 0 {
			return watchParams{}, errors.New("--prefix is mutually exclusive with a positional key")
		}
	} else {
		if fs.NArg() != 1 {
			return watchParams{}, errors.New("watch requires exactly one key, or --prefix to watch a list")
		}
		params.key = fs.Arg(0)
	}
	return params, nil
}

// ─────────────────────────────────────────────────────────────────────────────
// Subcommand executors
// ─────────────────────────────────────────────────────────────────────────────

func (a *app) execShow(ctx context.Context, c redisClient, key, output string) error {
	status, err := Inspect(ctx, c, key)
	if err != nil {
		return err
	}
	return renderShow(a.out, status, output)
}

func (a *app) execList(ctx context.Context, c redisClient, prefix string, limit int, output string) error {
	keys, err := c.ScanPrefix(ctx, prefix, limit)
	if err != nil {
		return fmt.Errorf("scan prefix %q: %w", prefix, err)
	}

	statuses := make([]lockStatus, 0, len(keys))
	for _, k := range keys {
		status, err := Inspect(ctx, c, k)
		if err != nil {
			return err
		}
		statuses = append(statuses, status)
	}
	sort.Slice(statuses, func(i, j int) bool {
		return statuses[i].Key < statuses[j].Key
	})

	truncated := len(keys) >= limit
	return renderList(a.out, prefix, limit, statuses, truncated, output)
}

func (a *app) printRootUsage() {
	fmt.Fprintln(a.err, "usage: lockctl [--mode cluster|standalone] [connection flags] <command> [flags]")
	fmt.Fprintln(a.err, "")
	fmt.Fprintln(a.err, "commands:")
	fmt.Fprintln(a.err, "  show <key>                         view a single lock")
	fmt.Fprintln(a.err, "  list --prefix <prefix> [--limit N] list locks matching a prefix")
	fmt.Fprintln(a.err, "  watch <key> | --prefix <p>         continuously refresh")
	fmt.Fprintln(a.err, "")
	fmt.Fprintln(a.err, "global flags (must precede the subcommand):")
	fmt.Fprintln(a.err, "  --mode cluster|standalone (default standalone)")
	fmt.Fprintln(a.err, "  --addrs a,b,c   cluster addresses (env REDIS_ADDRS)")
	fmt.Fprintln(a.err, "  --addr host:port standalone address (env REDIS_ADDR)")
	fmt.Fprintln(a.err, "  --username, --password (env REDIS_USERNAME / REDIS_PASSWORD)")
	fmt.Fprintln(a.err, "  --dial-timeout, --read-timeout, --write-timeout")
}
