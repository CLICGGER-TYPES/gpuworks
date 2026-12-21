package app

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	"gpuworks.ai/gpuworks/internal/accelerator"
	"gpuworks.ai/gpuworks/internal/agent/engine"
	"gpuworks.ai/gpuworks/internal/agent/gpu"
	"gpuworks.ai/gpuworks/internal/agent/hostsim"
	partitionprobe "gpuworks.ai/gpuworks/internal/agent/probe"
	"gpuworks.ai/gpuworks/internal/agent/runtime"
	"gpuworks.ai/gpuworks/internal/agent/slurm"
	"gpuworks.ai/gpuworks/internal/assets"
	"gpuworks.ai/gpuworks/internal/proto"
)

// nodeCards owns the node's accelerator cards: health checks, periodic runtime
// smoke checks, PCIe/NVLink/Xid watches, card occupancy, dGPU partition
// probing, DCGM opt-in mode, and multi-vendor selection (ADR 0066).
type nodeCards struct {
	wired sync.Once
	deps  cardDeps

	// smoke asks each card whether the runtime can use it, on its own
	// schedule (see card_smoke.go), and holds the lifetime it runs for.
	smoke atomic.Pointer[cardSmokeRun]
	// checks is each card's check states and last runs (card_checks.go).
	checks cardCheckMemory
	// pcie follows each card's PCIe links and error counters (card_pcie.go).
	pcie pcieWatch
	// nvlink follows each card's active NVLinks (card_nvlink.go).
	nvlink nvlinkWatch
	// xid follows the kernel log for NVIDIA Xid events; nil off NVIDIA.
	xid atomic.Pointer[gpu.XidWatcher]
	// occupancy carries the last real answer across a round in which card
	// occupancy could not be asked (card_occupancy.go).
	occupancy cardOccupancy
	// accelerator is which vendor's cards this process manages and how
	// that is changed (accelerator_choice.go).
	accelerator acceleratorChoice
	// dcgmMode is "" (== off, the default) | "auto" (opt in) | "off".
	dcgmMode string

	// Test seams over the engine for card occupancy and failure recheck rules.
	instanceCardIdents func(uuid string) ([]string, engine.HeldCards)
	heldCards          func() engine.HeldCards
	sleepingCards      func() map[string]map[int]bool

	partitionProbe                *partitionprobe.Runner
	partitionProbeStateMu         sync.Mutex
	partitionProbeInputsSeen      bool
	partitionProbeFingerprintSeen string
}

type cardDeps struct {
	log          func() *slog.Logger
	prober       func() gpu.Prober
	engine       func() *engine.Engine
	driver       func() runtime.Driver
	driverName   func() string
	kubeNode     func() bool
	stateDir     func() string
	host         func() *hostsim.Host
	imageCatalog func() []string
}

func (n *NodeRuntime) cardWork() *nodeCards {
	n.cards.wired.Do(func() {
		n.cards.deps = cardDeps{
			log:          func() *slog.Logger { return n.log },
			prober:       func() gpu.Prober { return n.prober },
			engine:       func() *engine.Engine { return n.engine },
			driver:       n.runtimeDriver,
			driverName:   n.RuntimeDriverName,
			kubeNode:     func() bool { return n.kubeNode },
			stateDir:     func() string { return n.stateDir },
			host:         func() *hostsim.Host { return n.host },
			imageCatalog: func() []string { return n.imageWork().catalog() },
		}
	})
	return &n.cards
}

var cardHandlers = map[string]func(*nodeCards, context.Context, json.RawMessage) (any, error){
	proto.RPCNodeCardCheckDetail: (*nodeCards).rpcCardCheckDetail,
	proto.RPCNodeCardRecheck:     (*nodeCards).rpcCardRecheck,
	proto.RPCNodeSetAccelerator:  (*nodeCards).rpcSetAccelerator,
	proto.RPCPartitionReprobe:    (*nodeCards).rpcPartitionReprobe,
}

func (c *nodeCards) handler(method string) func(context.Context, json.RawMessage) (any, error) {
	if handle := cardHandlers[method]; handle != nil {
		return func(ctx context.Context, raw json.RawMessage) (any, error) { return handle(c, ctx, raw) }
	}
	return nil
}

