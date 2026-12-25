package gpu

import (
	"context"
	"encoding/csv"
	"fmt"
	"log/slog"
	"os"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"syscall"

	"gpuworks.ai/gpuworks/internal/accelerator"
	agentruntime "gpuworks.ai/gpuworks/internal/agent/runtime"
	"gpuworks.ai/gpuworks/internal/proto"
)

const iluvatarDriverLibrary = "/usr/local/corex/lib64/libcuda.so.1"

// iluvatarPlatformLibrary is the host's libixml, which ixformer's extension
// modules load. The image ships Corex user space without it, so importing
// ixformer fails and vLLM's Iluvatar platform plugin never registers: the
// engine then stops with "Failed to infer device type".
const iluvatarPlatformLibrary = "/usr/local/corex/lib64/libixml.so"

// iluvatarDriverLibraries are the host driver libraries every workload gets.
var iluvatarDriverLibraries = []string{iluvatarDriverLibrary, iluvatarPlatformLibrary}

// iluvatarRuntimeDevice is the control node the Corex runtime opens before it
// allocates device memory. Without it every card fails with error 1001.
const iluvatarRuntimeDevice = "/dev/itrctl"

// IluvatarProber reads Iluvatar Corex cards (MR-V100) through ixsmi and grants
// the selected cards to a workload through RuntimeInjectionForDriver.
type IluvatarProber struct {
	// seen is what each card was when ixsmi last listed it.
	seen cardBaseline

	// hostRoot is where the host's /sys is read for the PCI roster; empty
	// means "/". A test sets it so the roster describes its fixture
	// rather than whatever is in the machine running the test.
	hostRoot string

	// A fixture can supply the host platform alongside its driver files.
	// With nil hooks use the running agent's platform and file system.
	hostRuntime func() accelerator.HostRuntime
	readFile    func(string) ([]byte, error)
	stat        func(string) (os.FileInfo, error)
}

var _ DriverAwareInjector = (*IluvatarProber)(nil)

func (p *IluvatarProber) Vendor() string { return accelerator.VendorIluvatar }

func (p *IluvatarProber) Available() bool {
	if _, err := lookCLI("ixsmi"); err != nil {
		return false
	}
	_, err := queryIluvatar(context.Background(), "--query-gpu=index", "--format=csv,noheader,nounits")
	return err == nil
}

const iluvatarInfoFields = "index,name,uuid,pci.bus_id,memory.total,gpu.current.power.limit,driver_version,ecc.errors.uncorrected.volatile,ecc.errors.uncorrected.aggregate"

func (p *IluvatarProber) Probe(ctx context.Context) ([]proto.GPUInfo, error) {
	_, err := lookCLI("ixsmi")
	return probeCards(ctx, accelerator.VendorIluvatar, p.hostRoot, err == nil, p.list, &p.seen)
}

// list is the cards ixsmi lists.
func (p *IluvatarProber) list(ctx context.Context) ([]proto.GPUInfo, error) {
	out, err := queryIluvatar(ctx, "--query-gpu="+iluvatarInfoFields, "--format=csv,noheader,nounits")
	if err != nil {
		return nil, err
	}
	return parseIluvatarInfo(out)
}

func (p *IluvatarProber) DriverVersion(ctx context.Context) string {
	out, err := queryIluvatar(ctx, "--query-gpu=driver_version", "--format=csv,noheader,nounits")
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		if v := strings.TrimSpace(line); v != "" {
			return v
		}
	}
	return ""
}

func (p *IluvatarProber) Topology(context.Context) string { return "" }

func (p *IluvatarProber) Metrics(ctx context.Context) ([]Metric, error) {
	const fields = "index,uuid,memory.used,memory.total,utilization.gpu,temperature.gpu,gpu.power.draw"
	out, err := queryIluvatar(ctx, "--query-gpu="+fields, "--format=csv,noheader,nounits")
	if err != nil {
		return nil, err
	}
	return parseIluvatarMetrics(out)
}

// RuntimeInjection has no runtime to ask for: a caller that does not say which
// container runtime will start the workload gets nothing granted, the same as
// Kunlun. gpu.ResolveInjection reaches RuntimeInjectionForDriver instead.
func (p *IluvatarProber) RuntimeInjection(indexes []int) RuntimeInjection {
	return p.RuntimeInjectionForDriver(indexes, agentruntime.Target{})
}

