package store

import (
	"encoding/json"
	"errors"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

// Container IDs as docker reports them: the full 64 hexadecimal characters
// `docker run --cidfile` writes, which is the handle Run returns and what
// `docker inspect` reports as the container's Id.
const (
	endedContainer   = "1111111111111111111111111111111111111111111111111111111111111111"
	runningContainer = "2222222222222222222222222222222222222222222222222222222222222222"
)

// observedContainer is the observation the agent sends for a container it
// started or adopted, as collectRuntimeObservation fills it.
func observedContainer(id string) *proto.InstanceRuntimeObservation {
	return &proto.InstanceRuntimeObservation{
		Runtime: "docker",
		Container: proto.RuntimeContainerObservation{
			Status: proto.ObservationObserved, ObservedAtUnixMS: 1, ContainerID: id,
			Entrypoint: []string{}, Cmd: []string{}, Args: []string{}, Env: map[string]string{}, Mounts: []proto.RuntimeMountObservation{}, Devices: []string{},
		},
		Image:   proto.RuntimeImageObservation{Status: proto.ObservationUnknown, Reason: proto.ObservationReasonNotCollected, Entrypoint: []string{}, Cmd: []string{}, Env: map[string]string{}, Volumes: []string{}},
		Process: proto.RuntimeProcessObservation{Status: proto.ObservationUnknown, Reason: proto.ObservationReasonNotCollected},
	}
}

// containerNameOf is the agent's deterministic container name for uuid
// (agent/engine containerName).
func containerNameOf(uuid string) string { return "gpuworks-" + uuid[:12] }

// startShape is what the running report of a started container carries in
// container_id: the handle Run returned (a docker start: the full ID) or the
// container's name (an adopted container: the agent looked it up by name).
type startShape int

const (
	dockerStarted startShape = iota
	adopted
)

// runningInstance is a row the agent started (or adopted) on cards 0 and 1,
// with the container's observation and its running report written as the
// agent sends them: the observation first, then running.
func runningInstance(t *testing.T, st *Store, uuid, container string, shape startShape) (*Instance, uint) {
	t.Helper()
	node := Node{UUID: "node-" + uuid, Name: uuid}
	if err := st.DB().Create(&node).Error; err != nil {
		t.Fatal(err)
	}
	inst, err := st.CreateInstance(&Instance{UUID: uuid, NodeID: node.ID, State: proto.InstPending, GPUIndexes: "[0,1]"})
	if err != nil {
		t.Fatal(err)
	}
	reported := container
	if shape == adopted {
		reported = containerNameOf(uuid)
	}
	for _, report := range []proto.InstanceStatus{
		{UUID: uuid, RuntimeObservation: observedContainer(container)},
		{UUID: uuid, State: proto.InstRunning, ContainerID: reported, DirectAddr: "127.0.0.1:8000"},
	} {
		if err := st.UpdateInstanceStatusFromNode(node.ID, report); err != nil {
			t.Fatal(err)
		}
	}
	return inst, node.ID
}

func terminalReport(uuid, state, container string) proto.InstanceStatus {
	report := proto.InstanceStatus{UUID: uuid, State: state, ContainerID: container}
	if state == proto.InstFailed {
		report.Message = "container exited while running (code 3)"
		report.RuntimeFailure = &proto.RuntimeFailure{Code: proto.ErrorContainerExited, Phase: proto.PhaseServing}
	}
	return report
}

func openTerminalStore(t *testing.T, name string) *Store {
	t.Helper()
	st, err := Open(memdb.DSN(t, name), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

// eventParams is the params of the instance's events with code.
func eventParams(t *testing.T, st *Store, inst *Instance, code string) []map[string]any {
	t.Helper()
	events, err := st.InstanceEvents(inst.ID, 100)
	if err != nil {
		t.Fatal(err)
	}
	var out []map[string]any
	for _, ev := range events {
		var params map[string]any
		if ev.Code == code && json.Unmarshal([]byte(ev.Data), &params) == nil {
			out = append(out, params)
		}
	}
	return out
}

// statusEvents is the instance's INSTANCE_STATUS_UPDATED events that
// recorded state.
func statusEvents(t *testing.T, st *Store, inst *Instance, state string) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, params := range eventParams(t, st, inst, instanceEventStatusUpdated) {
		if params["state"] == state {
			out = append(out, params)
		}
	}
	return out
}

// A failed or stopped report queued in an ended session can be written after
// the replay restarted the instance on the new session. It names the
// container it ended, which is not the one the row now holds: the row stays
// running, and the report is kept as an event of its own with its reason
// (ADR 0110 decision 9). The same report naming the row's container ends it as
// before. Both shapes a running row has: a docker start (container_id is the
// full ID Run returned) and an adopted container (container_id is the name).
func TestLateTerminalReportOfAnEarlierContainerLeavesTheRestartedRow(t *testing.T) {
	for _, shape := range []struct {
		name  string
		shape startShape
	}{{"docker start", dockerStarted}, {"adopted", adopted}} {
		for _, state := range []string{proto.InstFailed, proto.InstStopped} {
			t.Run(shape.name+"/"+state, func(t *testing.T) {
				st := openTerminalStore(t, "late-terminal")
				uuid := "late-terminal-0123456789"
				inst, nodeID := runningInstance(t, st, uuid, runningContainer, shape.shape)

				if err := st.UpdateInstanceStatusFromNode(nodeID, terminalReport(uuid, state, endedContainer)); err != nil {
					t.Fatal(err)
				}
				got, _ := st.InstanceByUUID(uuid)
				if got.State != proto.InstRunning || got.FailedAt != nil || got.RuntimeFailure != "" || got.DirectAddr != "127.0.0.1:8000" {
					t.Fatalf("an earlier container's %s report changed the restarted row: state=%q failed_at=%v failure=%q addr=%q", state, got.State, got.FailedAt, got.RuntimeFailure, got.DirectAddr)
				}
				ended := eventParams(t, st, inst, instanceEventEarlierAttemptEnded)
				if len(ended) != 1 || ended[0]["container_id"] != endedContainer || ended[0]["state"] != state {
					t.Fatalf("earlier-attempt events = %+v, want the late %s report recorded once with its container", ended, state)
				}
				if state == proto.InstFailed && EventFailure(ended[0]) == nil {
					t.Fatalf("the late failure's reason was not recorded: %+v", ended[0])
				}
				if got := statusEvents(t, st, inst, state); len(got) != 0 {
					t.Fatalf("the late report was recorded as a %s state of the instance: %+v", state, got)
				}

				if err := st.UpdateInstanceStatusFromNode(nodeID, terminalReport(uuid, state, runningContainer)); err != nil {
					t.Fatal(err)
				}
				got, _ = st.InstanceByUUID(uuid)
				if got.State != state {
					t.Fatalf("the running container's %s report left the row %q", state, got.State)
				}
				if state == proto.InstFailed && (got.FailedAt == nil || got.RuntimeFailure == "") {
					t.Fatalf("the running container's failure was not recorded: %+v", got)
				}
			})
		}
	}
}

// Only a report naming an immutable container ID is compared with the row.
// An agent that predates the ID reports its uncertain sleep with the
// container's name; against a docker-started row, whose container_id and
// observation both hold the full ID, that name matches neither, and the
// failure still applies (as does any report naming no container). A row with
// no observed container cannot tell attempts apart, so a report naming an
// ID applies too.
func TestTerminalReportAppliesWhenItCannotBeTold(t *testing.T) {
	for name, tc := range map[string]struct {
		observe bool
		report  func(uuid string) proto.InstanceStatus
	}{
		"older agent's uncertain sleep names the container": {observe: true, report: func(uuid string) proto.InstanceStatus {
			return proto.InstanceStatus{UUID: uuid, State: proto.InstFailed, ContainerID: containerNameOf(uuid), Phase: proto.PhaseSleep,
				Message: "sleep level uncertain after x", RuntimeFailure: &proto.RuntimeFailure{Code: proto.ErrorSleepStateUncertain, Phase: proto.PhaseSleep}}
		}},
		"failed names no container":  {observe: true, report: func(uuid string) proto.InstanceStatus { return terminalReport(uuid, proto.InstFailed, "") }},
		"stopped names no container": {observe: true, report: func(uuid string) proto.InstanceStatus { return terminalReport(uuid, proto.InstStopped, "") }},
		"row has no observation":     {report: func(uuid string) proto.InstanceStatus { return terminalReport(uuid, proto.InstFailed, endedContainer) }},
	} {
		t.Run(name, func(t *testing.T) {
			st := openTerminalStore(t, "terminal-applies")
			uuid := "applies-0123456789ab"
			node := Node{UUID: "node-" + uuid, Name: uuid}
			if err := st.DB().Create(&node).Error; err != nil {
				t.Fatal(err)
			}
			if _, err := st.CreateInstance(&Instance{UUID: uuid, NodeID: node.ID, State: proto.InstPending}); err != nil {
				t.Fatal(err)
			}
			reports := []proto.InstanceStatus{{UUID: uuid, State: proto.InstRunning, ContainerID: runningContainer}}
			if tc.observe {
				reports = append([]proto.InstanceStatus{{UUID: uuid, RuntimeObservation: observedContainer(runningContainer)}}, reports...)
			}
			report := tc.report(uuid)
			for _, r := range append(reports, report) {
				if err := st.UpdateInstanceStatusFromNode(node.ID, r); err != nil {
					t.Fatal(err)
				}
			}
			if got, _ := st.InstanceByUUID(uuid); got.State != report.State {
				t.Fatalf("state = %q, want %q", got.State, report.State)
			}
		})
	}
}

// The late report's event is not a state of the instance: the scheduling
// timeline keeps the restarted instance holding its cards to the end of the
// window, and the usage report does not count it as having reached failed.
func TestLateTerminalReportIsNotAStateOfTheInstance(t *testing.T) {
	st := openTerminalStore(t, "late-terminal-derived")
	from := time.Now().UTC().Add(-time.Second)
	uuid := "late-derived-0123456789"
	inst, nodeID := runningInstance(t, st, uuid, runningContainer, dockerStarted)
	if err := st.UpdateInstanceStatusFromNode(nodeID, terminalReport(uuid, proto.InstFailed, endedContainer)); err != nil {
		t.Fatal(err)
	}
	if got := eventParams(t, st, inst, instanceEventEarlierAttemptEnded); len(got) != 1 {
		t.Fatalf("precondition: earlier-attempt events = %+v", got)
	}
	to := time.Now().UTC().Add(time.Second)

	insts, events, err := st.ResidencyInputs([]uint{nodeID}, from)
	if err != nil {
		t.Fatal(err)
	}
	if len(insts) != 1 {
		t.Fatalf("residency instances = %+v", insts)
	}
	segments := DeriveResidency(insts[0], events[insts[0].EventsOf()], from, to)
	if len(segments) == 0 {
		t.Fatal("the running instance holds no cards on the timeline")
	}
	last := segments[len(segments)-1]
	if last.State != ResidencyAwake || !last.To.Equal(to) {
		t.Fatalf("the running instance's residency ends at %v as %q, want awake to the window's end %v: %+v", last.To, last.State, to, segments)
	}

	lifecycle, err := st.usageLifecycle(from, to)
	if err != nil {
		t.Fatal(err)
	}
	for _, ev := range lifecycle {
		if ev.InstanceUUID == uuid && ev.State == proto.InstFailed {
			t.Fatalf("the usage report counts the running instance as failed: %+v", lifecycle)
		}
	}
}

// The comparison is part of the UPDATE: a report decided against a row that
// a newer container's observation replaced between the read and the write is
// not written, and the report is decided again against a fresh read, where it
// is an earlier container's report.
func TestLateTerminalReportLosesToAnObservationWrittenAfterItsRead(t *testing.T) {
	st := openTerminalStore(t, "late-terminal-race")
	uuid := "late-race-0123456789"
	inst, nodeID := runningInstance(t, st, uuid, endedContainer, dockerStarted)
	stale, _ := st.InstanceByUUID(uuid)
	// The new session's agent restarted the instance in between.
	for _, report := range []proto.InstanceStatus{
		{UUID: uuid, RuntimeObservation: observedContainer(runningContainer)},
		{UUID: uuid, State: proto.InstRunning, ContainerID: runningContainer},
	} {
		if err := st.UpdateInstanceStatusFromNode(nodeID, report); err != nil {
			t.Fatal(err)
		}
	}
	late := terminalReport(uuid, proto.InstFailed, endedContainer)
	if err := st.updateInstanceStatus(stale, late); !errors.Is(err, errInstanceAttemptMoved) {
		t.Fatalf("a write decided on a replaced row returned %v, want errInstanceAttemptMoved", err)
	}
	if got, _ := st.InstanceByUUID(uuid); got.State != proto.InstRunning {
		t.Fatalf("a write decided on a replaced row failed the restarted row: %q", got.State)
	}
	reads := 0
	if err := st.applyInstanceStatusRead(func() (*Instance, error) {
		reads++
		if reads == 1 {
			return stale, nil
		}
		return st.InstanceByUUID(uuid)
	}, late); err != nil {
		t.Fatal(err)
	}
	if got, _ := st.InstanceByUUID(uuid); got.State != proto.InstRunning || reads != 2 {
		t.Fatalf("state = %q after %d reads, want running after one reread", got.State, reads)
	}
	if events := eventParams(t, st, inst, instanceEventEarlierAttemptEnded); len(events) != 1 {
		t.Fatalf("earlier-attempt events = %+v, want the late report recorded once", events)
	}
}

// A report whose every read finds the row moved on to another container is
// not dropped once the rereads run out: it is kept as its event, and the row
// is left to the containers that replaced it.
func TestTerminalReportKeptAsItsEventWhenTheRereadsRunOut(t *testing.T) {
	st := openTerminalStore(t, "terminal-reread-exhaustion")
	uuid := "reread-exh-0123456789"
	inst, _ := runningInstance(t, st, uuid, runningContainer, dockerStarted)
	stale, _ := st.InstanceByUUID(uuid)
	stale.ContainerID = endedContainer // every read is decided on a row that already moved
	reads := 0
	if err := st.applyInstanceStatusRead(func() (*Instance, error) { reads++; c := *stale; return &c, nil },
		terminalReport(uuid, proto.InstFailed, endedContainer)); err != nil {
		t.Fatal(err)
	}
	if reads != instanceStatusRereads {
		t.Fatalf("reads = %d, want %d", reads, instanceStatusRereads)
	}
	if got, _ := st.InstanceByUUID(uuid); got.State != proto.InstRunning {
		t.Fatalf("state = %q, want the row left running", got.State)
	}
	events := eventParams(t, st, inst, instanceEventEarlierAttemptEnded)
	if len(events) != 1 || events[0]["container_id"] != endedContainer || EventFailure(events[0]) == nil {
		t.Fatalf("earlier-attempt events = %+v, want the report kept with its reason", events)
	}
}
