package app

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/accelerator"
	"gpuworks.ai/gpuworks/internal/agent/engine"
	"gpuworks.ai/gpuworks/internal/agent/gpu"
	agentruntime "gpuworks.ai/gpuworks/internal/agent/runtime"
	"gpuworks.ai/gpuworks/internal/agent/runtime/kube"
	"gpuworks.ai/gpuworks/internal/agent/runtime/kube/kubeapi/kubefake"
	"gpuworks.ai/gpuworks/internal/agent/runtime/recording"
	"gpuworks.ai/gpuworks/internal/proto"
)

// A card that holds only partitions of ours is read by how many processes
// their engines keep there (readSharedCard) even when nothing foreign was
// known on it: a job somebody starts on it afterwards is reported, so the
// server can note it on the instance and count its memory
// (proto.PartitionSafetyForeignTrackedPartitioned).
func TestAProcessStartedBesideOurPartitionLaterIsReported(t *testing.T) {
	const bdf = "0000:3f:00.0"
	ours := accelerator.CardIdent("GPU-3f", bdf)
	prober := &occupiedProber{FixedProber: gpu.FixedProber{VendorName: "nvidia", GPUs: twoOwnedCards()}}
	n := occupancyNode(t, twoOwnedCards(), nil, nil)
	n.prober = prober
	n.cards.heldCards = func() engine.HeldCards {
		return engine.HeldCards{Idents: []string{ours}, Partitions: []string{ours}}
	}
	read := func() []proto.CardProcess {
		t.Helper()
		cards := twoOwnedCards()
		n.CardHealthFindings(context.Background(), cards, true)
		return cards[0].ForeignProcesses
	}
	engineProc := gpu.ComputeProcess{PID: 7001, Name: "python3", PCIeBDF: bdf, MemoryBytes: 17 << 30}
	prober.procs = []gpu.ComputeProcess{engineProc}
	if got := read(); len(got) != 0 {
		t.Fatalf("our partition's own engine = %+v, want nothing foreign", got)
	}
	// Somebody starts a job on the card.
	job := gpu.ComputeProcess{PID: 9100, Name: "train.py", PCIeBDF: bdf, MemoryBytes: 30 << 30}
	prober.procs = []gpu.ComputeProcess{engineProc, job}
	if got := read(); len(got) != 1 || got[0].PID != 9100 || got[0].MemoryBytes != 30<<30 {
		t.Fatalf("after a job started beside our partition = %+v, want it reported", got)
	}
	// Not knowing is not knowing it left.
	prober.err = context.DeadlineExceeded
	if got := read(); len(got) != 1 || got[0].PID != 9100 {
		t.Fatalf("a round that could not list = %+v, want the job restated", got)
	}
	prober.err = nil
	// The job ends: released after the release rounds, not at once.
	prober.procs = []gpu.ComputeProcess{engineProc}
	for i := 1; i < occupancyReleaseRounds; i++ {
		if got := read(); len(got) != 1 || got[0].PID != 9100 {
			t.Fatalf("reading %d after the job ended let the card go early: %+v", i, got)
		}
	}
	if got := read(); len(got) != 0 {
		t.Fatalf("after the release rounds = %+v, want the card clear", got)
	}
	// Our engine restarts under a new PID: still ours, not a stranger.
	prober.procs = []gpu.ComputeProcess{{PID: 7055, Name: "python3", PCIeBDF: bdf, MemoryBytes: 17 << 30}}
	if got := read(); len(got) != 0 {
		t.Fatalf("our engine restarted = %+v, want nothing foreign", got)
	}
}

// A card that also holds a whole-card instance of ours is not read so: a
// whole-card engine keeps no fixed number of processes, and a count would
// call its own workers foreign. It is examined as before - not at all.
func TestACardWithAWholeCardInstanceIsNotReadByCount(t *testing.T) {
	const bdf = "0000:3f:00.0"
	ours := accelerator.CardIdent("GPU-3f", bdf)
	prober := &occupiedProber{FixedProber: gpu.FixedProber{VendorName: "nvidia", GPUs: twoOwnedCards()},
		procs: []gpu.ComputeProcess{{PID: 7001, Name: "python3", PCIeBDF: bdf}, {PID: 7002, Name: "python3", PCIeBDF: bdf}}}
	n := occupancyNode(t, twoOwnedCards(), nil, nil)
	n.prober = prober
	for name, held := range map[string]engine.HeldCards{
		"whole-card only":         {Idents: []string{ours}},
		"a partition and a whole": {Idents: []string{ours, ours}, Partitions: []string{ours}},
	} {
		n.cards.heldCards = func() engine.HeldCards { return held }
		cards := twoOwnedCards()
		n.CardHealthFindings(context.Background(), cards, true)
		if got := cards[0].ForeignProcesses; len(got) != 0 {
			t.Fatalf("%s: %+v, want the card not read by count", name, got)
		}
	}
}

