//go:build linux && dqlite

package cluster

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/canonical/go-dqlite/v3/client"
)

const (
	dqliteDriverLogInterval = 5 * time.Second
	dqliteDriverLogMaxKeys  = 64
)

type driverLogKey struct {
	level  client.LogLevel
	format string
}

type driverLogEntry struct {
	last       time.Time
	suppressed int
}

// newRateLimitedDriverLogFunc adapts go-dqlite's client.LogFunc to slog with
// per-(level, format) rate limiting so dial and leader-switch diagnostics stay
// visible in server logs without flooding under high-frequency retry loops.
func newRateLimitedDriverLogFunc(
	pool string,
	memberID uint64,
	address string,
	logger *slog.Logger,
	interval time.Duration,
	now func() time.Time,
) client.LogFunc {
	if interval <= 0 {
		interval = dqliteDriverLogInterval
	}
	if now == nil {
		now = time.Now
	}
	var (
		mu      sync.Mutex
		entries = make(map[driverLogKey]*driverLogEntry)
	)
	return func(level client.LogLevel, format string, args ...any) {
		slogLevel, ok := dqliteLogLevel(level)
		if !ok {
			return
		}
		l := logger
		if l == nil {
			l = slog.Default()
		}
		if !l.Enabled(context.Background(), slogLevel) {
			return
		}
		at := now()
		key := driverLogKey{level: level, format: normalizeDriverLogFormat(format)}
		mu.Lock()
		entry, exists := entries[key]
		if !exists {
			if len(entries) >= dqliteDriverLogMaxKeys {
				key = driverLogKey{level: level, format: "*"}
				entry, exists = entries[key]
			}
			if !exists {
				entry = &driverLogEntry{}
				entries[key] = entry
			}
		}
		if !entry.last.IsZero() && at.Sub(entry.last) < interval {
			entry.suppressed++
			mu.Unlock()
			return
		}
		suppressed := entry.suppressed
		entry.suppressed = 0
		entry.last = at
		mu.Unlock()

		detail := strings.TrimRight(fmt.Sprintf(format, args...), "\r\n")
		attrs := []any{
			"pool", pool,
			"member", memberID,
			"address", address,
			"detail", detail,
		}
		if suppressed > 0 {
			attrs = append(attrs, "suppressed", suppressed)
		}
		l.Log(context.Background(), slogLevel, "dqlite driver", attrs...)
	}
}

// normalizeDriverLogFormat strips trailing newlines and go-dqlite's dynamic
// "attempt N: " prefix so consecutive retry attempts share one rate-limit
// bucket instead of bypassing rate limiting with a new key on every attempt.
func normalizeDriverLogFormat(format string) string {
	format = strings.TrimRight(format, "\r\n")
	rest, ok := strings.CutPrefix(format, "attempt ")
	if !ok {
		return format
	}
	i := 0
	for i < len(rest) && rest[i] >= '0' && rest[i] <= '9' {
		i++
	}
	if i == 0 || !strings.HasPrefix(rest[i:], ": ") {
		return format
	}
	return rest[i+2:]
}

func dqliteLogLevel(level client.LogLevel) (slog.Level, bool) {
	switch level {
	case client.LogError:
		return slog.LevelError, true
	case client.LogWarn:
		return slog.LevelWarn, true
	case client.LogInfo:
		return slog.LevelInfo, true
	case client.LogDebug:
		return slog.LevelDebug, true
	default:
		return 0, false
	}
}
