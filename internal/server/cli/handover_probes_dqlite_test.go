//go:build linux && dqlite && hamatrix

package cli

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/healthcheck"
	"gpuworks.ai/gpuworks/internal/testenv/apiwire"
)

// handoverInstance is an instance as GET /api/v1/instances reports it.
type handoverInstance struct {
	UUID         string `json:"uuid"`
	DeploymentID uint   `json:"deployment_id"`
	NodeUUID     string `json:"node_uuid"`
	State        string `json:"state"`
	ContainerID  string `json:"container_id"`
	SleepLevel   int    `json:"sleep_level"`
	DesiredSleep int    `json:"desired_sleep"`
	APIPort      int    `json:"api_port"`
	Ports        []int  `json:"ports"`
	// Message and RuntimeFailure say why an instance failed; they are
	// only reported.
	Message        string          `json:"message"`
	RuntimeFailure json.RawMessage `json:"runtime_failure"`
}

func (c *handoverCluster) instances() ([]handoverInstance, error) {
	var raw json.RawMessage
	if err := c.try(http.MethodGet, "/api/v1/instances", nil, http.StatusOK, &raw); err != nil {
		return nil, err
	}
	var out []handoverInstance
	return out, apiwire.UnmarshalList(raw, &out)
}

// instanceContainers is the prefix the recording runtime gives the
// container of an instance: "recording-" and the agent's container name,
// "gpuworks-" and the first 12 characters of the instance UUID.
const instanceContainers = "recording-gpuworks-"

// containers is every instance container the agents' runtimes run now, by
// the short instance UUID it names, with how many run under that name.
func (c *handoverCluster) containers() map[string]int {
	out := map[string]int{}
	for _, a := range c.agents {
		for _, id := range a.running() {
			short, ok := strings.CutPrefix(id, instanceContainers)
			if !ok || strings.HasPrefix(short, "card-smoke-") {
				continue
			}
			out[short]++
		}
	}
	return out
}

// fleet is what the cluster runs: the instances of each deployment, the
// containers on the agents, and what does not add up between them.
type fleet struct {
	byDeployment map[uint][]handoverInstance
	problems     []string
}

// observe reads the instances and the agents' containers once and reports
// every way they differ from want, the running replicas each deployment
// should have (and the extra deployments theirs): an instance not running, a deployment with more or fewer
// instances than wanted (a duplicate replica or a missing one), a container
// no instance owns (an orphan), an instance with no container, or one
// container started twice.
func (c *handoverCluster) observe(want map[uint]int) (fleet, error) {
	if len(c.extra) > 0 {
		want = maps.Clone(want)
		for id, n := range c.extra {
			if _, ok := want[id]; !ok {
				want[id] = n
			}
		}
	}
	instances, err := c.instances()
	if err != nil {
		return fleet{}, err
	}
	return c.fleetOf(want, instances, c.containers(), hostListener), nil
}

// fleetOf is observe on what it read: the instances, the agents' containers
// by short instance UUID, and listen, the host's listener on a port. A launch
// refused for a taken host port is left out of its deployment once the
// deployment runs a replacement (portRefusals); one whose port the server
// had given to its own instance on that node, or that this test process
// holds, is a problem.
func (c *handoverCluster) fleetOf(want map[uint]int, instances []handoverInstance, containers map[string]int, listen func(int) portListener) fleet {
	f := fleet{byDeployment: map[uint][]handoverInstance{}}
	owned := map[string]bool{}
	for _, inst := range instances {
		short := inst.UUID
		if len(short) > 12 {
			short = short[:12]
		}
		owned[short] = true
		if port := refusedPort(inst); port > 0 {
			r := c.refusals.first(inst, port, instances, listen, c.logf)
			if r.fails() {
				f.problems = append(f.problems, r.failure())
			}
			if replaced(instances, inst.DeploymentID, inst.UUID) {
				continue
			}
		}
		f.byDeployment[inst.DeploymentID] = append(f.byDeployment[inst.DeploymentID], inst)
	}
	for id, n := range want {
		got := f.byDeployment[id]
		if len(got) != n {
			f.problems = append(f.problems, fmt.Sprintf("deployment %d has %d instances, want %d", id, len(got), n))
		}
		for _, inst := range got {
			if inst.State != "running" || inst.ContainerID == "" {
				f.problems = append(f.problems, fmt.Sprintf("instance %s of deployment %d is %s (container %q, message %q, runtime failure %s)", inst.UUID, id, inst.State, inst.ContainerID, inst.Message, inst.RuntimeFailure))
			}
		}
	}
	for id, got := range f.byDeployment {
		if _, ok := want[id]; !ok {
			f.problems = append(f.problems, fmt.Sprintf("deployment %d still has %d instances", id, len(got)))
		}
	}
	for short, n := range containers {
		if !owned[short] {
			f.problems = append(f.problems, fmt.Sprintf("container %s%s belongs to no instance", instanceContainers, short))
		}
		if n > 1 {
			f.problems = append(f.problems, fmt.Sprintf("container %s%s runs %d times", instanceContainers, short, n))
		}
	}
	for _, inst := range instances {
		short := inst.UUID
		if len(short) > 12 {
			short = short[:12]
		}
		if inst.State == "running" && containers[short] == 0 {
			f.problems = append(f.problems, fmt.Sprintf("running instance %s has no container on any agent", inst.UUID))
		}
	}
	slices.Sort(f.problems)
	return f
}

