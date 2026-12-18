//go:build linux && dqlite && hamatrix

package cli

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/testenv/apiwire"
)

// sleepHeld is how long the fake engine holds a sleep call, so an order
// sent before the event is still being carried out while the leadership
// changes: the in-flight work started after it and the scale-up take
// seconds, and the event itself well under a minute. Each row checks, just
// before the event, that its order is still outstanding (armed).
const sleepHeld = 75 * time.Second

// scheduledHeld is how long the scheduled order's sleep is held: that row
// begins first, and every other row begins while it is held.
const scheduledHeld = 3 * time.Minute

// sleepOutstanding reports whether deployment id's one instance is ordered
// to sleep and has not yet reported the level: the order is being carried
// out.
func (c *handoverCluster) sleepOutstanding(id uint) error {
	instances, err := c.instances()
	if err != nil {
		return err
	}
	var mine []handoverInstance
	for _, i := range instances {
		if i.DeploymentID == id {
			mine = append(mine, i)
		}
	}
	if len(mine) != 1 || mine[0].DesiredSleep != 1 || mine[0].SleepLevel != 0 {
		return fmt.Errorf("the sleep order of deployment %d is not outstanding at the event: %+v", id, mine)
	}
	return nil
}

// sleepAcrossTheEvent is C3's clause that a sleep or wake in progress when
// the leader goes is finished or rolled back, not left half done. A second
// deployment of its own (so the watched one's replica count is untouched)
// runs on the second node; its engine is told to take sleepHeld over the
// sleep. Just before the event the test orders it to sleep; after
// the event the instance must reach level 1 and running, or stay at level 0
// and running with the order refused or rolled back, and a wake ordered
// through the new leader must then bring it to level 0. It must never be
// left between, failed, or with a second instance.
func (c *handoverCluster) sleepAcrossTheEvent(t *testing.T) func(t *testing.T) error {
	id := c.sleeper(t)
	// A check an earlier event cut short can leave the instance asleep or
	// an order of its own outstanding; this order starts from awake.
	if inst := c.onlyInstance(t, id); inst.SleepLevel != 0 || inst.DesiredSleep != 0 {
		t.Logf("C3 in flight: the sleeper is at level %d (asked for %d); waking it first", inst.SleepLevel, inst.DesiredSleep)
		if err := c.sleepLevel(id, "wake", 0); err != nil {
			t.Fatalf("C3 in flight: wake the sleeper before ordering its sleep: %v", err)
		}
	}
	inst := c.onlyInstance(t, id)
	c.engineDebug(t, inst, "sleep-delay", sleepHeld)
	ordered := make(chan error, 1)
	// The order may still be sent after this test has ended (an event
	// that failed at once), so its log lines are kept here and logged by
	// the check.
	var sent sentLog
	go func() {
		// A member that came back with the last event may not serve yet.
		ordered <- c.retrySetup(sent.logf, http.MethodPost, fmt.Sprintf("/api/v1/deployments/%d/sleep", id), nil, 0, nil, time.Minute)
	}()
	// The work begun after this waits for the order to be recorded, so
	// at the event the order is in flight and not still being sent.
	for deadline := time.Now().Add(time.Minute); len(ordered) == 0 && c.sleepOutstanding(id) != nil && time.Now().Before(deadline); time.Sleep(time.Second) {
	}
	c.arm("C3 in flight", func() (string, error) { return "the sleep is ordered and not yet reported", c.sleepOutstanding(id) })
	return func(t *testing.T) error {
		order := <-ordered
		for _, line := range sent.lines() {
			t.Log("C3 in flight: " + line)
		}
		// Later sleeps of this deployment (a rolled-back order sent again)
		// are not held.
		defer c.engineDebugAfter(t, id, "sleep-delay", 0)
		var last []handoverInstance
		var level int
		settled := false
		for deadline := time.Now().Add(sleepHeld + 2*time.Minute); time.Now().Before(deadline); time.Sleep(time.Second) {
			instances, err := c.instances()
			if err != nil {
				continue
			}
			last = last[:0]
			for _, i := range instances {
				if i.DeploymentID == id {
					last = append(last, i)
				}
			}
			if len(last) == 1 && last[0].State == "running" && (last[0].SleepLevel == 1 || order != nil && last[0].SleepLevel == 0) {
				level, settled = last[0].SleepLevel, true
				break
			}
			if len(last) > 1 {
				return fmt.Errorf("the deployment asked to sleep across the event has %d instances: %+v", len(last), last)
			}
			for _, i := range last {
				if i.State == "failed" {
					return fmt.Errorf("the deployment asked to sleep across the event failed: %+v", i)
				}
			}
		}
		if !settled {
			return fmt.Errorf("the sleep ordered before the event (answer %v) neither finished nor rolled back: %+v", order, last)
		}
		t.Logf("C3 in flight: the sleep ordered before the event answered %v and ended at level %d", order, level)
		if level == 0 {
			// Rolled back: ordering it again under the new leader works.
			if err := c.sleepLevel(id, "sleep", 1); err != nil {
				return fmt.Errorf("sleep again after the rolled-back order: %w", err)
			}
		}
		if err := c.sleepLevel(id, "wake", 0); err != nil {
			return fmt.Errorf("wake after the event: %w", err)
		}
		if got := c.onlyInstance(t, id); got.UUID != inst.UUID {
			return fmt.Errorf("sleeping and waking across the event replaced instance %s with %s", inst.UUID, got.UUID)
		}
		return nil
	}
}

