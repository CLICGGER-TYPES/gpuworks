package debuglog

import (
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestPollDenoiseFilterSuppressesPeriodicPollsAndKeepsActionableLogs(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	tee := New(slog.NewTextHandler(io.Discard, nil))
	tee.SetClock(func() time.Time { return now })
	tee.SetSessionFilter(func() SessionFilter {
		return NewPollDenoiseFilter(time.Minute)
	})
	log := slog.New(tee)
	path := filepath.Join(t.TempDir(), "s1.log")
	if err := tee.Start("s1", path, now.Add(10*time.Minute), 1<<20); err != nil {
		t.Fatal(err)
	}

	// Periodic polling spam within one 60s window.
	for i := 0; i < 20; i++ {
		log.Debug("gpu command", "vendor", "ascend", "args", "[info]")
		log.Debug("collecting host sysinfo")
		log.Debug("runtime command", "runtime", "docker", "args", "image inspect --format '{{json .}}' img:v1")
		log.Debug("runtime command failed", "runtime", "docker", "args", "image inspect --format '{{json .}}' img:v1", "err", "exit status 1")
	}
	// Actionable logs must never be suppressed.
	log.Debug("runtime command", "runtime", "docker", "args", "run -d img:v1")
	log.Debug("checked catalog images", "total", 20, "present", 2, "absent", 18)
	log.Warn("gpu command", "vendor", "ascend", "err", "driver timeout")

	// Advance past window so next poll rolls over and emits a summary.
	now = now.Add(61 * time.Second)
	log.Debug("gpu command", "vendor", "ascend", "args", "[info]")
	tee.Stop("s1")

	body := read(t, path)
	if got := strings.Count(body, `level=DEBUG msg="gpu command"`); got != 2 {
		t.Fatalf("gpu command debug count = %d, want 2 (first + after window):\n%s", got, body)
	}
	if got := strings.Count(body, `msg="collecting host sysinfo"`); got != 1 {
		t.Fatalf("sysinfo debug count = %d, want 1:\n%s", got, body)
	}
	if got := strings.Count(body, `image inspect`); got != 1 {
		t.Fatalf("image inspect debug count = %d, want 1:\n%s", got, body)
	}
	if !strings.Contains(body, `args="run -d img:v1"`) || !strings.Contains(body, `msg="checked catalog images"`) || !strings.Contains(body, `level=WARN msg="gpu command"`) {
		t.Fatalf("actionable log lost:\n%s", body)
	}
	if !strings.Contains(body, `category=gpu_poll suppressed=19`) ||
		!strings.Contains(body, `category=host_sysinfo suppressed=19`) ||
		!strings.Contains(body, `category=image_inspect suppressed=39`) {
		t.Fatalf("missing suppression summaries:\n%s", body)
	}
}
