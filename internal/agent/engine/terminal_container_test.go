package engine

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/agent/runtime"
	"gpuworks.ai/gpuworks/internal/proto"
)

// inspectedLivenessDriver is the liveness driver with docker's run and
// inspect: every container it runs has its own immutable ID, which Run
// returns (docker run's container ID file) and inspect reports.
type inspectedLivenessDriver struct {
	*livenessDriver
	ids map[string]string // container name -> immutable ID of its current incarnation
}

func newInspectedLivenessDriver() *inspectedLivenessDriver {
	return &inspectedLivenessDriver{livenessDriver: newLivenessDriver(), ids: map[string]string{}}
}

func (d *inspectedLivenessDriver) Run(ctx context.Context, ws runtime.WorkloadSpec) (string, error) {
	if _, err := d.livenessDriver.Run(ctx, ws); err != nil {
		return "", err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.ids[ws.Name] = fmt.Sprintf("%064x", d.runs)
	return d.ids[ws.Name], nil
}

// nameOf resolves a container reference the way docker does: by name, or by
// the ID of the container that name currently holds.
func (d *inspectedLivenessDriver) nameOf(ref string) string {
	d.mu.Lock()
	defer d.mu.Unlock()
	for name, id := range d.ids {
		if id == ref {
			return name
		}
	}
	return ref
}

func (d *inspectedLivenessDriver) Status(ctx context.Context, ref string) (runtime.Status, error) {
	return d.livenessDriver.Status(ctx, d.nameOf(ref))
}

func (d *inspectedLivenessDriver) Stop(ctx context.Context, ref string) error {
	return d.livenessDriver.Stop(ctx, d.nameOf(ref))
}

func (d *inspectedLivenessDriver) Remove(ctx context.Context, ref string) error {
	return d.livenessDriver.Remove(ctx, d.nameOf(ref))
}

func (d *inspectedLivenessDriver) Logs(ctx context.Context, ref string, follow bool, tail int) (io.ReadCloser, error) {
	return d.livenessDriver.Logs(ctx, d.nameOf(ref), follow, tail)
}

func (d *inspectedLivenessDriver) InspectWorkload(_ context.Context, ref string) (runtime.WorkloadInspection, error) {
	name := d.nameOf(ref)
	d.mu.Lock()
	defer d.mu.Unlock()
	if _, ok := d.containers[name]; !ok {
		return runtime.WorkloadInspection{}, runtime.ErrContainerNotFound
	}
	return runtime.WorkloadInspection{ContainerID: d.ids[name]}, nil
}

func (d *inspectedLivenessDriver) idOf(name string) string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.ids[name]
}

// A terminal report names the container whose process it ends, by the
// immutable ID the server was told in that container's observation, so the
// server can tell it from a container a later attempt of the same instance
// started (ADR 0110 decision 9). Each start is a new container with its
// own ID; a removal's stopped report names the one it removed.
func TestTerminalReportsNameTheReportedContainer(t *testing.T) {
	driver := newInspectedLivenessDriver()
	e, log := newLivenessEngine(t, driver)
	spec := runningSpec("terminal-names-container", healthyEngine(t))
	name := containerName(spec.UUID)

	serve(t, e, log, spec)
	first := driver.idOf(name)
	driver.exit(name, 3, false)
	e.checkLiveness(context.Background())
	failed := log.waitFor(t, proto.InstFailed, 1)
	if failed[0].ContainerID != first {
		t.Fatalf("failed report names %q, want the exited container %q", failed[0].ContainerID, first)
	}
	waitIdle(t, e, spec.UUID)

	// The replay of a desired state that still runs the instance starts a new
	// container: its end names that one, not the first.
	serve(t, e, log, spec)
	second := driver.idOf(name)
	if second == first {
		t.Fatal("the fake runtime reused a container ID")
	}
	e.SetDesiredFull(context.Background(), nil)
	stopped := log.waitFor(t, proto.InstStopped, 1)
	if stopped[0].ContainerID != second {
		t.Fatalf("stopped report names %q, want the removed container %q", stopped[0].ContainerID, second)
	}
}

// A container whose observation never reached the server is not named: the
// server would hold the previous container and read the report as another
// attempt's. Its terminal report says nothing of its container, as before.
func TestTerminalReportOmitsAContainerTheServerWasNotTold(t *testing.T) {
	driver := newInspectedLivenessDriver()
	log := &statusLog{}
	e := NewWithProber(driver, log.report, slog.Default(), t.TempDir(), injectionProber{},
		WithRuntimeObservationReporter(func() uint64 { return 1 }, func(uint64, proto.InstanceStatus) bool { return false }))
	e.headlessProbeInterval, e.headlessStableChecks, e.healthFailureWindow = time.Millisecond, 1, 0
	t.Cleanup(e.stopHealthProbes)
	spec := runningSpec("terminal-untold-container", healthyEngine(t))

	serve(t, e, log, spec)
	driver.exit(containerName(spec.UUID), 3, false)
	e.checkLiveness(context.Background())
	failed := log.waitFor(t, proto.InstFailed, 1)
	if failed[0].ContainerID != "" {
		t.Fatalf("failed report names %q, a container the server was never told of", failed[0].ContainerID)
	}
}

// An uncertain sleep fails the generation; its report names the container by
// the ID its observation sent, not by the container's name (which the server
// cannot tell from a later container's): the engine refused the sleep yet
// says it sleeps.
func TestUncertainSleepNamesTheReportedContainer(t *testing.T) {
	var refuse atomic.Bool
	engineAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/sleep" && refuse.Load():
			w.WriteHeader(http.StatusInternalServerError)
		case r.URL.Path == "/is_sleeping":
			_, _ = fmt.Fprintf(w, `{"is_sleeping":%t}`, refuse.Load())
		}
	}))
	t.Cleanup(engineAPI.Close)
	driver := newInspectedLivenessDriver()
	e, log := newLivenessEngine(t, driver)
	spec := runningSpec("uncertain-sleep-container", (&sleepHTTPServer{server: engineAPI}).port(t))
	serve(t, e, log, spec)
	started := driver.idOf(containerName(spec.UUID))

	refuse.Store(true)
	spec.Sleepable, spec.DesiredSleep = true, 1
	e.reconcileSleep(context.Background(), spec)
	failed := log.waitFor(t, proto.InstFailed, 1)
	if f := failed[0].RuntimeFailure; f == nil || f.Code != proto.ErrorSleepStateUncertain {
		t.Fatalf("failure = %+v, want an uncertain sleep", failed[0])
	}
	if failed[0].ContainerID != started {
		t.Fatalf("uncertain sleep names %q, want the observed container %q", failed[0].ContainerID, started)
	}
}