type partitionRootDriver struct {
	*recording.Driver
	lookup func(context.Context, string) (int, error)
}

func (d *partitionRootDriver) RootPID(ctx context.Context, container string) (int, error) {
	return d.lookup(ctx, container)
}

func partitionWorker(t *testing.T) int {
	t.Helper()
	cmd := exec.Command("sleep", "300")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	return cmd.Process.Pid
}

func TestPartitionGPUWorkersBelongToOneContainer(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("host PID ancestry uses Linux procfs")
	}
	cards := twoOwnedCards()
	prober := &occupiedProber{FixedProber: gpu.FixedProber{VendorName: "nvidia", GPUs: cards}}
	available := false
	driver := &partitionRootDriver{Driver: recording.New(filepath.Join(t.TempDir(), "calls")), lookup: func(_ context.Context, container string) (int, error) {
		if container != "gpuworks-speech" || !available {
			return 0, errors.New("container root unavailable")
		}
		return os.Getpid(), nil
	}}
	n := newNodeRuntime(slog.New(slog.DiscardHandler), driver, t.TempDir(), "", prober, nil)
	// Install the desired binding without launching a second workload in the recording runtime.
	setup, cancel := context.WithCancel(t.Context())
	cancel()
	n.engine.SetDesiredFull(setup, []proto.InstanceDesiredState{{
		UUID: "speech", DesiredState: "running", GPUIndexes: []int{0}, VRAMLimitBytes: 24 << 30,
	}})
	read := func(processes ...gpu.ComputeProcess) []proto.CardProcess {
		prober.procs = processes
		cards := twoOwnedCards()
		n.CardHealthFindings(t.Context(), cards, true)
		return cards[0].ForeignProcesses
	}
	stage0 := gpu.ComputeProcess{PID: partitionWorker(t), PCIeBDF: cards[0].PCIeBDF, Name: "python", MemoryBytes: 8 << 30}
	stage1 := gpu.ComputeProcess{PID: partitionWorker(t), PCIeBDF: cards[0].PCIeBDF, Name: "python", MemoryBytes: 6 << 30}
	external := gpu.ComputeProcess{PID: os.Getppid(), PCIeBDF: cards[0].PCIeBDF, Name: "python", MemoryBytes: 1 << 30}
	read(stage0)
	if got := read(stage0, stage1); len(got) != 1 || got[0].PID != stage1.PID {
		t.Fatalf("without container roots, expected the existing conservative report, got %+v", got)
	}
	available = true
	for range occupancyReleaseRounds {
		read(stage0, stage1)
	}
	if got := read(stage0, stage1); len(got) != 0 {
		t.Fatalf("the partition's own second GPU worker is still reported as foreign: %+v", got)
	}
	if got := read(stage0, stage1, external); len(got) != 1 || got[0].PID != external.PID || got[0].MemoryBytes != external.MemoryBytes {
		t.Fatalf("expected only the unrelated same-name process and its memory, got %+v", got)
	}
	available = false
	if got := read(stage0, stage1, external); len(got) != 2 {
		t.Fatalf("lost ownership evidence: expected only one worker slot, got %+v", got)
	}
}

type partitionImages struct {
	kube.ImageStore
	roots map[string]int
}

func (i partitionImages) InspectContainerPIDs(_ context.Context, ids []string) (map[string]int, error) {
	found := make(map[string]int)
	for _, id := range ids {
		if pid, ok := i.roots[id]; ok {
			found[id] = pid
		}
	}
	return found, nil
}

