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
// count when the window rolls over or the session ends. Records are the same
// poll only when they say the same thing: a GPU query is told apart by vendor
// and arguments, and an image inspect that failed from the command itself.
// Commands that change a device, and INFO, WARN, and ERROR records, always
// pass through untouched.
type PollDenoiseFilter struct {
	window time.Duration
	mu     sync.Mutex
	state  map[pollNoise]*pollNoiseBucket
}

// pollNoise names one repeating poll; detail tells the polls of a category
// apart and is empty when the category is one poll.
type pollNoise struct {
	category string
	detail   string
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
		state:  map[pollNoise]*pollNoiseBucket{},
	}
}

func (f *PollDenoiseFilter) Allow(now time.Time, r slog.Record) (bool, []slog.Record) {
	if r.Level != slog.LevelDebug {
		return true, nil
	}
	poll, ok := pollNoiseOf(r)
	if !ok {
		return true, nil
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	b, ok := f.state[poll]
	if !ok {
		f.state[poll] = &pollNoiseBucket{windowStart: now}
		return true, nil
	}
	if now.Sub(b.windowStart) >= f.window {
		var summaries []slog.Record
		if b.suppressed > 0 {
			summaries = append(summaries, f.summaryRecord(now, poll, b.suppressed))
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
	for poll, b := range f.state {
		if b.suppressed > 0 {
			out = append(out, f.summaryRecord(now, poll, b.suppressed))
			b.suppressed = 0
		}
	}
	return out
}

func (f *PollDenoiseFilter) summaryRecord(now time.Time, poll pollNoise, suppressed int) slog.Record {
	rec := slog.NewRecord(now, slog.LevelDebug, "suppressed periodic poll debug logs", 0)
	rec.AddAttrs(
		slog.String("category", poll.category),
		slog.Int("suppressed", suppressed),
		slog.Int("window_sec", int(f.window.Seconds())),
	)
	if poll.detail != "" {
		rec.AddAttrs(slog.String("poll", poll.detail))
	}
	return rec
}

// pollNoiseOf is the poll r repeats; ok is false for a record that is not
// background polling.
func pollNoiseOf(r slog.Record) (poll pollNoise, ok bool) {
	switch r.Message {
	case "collecting host sysinfo":
		return pollNoise{category: "host_sysinfo"}, true
	case "gpu command":
		args := recordAttr(r, "args")
		// npu-smi changes a device with "set"; everything else queries.
		if fields := strings.Fields(strings.Trim(args, "[]")); len(fields) > 0 && fields[0] == "set" {
			return pollNoise{}, false
		}
		return pollNoise{category: "gpu_poll", detail: strings.TrimSpace(recordAttr(r, "vendor") + " " + args)}, true
	case "runtime command", "runtime command failed":
		args := recordAttr(r, "args")
		if !strings.HasPrefix(args, "image inspect") && !strings.Contains(args, " image inspect ") {
			return pollNoise{}, false
		}
		if r.Message == "runtime command failed" {
			return pollNoise{category: "image_inspect_failed"}, true
		}
		return pollNoise{category: "image_inspect"}, true
	}
	return pollNoise{}, false
}

func recordAttr(r slog.Record, key string) string {
	var value string
	r.Attrs(func(a slog.Attr) bool {
		if a.Key == key {
			value = a.Value.String()
			return false
		}
		return true
	})
	return value
}