// sleeper is the deployment C3's in-flight order acts on, created once on
// the second node and left awake after each event.
func (c *handoverCluster) sleeper(t *testing.T) uint {
	t.Helper()
	c.sleeperOnce.Do(func() {
		var dep struct {
			ID uint `json:"id"`
		}
		on := true
		body := map[string]any{
			"model_id": c.handoverModelID, "placement_mode": "auto", "node_uuid": c.agents[1].uuid, "served_name": "handover-sleeper", "engine": "vllm",
			"image": "gpuworks/fake-engine:test", "quick_params": map[string]any{"max_model_len": 128}, "health_check": on, "sleepable": true,
		}
		c.api(t, http.MethodPost, "/api/v1/deployments", body, http.StatusCreated, &dep)
		c.sleeperID = dep.ID
		c.extra[dep.ID] = 1
	})
	if _, err := c.settled(t, c.steady(), 3*time.Minute); err != nil {
		t.Fatalf("the sleeper deployment: %v", err)
	}
	return c.sleeperID
}

// onlyInstance is deployment id's one instance.
func (c *handoverCluster) onlyInstance(t *testing.T, id uint) handoverInstance {
	t.Helper()
	instances, err := c.instances()
	if err != nil {
		t.Fatal(err)
	}
	var mine []handoverInstance
	for _, i := range instances {
		if i.DeploymentID == id {
			mine = append(mine, i)
		}
	}
	if len(mine) != 1 {
		t.Fatalf("deployment %d has %d instances, want 1: %+v", id, len(mine), mine)
	}
	return mine[0]
}

