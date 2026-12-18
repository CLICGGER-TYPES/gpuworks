package store

import (
	"fmt"
	"reflect"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/bus"
)

// observationReport is what an adopting agent sends first for a container:
// its runtime observation and nothing else.
func observationReport(uuid, image string) proto.InstanceStatus {
	return proto.InstanceStatus{UUID: uuid, RuntimeObservation: &proto.InstanceRuntimeObservation{Runtime: "docker",
		Container: proto.RuntimeContainerObservation{Status: proto.ObservationObserved, ContainerID: "ctr-" + uuid, ImageID: image,
			Entrypoint: []string{}, Cmd: []string{}, Args: []string{}, Env: map[string]string{}, Mounts: []proto.RuntimeMountObservation{}, Devices: []string{}},
		Image:   proto.RuntimeImageObservation{Status: proto.ObservationUnknown, Reason: "not_collected"},
		Process: proto.RuntimeProcessObservation{Status: proto.ObservationUnknown, Reason: "not_collected"},
	}}
}

// observationRow is the row as the two paths are compared: the receive time
// is each store's own clock, so only whether it is set counts.
func observationRow(t *testing.T, s *Store, uuid string) (Instance, bool) {
	t.Helper()
	row := progressRow(t, s, uuid)
	received := row.RuntimeObservationReceivedAt != nil
	row.RuntimeObservationReceivedAt = nil
	return row, received
}

// An observation-only report is the runtime observation alone: a report
// carrying any other field is not one, so a field added to the protocol
// later is never silently batched as an observation.
func TestInstanceObservationOnlyRejectsEveryOtherField(t *testing.T) {
	base := observationReport("i", "sha256:a")
	if !InstanceObservationOnly(base) || !InstanceBatchable(base) {
		t.Fatal("an adopt observation must be observation-only and batchable")
	}
	if InstanceObservationOnly(proto.InstanceStatus{UUID: "i"}) {
		t.Fatal("a report with no observation is not observation-only")
	}
	typ := reflect.TypeOf(base)
	for i := 0; i < typ.NumField(); i++ {
		field := typ.Field(i)
		if field.Name == "UUID" || field.Name == "RuntimeObservation" {
			continue
		}
		st := base
		v := reflect.ValueOf(&st).Elem().Field(i)
		switch v.Kind() {
		case reflect.Pointer:
			v.Set(reflect.New(field.Type.Elem()))
		case reflect.Slice:
			v.Set(reflect.MakeSlice(field.Type, 1, 1))
		case reflect.Bool:
			v.SetBool(true)
		case reflect.Int, reflect.Int64:
			v.SetInt(1)
		case reflect.Uint, reflect.Uint64:
			v.SetUint(1)
		case reflect.Float64:
			v.SetFloat(0.5)
		case reflect.String:
			v.SetString("x")
		default:
			t.Fatalf("field %s has kind %s: teach this test how to set it", field.Name, v.Kind())
		}
		if InstanceObservationOnly(st) {
			t.Errorf("a report carrying %s was classified observation-only: extend InstanceObservationOnly", field.Name)
		}
	}
}