// RuntimeInjectionForDriver implements DriverAwareInjector. Docker passes only
// the selected cards' nodes, so Corex numbers them 0..N-1 in the container and
// CUDA_VISIBLE_DEVICES must name those positions. A runtime that sees the
// host's whole /dev keeps the host's own numbers.
//
// Every selected card must still be the one the probe saw, its node must be
// the character device the driver maps to that card, and the runtime control
// node and host libraries must exist. Any shortfall refuses the whole grant.
func (p *IluvatarProber) RuntimeInjectionForDriver(indexes []int, target agentruntime.Target) RuntimeInjection {
	if len(indexes) == 0 {
		return RuntimeInjection{}
	}
	fail := func(s string) RuntimeInjection {
		return rejectedInjection(proto.RuntimeFailure{Code: proto.ErrorAcceleratorDeviceUnavailable, Vendor: p.Vendor()}, s)
	}
	actual := accelerator.HostRuntime{OS: runtime.GOOS, Arch: runtime.GOARCH}
	if p.hostRuntime != nil {
		actual = p.hostRuntime()
	}
	actual.Driver = target.Name
	if err := RuntimeRequirementError(p.Vendor(), actual); err != nil {
		return rejectedInjection(err.Failure, err.Error())
	}

	out, err := queryIluvatar(context.Background(), "--query-gpu="+iluvatarInfoFields, "--format=csv,noheader,nounits")
	if err != nil {
		return rejectedInjection(proto.RuntimeFailure{Code: proto.ErrorAcceleratorInventoryUnavailable, Vendor: p.Vendor()}, "cannot verify Iluvatar device inventory: ixsmi: "+err.Error())
	}
	gpus, err := parseIluvatarInfo(out)
	if err != nil {
		return rejectedInjection(proto.RuntimeFailure{Code: proto.ErrorAcceleratorInventoryUnavailable, Vendor: p.Vendor()}, "cannot verify Iluvatar device inventory: "+err.Error())
	}
	byIndex := make(map[int]proto.GPUInfo, len(gpus))
	managed := make([]string, 0, len(gpus)+1)
	for _, gpu := range gpus {
		byIndex[gpu.Index] = gpu
		managed = append(managed, "/dev/iluvatar"+strconv.Itoa(gpu.Index))
	}
	managed = append(managed, iluvatarRuntimeDevice)

	var devices []agentruntime.Device
	seen := make(map[int]bool, len(indexes))
	for _, index := range indexes {
		if seen[index] {
			return fail(fmt.Sprintf("Iluvatar device index %d was selected more than once", index))
		}
		seen[index] = true
		gpu, ok := byIndex[index]
		if !ok {
			return fail(fmt.Sprintf("Iluvatar device %d is absent from the ixsmi inventory", index))
		}
		if expected, had := p.seen.at(index); had && (expected.UUID != gpu.UUID || expected.PCIeBDF != gpu.PCIeBDF) {
			return fail(fmt.Sprintf("Iluvatar index %d changed from %s at %s to %s at %s since probe", index, expected.UUID, expected.PCIeBDF, gpu.UUID, gpu.PCIeBDF))
		}
		node := "/dev/iluvatar" + strconv.Itoa(index)
		if err := p.verifyCardNode(index, node); err != nil {
			return fail(err.Error())
		}
		devices = append(devices, agentruntime.Device{Path: node, Access: agentruntime.DeviceAccessAll})
	}
	if err := p.requireCharDevice(iluvatarRuntimeDevice); err != nil {
		return fail(fmt.Sprintf("required Iluvatar runtime device is unavailable: %s: %v", iluvatarRuntimeDevice, err))
	}
	devices = append(devices, agentruntime.Device{Path: iluvatarRuntimeDevice, Access: agentruntime.DeviceAccessAll})
	for _, library := range iluvatarDriverLibraries {
		if _, err := p.inspect(library); err != nil {
			return fail(fmt.Sprintf("required Iluvatar driver library is unavailable: %s: %v", library, err))
		}
	}

	visible := joinDeviceIndexes(indexes)
	if target.View == agentruntime.ViewGranted {
		visible = joinDeviceIndexes(iluvatarContainerPositions(indexes))
	}
	mounts := make([]RuntimeMount, 0, len(iluvatarDriverLibraries))
	for _, library := range iluvatarDriverLibraries {
		mounts = append(mounts, RuntimeMount{Source: library, Target: library, ReadOnly: true})
	}
	return RuntimeInjection{
		Env: map[string]string{accelerator.EnvCUDAVisibleDevices: visible},
		Grant: agentruntime.DeviceGrant{
			// The plain runtime, so that a node whose default runtime injects
			// another vendor's devices cannot add them.
			RuntimeClass: agentruntime.PlainRuntimeClass,
			Devices:      devices,
			Replaces:     agentruntime.Replaced{Devices: managed},
		},
		Mounts: mounts,
	}
}