func (c *nodeCards) rpcCardCheckDetail(_ context.Context, params json.RawMessage) (any, error) {
	var req proto.CardCheckDetailRequest
	if err := json.Unmarshal(params, &req); err != nil {
		return nil, fmt.Errorf("decode card check request: %w", err)
	}
	if _, ok := accelerator.CardCheckFor(req.Check); !ok || req.Ident == "" {
		return nil, fmt.Errorf("unknown card check %q on card %q", req.Check, req.Ident)
	}
	return c.checkDetail(req.Ident, req.Check), nil
}

func (c *nodeCards) rpcCardRecheck(ctx context.Context, params json.RawMessage) (any, error) {
	var req proto.CardRecheckRequest
	if err := json.Unmarshal(params, &req); err != nil {
		return nil, fmt.Errorf("decode card recheck request: %w", err)
	}
	ctx, cancel := context.WithTimeout(ctx, cardRecheckBudget(c.smoke.Load().runnerOrNil()))
	defer cancel()
	return c.recheckCard(ctx, req.Ident)
}

func (c *nodeCards) rpcPartitionReprobe(ctx context.Context, _ json.RawMessage) (any, error) {
	if c.partitionProbe == nil {
		return []proto.PartitionProbeResult{}, nil
	}
	gpus, err := c.deps.prober().Probe(ctx)
	if err != nil {
		return nil, err
	}
	reports := c.partitionAssets(ctx)
	// Remember the explicitly refreshed snapshot so the next periodic SysInfo
	// report does not immediately execute the same probe a second time.
	_ = c.partitionProbeNeedsRefresh(reports, gpus)
	return c.partitionProbe.Refresh(ctx, reports, gpus), nil
}

func (c *nodeCards) setPartitionDriver(d runtime.Driver) {
	if c.partitionProbe != nil {
		c.partitionProbe.SetDriver(d)
	}
}

func (c *nodeCards) slurmLeaser() *slurm.Leaser { return c.occupancy.slurm.Load() }

func (c *nodeCards) slurmSlot() *atomic.Pointer[slurm.Leaser] { return &c.occupancy.slurm }

func (c *nodeCards) configureAccelerator(preference string, host AcceleratorHost) {
	c.accelerator.preference = preference
	c.accelerator.census = host
}

func (c *nodeCards) setDCGMMode(mode string) { c.dcgmMode = mode }

func (c *nodeCards) startXidWatch(ctx context.Context) {
	prober := c.deps.prober()
	if prober != nil && accelerator.NormalizeVendor(prober.Vendor()) == accelerator.VendorNVIDIA && !gpu.IsSynthetic(prober) {
		xid := &gpu.XidWatcher{}
		c.xid.Store(xid)
		go xid.Run(ctx)
	}
}

// partitionAssets reports observed files only. Server-side policy decides
// whether those facts make a backend ready for a particular GPU.
func (c *nodeCards) partitionAssets(ctx context.Context) []proto.AssetReport {
	prober := c.deps.prober()
	if prober == nil {
		return nil
	}
	vendor := accelerator.NormalizeVendor(prober.Vendor())
	if vendor == accelerator.VendorNVIDIA {
		if assets.LibvgpuAvailable() || c.deps.host().LibvgpuExtractor() != nil {
			return []proto.AssetReport{{Backend: accelerator.BackendNVIDIALogical, Root: "embedded://dgpu", Files: []string{"libvgpu.so"}}}
		}
		return []proto.AssetReport{}
	}
	if hasPartitionBackendForVendor(vendor) {
		return engine.ObservedPartitionAssets(ctx, c.deps.stateDir(), prober)
	}
	return []proto.AssetReport{}
}

// Asset and probe reporting is vendor-wide; SKU admission happens later for
// each card. A strict backend match must not hide observations for that vendor.
func hasPartitionBackendForVendor(vendor string) bool {
	vendor = accelerator.NormalizeVendor(vendor)
	for _, backend := range accelerator.All() {
		if backend.Metadata().Vendor == vendor {
			return true
		}
	}
	return false
}

func (c *nodeCards) partitionProbes(ctx context.Context, reports []proto.AssetReport, gpus []proto.GPUInfo) []proto.PartitionProbeResult {
	if c.partitionProbe == nil {
		return []proto.PartitionProbeResult{}
	}
	if c.partitionProbeNeedsRefresh(reports, gpus) {
		return c.partitionProbe.Refresh(ctx, reports, gpus)
	}
	return c.partitionProbe.Results(ctx, reports, gpus)
}

func (c *nodeCards) cachedPartitionProbes() []proto.PartitionProbeResult {
	if c.partitionProbe == nil {
		return []proto.PartitionProbeResult{}
	}
	return c.partitionProbe.Cached()
}