// engineDebug sets one of the fake engine's debug delays on inst's engine,
// on loopback at the instance's API port.
func (c *handoverCluster) engineDebug(t *testing.T, inst handoverInstance, knob string, d time.Duration) {
	t.Helper()
	if inst.APIPort == 0 {
		t.Fatalf("instance %s reports no API port", inst.UUID)
	}
	u := fmt.Sprintf("http://127.0.0.1:%d/debug/%s?ms=%d", inst.APIPort, knob, d.Milliseconds())
	resp, err := handoverHTTP.Post(u, "application/json", nil)
	if err != nil {
		t.Fatalf("set %s on %s: %v", knob, inst.UUID, err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("set %s on %s: %d", knob, inst.UUID, resp.StatusCode)
	}
}

// engineDebugAfter sets a fake engine knob on deployment id's one instance
// at the end of a row's check, when the instance may have been replaced.
func (c *handoverCluster) engineDebugAfter(t *testing.T, id uint, knob string, d time.Duration) {
	t.Helper()
	instances, err := c.instances()
	if err != nil {
		t.Logf("reset %s on deployment %d: %v", knob, id, err)
		return
	}
	for _, inst := range instances {
		if inst.DeploymentID != id || inst.APIPort == 0 {
			continue
		}
		// A failed reset is logged, not fatal: this runs deferred, and a
		// Fatal here would hide the check's own error.
		u := fmt.Sprintf("http://127.0.0.1:%d/debug/%s?ms=%d", inst.APIPort, knob, d.Milliseconds())
		resp, err := handoverHTTP.Post(u, "application/json", nil)
		if err != nil {
			t.Logf("reset %s on %s: %v", knob, inst.UUID, err)
			continue
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Logf("reset %s on %s: %d", knob, inst.UUID, resp.StatusCode)
		}
	}
}

// nodeFile is a file on the first node's local storage that the test
// downloads through the platform after an event (GWKS-645).
type nodeFile struct {
	once    sync.Once
	storage uint
	path    string
	sum     [32]byte
	size    int
}

// downloadsAfterTheEvent are the D3/C6/C8 clause of a planned or unplanned
// lead move: a node's file downloads through the cluster with 200 and its
// bytes at +1, +5 and +20 s after the new leader is seen, through the entry
// and, at +20 s, on each live member (GWKS-645: a download right after the
// move could find the agent's data lane closed instead of retired). When the
// entry's pool was empty as the new leader was seen, +1 and +5 s are timed
// from the first member back in the pool and the time until a member's
// readyz answered 200 is judged on its own (downloadAnchor).
func (c *handoverCluster) downloadsAfterTheEvent(t *testing.T) func(t *testing.T) error {
	f := c.nodeFile(t)
	// The downloads are timed from the new leader being seen, which comes
	// before the scale-up and the other checks settle: they run on their
	// own and the check waits for them.
	led := c.led
	type result struct{ notes, problems []string }
	done := make(chan result, 1)
	go func() {
		var r result
		select {
		case <-led:
		case <-time.After(5 * time.Minute):
			r.problems = []string{"no new leader was seen within 5 minutes"}
			done <- r
			return
		}
		ledAt := c.ledAt
		eviction := evictionWindow(c.entry.check)
		fetch := func(name string, allowStartingRetry bool) {
			err := c.downloadOn(c.entry.url(), f)
			if err == nil {
				return
			}
			if !allowStartingRetry {
				r.problems = append(r.problems, fmt.Sprintf("%s through the entry: %v", name, err))
				return
			}
			firstErr := err
			retries := 0
			deadline := ledAt.Add(eviction + 4*time.Second)
			for {
				wait, ok := startingMemberRetryAfter(err)
				if !ok || time.Now().After(deadline) {
					r.problems = append(r.problems, fmt.Sprintf("%s through the entry: %v", name, err))
					return
				}
				retries++
				time.Sleep(wait)
				err = c.downloadOn(c.entry.url(), f)
				if err == nil {
					r.notes = append(r.notes, fmt.Sprintf("%s through the entry: retried %d time(s) after starting-member refusal (%v) and succeeded", name, retries, firstErr))
					return
				}
			}
		}
		// The anchor is known at once unless the pool was empty; then the
		// +20 s download does not wait for it.
		anchor := anchorAt(c.entry.seen(), c.entry.members, ledAt)
		for !anchor.settled() && time.Now().Before(ledAt.Add(20*time.Second)) {
			time.Sleep(50 * time.Millisecond)
			anchor = anchorAt(c.entry.seen(), c.entry.members, ledAt)
		}
		var plan []download
		if anchor.settled() {
			plan = anchor.downloads(ledAt)
		} else {
			time.Sleep(time.Until(ledAt.Add(20 * time.Second)))
			fetch("+20s from the new leader seen", false)
			for !anchor.settled() && time.Now().Before(ledAt.Add(3*time.Minute)) {
				time.Sleep(50 * time.Millisecond)
				anchor = anchorAt(c.entry.seen(), c.entry.members, ledAt)
			}
			if !anchor.settled() {
				r.problems = append(r.problems, "the entry's pool was empty as the new leader was seen and no member was back in it within 3 minutes")
			} else {
				plan = slices.DeleteFunc(anchor.downloads(ledAt), func(d download) bool { return d.at.Equal(ledAt.Add(20 * time.Second)) })
			}
		}
		for _, d := range plan {
			time.Sleep(time.Until(d.at))
			allowStartingRetry := !anchor.moved && !d.at.After(ledAt.Add(eviction))
			fetch(d.name, allowStartingRetry)
		}
		if note, problem := anchor.movedSpan(ledAt, movedSpanBound(c.entry.check)); note != "" || problem != "" {
			if note != "" {
				r.notes = append(r.notes, note)
			}
			if problem != "" {
				r.problems = append(r.problems, problem)
			}
		}
		for _, m := range c.live() {
			if err := c.downloadOn("http://"+m.http, f); err != nil {
				r.problems = append(r.problems, fmt.Sprintf("+20s on %s: %v", m.name, err))
			}
		}
		done <- r
	}()
	return func(t *testing.T) error {
		select {
		case r := <-done:
			for _, note := range r.notes {
				t.Logf("node file downloads after the event: %s", note)
			}
			if len(r.problems) > 0 {
				return fmt.Errorf("node file downloads after the event: %s", strings.Join(r.problems, "; "))
			}
			return nil
		case <-time.After(3 * time.Minute):
			return fmt.Errorf("the node file downloads after the event did not end within 3 minutes")
		}
	}
}

// nodeFile creates, once, a local storage over a directory of the first
// node and a file in it.
func (c *handoverCluster) nodeFile(t *testing.T) *nodeFile {
	t.Helper()
	f := &c.file
	f.once.Do(func() {
		dir := filepath.Join(c.root.TempDir(), "shelf")
		if err := os.MkdirAll(filepath.Join(dir, "files"), 0o755); err != nil {
			t.Fatal(err)
		}
		content := bytes.Repeat([]byte("handover node file\n"), 4096)
		if err := os.WriteFile(filepath.Join(dir, "files", "weights.bin"), content, 0o644); err != nil {
			t.Fatal(err)
		}
		var created struct {
			ID uint `json:"id"`
		}
		c.api(t, http.MethodPost, "/api/v1/storages", map[string]any{"name": "handover-shelf", "type": "local", "path": dir, "enabled": true, "all_nodes": true}, http.StatusCreated, &created)
		f.storage, f.path, f.sum, f.size = created.ID, "files/weights.bin", sha256.Sum256(content), len(content)
		c.eventually(t, "the node file downloadable", 2*time.Minute, func() bool { return c.downloadOn(c.entry.url(), f) == nil })
	})
	if f.storage == 0 {
		t.Fatal("the node file was not set up")
	}
	return f
}

// downloadOn downloads f through base and checks its bytes.
func (c *handoverCluster) downloadOn(base string, f *nodeFile) error {
	q := url.Values{"node_uuid": {c.agents[0].uuid}, "path": {f.path}}
	req, err := http.NewRequest(http.MethodGet, fmt.Sprintf("%s/api/v1/storages/%d/files/download?%s", base, f.storage, q.Encode()), nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	resp, err := handoverHTTP.Do(req)
	if err != nil {
		return err
	}
	data, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return &downloadStatusError{
			status:     resp.StatusCode,
			refusal:    resp.Header.Get(proto.RefusalHeader),
			retryAfter: resp.Header.Get("Retry-After"),
			body:       bytes.TrimSpace(data[:min(len(data), 200)]),
		}
	}
	if err != nil || len(data) != f.size || sha256.Sum256(data) != f.sum {
		return fmt.Errorf("200 with %d bytes, not the file's %d (%v)", len(data), f.size, err)
	}
	return nil
}

// scheduledAcrossTheEvent is C3's clause that a scheduled order the leader
// is carrying out when it goes is finished or rolled back and not carried
// out twice. A deployment of its own on the first node gets a sleep order
// for the next whole minute (UTC); its engine takes scheduledHeld over the
// sleep. The test waits until the leader has claimed the
// occurrence and sent the sleep (the AUTO_SLEEP event for that minute),
// then the event happens with the engine still sleeping. Afterwards the
// instance must reach level 1, running, the same one; the occurrence must
// have been carried out exactly once (one AUTO_SLEEP for that minute: the
// evaluator claims an occurrence before acting, automation.go fire, so the
// next leader does not repeat a cut-short order); and a wake through the new leader works.
func (c *handoverCluster) scheduledAcrossTheEvent(t *testing.T) func(t *testing.T) error {
	// The in-flight sleep's deployment is created here, before the wait
	// for the minute, so creating it cannot outlast this order's hold.
	c.sleeper(t)
	id := c.scheduled(t)
	inst := c.onlyInstance(t, id)
	c.engineDebug(t, inst, "sleep-delay", scheduledHeld)
	// The next whole minute at least 20 s away, so the order is stored
	// before the evaluator's tick reaches it.
	at := time.Now().UTC().Add(20 * time.Second).Truncate(time.Minute).Add(time.Minute)
	var schedule struct {
		ID uint `json:"id"`
	}
	c.api(t, http.MethodPost, fmt.Sprintf("/api/v1/deployments/%d/schedule", id), map[string]any{
		"action": "sleep", "weekdays": []int{int(at.Weekday())}, "time": at.Format("15:04"), "timezone": "UTC", "sleep_level": 1,
	}, http.StatusCreated, &schedule)
	scheduledAt := at.Format(time.RFC3339)
	c.eventually(t, "the leader sending the scheduled sleep for "+scheduledAt, time.Until(at)+time.Minute, func() bool {
		n, err := c.autoSleeps(id, scheduledAt)
		return err == nil && n > 0
	})
	c.arm("C3 schedule", func() (string, error) { return "the sleep is ordered and not yet reported", c.sleepOutstanding(id) })
	return func(t *testing.T) error {
		defer c.engineDebugAfter(t, id, "sleep-delay", 0)
		defer func() {
			if err := c.retrySetup(t.Logf, http.MethodDelete, fmt.Sprintf("/api/v1/deployments/%d/schedule/%d", id, schedule.ID), nil, 0, nil, time.Minute); err != nil {
				t.Logf("C3 schedule: delete the schedule: %v", err)
			}
		}()
		var last []handoverInstance
		reached := false
		for deadline := time.Now().Add(scheduledHeld + 2*time.Minute); time.Now().Before(deadline) && !reached; time.Sleep(time.Second) {
			instances, err := c.instances()
			if err != nil {
				continue
			}
			last = last[:0]
			for _, i := range instances {
				if i.DeploymentID == id {
					last = append(last, i)
				}
			}
			reached = len(last) == 1 && last[0].State == "running" && last[0].SleepLevel == 1
		}
		if !reached {
			return fmt.Errorf("the scheduled sleep cut by the event did not end at level 1: %+v", last)
		}
		if last[0].UUID != inst.UUID {
			return fmt.Errorf("the scheduled sleep across the event replaced instance %s with %s", inst.UUID, last[0].UUID)
		}
		if n, err := c.autoSleeps(id, scheduledAt); err != nil || n != 1 {
			return fmt.Errorf("the occurrence %s was carried out %d times (%v)", scheduledAt, n, err)
		}
		if err := c.sleepLevel(id, "wake", 0); err != nil {
			return fmt.Errorf("wake after the scheduled sleep: %w", err)
		}
		return nil
	}
}

// scheduled is the deployment C3's scheduled order acts on, created once on
// the first node.
func (c *handoverCluster) scheduled(t *testing.T) uint {
	t.Helper()
	c.scheduledOnce.Do(func() {
		var dep struct {
			ID uint `json:"id"`
		}
		body := map[string]any{
			"model_id": c.handoverModelID, "placement_mode": "auto", "node_uuid": c.agents[0].uuid, "served_name": "handover-scheduled", "engine": "vllm",
			"image": "gpuworks/fake-engine:test", "quick_params": map[string]any{"max_model_len": 128}, "sleepable": true,
		}
		c.api(t, http.MethodPost, "/api/v1/deployments", body, http.StatusCreated, &dep)
		c.scheduledID = dep.ID
		c.extra[dep.ID] = 1
	})
	if _, err := c.settled(t, c.steady(), 3*time.Minute); err != nil {
		t.Fatalf("the scheduled deployment: %v", err)
	}
	return c.scheduledID
}

// autoSleeps counts the AUTO_SLEEP events of deployment id for the
// occurrence scheduledAt.
func (c *handoverCluster) autoSleeps(id uint, scheduledAt string) (int, error) {
	var raw json.RawMessage
	if err := c.try(http.MethodGet, fmt.Sprintf("/api/v1/deployments/%d/events?limit=200", id), nil, http.StatusOK, &raw); err != nil {
		return 0, err
	}
	var events []struct {
		Code   string         `json:"code"`
		Params map[string]any `json:"params"`
	}
	if err := apiwire.UnmarshalCursorPage(raw, &events); err != nil {
		return 0, err
	}
	n := 0
	for _, ev := range events {
		if ev.Code == "AUTO_SLEEP" && ev.Params["scheduled_at"] == scheduledAt {
			n++
		}
	}
	return n, nil
}

// sentLog keeps the log lines of a request sent from a goroutine that may
// outlive its test.
type sentLog struct {
	mu   sync.Mutex
	kept []string
}

func (l *sentLog) logf(format string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.kept = append(l.kept, fmt.Sprintf(format, args...))
}

func (l *sentLog) lines() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.kept)
}
