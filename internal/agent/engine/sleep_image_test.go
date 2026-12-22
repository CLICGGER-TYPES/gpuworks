package engine

import (
	"context"
	"log/slog"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/agent/gpu"
	"gpuworks.ai/gpuworks/internal/agent/runtime"
	"gpuworks.ai/gpuworks/internal/proto"
)

func TestLegacyAscendL2OrderIsRejectedBeforeTouchingTheEngine(t *testing.T) {
	for _, cur := range []int{0, proto.SleepLevelL1} {
		h := newSleepHTTPServer(t)
		var report proto.InstanceStatus
		e := NewWithProber(&headlessTestDriver{}, func(status proto.InstanceStatus) { report = status }, slog.Default(), t.TempDir(), &gpu.FixedProber{VendorName: "ascend"})
		spec := proto.InstanceDesiredState{
			UUID: "legacy", Sleepable: true, APIPort: h.port(t), DesiredSleep: proto.SleepLevelL2,
			Image: "gpuworks/gpuworks-runner:cann9.1-910b-vllm0.26.0rc1-r2",
		}
		e.setSleepLevelLocked(spec.UUID, cur)
		e.reconcileSleep(context.Background(), spec)
		if len(h.calls) != 0 || report.State != proto.InstRunning || report.Phase != proto.PhaseSleep ||
			report.SleepLevel != cur || report.SleepTarget == nil || *report.SleepTarget != proto.SleepLevelL2 || report.Message == "" {
			t.Fatalf("refusal at level %d: calls=%v status=%+v", cur, h.calls, report)
		}
	}
}

const brokenRunnerDigest = "sha256:7f35ff81a5b3ac1c34452d6caad6400134b4641728d163b9b01138a4853b008d"

type retaggedObservationDriver struct {
	*inspectedLivenessDriver
	imageID string
}

func (d *retaggedObservationDriver) InspectWorkload(ctx context.Context, ref string) (runtime.WorkloadInspection, error) {
	got, err := d.inspectedLivenessDriver.InspectWorkload(ctx, ref)
	if err != nil {
		return got, err
	}
	d.mu.Lock()
	got.ImageID = d.imageID
	d.mu.Unlock()
	return got, nil
}

func (d *retaggedObservationDriver) InspectImage(_ context.Context, ref string) (runtime.ImageInspection, error) {
	d.mu.Lock()
	imageID := d.imageID
	d.mu.Unlock()
	return runtime.ImageInspection{ID: imageID}, nil
}

func newRetaggedObservationDriver() *retaggedObservationDriver {
	return &retaggedObservationDriver{inspectedLivenessDriver: newInspectedLivenessDriver(), imageID: brokenRunnerDigest}
}

// sleepCalls are the engine sleep/wake orders a test's HTTP fixture saw, as
// opposed to health and readiness probes.
func sleepCalls(h *sleepHTTPServer) []string {
	var out []string
	for _, call := range h.calls {
		if strings.HasPrefix(call, "POST /sleep") || strings.HasPrefix(call, "POST /wake_up") {
			out = append(out, call)
		}
	}
	return out
}

// A failed runtime observation report during adoption must not let an outdated
// L2 order reach a private alias of a known-broken runner: the locally
// inspected digest is kept for this process epoch even though the server never
// received it.
func TestFailedObservationReportKeepsLocalRetaggedImageGuard(t *testing.T) {
	driver := newRetaggedObservationDriver()
	engineAPI := newSleepHTTPServer(t)
	spec := runningSpec("retagged-l2", engineAPI.port(t))
	spec.Sleepable = true
	spec.Image = "registry.local/private/runner:my-alias"
	// The agent restarted and finds the legacy container already running.
	name := containerName(spec.UUID)
	driver.mu.Lock()
	driver.containers[name] = &livenessContainer{running: true}
	driver.ids[name] = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	driver.mu.Unlock()

	log := &statusLog{}
	e := NewWithProber(driver, log.report, slog.Default(), t.TempDir(), injectionProber{},
		WithRuntimeObservationReporter(func() uint64 { return 1 }, func(uint64, proto.InstanceStatus) bool { return false }))
	e.headlessProbeInterval, e.headlessStableChecks, e.healthFailureWindow = time.Millisecond, 1, 0
	t.Cleanup(e.stopHealthProbes)

	serve(t, e, log, spec)
	waitIdle(t, e, spec.UUID)

	e.mu.Lock()
	imageID := e.processOfLocked(spec.UUID).imageID
	e.mu.Unlock()
	if imageID != brokenRunnerDigest {
		t.Fatalf("inspected image identity = %q, want %q", imageID, brokenRunnerDigest)
	}
	// Adoption prewarms the engine (L1 sleep then wake); only a later L2
	// order must add no engine sleep/wake call.
	engineAPI.calls = nil

	spec.DesiredSleep = proto.SleepLevelL2
	e.reconcileSleep(context.Background(), spec)
	if calls := sleepCalls(engineAPI); len(calls) != 0 {
		t.Fatalf("legacy L2 order reached the engine: calls=%v", calls)
	}
	e.mu.Lock()
	containerID := e.processOfLocked(spec.UUID).containerID
	e.mu.Unlock()
	if containerID != "" {
		t.Fatalf("failed observation report recorded terminal container ID %q", containerID)
	}
	last := log.snapshot()
	if len(last) == 0 {
		t.Fatal("no sleep failure report")
	}
	status := last[len(last)-1]
	if status.State != proto.InstRunning || status.SleepLevel != 0 || status.SleepTarget == nil || *status.SleepTarget != proto.SleepLevelL2 {
		t.Fatalf("status = %+v, want original level and failed L2 target", status)
	}
}

