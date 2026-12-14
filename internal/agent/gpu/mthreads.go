package gpu

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"gpuworks.ai/gpuworks/internal/accelerator"
	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/pkg/topoparse"
)

// MooreThreadsProber reads Moore Threads cards from `mthreads-gmi -q --json`.
// The agent links no vendor SDK: MTML is reached only through the tool.
//
// The tool answers for every card its driver has bound and honours no
// visibility variable of any kind (measured 2026-12-02: both
// MUSA_VISIBLE_DEVICES and MTHREADS_VISIBLE_DEVICES left `mthreads-gmi -L`
// listing all eight cards), so the view it gives is decided by which
// /dev/mtgpu.N nodes it can open and by nothing else.
type MooreThreadsProber struct {
	hostRoot string
	platform func() accelerator.HostRuntime
	command  func(context.Context, ...string) (string, error)
	lookPath func(string) (string, error)
	readFile func(string) ([]byte, error)
	glob     func(string) ([]string, error)
	stat     func(string) (os.FileInfo, error)
	readLink func(string) (string, error)
	// seen is what each card was when the tool last listed it.
	seen cardBaseline
}

func (p *MooreThreadsProber) Vendor() string { return accelerator.VendorMooreThreads }

func (p *MooreThreadsProber) executable() (string, error) {
	if p.lookPath != nil {
		return p.lookPath("mthreads-gmi")
	}
	return lookCLI("mthreads-gmi")
}

func (p *MooreThreadsProber) run(ctx context.Context, args ...string) (string, error) {
	if p.command != nil {
		bounded, cancel := context.WithTimeout(ctx, vendorCLITimeout)
		defer cancel()
		return p.command(bounded, args...)
	}
	exe, err := p.executable()
	if err != nil {
		return "", err
	}
	return QueryVendorCLIStdout(ctx, exe, args...)
}

// hostPath roots real filesystem access in a fixture tree when one is set,
// so a test can model exact sysfs and /dev layouts without translating
// every path at the call sites.
func (p *MooreThreadsProber) hostPath(path string) string {
	if p.hostRoot == "" {
		return path
	}
	root := filepath.Clean(p.hostRoot)
	clean := filepath.Clean(path)
	if rel, err := filepath.Rel(root, clean); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return clean
	}
	return filepath.Join(root, strings.TrimLeft(clean, string(filepath.Separator)))
}

func (p *MooreThreadsProber) read(path string) ([]byte, error) {
	if p.readFile != nil {
		return p.readFile(path)
	}
	if p.hostRoot != "" {
		return os.ReadFile(p.hostPath(path))
	}
	return readTool(path)
}

func (p *MooreThreadsProber) match(pattern string) ([]string, error) {
	if p.glob != nil {
		return p.glob(pattern)
	}
	if p.hostRoot != "" {
		return filepath.Glob(p.hostPath(pattern))
	}
	return globTool(pattern), nil
}

func (p *MooreThreadsProber) inspect(path string) (os.FileInfo, error) {
	if p.stat != nil {
		return p.stat(path)
	}
	if p.hostRoot != "" {
		return os.Lstat(p.hostPath(path))
	}
	// A privileged pod's /dev is a copy made at container start; lstatTool
	// checks the host's live /dev when CLIs run on the host.
	return lstatTool(path)
}

func (p *MooreThreadsProber) inventory(ctx context.Context) (mthreadsInventory, error) {
	return p.inventoryWithFreshness(ctx, false)
}

// inventoryWithFreshness asks the tool again rather than taking a cached
// answer when the caller is about to act on the result (injection).
func (p *MooreThreadsProber) inventoryWithFreshness(ctx context.Context, fresh bool) (mthreadsInventory, error) {
	var out string
	var err error
	if fresh && p.command == nil {
		exe, pathErr := p.executable()
		if pathErr != nil {
			return mthreadsInventory{}, pathErr
		}
		out, err = RunVendorCLIStdout(ctx, nil, exe, "-q", "--json")
	} else {
		out, err = p.run(ctx, "-q", "--json")
	}
	if err != nil {
		return mthreadsInventory{}, err
	}
	var inv mthreadsInventory
	if err := json.Unmarshal([]byte(out), &inv); err != nil {
		return mthreadsInventory{}, fmt.Errorf("parse mthreads-gmi JSON: %w", err)
	}
	markMooreThreadsCards(&inv)
	if attached, ok := mthreadsCount(inv.Attached); ok && int(attached) != len(inv.Cards) {
		slog.Warn("Moore Threads attached card count differs from inventory rows", "attached_gpus", inv.Attached, "rows", len(inv.Cards))
	}
	return inv, nil
}

