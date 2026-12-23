package deployment

import (
	"errors"
	"maps"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/nodelabel"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// priorityStoreFake answers as the store does: the step is done once its
// completion succeeds, and a completion after that is a no-op.
type priorityStoreFake struct {
	deps                              []store.Deployment
	reqs                              map[uint]nodelabel.Requirements
	listErr, reqsErr, offErr, doneErr error
	turnedOff                         map[uint]store.PriorityOffReason
	done                              bool
	reads                             int
}

func (f *priorityStoreFake) NodeByUUID(uuid string) (*store.Node, error) {
	if uuid == "pinned" {
		return &store.Node{GPUVendor: "ascend"}, nil
	}
	return nil, store.ErrNotFound
}
func (f *priorityStoreFake) NodeByID(id uint) (*store.Node, error) {
	if id == 8 {
		return &store.Node{GPUVendor: "ascend"}, nil
	}
	return nil, store.ErrNotFound
}

func TestLegacyPriorityStepResolvesTargetWithoutVendor(t *testing.T) {
	fake := &priorityStoreFake{deps: []store.Deployment{
		{ID: 1, Engine: "vllm", NodeID: 2, PriorityScheduling: true},
		{ID: 2, Engine: "vllm", NodeID: 8, PriorityScheduling: true},
		{ID: 3, Engine: "vllm", NNodes: 2, NodeIDs: "[0,8,5]", PriorityScheduling: true},
		{ID: 4, Engine: "vllm", NodeID: 8, PriorityScheduling: true},
	}, reqs: map[uint]nodelabel.Requirements{1: {nodelabel.KeyNode: {"pinned"}}, 4: {nodelabel.KeyVendor: {"nvidia"}}}}
	for _, tc := range []struct {
		id   uint
		want string
	}{
		{1, "ascend"},
		{2, "ascend"},
		{3, "ascend"},
		{4, "nvidia"},
	} {
		got, err := PriorityVendor(fake, &fake.deps[tc.id-1], fake.reqs[tc.id])
		if err != nil || got != tc.want {
			t.Fatalf("PriorityVendor(dep %d) = %q, err=%v; want %q", tc.id, got, err, tc.want)
		}
	}
	// Ascend vLLM deployments are eligible and stay on.
	off, skip, err := TurnOffUnrunPriorityScheduling(fake)
	if err != nil || off != 0 || len(skip) != 0 || len(fake.turnedOff) != 0 {
		t.Fatalf("off=%d, skipped=%v, reasons=%v, err=%v", off, skip, fake.turnedOff, err)
	}
}

func (f *priorityStoreFake) DataStepDone(name string) (bool, error) {
	if name != store.DataStepPriorityScheduling {
		return false, errors.New("unexpected step " + name)
	}
	return f.done, f.doneErr
}

func (f *priorityStoreFake) DeploymentsWithPrioritySchedulingOn() ([]store.Deployment, error) {
	f.reads++
	return f.deps, f.listErr
}

func (f *priorityStoreFake) DeploymentRequirementsFor([]uint) (map[uint]nodelabel.Requirements, error) {
	f.reads++
	return f.reqs, f.reqsErr
}

func (f *priorityStoreFake) CompletePrioritySchedulingStep(reasons map[uint]store.PriorityOffReason) (int64, error) {
	if f.offErr != nil {
		return 0, f.offErr
	}
	if f.done {
		return 0, nil
	}
	f.turnedOff, f.done = reasons, true
	return int64(len(reasons)), nil
}

// Startup turns the switch off exactly where the launch leaves it out: a
// conflicting scheduling policy, a PD deployment, a manual command. A launch
// that runs with it (including Ascend and PPU) keeps it.
func TestTurnOffUnrunPrioritySchedulingTurnsOffOnlyWhatTheLaunchLeavesOut(t *testing.T) {
	fake := &priorityStoreFake{
		deps: []store.Deployment{
			{ID: 1, Engine: "vllm", PriorityScheduling: true},
			{ID: 2, Engine: "vllm", PriorityScheduling: true, ExtraArgs: "--scheduling-policy fcfs"},
			{ID: 3, Engine: "vllm", PriorityScheduling: true, Placement: `{"pd":{"mode":"sglang_mooncake","roles":{"prefill":{"units":[{"node_uuid":"n1"}]},"decode":{"units":[{"node_uuid":"n2"}]}}}}`},
			{ID: 4, Engine: "vllm", PriorityScheduling: true, ContainerOverrides: `{"command_mode":"manual","cmd_display":"sleep infinity"}`},
			{ID: 5, Engine: "vllm", PriorityScheduling: true},
			{ID: 6, Engine: "sglang", PriorityScheduling: true},
		},
		reqs: map[uint]nodelabel.Requirements{
			1: {nodelabel.KeyVendor: {"nvidia"}},
			2: {nodelabel.KeyVendor: {"ascend"}},
			5: {nodelabel.KeyVendor: {"ascend"}},
			6: {nodelabel.KeyVendor: {"ppu"}},
		},
	}
	off, skipped, err := TurnOffUnrunPriorityScheduling(fake)
	if err != nil || len(skipped) != 0 {
		t.Fatalf("err=%v skipped=%v", err, skipped)
	}
	// Each row is turned off with the reason its launch leaves the switch
	// out, which its timeline event carries.
	want := map[uint]string{2: messages.ErrorPrioritySchedulingPolicyConflict, 3: messages.ErrorPrioritySchedulingPDUnsupported, 4: messages.ErrorPrioritySchedulingLaunchUnsupported}
	if off != 3 || !maps.Equal(reasonCodes(fake.turnedOff), want) {
		t.Fatalf("turned off %d %v, want %v", off, fake.turnedOff, want)
	}
	// The refusal's params travel with its code, for the timeline's text.
	if fake.turnedOff[2].Params["flag"] != "--scheduling-policy" || fake.turnedOff[2].Params["value"] != "fcfs" {
		t.Fatalf("the policy conflict's reason lost its params: %+v", fake.turnedOff[2])
	}
}

func reasonCodes(reasons map[uint]store.PriorityOffReason) map[uint]string {
	out := map[uint]string{}
	for id, reason := range reasons {
		out[id] = reason.Code
	}
	return out
}

func TestTurnOffUnrunPrioritySchedulingStopsOnAnError(t *testing.T) {
	want := errors.New("injected")
	for _, tc := range []struct {
		name string
		fake *priorityStoreFake
	}{
		{"list", &priorityStoreFake{listErr: want}},
		{"requirements", &priorityStoreFake{deps: []store.Deployment{{ID: 1, Engine: "vllm", PriorityScheduling: true}}, reqsErr: want}},
		{"write", &priorityStoreFake{deps: []store.Deployment{{ID: 1, Engine: "vllm", PriorityScheduling: true, ExtraArgs: "--scheduling-policy fcfs"}}, reqs: map[uint]nodelabel.Requirements{1: {nodelabel.KeyVendor: {"ascend"}}}, offErr: want}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, _, err := TurnOffUnrunPriorityScheduling(tc.fake); !errors.Is(err, want) {
				t.Fatalf("err = %v, want the injected one", err)
			}
		})
	}
	// A row whose launch cannot be read is left as stored and reported, not
	// guessed off or on; the rows after it are still judged, and the server
	// still starts.
	broken := &priorityStoreFake{
		deps: []store.Deployment{
			{ID: 7, Engine: "vllm", PriorityScheduling: true, ExtraArgs: `--a "unterminated`},
			{ID: 8, Engine: "vllm", PriorityScheduling: true, Placement: `{"pd":`},
			{ID: 9, Engine: "vllm", PriorityScheduling: true, ExtraArgs: "--scheduling-policy fcfs"},
		},
		reqs: map[uint]nodelabel.Requirements{9: {nodelabel.KeyVendor: {"ascend"}}},
	}
	off, skipped, err := TurnOffUnrunPriorityScheduling(broken)
	if err != nil || off != 1 || !maps.Equal(reasonCodes(broken.turnedOff), map[uint]string{9: messages.ErrorPrioritySchedulingPolicyConflict}) {
		t.Fatalf("unreadable rows: off=%d turned off %v err=%v", off, broken.turnedOff, err)
	}
	if len(skipped) != 2 || skipped[7] == nil || skipped[8] == nil {
		t.Fatalf("skipped = %v, want rows 7 and 8 with their errors", skipped)
	}
	// Nothing stored on: the requirements are not read, and the step is
	// recorded done.
	empty := &priorityStoreFake{reqsErr: want}
	if off, _, err := TurnOffUnrunPriorityScheduling(empty); err != nil || off != 0 || !empty.done {
		t.Fatalf("empty: off=%d err=%v done=%v", off, err, empty.done)
	}
}