// Every row state a node can report into, the reporting node's row or
// another node's, awake or asleep, with an image digest or an image name:
// applying the batch and then the full path for what it returns leaves each
// row, its timeline and the notifications exactly as the full path alone.
func TestApplyInstanceObservationMatchesFullPathEverywhere(t *testing.T) {
	type combo struct {
		row    Instance
		report proto.InstanceStatus
		other  bool
	}
	var combos []combo
	for _, state := range proto.InstanceStates() {
		for _, phase := range []string{"", proto.PhaseSleep} {
			for _, sleep := range []int{0, 1} {
				for _, image := range []string{"sha256:new", "registry.example/vllm:latest"} {
					for _, other := range []bool{false, true} {
						uuid := fmt.Sprintf("%s.%s.%d.%s.%v", state, phase, sleep, image, other)
						combos = append(combos, combo{
							row: Instance{UUID: uuid, State: state, Phase: phase, SleepLevel: sleep, ContainerID: "lifecycle",
								ImageDigestID: "sha256:old", RuntimeObservation: `{"runtime":"old"}`},
							report: observationReport(uuid, image),
							other:  other,
						})
					}
				}
			}
		}
	}
	open := func(name string) (*Store, uint, *bus.Subscription) {
		s, err := Open(t.TempDir()+"/"+name+".db", bus.New())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = s.Close() })
		node, other := Node{UUID: "node", Name: "node"}, Node{UUID: "other", Name: "other"}
		for _, n := range []*Node{&node, &other} {
			if err := s.DB().Create(n).Error; err != nil {
				t.Fatal(err)
			}
		}
		for _, c := range combos {
			row := c.row
			row.NodeID = node.ID
			row.DeploymentID = fixtureDeploymentID(t, s)
			if c.other {
				row.NodeID = other.ID
			}
			if _, err := s.CreateInstance(&row); err != nil {
				t.Fatal(err)
			}
		}
		sub := s.Bus.Subscribe(4096, "instance", "deployment")
		t.Cleanup(sub.Close)
		return s, node.ID, sub
	}
	full, fullNode, fullSub := open("full")
	batch, batchNode, batchSub := open("batch")
	reports := make([]proto.InstanceStatus, 0, len(combos))
	for _, c := range combos {
		reports = append(reports, c.report)
		_ = full.UpdateInstanceStatusFromNode(fullNode, c.report)
	}
	unapplied, err := batch.ApplyInstanceProgress(batchNode, reports)
	if err != nil {
		t.Fatal(err)
	}
	for _, st := range unapplied {
		_ = batch.UpdateInstanceStatusFromNode(batchNode, st)
	}
	applied := len(combos) - len(unapplied)
	if applied == 0 || len(unapplied) == 0 {
		t.Fatalf("applied %d of %d: the matrix must exercise both the batch and the fallback", applied, len(combos))
	}
	for _, c := range combos {
		got, gotReceived := observationRow(t, batch, c.row.UUID)
		want, wantReceived := observationRow(t, full, c.row.UUID)
		if !reflect.DeepEqual(got, want) || gotReceived != wantReceived {
			t.Errorf("%s: batch then full path disagrees with the full path:\nbatch %+v (received %v)\n full %+v (received %v)",
				c.row.UUID, got, gotReceived, want, wantReceived)
		}
	}
	if got, want := drainEvents(batchSub), drainEvents(fullSub); !reflect.DeepEqual(got, want) {
		t.Errorf("notifications differ:\nbatch %v\n full %v", got, want)
	}
	if got, want := instanceEventCount(t, batch), instanceEventCount(t, full); got != want {
		t.Errorf("timeline rows: batch %d, full path %d", got, want)
	}
	t.Logf("%d combinations: %d batched, %d through the full path", len(combos), applied, len(unapplied))
}

// An adopting agent's two reports of an instance, its observation and then
// its running result, keep their order in a batch: the observation lands
// here, the running result is the full path's, and a later observation of
// the same instance waits for it.
func TestAnObservationAndTheResultAfterItKeepTheirOrder(t *testing.T) {
	s, node, _, _ := progressStore(t, "observation-order")
	if _, err := s.CreateInstance(&Instance{DeploymentID: fixtureDeploymentID(t, s), UUID: "adopted", NodeID: node, State: proto.InstRunning}); err != nil {
		t.Fatal(err)
	}
	first := observationReport("adopted", "sha256:first")
	running := proto.InstanceStatus{UUID: "adopted", State: proto.InstRunning, ContainerID: "ctr-adopted", Ports: []int{8000}}
	later := observationReport("adopted", "sha256:later")
	unapplied, err := s.ApplyInstanceProgress(node, []proto.InstanceStatus{first, running, later})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(unapplied, []proto.InstanceStatus{running, later}) {
		t.Fatalf("unapplied = %+v, want the running result and every later report of the instance", unapplied)
	}
	if got := progressRow(t, s, "adopted").ImageDigestID; got != "sha256:first" {
		t.Fatalf("image digest = %q: a report after one left for the full path was applied first", got)
	}
}
