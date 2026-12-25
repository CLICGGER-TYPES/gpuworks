package app

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/accelerator"
	"gpuworks.ai/gpuworks/internal/agent/engine"
	"gpuworks.ai/gpuworks/internal/agent/gpu"
	"gpuworks.ai/gpuworks/internal/agent/runtime"
	"gpuworks.ai/gpuworks/internal/agent/runtime/recording"
	"gpuworks.ai/gpuworks/internal/proto"
)

// twoUBOwnedCards is a UB-attached Ascend host such as the real 950DT
// capture: npu-smi prints Bus-Id "NA", so the cards carry no PCI address and
// are identified by their UUID, and their processes by the NPU id (device
// index) the listing names.
func twoUBOwnedCards() []proto.GPUInfo {
	return []proto.GPUInfo{
		{Index: 0, UUID: "ascend-0", Vendor: accelerator.VendorAscend, Name: "Ascend 950DT", Healthy: true, HealthStatus: accelerator.HealthOK},
		{Index: 1, UUID: "ascend-1", Vendor: accelerator.VendorAscend, Name: "Ascend 950DT", Healthy: true, HealthStatus: accelerator.HealthOK},
	}
}

func ubProcess(pid int, name string, index int, memory int64) gpu.ComputeProcess {
	return gpu.ComputeProcess{PID: pid, Name: name, MemoryBytes: memory, CardIndex: index, HasCardIndex: true}
}

// ubProber is an Ascend UB host whose compute-process listing changes between
// occupancy rounds while its card roster stays fixed.
type ubProber struct {
	gpu.FixedProber
	mu    sync.Mutex
	procs []gpu.ComputeProcess
	used  map[int]float64
}

func (p *ubProber) setProcesses(procs ...gpu.ComputeProcess) {
	p.mu.Lock()
	p.procs = append([]gpu.ComputeProcess(nil), procs...)
	p.mu.Unlock()
}

func (p *ubProber) ComputeProcesses(context.Context) ([]gpu.ComputeProcess, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]gpu.ComputeProcess(nil), p.procs...), nil
}

func (p *ubProber) Metrics(context.Context) ([]gpu.Metric, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	var metrics []gpu.Metric
	for index, used := range p.used {
		metrics = append(metrics, gpu.Metric{Index: index, Vendor: accelerator.VendorAscend, Values: map[string]float64{
			"gpuworks_gpu_utilization":        0,
			"gpuworks_gpu_memory_total_bytes": 64 << 30,
			"gpuworks_gpu_memory_used_bytes":  used,
		}})
	}
	return metrics, nil
}

// ubSleepDriver records the container operations and answers the engine's
// pre-create host-port check in its own terms.
type ubSleepDriver struct {
	*recording.Driver
}

type ubPortCloser struct{}

func (ubPortCloser) Close() error { return nil }

func (d *ubSleepDriver) BindHostPort(int) (io.Closer, error) {
	return ubPortCloser{}, nil
}

