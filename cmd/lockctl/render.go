package main

import (
	"encoding/json"
	"fmt"
	"io"
	"text/tabwriter"
	"time"
)

// formatTTL formats a TTL duration for human display.
//
// When the key does not exist the caller passes exists=false and the result is
// "-". Negative TTL (returned by Redis when a key exists but has no expiry)
// renders as "no-expire".
func formatTTL(d time.Duration, exists bool) string {
	if !exists {
		return "-"
	}
	if d < 0 {
		return "no-expire"
	}
	if d == 0 {
		return "expired"
	}
	return d.Round(100 * time.Millisecond).String()
}

func renderShow(w io.Writer, status lockStatus, output string) error {
	if output == "json" {
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		return enc.Encode(status)
	}

	fmt.Fprintf(w, "lock: %s\n", status.Key)
	fmt.Fprintf(w, "  exists: %t\n", status.Exists)
	if status.Exists {
		fmt.Fprintf(w, "  value:  %s\n", fallbackValue(status.Value))
		fmt.Fprintf(w, "  ttl:    %s\n", formatTTL(status.TTL, true))
	} else {
		fmt.Fprintf(w, "  value:  -\n")
		fmt.Fprintf(w, "  ttl:    -\n")
	}
	return nil
}

func renderList(w io.Writer, prefix string, limit int, statuses []lockStatus, truncated bool, output string) error {
	if output == "json" {
		if statuses == nil {
			statuses = []lockStatus{}
		}
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		if err := enc.Encode(statuses); err != nil {
			return err
		}
		return nil
	}

	if len(statuses) == 0 {
		fmt.Fprintln(w, "no locks found")
		return nil
	}

	fmt.Fprintf(w, "locks (prefix=%s, limit=%d):\n", prefix, limit)

	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "KEY\tEXISTS\tTTL")
	for _, s := range statuses {
		ttl := formatTTL(s.TTL, s.Exists)
		fmt.Fprintf(tw, "%s\t%t\t%s\n", s.Key, s.Exists, ttl)
	}
	tw.Flush()

	if truncated {
		fmt.Fprintf(w, "\noutput truncated to %d results; rerun with a larger --limit to see more\n", limit)
	}
	return nil
}

func fallbackValue(v string) string {
	if v == "" {
		return "-"
	}
	return v
}