func (c *nodeCards) partitionProbeNeedsRefresh(reports []proto.AssetReport, gpus []proto.GPUInfo) bool {
	fingerprint := partitionProbeFingerprint(reports, gpus, c.deps.driverName())
	c.partitionProbeStateMu.Lock()
	defer c.partitionProbeStateMu.Unlock()
	changed := c.partitionProbeInputsSeen && c.partitionProbeFingerprintSeen != fingerprint
	c.partitionProbeInputsSeen = true
	c.partitionProbeFingerprintSeen = fingerprint
	return changed
}

// partitionProbeFingerprint covers what a partition probe's verdict depends
// on: which cards there are, where, and of what kind. Not the facts that
// change between reports without changing that — a card's health finding,
// the processes on it — or every minute's report would rerun a probe
// container on every card.
func partitionProbeFingerprint(reports []proto.AssetReport, gpus []proto.GPUInfo, runtimeName string) string {
	type probedCard struct {
		Index                         int
		UUID, BDF, Vendor, Arch, Name string
		Driver                        string
		MemoryTotalBytes              int64
		Ownership                     string
	}
	normalized := make([]probedCard, 0, len(gpus))
	for _, g := range gpus {
		normalized = append(normalized, probedCard{
			Index: g.Index, UUID: g.UUID, BDF: g.PCIeBDF, Vendor: g.Vendor, Arch: g.ArchID, Name: g.Name,
			Driver: g.DriverVersion, MemoryTotalBytes: g.MemoryTotalBytes, Ownership: g.Ownership,
		})
	}
	sort.Slice(normalized, func(i, j int) bool {
		if normalized[i].Index != normalized[j].Index {
			return normalized[i].Index < normalized[j].Index
		}
		return normalized[i].BDF < normalized[j].BDF
	})
	gpuData, _ := json.Marshal(normalized)
	return partitionAssetFingerprint(reports) + "\x00" + runtimeName + "\x00" + string(gpuData)
}

func partitionAssetFingerprint(reports []proto.AssetReport) string {
	normalized := append([]proto.AssetReport(nil), reports...)
	for i := range normalized {
		normalized[i].Files = append([]string(nil), normalized[i].Files...)
		sort.Strings(normalized[i].Files)
	}
	sort.Slice(normalized, func(i, j int) bool {
		if normalized[i].Backend != normalized[j].Backend {
			return normalized[i].Backend < normalized[j].Backend
		}
		if normalized[i].Root != normalized[j].Root {
			return normalized[i].Root < normalized[j].Root
		}
		return strings.Join(normalized[i].Files, "\x00") < strings.Join(normalized[j].Files, "\x00")
	})
	data, _ := json.Marshal(normalized)
	return string(data)
}

// cardSet is cardsInUse's answer without the counts and kinds.
func cardSet(counts map[string]int, _ map[string]bool, known bool) (map[string]bool, bool) {
	cards := make(map[string]bool, len(counts))
	for ident := range counts {
		cards[ident] = true
	}
	return cards, known
}

// externalCardHolders is a runtime that knows of allocations outside the
// platform no process list shows: the kube runtime, whose kubelet may have
// given a card to another pod that has not touched it yet.
type externalCardHolders interface {
	ExternalCardHolders(context.Context) (map[string][]proto.CardProcess, error)
}

// applyExternalHolders adds those holders to the cards' foreign use. A round
// that cannot ask restates the last answer, as for processes: not knowing is
// not the same as knowing a card is free.
func (c *nodeCards) applyExternalHolders(ctx context.Context, gpus []proto.GPUInfo) {
	var rt externalCardHolders
	if l := c.occupancy.slurm.Load(); l != nil {
		// Slurm hands this node's cards out; whatever the runtime is, the
		// other jobs' allocations are the ones to report.
		rt = l
	} else if r, ok := c.deps.driver().(externalCardHolders); ok {
		rt = r
	} else {
		return
	}
	holders, err := rt.ExternalCardHolders(ctx)
	c.occupancy.mu.Lock()
	if err != nil {
		slog.Debug("allocations outside the platform unavailable; restating the last", "err", err)
		holders = c.occupancy.external
	} else {
		c.occupancy.external = holders
	}
	c.occupancy.mu.Unlock()
	for i := range gpus {
		card := &gpus[i]
		if accelerator.CardUsable(card.Ownership) {
			card.ForeignProcesses = append(card.ForeignProcesses, holders[card.UUID]...)
		}
	}
}
