package debuglog

import (
	"log/slog"
	"strings"
	"sync"
	"time"
)

// SessionFilter optionally rate-limits or summarizes repetitive DEBUG records
// written to a debug session file without affecting the process's ordinary log.
type SessionFilter interface {
	// Allow reports whether r should be written to the session file and
	// returns any rolled-over summary records that should be emitted first.
	Allow(now time.Time, r slog.Record) (allow bool, summaries []slog.Record)
	// Flush returns any pending suppression summaries when a session closes.
	Flush(now time.Time) []slog.Record
}

// PollDenoiseFilter suppresses repetitive DEBUG-level background polling logs
// (periodic GPU queries, host sysinfo collection, and catalog image inspect
// scans) within each window, emitting the first record verbatim and a summary
// count when the window rolls over or the session ends. INFO, WARN, and ERROR
// records always pass through untouched.
type PollDenoiseFilter struct {
	window time.Duration
	mu     sync.Mutex
	state  map[string]*pollNoiseBucket
}

type pollNoiseBucket struct {
	windowStart time.Time
	suppressed  int
}

// NewPollDenoiseFilter creates a periodic-poll noise filter with the given
// summary window (defaults to 60 seconds when window <= 0).
func NewPollDenoiseFilter(window time.Duration) *PollDenoiseFilter {
	if window <= 0 {
		window = time.Minute
	}
	return &PollDenoiseFilter{
		window: window,
		state:  map[string]*pollNoiseBucket{},
	}
}

func (f *PollDenoiseFilter) Allow(now time.Time, r slog.Record) (bool, []slog.Record) {
	if r.Level != slog.LevelDebug {
		return true, nil
	}
	category := pollNoiseCategory(r)
	if category == "" {
		return true, nil
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	b, ok := f.state[category]
	if !ok {
		f.state[category] = &pollNoiseBucket{windowStart: now}
		return true, nil
	}
	if now.Sub(b.windowStart) >= f.window {
		var summaries []slog.Record
		if b.suppressed > 0 {
			summaries = append(summaries, f.summaryRecord(now, category, b.suppressed))
		}
		b.windowStart = now
		b.suppressed = 0
		return true, summaries
	}
	b.suppressed++
	return false, nil
}

func (f *PollDenoiseFilter) Flush(now time.Time) []slog.Record {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []slog.Record
	for category, b := range f.state {
		if b.suppressed > 0 {
			out = append(out, f.summaryRecord(now, category, b.suppressed))
			b.suppressed = 0
		}
	}
	return out
}

func (f *PollDenoiseFilter) summaryRecord(now time.Time, category string, suppressed int) slog.Record {
	rec := slog.NewRecord(now, slog.LevelDebug, "suppressed periodic poll debug logs", 0)
	rec.AddAttrs(
		slog.String("category", category),
		slog.Int("suppressed", suppressed),
		slog.Int("window_sec", int(f.window.Seconds())),
	)
	return rec
}

func pollNoiseCategory(r slog.Record) string {
	switch r.Message {
	case "collecting host sysinfo":
		return "host_sysinfo"
	case "gpu command":
		return "gpu_poll"
	case "runtime command", "runtime command failed":
		var args string
		r.Attrs(func(a slog.Attr) bool {
			if a.Key == "args" {
				args = a.Value.String()
				return false
			}
			return true
		})
		if strings.HasPrefix(args, "image inspect") || strings.Contains(args, " image inspect ") {
			return "image_inspect"
		}
	}
	return ""
}
