package main

import (
	"log"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

const defaultActionTimeout = 2 * time.Hour

var warnBadActionTimeoutOnce sync.Once

// actionTimeout returns the deadline for long-running stack actions (install,
// up, update, auto-update). Defaults to 2 hours so large image pulls finish on
// slow links; override with FJORD_ACTION_TIMEOUT (a Go duration like "4h" or
// "90m", or a positive integer number of seconds like "28800").
func actionTimeout() time.Duration {
	raw := strings.TrimSpace(os.Getenv("FJORD_ACTION_TIMEOUT"))
	if raw == "" {
		return defaultActionTimeout
	}
	d, ok := parseActionTimeout(raw)
	if !ok {
		warnBadActionTimeoutOnce.Do(func() {
			log.Printf("ignoring invalid FJORD_ACTION_TIMEOUT=%q (using %s)", raw, defaultActionTimeout)
		})
		return defaultActionTimeout
	}
	return d
}

func parseActionTimeout(raw string) (time.Duration, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, false
	}
	if secs, err := strconv.ParseInt(raw, 10, 64); err == nil {
		if secs <= 0 {
			return 0, false
		}
		return time.Duration(secs) * time.Second, true
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 {
		return 0, false
	}
	return d, true
}