func (p *MooreThreadsProber) Available() bool {
	if _, err := p.executable(); err != nil {
		return false
	}
	inv, err := p.inventory(context.Background())
	if err != nil {
		return false
	}
	for _, card := range inv.Cards {
		if strings.EqualFold(strings.TrimSpace(card.Brand), "MTT") {
			return true
		}
	}
	return false
}

func (p *MooreThreadsProber) Probe(ctx context.Context) ([]proto.GPUInfo, error) {
	_, err := p.executable()
	return probeCards(ctx, p.Vendor(), p.hostRoot, err == nil, p.list, &p.seen)
}

// list is the cards the tool lists, each with its health finding.
func (p *MooreThreadsProber) list(ctx context.Context) ([]proto.GPUInfo, error) {
	inv, err := p.inventory(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]proto.GPUInfo, 0, len(inv.Cards))
	for _, c := range inv.Cards {
		index := -1
		if n, err := strconv.Atoi(c.Index); err == nil && n >= 0 && n < 255 {
			index = n
		}
		numa := -1
		if c.PCI.BusID != "" {
			if raw, err := p.read("/sys/bus/pci/devices/" + c.PCI.BusID + "/numa_node"); err == nil {
				if value, err := strconv.Atoi(strings.TrimSpace(string(raw))); err == nil {
					numa = value
				}
			}
		}
		gpu := proto.GPUInfo{
			Index:            index,
			UUID:             c.UUID,
			Name:             c.Name,
			Vendor:           p.Vendor(),
			ArchID:           mthreadsArchID(c.Name),
			PCIeBDF:          c.PCI.BusID,
			NUMANode:         numa,
			MemoryTotalBytes: mthreadsMemoryBytes(c.Memory.Total),
			DriverVersion:    strings.TrimSpace(inv.Driver),
		}
		if limit, ok := mthreadsValue(c.Power.Limit, "W"); ok {
			gpu.PowerLimitWatts = limit
		}
		code, evidence := p.finding(inv, c)
		SetCardFinding(&gpu, code, evidence)
		out = append(out, gpu)
	}
	return out, nil
}

// finding is the health verdict on one row: what the tool said about it,
// with the evidence it said it with. An ECC or retired-page counter that
// answers "N/A" is not a verdict - an S4000 reports every one of them that
// way - so only a counted value is read.
func (p *MooreThreadsProber) finding(inv mthreadsInventory, c mthreadsCard) (string, []accelerator.HealthField) {
	code := ""
	var evidence []accelerator.HealthField
	note := func(name, value string) {
		evidence = append(evidence, accelerator.HealthField{Name: name, Value: value})
	}
	if c.invalid != "" {
		code = accelerator.HealthInventoryInvalid
		note("card_validation", c.invalid)
	}
	if count, ok := mthreadsCount(c.ECCErrors.Inline.Volatile.Uncorrectable); ok && count > 0 {
		code = accelerator.MostSevereHealth(code, accelerator.HealthMemoryUncorrectable)
		note("ecc_errors.inline.volatile.dram_uncorrectable", c.ECCErrors.Inline.Volatile.Uncorrectable)
	}
	if count, ok := mthreadsCount(c.RetiredPages.Inline.Pending); ok && count > 0 {
		code = accelerator.MostSevereHealth(code, accelerator.HealthMemoryRepairPending)
		note("retired_pages.inline.pending_page_blacklist", c.RetiredPages.Inline.Pending)
	}
	if count, ok := mthreadsCount(c.RetiredPages.Inline.DoubleBit); ok && count > 0 {
		code = accelerator.MostSevereHealth(code, accelerator.HealthMemoryErrorHistory)
		note("retired_pages.inline.double_bit_ecc", c.RetiredPages.Inline.DoubleBit)
	}
	if attached, ok := mthreadsCount(inv.Attached); ok && int(attached) != len(inv.Cards) {
		code = accelerator.MostSevereHealth(code, accelerator.HealthInventoryIncomplete)
		note("attached_gpus", inv.Attached)
		note("inventory_rows", strconv.Itoa(len(inv.Cards)))
	}
	return code, evidence
}