// A replacement container under the same instance UUID is a new process and
// must not inherit the previous inspected image digest.
func TestReplacementProcessDoesNotInheritInspectedImage(t *testing.T) {
	driver := newRetaggedObservationDriver()
	log := &statusLog{}
	e := NewWithProber(driver, log.report, slog.Default(), t.TempDir(), injectionProber{},
		WithRuntimeObservationReporter(func() uint64 { return 1 }, func(uint64, proto.InstanceStatus) bool { return false }))
	e.headlessProbeInterval, e.headlessStableChecks, e.healthFailureWindow = time.Millisecond, 1, 0
	t.Cleanup(e.stopHealthProbes)

	engineAPI := newSleepHTTPServer(t)
	spec := runningSpec("retagged-replaced", engineAPI.port(t))
	spec.Sleepable = true
	spec.Image = "registry.local/private/runner:my-alias"
	serve(t, e, log, spec)
	waitIdle(t, e, spec.UUID)
	e.mu.Lock()
	firstImageID := e.processOfLocked(spec.UUID).imageID
	e.mu.Unlock()
	if firstImageID != brokenRunnerDigest {
		t.Fatalf("first process image identity = %q, want %q", firstImageID, brokenRunnerDigest)
	}

	driver.mu.Lock()
	name := containerName(spec.UUID)
	driver.containers[name] = &livenessContainer{running: true}
	driver.ids[name] = "abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789"
	driver.imageID = newImageID
	driver.mu.Unlock()
	driver.exit(name, 3, false)
	e.checkLiveness(context.Background())
	log.waitFor(t, proto.InstFailed, 1)
	waitIdle(t, e, spec.UUID)
	if driver.exists(name) {
		t.Fatal("failed container was not reclaimed before replacement")
	}

	// Start a replacement container in the same UUID with a benign image. The
	// previous process's inspected digest must not survive its removal.
	driver.mu.Lock()
	delete(driver.ids, name)
	driver.mu.Unlock()
	serve(t, e, log, spec)
	waitIdle(t, e, spec.UUID)
	e.mu.Lock()
	imageID := e.processOfLocked(spec.UUID).imageID
	e.mu.Unlock()
	if imageID != newImageID {
		t.Fatalf("replacement image identity = %q, want %q", imageID, newImageID)
	}
}

// Waking an existing L2 sleeper is unaffected by the local retagged-image
// guard: only a new L2 sleep order is refused.
func TestLegacyGuardStillAllowsWakingExistingL2Sleeper(t *testing.T) {
	engineAPI := newSleepHTTPServer(t)
	engineAPI.body["/is_sleeping"] = `{"is_sleeping":true}`
	var reports []proto.InstanceStatus
	e := NewWithProber(&headlessTestDriver{}, func(status proto.InstanceStatus) { reports = append(reports, status) }, slog.Default(), t.TempDir(), &gpu.FixedProber{VendorName: "ascend"})
	spec := proto.InstanceDesiredState{
		UUID: "legacy-wake", Sleepable: true, APIPort: engineAPI.port(t), DesiredSleep: proto.SleepLevelL2,
		Image: "gpuworks/gpuworks-runner:cann9.1-910b-vllm0.26.0rc1-r2",
	}
	e.mu.Lock()
	e.processLocked(spec.UUID).sleepLevel = proto.SleepLevelL2
	e.processLocked(spec.UUID).sleepKnown = true
	e.processLocked(spec.UUID).imageID = brokenRunnerDigest
	e.mu.Unlock()
	spec.DesiredSleep = 0
	e.reconcileSleep(context.Background(), spec)
	want := []string{"POST /wake_up?tags=weights", "POST /collective_rpc", "POST /wake_up?tags=kv_cache", "POST /reset_prefix_cache"}
	if strings.Join(engineAPI.calls, ",") != strings.Join(want, ",") {
		t.Fatalf("wake calls=%v, want staged L2 wake %v", engineAPI.calls, want)
	}
	if len(reports) == 0 || reports[len(reports)-1].SleepLevel != 0 {
		t.Fatalf("wake reports=%+v", reports)
	}
}