// The step runs once: after it completes - whatever it turned off or
// skipped - the next start reads nothing and changes nothing. A failed
// completion is not recorded, so the next start does the work again.
func TestThePriorityStepRunsOnce(t *testing.T) {
	fake := &priorityStoreFake{
		deps: []store.Deployment{
			{ID: 2, Engine: "vllm", PriorityScheduling: true, ExtraArgs: "--scheduling-policy fcfs"},
			{ID: 7, Engine: "vllm", PriorityScheduling: true, ExtraArgs: `--a "unterminated`},
		},
		reqs: map[uint]nodelabel.Requirements{2: {nodelabel.KeyVendor: {"ascend"}}},
	}
	off, skipped, err := TurnOffUnrunPriorityScheduling(fake)
	if err != nil || off != 1 || len(skipped) != 1 || !fake.done {
		t.Fatalf("first start: off=%d skipped=%v err=%v done=%v", off, skipped, err, fake.done)
	}
	// A skipped row is logged by the caller and the step still completes:
	// the operator fixes it through an edit, which judges the switch.
	reads := fake.reads
	off, skipped, err = TurnOffUnrunPriorityScheduling(fake)
	if err != nil || off != 0 || len(skipped) != 0 || fake.reads != reads {
		t.Fatalf("second start: off=%d skipped=%v err=%v reads %d -> %d", off, skipped, err, reads, fake.reads)
	}
	// A completion that fails leaves the step to the next start.
	failing := &priorityStoreFake{deps: fake.deps, reqs: fake.reqs, offErr: errors.New("injected")}
	if _, _, err := TurnOffUnrunPriorityScheduling(failing); err == nil || failing.done {
		t.Fatalf("failed completion: err=%v done=%v", err, failing.done)
	}
	failing.offErr = nil
	if off, _, err := TurnOffUnrunPriorityScheduling(failing); err != nil || off != 1 || !failing.done {
		t.Fatalf("next start after a failure: off=%d err=%v done=%v", off, err, failing.done)
	}
	// A step whose record cannot be read is an error, not a rerun.
	unreadable := &priorityStoreFake{doneErr: errors.New("injected")}
	if _, _, err := TurnOffUnrunPriorityScheduling(unreadable); err == nil || unreadable.reads != 0 {
		t.Fatalf("unreadable record: err=%v reads=%d", err, unreadable.reads)
	}
}