func (p *MooreThreadsProber) DriverVersion(ctx context.Context) string {
	inv, err := p.inventory(ctx)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(inv.Driver)
}

// Framework is the MUSA toolkit, whose version marker the SDK installs next
// to itself. The tool's own version is the management library's, not the
// compute runtime's, so it is not reported as the framework.
func (p *MooreThreadsProber) Framework(context.Context) (string, string) {
	raw, err := p.read("/usr/local/musa/version.json")
	if err != nil {
		return "musa", ""
	}
	var marker struct {
		Toolkits struct {
			Version string `json:"version"`
		} `json:"musa_toolkits"`
	}
	if err := json.Unmarshal(raw, &marker); err != nil {
		return "musa", ""
	}
	return "musa", strings.TrimSpace(marker.Toolkits.Version)
}

// Topology prefers `mthreads-gmi topo -m`, which reports the inter-card link
// matrix (MT#, INT, SPB, MPB, HPB, NODE, SYS) plus CPU and NUMA affinity.
// When `topo -m` fails, returns nothing, or prints unparseable output (for
// example on an older driver that prints a text notice with exit status 0),
// it falls back to each card's PCI address and NUMA node so the server still
// keeps NUMA groups without replacing any previously stored matrix.
func (p *MooreThreadsProber) Topology(ctx context.Context) string {
	if out, err := p.run(ctx, "topo", "-m"); err == nil {
		if topo, perr := topoparse.ParseAuto(out); perr == nil && len(topo.GPUs) > 0 {
			return out
		}
	}
	inv, err := p.inventory(ctx)
	if err != nil {
		return ""
	}
	var b strings.Builder
	b.WriteString("GPU\tBDF\tNUMA\n")
	for _, c := range inv.Cards {
		numa := "-1"
		if c.PCI.BusID != "" {
			if raw, err := p.read("/sys/bus/pci/devices/" + c.PCI.BusID + "/numa_node"); err == nil {
				numa = strings.TrimSpace(string(raw))
			}
		}
		fmt.Fprintf(&b, "%s\t%s\t%s\n", c.Index, c.PCI.BusID, numa)
	}
	return b.String()
}

func (p *MooreThreadsProber) Metrics(ctx context.Context) ([]Metric, error) {
	inv, err := p.inventory(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]Metric, 0, len(inv.Cards))
	for _, c := range inv.Cards {
		// A row whose identity the tool could not state cannot carry
		// readings: there is nothing to attribute them to.
		if c.invalid != "" || c.UUID == "" {
			continue
		}
		index, err := strconv.Atoi(c.Index)
		if err != nil {
			continue
		}
		// The index may already name another card: the tool is asked again
		// here, long after the probe that published the baseline.
		if baseline, ok := p.seen.at(index); ok && (baseline.UUID != c.UUID || baseline.PCIeBDF != c.PCI.BusID) {
			continue
		}
		metric := Metric{Index: index, UUID: c.UUID, Vendor: p.Vendor(), Values: map[string]float64{}}
		total, totalOK := mthreadsValue(c.Memory.Total, "MiB")
		for _, reading := range []struct {
			key, raw, unit string
			scale          float64
		}{
			{"gpuworks_gpu_memory_total_bytes", c.Memory.Total, "MiB", 1 << 20},
			{"gpuworks_gpu_memory_used_bytes", c.Memory.Used, "MiB", 1 << 20},
			{"gpuworks_gpu_utilization", c.Utilization.GPU, "%", 1},
			{"gpuworks_gpu_temperature_celsius", c.Temperature.Current, "C", 1},
			{"gpuworks_gpu_power_watts", c.PowerDraw(), "W", 1},
			{"gpuworks_gpu_sm_clock_mhz", c.Clocks.Graphics, "MHz", 1},
		} {
			value, ok := mthreadsValue(reading.raw, reading.unit)
			if !ok || value*reading.scale > math.MaxInt64 {
				continue
			}
			if reading.unit == "%" && value > 100 {
				continue
			}
			if reading.key == "gpuworks_gpu_memory_used_bytes" && (!totalOK || value > total) {
				continue
			}
			metric.Values[reading.key] = value * reading.scale
		}
		out = append(out, metric)
	}
	return out, nil
}