// iluvatarContainerPositions gives each selected card its place among the
// selected cards in host order, which is the order the container numbers them.
func iluvatarContainerPositions(indexes []int) []int {
	sorted := append([]int(nil), indexes...)
	sort.Ints(sorted)
	positions := make([]int, len(indexes))
	for i, index := range indexes {
		positions[i] = sort.SearchInts(sorted, index)
	}
	return positions
}

// verifyCardNode checks that the card's node is the character device the
// driver maps to that card: its sysfs entry names major:minor, and the node on
// disk carries the same pair. The minor is the card's index.
func (p *IluvatarProber) verifyCardNode(index int, node string) error {
	raw, err := p.read("/sys/class/iluvatar-sys/iluvatar" + strconv.Itoa(index) + "/dev")
	if err != nil {
		return fmt.Errorf("Iluvatar sysfs mapping unavailable for card %d: %w", index, err)
	}
	parts := strings.Split(strings.TrimSpace(string(raw)), ":")
	if len(parts) != 2 || parts[1] != strconv.Itoa(index) {
		return fmt.Errorf("Iluvatar sysfs minor mismatch for card %d", index)
	}
	major, err := strconv.Atoi(parts[0])
	if err != nil || major <= 0 {
		return fmt.Errorf("Iluvatar sysfs major invalid for card %d", index)
	}
	info, err := p.inspect(node)
	if err != nil || info.Mode()&os.ModeCharDevice == 0 {
		return fmt.Errorf("Iluvatar character device unavailable: %s", node)
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("cannot inspect Iluvatar character device %s", node)
	}
	dev := uint64(st.Rdev)
	actualMajor := ((dev >> 8) & 0xfff) | ((dev >> 32) & 0xfffff000)
	if actualMajor != uint64(major) || unixMinor(dev) != uint64(index) {
		return fmt.Errorf("Iluvatar character device major/minor mismatch: %s", node)
	}
	return nil
}

func (p *IluvatarProber) requireCharDevice(path string) error {
	info, err := p.inspect(path)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeCharDevice == 0 {
		return fmt.Errorf("not a character device")
	}
	return nil
}

func (p *IluvatarProber) read(path string) ([]byte, error) {
	if p.readFile != nil {
		return p.readFile(path)
	}
	return os.ReadFile(path)
}

func (p *IluvatarProber) inspect(path string) (os.FileInfo, error) {
	if p.stat != nil {
		return p.stat(path)
	}
	return statTool(path)
}

func queryIluvatar(ctx context.Context, args ...string) (string, error) {
	return queryLogged(ctx, accelerator.VendorIluvatar, "ixsmi", args...)
}

