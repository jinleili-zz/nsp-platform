package main

import (
	"context"
	"fmt"
	"io"
	"time"
)

// maxConsecutiveWatchErrors bounds how many refreshes may fail in a row before
// watch gives up. Individual failures (e.g. a transient Redis hiccup) are
// logged and retried; a sustained outage is treated as fatal.
const maxConsecutiveWatchErrors = 3

// execWatch refreshes the lock view every params.interval until the context is
// cancelled. It clears the screen between refreshes so the output can be
// monitored continuously, mirroring `sagactl watch`.
func (a *app) execWatch(ctx context.Context, c redisClient, params watchParams) error {
	ticker := time.NewTicker(params.interval)
	defer ticker.Stop()

	consecutive := 0
	for {
		if err := ctx.Err(); err != nil {
			return nil
		}

		if err := a.refreshOnce(ctx, c, params); err != nil {
			consecutive++
			fmt.Fprintf(a.err, "watch refresh failed (%d/%d): %v\n", consecutive, maxConsecutiveWatchErrors, err)
			if consecutive >= maxConsecutiveWatchErrors {
				return fmt.Errorf("watch aborted after %d consecutive errors: %w", consecutive, err)
			}
		} else {
			consecutive = 0
		}

		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

func (a *app) refreshOnce(ctx context.Context, c redisClient, params watchParams) error {
	io.WriteString(a.out, "\033[H\033[2J")
	fmt.Fprintf(a.out, "watching %s (refresh=%s)\n\n", watchSubject(params), params.interval)

	if params.listMode {
		keys, err := c.ScanPrefix(ctx, params.prefix, defaultListLimit)
		if err != nil {
			return fmt.Errorf("scan prefix %q: %w", params.prefix, err)
		}

		statuses := make([]lockStatus, 0, len(keys))
		for _, k := range keys {
			status, err := Inspect(ctx, c, k)
			if err != nil {
				return err
			}
			statuses = append(statuses, status)
		}
		return renderList(a.out, params.prefix, defaultListLimit, statuses, false, params.output)
	}

	status, err := Inspect(ctx, c, params.key)
	if err != nil {
		return err
	}
	return renderShow(a.out, status, params.output)
}

func watchSubject(params watchParams) string {
	if params.listMode {
		return "prefix " + params.prefix
	}
	return "key " + params.key
}