// GWKS-1206: three vLLM engines and a single SGLang pod with both its main
// process and scheduler in the GPU list. Use real Linux parent/child PIDs.
func TestKubePartitionWorkersShareOnePod(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("host PID ancestry uses Linux procfs")
	}
	const ns, node = "gpuworks-system", "gpu-node"
	srv := kubefake.New(t, ns, node)
	roots := make(map[string]int)
	driver := kube.New(kube.Options{API: srv.Client(), Namespace: ns, NodeName: node, Images: partitionImages{roots: roots}})
	card := twoOwnedCards()[0]
	prober := &occupiedProber{FixedProber: gpu.FixedProber{VendorName: "nvidia", GPUs: []proto.GPUInfo{card}}}
	n := newNodeRuntime(slog.New(slog.DiscardHandler), driver, t.TempDir(), kube.DriverName, prober, nil)
	var desired []proto.InstanceDesiredState
	var sglangID string
	for _, uuid := range []string{"vllm-a", "vllm-b", "vllm-c", "sglang"} {
		name, err := driver.Run(t.Context(), agentruntime.WorkloadSpec{Name: "gpuworks-" + uuid, Image: "engine:1", HostNetwork: true})
		if err != nil {
			t.Fatal(err)
		}
		desired = append(desired, proto.InstanceDesiredState{UUID: uuid, DesiredState: "running", GPUIndexes: []int{card.Index}, VRAMLimitBytes: 8 << 30})
		cid := strings.TrimPrefix(srv.Pod(ns, name).Status.ContainerStatuses[0].ContainerID, "containerd://")
		if uuid == "sglang" {
			sglangID = cid
			roots[cid] = os.Getpid()
			prober.procs = append(prober.procs, gpu.ComputeProcess{PID: partitionWorker(t), Name: "sglang::scheduler", PCIeBDF: card.PCIeBDF})
		} else {
			roots[cid] = partitionWorker(t)
			prober.procs = append(prober.procs, gpu.ComputeProcess{PID: roots[cid], Name: "VLLM::EngineCore", PCIeBDF: card.PCIeBDF})
		}
	}
	setup, cancel := context.WithCancel(t.Context())
	cancel()
	n.engine.SetDesiredFull(setup, desired)
	read := func() []proto.CardProcess {
		cards := []proto.GPUInfo{card}
		n.CardHealthFindings(t.Context(), cards, true)
		return cards[0].ForeignProcesses
	}
	if got := read(); len(got) != 0 {
		t.Fatalf("one worker per partition: %+v", got)
	}
	main := gpu.ComputeProcess{PID: os.Getpid(), Name: "sglang", PCIeBDF: card.PCIeBDF, MemoryBytes: 1 << 30}
	prober.procs = append(prober.procs, main)
	if got := read(); len(got) != 0 {
		t.Fatalf("SGLang main and scheduler in one pod, reported foreign: %+v", got)
	}
	// Incomplete evidence must bring back the conservative estimate. Once
	// the lookup recovers, the stale warning expires on the normal schedule.
	delete(roots, sglangID)
	if got := read(); len(got) != 1 {
		t.Fatalf("missing a container root, expected one unverified process: %+v", got)
	}
	roots[sglangID] = os.Getpid()
	for round := 1; round <= occupancyReleaseRounds; round++ {
		if got := read(); (len(got) == 0) != (round == occupancyReleaseRounds) {
			t.Fatalf("unexpected foreign report on recovery round %d: %+v", round, got)
		}
	}
	outside := main
	outside.PID = os.Getppid()
	prober.procs = append(prober.procs, outside)
	if got := read(); len(got) != 1 || got[0].PID != outside.PID || got[0].MemoryBytes != outside.MemoryBytes {
		t.Fatalf("only the unrelated same-name process should be foreign: %+v", got)
	}
}

func TestPartitionRootLookupsShareOneReportDeadline(t *testing.T) {
	var deadlines []time.Time
	driver := &partitionRootDriver{Driver: recording.New(filepath.Join(t.TempDir(), "calls")), lookup: func(ctx context.Context, _ string) (int, error) {
		deadline, _ := ctx.Deadline()
		deadlines = append(deadlines, deadline)
		return 0, context.DeadlineExceeded
	}}
	cards := twoOwnedCards()
	prober := &occupiedProber{FixedProber: gpu.FixedProber{VendorName: "nvidia", GPUs: cards}}
	for i, card := range cards {
		prober.procs = append(prober.procs,
			gpu.ComputeProcess{PID: 10 + i, PCIeBDF: card.PCIeBDF, Name: "worker"},
			gpu.ComputeProcess{PID: 20 + i, PCIeBDF: card.PCIeBDF, Name: "worker"})
	}
	n := newNodeRuntime(slog.New(slog.DiscardHandler), driver, t.TempDir(), "", prober, nil)
	setup, cancel := context.WithCancel(t.Context())
	cancel()
	n.engine.SetDesiredFull(setup, []proto.InstanceDesiredState{{
		UUID: "two-cards", DesiredState: "running", GPUIndexes: []int{0, 1}, VRAMLimitBytes: 24 << 30,
	}})
	n.CardHealthFindings(t.Context(), cards, true)
	if len(deadlines) != 2 || deadlines[0].IsZero() || !deadlines[0].Equal(deadlines[1]) {
		t.Fatalf("container queries should share one bounded lookup window: %v", deadlines)
	}
	for _, c := range cards {
		if len(c.ForeignProcesses) != 1 {
			t.Fatalf("GPU %d lost its conservative report on timeout: %+v", c.Index, c.ForeignProcesses)
		}
	}
}