// parseIluvatarInfo reads the rows of iluvatarInfoFields. A row with the
// wrong number of fields, or an index or PCI address that repeats, refuses
// the whole listing: a truncated answer is not a complete inventory.
func parseIluvatarInfo(out string) ([]proto.GPUInfo, error) {
	rows, err := parseIluvatarCSV(out, 9)
	if err != nil {
		return nil, err
	}
	seenIndex := make(map[int]bool, len(rows))
	seenBDF := make(map[string]bool, len(rows))
	gpus := make([]proto.GPUInfo, 0, len(rows))
	for _, f := range rows {
		idx, err := strconv.Atoi(f[0])
		if err != nil {
			return nil, fmt.Errorf("ixsmi index %q: %w", f[0], err)
		}
		bdf := accelerator.NormalizeBDF(f[3])
		if seenIndex[idx] || seenBDF[bdf] {
			return nil, fmt.Errorf("ixsmi listed index %d or PCI %s twice", idx, bdf)
		}
		seenIndex[idx], seenBDF[bdf] = true, true
		memMiB, _ := strconv.ParseInt(f[4], 10, 64)
		name := accelerator.NormalizeGPUName(f[1])
		gpu := proto.GPUInfo{
			Index: idx, UUID: f[2], Name: name, ArchID: name,
			MemoryTotalBytes: memMiB * 1024 * 1024, Vendor: accelerator.VendorIluvatar,
			PCIeBDF: bdf, NUMANode: numaForBDF(bdf), DriverVersion: f[6],
			PowerLimitWatts: iluvatarNumber(f[5]),
		}
		code, evidence := iluvatarHealth(f[7], f[8])
		SetCardFinding(&gpu, code, evidence)
		gpus = append(gpus, gpu)
	}
	return gpus, nil
}

// iluvatarHealth reads the uncorrected memory errors ixsmi reports. A
// volatile count is one this boot; an aggregate one is lifetime history,
// which is a warning the card still serves through (HealthLevel).
func iluvatarHealth(volatile, aggregate string) (string, []accelerator.HealthField) {
	var evidence []accelerator.HealthField
	code := ""
	if iluvatarNumber(volatile) > 0 {
		code = accelerator.HealthMemoryUncorrectable
		evidence = append(evidence, accelerator.HealthField{Name: "ecc.errors.uncorrected.volatile", Value: volatile})
	}
	if code == "" && iluvatarNumber(aggregate) > 0 {
		code = accelerator.HealthMemoryErrorHistory
		evidence = append(evidence, accelerator.HealthField{Name: "ecc.errors.uncorrected.aggregate", Value: aggregate})
	}
	return code, evidence
}

// parseIluvatarMetrics reads the rows of the Metrics query. Memory is in
// MiB, as ixsmi prints it without units, and is stored in bytes.
func parseIluvatarMetrics(out string) ([]Metric, error) {
	rows, err := parseIluvatarCSV(out, 7)
	if err != nil {
		return nil, err
	}
	metrics := make([]Metric, 0, len(rows))
	for _, f := range rows {
		idx, err := strconv.Atoi(f[0])
		if err != nil {
			continue
		}
		m := Metric{Index: idx, UUID: f[1], Vendor: accelerator.VendorIluvatar, Values: map[string]float64{}}
		setIluvatarMetric(m.Values, "gpuworks_gpu_memory_used_bytes", f[2], 1024*1024)
		setIluvatarMetric(m.Values, "gpuworks_gpu_memory_total_bytes", f[3], 1024*1024)
		setIluvatarMetric(m.Values, "gpuworks_gpu_utilization", f[4], 1)
		setIluvatarMetric(m.Values, "gpuworks_gpu_temperature_celsius", f[5], 1)
		setIluvatarMetric(m.Values, "gpuworks_gpu_power_watts", f[6], 1)
		metrics = append(metrics, m)
	}
	return metrics, nil
}

// parseIluvatarCSV splits ixsmi's csv output into rows of exactly width
// fields, failing on any row that does not have them.
func parseIluvatarCSV(out string, width int) ([][]string, error) {
	r := csv.NewReader(strings.NewReader(out))
	r.TrimLeadingSpace = true
	r.FieldsPerRecord = width
	rows, err := r.ReadAll()
	if err != nil {
		return nil, fmt.Errorf("ixsmi output: %w", err)
	}
	for i := range rows {
		for j := range rows[i] {
			rows[i][j] = strings.TrimSpace(rows[i][j])
		}
	}
	return rows, nil
}

// iluvatarNumber reads one ixsmi value; "N/A" and anything else
// non-numeric read as zero, the same as an absent field.
func iluvatarNumber(value string) float64 {
	v, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
	if err != nil {
		return 0
	}
	return v
}

func setIluvatarMetric(dst map[string]float64, name, value string, scale float64) {
	if v, err := strconv.ParseFloat(strings.TrimSpace(value), 64); err == nil {
		dst[name] = v * scale
	} else {
		slog.Debug("ixsmi value not numeric", "metric", name, "value", value)
	}
}