// settled waits until the fleet is what want says, and returns it.
func (c *handoverCluster) settled(t *testing.T, want map[uint]int, bound time.Duration) (fleet, error) {
	t.Helper()
	var f fleet
	var err error
	for deadline := time.Now().Add(bound); ; time.Sleep(time.Second) {
		f, err = c.observe(want)
		if err == nil && len(f.problems) == 0 {
			return f, nil
		}
		if time.Now().After(deadline) {
			if err != nil {
				return f, err
			}
			return f, fmt.Errorf("the fleet did not settle within %s: %s", bound, strings.Join(f.problems, "; "))
		}
	}
}

// uuids is the instance UUIDs of deployment id, sorted.
func (f fleet) uuids(id uint) []string {
	var out []string
	for _, inst := range f.byDeployment[id] {
		out = append(out, inst.UUID)
	}
	slices.Sort(out)
	return out
}

// handoverModel registers one model directory on every agent's node and
// returns the model's id.
func (c *handoverCluster) handoverModel(t *testing.T) uint {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "model")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte(`{"model_type":"qwen3","architectures":["Qwen3ForCausalLM"],"max_position_embeddings":2048}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "model.safetensors"), []byte("fixture"), 0o644); err != nil {
		t.Fatal(err)
	}
	var id uint
	for _, a := range c.agents {
		var model struct {
			ID uint `json:"id"`
		}
		body := map[string]any{"node_uuid": a.uuid, "path": dir, "name": "handover-model", "source_id": "handover-model"}
		var err error
		for deadline := time.Now().Add(time.Minute); ; time.Sleep(time.Second) {
			if err = c.try(http.MethodPost, "/api/v1/models/local", body, 0, &model); err == nil {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("register the model on %s: %v", a.name, err)
			}
		}
		if id != 0 && model.ID != id {
			t.Fatalf("one model directory registered as models %d and %d", id, model.ID)
		}
		id = model.ID
	}
	c.handoverModelID = id
	return id
}

// deploy creates a one-replica deployment of model with the health check on
// and returns its id.
func (c *handoverCluster) deploy(t *testing.T, model uint, name string) (uint, error) {
	t.Helper()
	var dep struct {
		ID uint `json:"id"`
	}
	on := true
	body := map[string]any{
		"model_id": model, "placement_mode": "auto", "node_uuid": c.agents[0].uuid, "served_name": name, "engine": "vllm",
		"image": "gpuworks/fake-engine:test", "quick_params": map[string]any{"max_model_len": 128}, "health_check": on, "sleepable": true,
	}
	err := c.try(http.MethodPost, "/api/v1/deployments", body, http.StatusCreated, &dep)
	return dep.ID, err
}

// probe is one row's check after a leadership change: nil when the row's
// work went on under the new leader.
type probe struct {
	row   string
	check func(t *testing.T, since time.Time) error
}

// c11Window holds C11's takeover-relative round bound and polling deadline.
// deadline is computed once at initialization and extended only when a newer
// leadership term actually starts, so a quiet poll loop always terminates.
type c11Window struct {
	led       time.Time
	termSince time.Time
	bound     time.Time
	deadline  time.Time
}

func newC11Window(initialLed, since, latest, now time.Time) c11Window {
	w := c11Window{led: initialLed, termSince: since}
	if latest.After(w.led) {
		w.led = latest
		w.termSince = latest.Add(-time.Second)
	}
	w.bound, w.deadline = c11Bounds(w.led, now)
	return w
}

func (w *c11Window) advance(latest, now time.Time) bool {
	if !latest.After(w.led) {
		return false
	}
	w.led = latest
	w.termSince = latest.Add(-time.Second)
	var nextDeadline time.Time
	w.bound, nextDeadline = c11Bounds(w.led, now)
	if nextDeadline.After(w.deadline) {
		w.deadline = nextDeadline
	}
	return true
}

func c11Bounds(led, now time.Time) (bound, deadline time.Time) {
	bound = led.Add(time.Minute + 15*time.Second)
	deadline = bound.Add(5 * time.Second)
	if late := now.Add(30 * time.Second); late.After(deadline) {
		deadline = late
	}
	return bound, deadline
}

// rowProbes are the checks of the rows a scenario can observe from outside
// the cluster, against the long-lived deployment watched. Each leaves the
// fleet as it found it.
func (c *handoverCluster) rowProbes(model, watched uint) []probe {
	return []probe{
		{"C11", func(t *testing.T, since time.Time) error {
			// The new leader's health check, whose records live in the
			// leader's memory, checks the watched deployment within one
			// round (healthcheck.Interval) of taking over and finds it ok:
			// every check recorded after the event is ok, the first of the
			// active leader's term within one round of its takeover, and the
			// status read is never no_replica (a no_replica result is not kept
			// in the history, so only a read can see it; a failed or timeout
			// one is, with its time). If leadership moved again after the
			// initial takeover (c.ledAt), the round bound is measured from the
			// latest leadership term start so the active leader's in-memory
			// history is judged against its own takeover. The replica ran
			// throughout. The history is judged when read, so the probe may
			// run after the round is over; it runs first among the probes,
			// before any of them sleeps or scales the deployment.
			win := newC11Window(c.ledAt, since, c.latestTermStart(since), time.Now())
			if win.led.After(c.ledAt) {
				t.Logf("C11: leadership moved again at %s (after initial %s); measuring one round from latest takeover", win.led.Format(wallClock), c.ledAt.Format(wallClock))
			}
			var last string
			for {
				if prev := win.led; win.advance(c.latestTermStart(since), time.Now()) {
					t.Logf("C11: leadership moved again at %s (after previous %s); measuring one round from latest takeover", win.led.Format(wallClock), prev.Format(wallClock))
				}
				var dep struct {
					Health struct {
						Status string `json:"status"`
						Recent []struct {
							AtMS         int64  `json:"at_ms"`
							Status       string `json:"status"`
							HTTPStatus   int    `json:"http_status"`
							Message      string `json:"message"`
							InstanceUUID string `json:"instance_uuid"`
						} `json:"recent"`
					} `json:"health"`
				}
				err := c.try(http.MethodGet, fmt.Sprintf("/api/v1/deployments/%d", watched), nil, http.StatusOK, &dep)
				switch {
				case err != nil:
					last = err.Error()
				case dep.Health.Status == "no_replica":
					return fmt.Errorf("the health check reports the watched deployment no_replica after the change, its replica running throughout")
				case len(dep.Health.Recent) == healthcheck.RecentSize && dep.Health.Recent[0].AtMS > win.termSince.UnixMilli():
					// A new leader's history starts with its own first check,
					// after the change; only a full history can have lost
					// the checks since.
					return fmt.Errorf("the health history no longer reaches back to the change (oldest of %d checks %s), so the first check after it is not known", len(dep.Health.Recent), time.UnixMilli(dep.Health.Recent[0].AtMS).Format(time.TimeOnly))
				default:
					var first time.Time
					for _, p := range dep.Health.Recent {
						if p.AtMS <= since.UnixMilli() {
							continue
						}
						if p.Status != "ok" {
							return fmt.Errorf("a health check at %s, after the change, ended %s (HTTP %d, instance %s, message %q), the replica running throughout",
								time.UnixMilli(p.AtMS).Format("15:04:05.000"), p.Status, p.HTTPStatus, p.InstanceUUID, p.Message)
						}
						if p.AtMS > win.termSince.UnixMilli() && first.IsZero() {
							first = time.UnixMilli(p.AtMS)
						}
					}
					switch {
					case first.IsZero():
						last = fmt.Sprintf("status %s, %d recent checks, none after the takeover at %s", dep.Health.Status, len(dep.Health.Recent), win.led.Format(time.TimeOnly))
					case first.After(win.bound):
						return fmt.Errorf("the first health check after the change ran %s after the new leader took over, more than one round", first.Sub(win.led).Round(time.Second))
					default:
						return nil
					}
				}
				if time.Now().After(win.deadline) {
					return fmt.Errorf("no health check within one round of the new leader taking over at %s: %s", win.led.Format(time.TimeOnly), last)
				}
				time.Sleep(time.Second)
			}
		}},
		{"C1", func(t *testing.T, since time.Time) error {
			// The deployment that ran before keeps its instance, and a new
			// one is placed, runs and is removed by the new leader.
			before, err := c.settled(t, map[uint]int{watched: 1}, 2*time.Minute)
			if err != nil {
				return err
			}
			id, err := c.deploy(t, model, fmt.Sprintf("handover-%d", time.Now().UnixNano()))
			if err != nil {
				return fmt.Errorf("create a deployment: %w", err)
			}
			if _, err := c.settled(t, map[uint]int{watched: 1, id: 1}, 2*time.Minute); err != nil {
				return fmt.Errorf("the new deployment: %w", err)
			}
			if err := c.try(http.MethodDelete, fmt.Sprintf("/api/v1/deployments/%d", id), nil, 0, nil); err != nil {
				return fmt.Errorf("delete the new deployment: %w", err)
			}
			after, err := c.settled(t, map[uint]int{watched: 1}, 2*time.Minute)
			if err != nil {
				return fmt.Errorf("after deleting the new deployment: %w", err)
			}
			if !slices.Equal(before.uuids(watched), after.uuids(watched)) {
				return fmt.Errorf("the watched deployment's instances changed from %v to %v", before.uuids(watched), after.uuids(watched))
			}
			return nil
		}},
		{"C2", func(t *testing.T, since time.Time) error {
			before, err := c.settled(t, map[uint]int{watched: 1}, 2*time.Minute)
			if err != nil {
				return err
			}
			path := fmt.Sprintf("/api/v1/deployments/%d/replicas", watched)
			if err := c.try(http.MethodPut, path, map[string]any{"replicas": 2}, 0, nil); err != nil {
				return fmt.Errorf("scale to 2: %w", err)
			}
			grown, err := c.settled(t, map[uint]int{watched: 2}, 2*time.Minute)
			if err != nil {
				return fmt.Errorf("scaled to 2: %w", err)
			}
			for _, kept := range before.uuids(watched) {
				if !slices.Contains(grown.uuids(watched), kept) {
					return fmt.Errorf("scaling up replaced instance %s: %v", kept, grown.uuids(watched))
				}
			}
			if err := c.try(http.MethodPut, path, map[string]any{"replicas": 1}, 0, nil); err != nil {
				return fmt.Errorf("scale to 1: %w", err)
			}
			if _, err := c.settled(t, map[uint]int{watched: 1}, 2*time.Minute); err != nil {
				return fmt.Errorf("scaled back to 1: %w", err)
			}
			return nil
		}},
		{"C3", func(t *testing.T, since time.Time) error {
			if _, err := c.settled(t, map[uint]int{watched: 1}, 2*time.Minute); err != nil {
				return err
			}
			if err := c.sleepLevel(watched, "sleep", 1); err != nil {
				return err
			}
			return c.sleepLevel(watched, "wake", 0)
		}},
		{"D3", func(t *testing.T, since time.Time) error {
			for _, a := range c.agents {
				var listing struct {
					Total int `json:"total"`
				}
				path := "/api/v1/nodes/" + a.uuid + "/fs?path=" + a.stateDir
				var err error
				for deadline := time.Now().Add(time.Minute); ; time.Sleep(time.Second) {
					if err = c.try(http.MethodGet, path, nil, http.StatusOK, &listing); err == nil && listing.Total > 0 {
						break
					}
					if time.Now().After(deadline) {
						return fmt.Errorf("list %s's state directory: %v (total %d)", a.name, err, listing.Total)
					}
				}
			}
			return nil
		}},
		{"O4", func(t *testing.T, since time.Time) error {
			// The agents' metric batches keep arriving: some member stores a
			// host sample of each node taken after the change.
			for _, a := range c.agents {
				var newest int64
				for deadline := time.Now().Add(2 * time.Minute); newest <= since.UnixMilli(); time.Sleep(2 * time.Second) {
					newest = c.newestHostSample(a)
					if time.Now().After(deadline) {
						return fmt.Errorf("no host sample of %s after the change (newest %s)", a.name, time.UnixMilli(newest).Format(time.RFC3339))
					}
				}
			}
			return nil
		}},
	}
}

// sleepLevel orders the watched deployment to sleep or wake and waits for
// its instance to reach level.
func (c *handoverCluster) sleepLevel(id uint, action string, level int) error {
	path := fmt.Sprintf("/api/v1/deployments/%d/%s", id, action)
	if err := c.retryUnavailable(http.MethodPost, path, nil, 0, nil, time.Minute); err != nil {
		return fmt.Errorf("%s: %w", action, err)
	}
	var last []handoverInstance
	for deadline := time.Now().Add(2 * time.Minute); time.Now().Before(deadline); time.Sleep(time.Second) {
		instances, err := c.instances()
		if err != nil {
			continue
		}
		last = last[:0]
		done := false
		for _, inst := range instances {
			if inst.DeploymentID == id {
				last = append(last, inst)
				done = inst.SleepLevel == level && inst.State == "running"
			}
		}
		if done && len(last) == 1 {
			return nil
		}
	}
	return fmt.Errorf("%s: the instance did not reach sleep level %d: %+v", action, level, last)
}

// newestHostSample is the time of the newest host memory sample of a's node
// that any live member stores, in Unix milliseconds. Metrics are a member's
// own data, so every member is asked.
func (c *handoverCluster) newestHostSample(a *handoverAgent) int64 {
	var newest int64
	end := time.Now()
	query := fmt.Sprintf("/api/v1/metrics/query?metric=gpuworks_node_mem_used_bytes&start=%d&end=%d&step=5s", end.Add(-5*time.Minute).UnixMilli(), end.Add(time.Minute).UnixMilli())
	for _, m := range c.live() {
		var raw json.RawMessage
		if err := c.tryOn(m, http.MethodGet, query, nil, http.StatusOK, &raw); err != nil {
			continue
		}
		var series []struct {
			Labels map[string]string `json:"labels"`
			Points [][2]float64      `json:"points"`
		}
		if apiwire.UnmarshalList(raw, &series) != nil {
			continue
		}
		for _, s := range series {
			if node := s.Labels["node"]; node != a.uuid && node != a.name {
				continue
			}
			for _, p := range s.Points {
				newest = max(newest, int64(p[0]))
			}
		}
	}
	return newest
}

// createdSince is how many instances deployment id's timeline records
// created after since: a replica created twice shows here even when one of
// the two was removed again before anyone looked.
func (c *handoverCluster) createdSince(id uint, since time.Time) (int, error) {
	var raw json.RawMessage
	if err := c.try(http.MethodGet, fmt.Sprintf("/api/v1/deployments/%d/events?limit=200", id), nil, http.StatusOK, &raw); err != nil {
		return 0, err
	}
	var events []struct {
		Code      string    `json:"code"`
		CreatedAt time.Time `json:"created_at"`
	}
	if err := apiwire.UnmarshalCursorPage(raw, &events); err != nil {
		return 0, err
	}
	n := 0
	for _, ev := range events {
		if ev.Code == "INSTANCE_CREATED" && ev.CreatedAt.After(since) {
			n++
		}
	}
	return n, nil
}