// ubSleepServer answers the endpoints the engine polls for a sleeping model.
func ubSleepServer(t *testing.T) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/is_sleeping" {
			_ = json.NewEncoder(w).Encode(map[string]bool{"is_sleeping": true})
			return
		}
		switch r.URL.Path {
		case "/health", "/sleep", "/wake_up", "/collective_rpc", "/reset_prefix_cache":
			w.WriteHeader(http.StatusOK)
		case "/openapi.json":
			_, _ = io.WriteString(w, `{"paths":{}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	return server
}

func ubSleepServerPort(t *testing.T, server *httptest.Server) int {
	t.Helper()
	addr, ok := server.Listener.Addr().(*net.TCPAddr)
	if !ok {
		t.Fatalf("server address = %T, want *net.TCPAddr", server.Listener.Addr())
	}
	return addr.Port
}

// A UB-attached card prints no PCI address, so matching by address alone
// dropped every holder: the card read as free and was offered to a
// deployment while an outside process held 29 GiB of its HBM. Each holder
// must now land only on the NPU its row named.
func TestAUBOwnedAscendCardReportsItsExternalHolderByNPU(t *testing.T) {
	cards := twoUBOwnedCards()
	n := occupancyNode(t, cards, []gpu.ComputeProcess{
		ubProcess(2018733, "VLLMWorker_TP", 1, 29<<30),
	}, nil)
	got := twoUBOwnedCards()
	n.CardHealthFindings(context.Background(), got, true)

	if len(got[0].ForeignProcesses) != 0 {
		t.Fatalf("the idle UB card = %+v, want nothing on it", got[0].ForeignProcesses)
	}
	held := got[1].ForeignProcesses
	if len(held) != 1 || held[0].PID != 2018733 || held[0].Name != "VLLMWorker_TP" || held[0].MemoryBytes != 29<<30 {
		t.Fatalf("the occupied UB card = %+v, want the 29 GiB holder by NPU 1", held)
	}
	if c := checksOf(got[1])[accelerator.CheckOccupancy]; c.Status != proto.CheckWarn || c.Code != proto.CardCheckForeignProcesses {
		t.Fatalf("occupancy check = %+v, want a FOREIGN_PROCESSES warning", c)
	}
}

// One process per card, plus a second holder on one of them, must not cross
// between cards: a holder on NPU 0 is not attributed to NPU 1 and vice
// versa.
func TestUBOwnedAscendCardHoldersDoNotCrossCards(t *testing.T) {
	n := occupancyNode(t, twoUBOwnedCards(), []gpu.ComputeProcess{
		ubProcess(100, "python3", 0, 8<<30),
		ubProcess(200, "train.py", 1, 12<<30),
		ubProcess(201, "train.py", 1, 4<<30),
	}, nil)
	got := twoUBOwnedCards()
	n.CardHealthFindings(context.Background(), got, true)

	if len(got[0].ForeignProcesses) != 1 || got[0].ForeignProcesses[0].PID != 100 {
		t.Fatalf("NPU 0 = %+v, want only its own process", got[0].ForeignProcesses)
	}
	if len(got[1].ForeignProcesses) != 2 || got[1].ForeignProcesses[0].PID != 200 || got[1].ForeignProcesses[1].PID != 201 {
		t.Fatalf("NPU 1 = %+v, want its own two processes", got[1].ForeignProcesses)
	}
}

// An addressless process the parser could not tie to an NPU belongs to no
// card: it is not attributed to every addressless card, which would mark the
// whole host busy.
func TestAnAddresslessProcessWithoutAnNPUIsReportedNowhere(t *testing.T) {
	n := occupancyNode(t, twoUBOwnedCards(), []gpu.ComputeProcess{
		{PID: 300, Name: "python3", MemoryBytes: 8 << 30},
	}, nil)
	got := twoUBOwnedCards()
	n.CardHealthFindings(context.Background(), got, true)
	for _, card := range got {
		if len(card.ForeignProcesses) != 0 {
			t.Fatalf("card %d = %+v, want nothing without an NPU id", card.Index, card.ForeignProcesses)
		}
	}
}

// partial reading with nothing of ours on the card: both holders are still
// reported, but the tool's unknown figure stays unknown. The report cannot
// pretend the first holder still holds its last 8 GiB here: readSharedCard is
// the only path that carries a known holder's bytes forward, and with zero
// platform slots this card never takes that path. Keeping the unknown figure
// is what stops the server admitting a shared partition on stale bytes
// (store/card_foreign.go ForeignBytes).
func TestUBOwnedAscendCardPartialMemoryStillReportsHolders(t *testing.T) {
	n := occupancyNode(t, twoUBOwnedCards(), []gpu.ComputeProcess{
		ubProcess(100, "python3", 0, 8<<30),
		ubProcess(200, "train.py", 0, 12<<30),
	}, nil)
	got := twoUBOwnedCards()
	n.CardHealthFindings(context.Background(), got, true)
	if held := got[0].ForeignProcesses; len(held) != 2 || held[0].MemoryBytes != 8<<30 || held[1].MemoryBytes != 12<<30 {
		t.Fatalf("first reading = %+v, want both holders with their figures", held)
	}

	// The tool now prints no memory for the first holder.
	first := ubProcess(100, "python3", 0, 0)
	second := ubProcess(200, "train.py", 0, 12<<30)
	n.prober = &occupiedProber{FixedProber: gpu.FixedProber{VendorName: accelerator.VendorAscend, GPUs: twoUBOwnedCards()},
		procs: []gpu.ComputeProcess{first, second}}
	got = twoUBOwnedCards()
	n.CardHealthFindings(context.Background(), got, true)
	held := got[0].ForeignProcesses
	if len(held) != 2 || held[0].PID != 100 || held[0].MemoryBytes != 0 || held[1].PID != 200 || held[1].MemoryBytes != 12<<30 {
		t.Fatalf("partial reading = %+v, want both holders with the first unknown and the second at 12 GiB", held)
	}
}

// With a platform partition on the card, readSharedCard is the path that
// reads the holders, and an unknown figure is filled in from the last one that
// was known.
func TestUBOwnedAscendCardSharedWithAPartitionCarriesKnownMemoryForward(t *testing.T) {
	const ident = "uuid:ascend-0"
	n := occupancyNode(t, twoUBOwnedCards(), []gpu.ComputeProcess{
		ubProcess(100, "python3", 0, 8<<30),
		ubProcess(200, "train.py", 0, 12<<30),
	}, nil)
	got := twoUBOwnedCards()
	n.CardHealthFindings(context.Background(), got, true)
	if held := got[0].ForeignProcesses; len(held) != 2 || held[0].MemoryBytes != 8<<30 || held[1].MemoryBytes != 12<<30 {
		t.Fatalf("first reading = %+v, want both holders with their figures", held)
	}

	// Our partition and its engine worker join the card, then the tool prints
	// no memory for the first holder.
	n.cards.heldCards = func() engine.HeldCards {
		return engine.HeldCards{Idents: []string{ident}, Partitions: []string{ident}}
	}
	n.prober = &occupiedProber{FixedProber: gpu.FixedProber{VendorName: accelerator.VendorAscend, GPUs: twoUBOwnedCards()},
		procs: []gpu.ComputeProcess{
			ubProcess(100, "python3", 0, 0),
			ubProcess(200, "train.py", 0, 12<<30),
			ubProcess(7001, "python3", 0, 6<<30),
		}}
	got = twoUBOwnedCards()
	n.CardHealthFindings(context.Background(), got, true)
	held := got[0].ForeignProcesses
	if len(held) != 2 || held[0].PID != 100 || held[0].MemoryBytes != 8<<30 || held[1].PID != 200 || held[1].MemoryBytes != 12<<30 {
		t.Fatalf("partial reading shared with our partition = %+v, want the known holders carried forward and our worker left out", held)
	}
}

// A process list that fails after a known reading must restate the last
// holders rather than clear them: an empty list reads as a free card.
func TestAUBOwnedAscendCardRestatesHoldersWhenTheToolFails(t *testing.T) {
	n := occupancyNode(t, twoUBOwnedCards(), []gpu.ComputeProcess{
		ubProcess(2018733, "VLLMWorker_TP", 1, 29<<30),
	}, nil)
	first := twoUBOwnedCards()
	n.CardHealthFindings(context.Background(), first, true)
	if len(first[1].ForeignProcesses) != 1 {
		t.Fatalf("first reading = %+v", first[1].ForeignProcesses)
	}

	prober := n.prober.(*occupiedProber)
	prober.err = errors.New("npu-smi: no answer within 10s")
	got := twoUBOwnedCards()
	n.CardHealthFindings(context.Background(), got, true)
	held := got[1].ForeignProcesses
	if len(held) != 1 || held[0].PID != 2018733 || held[0].MemoryBytes != 29<<30 {
		t.Fatalf("after a failed listing = %+v, want the last holder restated", held)
	}
	if len(got[0].ForeignProcesses) != 0 {
		t.Fatalf("the idle card = %+v, want nothing", got[0].ForeignProcesses)
	}
}

// Our own engine on a UB card is taken by its host PID, not called foreign.
func TestOurOwnEngineOnAUBOwnedAscendCardIsNotForeign(t *testing.T) {
	ident := accelerator.CardIdent("ascend-0", "")
	n := occupancyNode(t, twoUBOwnedCards(), []gpu.ComputeProcess{
		ubProcess(7001, "python3", 0, 20<<30),
	}, nil)
	n.cards.heldCards = func() engine.HeldCards { return engine.HeldCards{Idents: []string{ident}} }
	got := twoUBOwnedCards()
	n.CardHealthFindings(context.Background(), got, true)
	if len(got[0].ForeignProcesses) != 0 {
		t.Fatalf("our own UB card = %+v, want its engine not called foreign", got[0].ForeignProcesses)
	}
}

// A sleeping engine on a UB card is discovered through the real sleep
// measurement and SleepingCardPIDs producer, not an injected map. Once its
// own process is known as the sleeper's, a newly added process on the same
// NPU is foreign while a holder on another NPU stays isolated. Server wake
// admission then refuses waking onto that card.
func TestASleepingEngineOnAUBOwnedAscendCardReportsANewForeignHolder(t *testing.T) {
	base := t.TempDir()
	prober := &ubProber{
		FixedProber: gpu.FixedProber{VendorName: accelerator.VendorAscend, GPUs: twoUBOwnedCards()},
		procs:       []gpu.ComputeProcess{ubProcess(7001, "python3", 0, 20<<30)},
		used:        map[int]float64{0: 600 << 20},
	}
	driver := &ubSleepDriver{Driver: recording.New(filepath.Join(base, "calls.json"))}
	server := ubSleepServer(t)
	port := ubSleepServerPort(t, server)
	n := newNodeRuntime(slog.New(slog.DiscardHandler), driver, filepath.Join(base, "models"), runtime.DriverDocker, prober, nil,
		engine.WithHostRuntimeFacts(func() accelerator.HostRuntime {
			return accelerator.HostRuntime{OS: "linux", Arch: "amd64"}
		}),
		engine.WithNetworkInterfaceResolver(nil))
	n.engine.SetDesiredFull(context.Background(), []proto.InstanceDesiredState{{
		UUID:         "ascend-sleeper",
		DesiredState: "running",
		Sleepable:    true,
		DesiredSleep: 1,
		GPUIndexes:   []int{0},
		GPUIdents:    []string{"uuid:ascend-0"},
		Image:        "repo:v1",
		APIPort:      port,
		Ports:        []int{port},
		StartTimeout: 20,
	}})
	t.Cleanup(func() {
		n.engine.SetDesiredFull(context.Background(), nil)
		deadline := time.Now().Add(20 * time.Second)
		for {
			held := n.engine.HeldCards()
			if len(held.Idents) == 0 && len(held.Indexes) == 0 {
				return
			}
			if time.Now().After(deadline) {
				t.Errorf("engine still holds cards after cleanup: %+v", held)
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	})
	ident := accelerator.CardIdent("ascend-0", "")
	deadline := time.Now().Add(20 * time.Second)
	for {
		got := n.engine.SleepingCardPIDs()
		if len(got) == 1 && len(got[ident]) == 1 && got[ident][7001] {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("sleeping card pids = %v, want pid 7001 on %s", got, ident)
		}
		time.Sleep(10 * time.Millisecond)
	}

	first := twoUBOwnedCards()
	n.CardHealthFindings(context.Background(), first, true)
	if held := first[0].ForeignProcesses; len(held) != 0 {
		t.Fatalf("the sleeping UB card alone = %+v, want its own process accounted for", held)
	}

	prober.setProcesses(
		ubProcess(7001, "python3", 0, 20<<30),
		ubProcess(7002, "python3", 0, 9<<30),
		ubProcess(7003, "python3", 1, 4<<30),
	)
	got := twoUBOwnedCards()
	n.CardHealthFindings(context.Background(), got, true)
	if held := got[0].ForeignProcesses; len(held) != 1 || held[0].PID != 7002 || held[0].MemoryBytes != 9<<30 {
		t.Fatalf("NPU 0 with a new holder = %+v, want only the new 9 GiB process", held)
	}
	if c := checksOf(got[0])[accelerator.CheckOccupancy]; c.Status != proto.CheckWarn || c.Code != proto.CardCheckForeignProcesses {
		t.Fatalf("NPU 0 occupancy check = %+v, want a FOREIGN_PROCESSES warning", c)
	}
	if held := got[1].ForeignProcesses; len(held) != 1 || held[0].PID != 7003 || held[0].MemoryBytes != 4<<30 {
		t.Fatalf("NPU 1 with its own holder = %+v, want only its 4 GiB process", held)
	}
}
