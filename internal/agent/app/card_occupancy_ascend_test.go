package app

import (
	"context"
	"errors"
	"testing"

	"gpuworks.ai/gpuworks/internal/accelerator"
	"gpuworks.ai/gpuworks/internal/agent/engine"
	"gpuworks.ai/gpuworks/internal/agent/gpu"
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

// partial reading: one holder's memory is known and another's is not. The
// card is still held (the holders are listed), and a process the tool gives
// no figure for must not erase the figure it last reported.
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
	if len(held) != 2 || held[0].PID != 100 || held[0].MemoryBytes != 8<<30 || held[1].MemoryBytes != 12<<30 {
		t.Fatalf("partial reading = %+v, want the first holder at its last 8 GiB", held)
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

// Our own engine on a UB card is taken by its host PID, not called foreign,
// and an outside holder that appears beside it is still counted.
func TestOurOwnEngineOnAUBOwnedAscendCardIsNotForeign(t *testing.T) {
	ident := accelerator.CardIdent("ascend-0", "")
	n := occupancyNode(t, twoUBOwnedCards(), []gpu.ComputeProcess{
		ubProcess(7001, "python3", 0, 20<<30),
	}, nil)
	n.heldCards = func() engine.HeldCards { return engine.HeldCards{Idents: []string{ident}} }
	got := twoUBOwnedCards()
	n.CardHealthFindings(context.Background(), got, true)
	if len(got[0].ForeignProcesses) != 0 {
		t.Fatalf("our own UB card = %+v, want its engine not called foreign", got[0].ForeignProcesses)
	}

	// A sleeper's PID on the card is known: an extra process is somebody
	// else's and counted (ADR 0068).
	n.sleepingCards = func() map[string]map[int]bool { return map[string]map[int]bool{ident: {7001: true}} }
	n.prober = &occupiedProber{FixedProber: gpu.FixedProber{VendorName: accelerator.VendorAscend, GPUs: twoUBOwnedCards()},
		procs: []gpu.ComputeProcess{
			ubProcess(7001, "python3", 0, 20<<30),
			ubProcess(7002, "python3", 0, 9<<30),
		}}
	got = twoUBOwnedCards()
	n.CardHealthFindings(context.Background(), got, true)
	if held := got[0].ForeignProcesses; len(held) != 1 || held[0].PID != 7002 || held[0].MemoryBytes != 9<<30 {
		t.Fatalf("shared UB card = %+v, want only the extra 9 GiB process", held)
	}
}
