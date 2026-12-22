package gpu

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"gpuworks.ai/gpuworks/internal/accelerator"
	"gpuworks.ai/gpuworks/internal/agent/runtime"
	"gpuworks.ai/gpuworks/internal/proto"
)

const (
	ascendInfoCacheTTL   = 5 * time.Second
	ascendInfoFailureTTL = 250 * time.Millisecond
)

var _ DriverAwareInjector = (*AscendProber)(nil)

type AscendProber struct {
	infoMu         sync.Mutex
	infoOut        string
	infoErr        error
	infoAt         time.Time
	mappingOut     string
	mappingErr     error
	mappingAt      time.Time
	infoTTL        time.Duration
	infoFailureTTL time.Duration
	runner         ascendCommandRunner

	// Rotate the first optional clock read when the sample budget is short.
	clockStart atomic.Uint64

	// hccn runs hccn_tool; nil runs the host's. ports is the state kept
	// about the cards' network ports (ascend_ports.go).
	hccn     ascendCommandRunner
	ports    ascendCardPorts
	portsTTL time.Duration

	// hostRoot is where the host's /sys is read for the PCI roster; empty
	// means "/". A test sets it so the roster describes its fixture
	// rather than whatever is in the machine running the test.
	hostRoot string
}

var ascendFrameworkProbeMiss sync.Once

func (p *AscendProber) Vendor() string { return accelerator.VendorAscend }

// DetectRuntimePlugin reports the Ascend Docker Runtime on a runtime whose
// containers get their devices from it; on the others GPUWorks injects the
// devices and driver mounts itself and there is no plugin to look for.
func (p *AscendProber) DetectRuntimePlugin(ctx context.Context, driver string) runtime.PluginInfo {
	if accelerator.RuntimeGPUPlugin(accelerator.VendorAscend, driver) != accelerator.PluginAscendDockerRuntime {
		return runtime.PluginInfo{}
	}
	// The package name differs between Ascend releases. Keep the lookup
	// conservative and report the first executable's version when exposed.
	for _, binary := range []string{"ascend-docker-runtime", "ascend-container-runtime"} {
		if _, err := lookCLI(binary); err != nil {
			continue
		}
		out, err := cliCommand(ctx, binary, "--version").CombinedOutput()
		if err == nil {
			return runtime.PluginInfo{Name: accelerator.PluginAscendDockerRuntime, Version: runtime.FirstVersion(string(out)), Installed: true}
		}
		return runtime.PluginInfo{Name: accelerator.PluginAscendDockerRuntime}
	}
	// Some Ascend packages install the runtime outside PATH and only expose
	// the registration through Docker's runtime list. This still proves the
	// plugin is installed, although its package version is unavailable.
	if out, err := exec.CommandContext(ctx, "docker", "info", "--format", "{{json .Runtimes}}").CombinedOutput(); err == nil && strings.Contains(strings.ToLower(string(out)), "ascend") {
		return runtime.PluginInfo{Name: accelerator.PluginAscendDockerRuntime, Installed: true}
	}
	return runtime.PluginInfo{Name: accelerator.PluginAscendDockerRuntime}
}

func (p *AscendProber) Available() bool {
	if _, err := lookCLI("npu-smi"); err != nil && p.runner == nil {
		return false
	}
	_, err := p.info(context.Background())
	return err == nil
}

func (p *AscendProber) DriverVersion(ctx context.Context) string {
	out, err := p.info(ctx)
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(out, "\n") {
		if strings.Contains(strings.ToLower(line), "npu-smi") {
			// npu-smi pads its banner out to the table width:
			// "| npu-smi 26.1.1      Version: 26.1.1        |".
			// Collapsing the runs keeps it a version string rather than a
			// column of spaces, which is what the node's driver field and
			// the doctor report show.
			return strings.Join(strings.Fields(strings.Trim(line, "| ")), " ")
		}
	}
	return ""
}

func (p *AscendProber) Framework(ctx context.Context) (string, string) {
	// CANN toolkit publishes version.info/install metadata independently of
	// npu-smi. Prefer that signal; a driver-only host intentionally reports an
	// empty framework version so catalog selection can show “未检测到”.
	paths := []string{
		"/usr/local/Ascend/ascend-toolkit/latest/version.info",
		"/usr/local/Ascend/ascend-toolkit/latest/aarch64-linux/ascend_toolkit_install.info",
		"/usr/local/Ascend/ascend-toolkit/latest/x86_64-linux/ascend_toolkit_install.info",
		"/usr/local/Ascend/ascend-toolkit/latest/arm64-linux/ascend_toolkit_install.info",
	}
	if home := strings.TrimSpace(os.Getenv("ASCEND_HOME_PATH")); home != "" {
		paths = append([]string{
			filepath.Join(home, "version.info"),
			filepath.Join(home, "ascend_toolkit_install.info"),
		}, paths...)
	}
	for _, pattern := range []string{
		"/usr/local/Ascend/cann-*/version.info",
		"/usr/local/Ascend/cann-*/aarch64-linux/ascend_toolkit_install.info",
		"/usr/local/Ascend/cann-*/x86_64-linux/ascend_toolkit_install.info",
	} {
		paths = append(paths, globTool(pattern)...)
	}
	for _, path := range paths {
		if raw, err := readTool(path); err == nil {
			if version := parseCANNFrameworkVersion(string(raw)); version != "" {
				return "cann", version
			}
		}
	}
	// Newer npu-smi releases expose richer info subcommands but driver-only
	// hosts still do not necessarily carry a CANN version. Probe quietly and
	// never invoke the obsolete `npu-smi version.info` pseudo-command (26.x
	// exits 211 and previously produced a warning every status interval).
	for _, args := range [][]string{{"info", "-t", "version"}, {"info", "-t", "common"}} {
		if out, err := runNPUQuiet(ctx, args...); err == nil {
			if version := parseCANNFrameworkVersion(out); version != "" {
				return "cann", version
			}
		}
	}
	ascendFrameworkProbeMiss.Do(func() {
		slog.Debug("CANN toolkit version unavailable; treating host as driver-only", "vendor", accelerator.VendorAscend)
	})
	return "cann", ""
}

func parseCANNFrameworkVersion(text string) string {
	for _, pattern := range []string{
		`(?im)CANN(?:\s+Version)?\s*[:=]\s*([0-9]+(?:\.[0-9]+){1,2})`,
		`(?im)version\s*[:=]\s*([0-9]+(?:\.[0-9]+){1,2})`,
	} {
		if version := parseFrameworkVersion(text, pattern); version != "" {
			return version
		}
	}
	return ""
}

func (p *AscendProber) Probe(ctx context.Context) ([]proto.GPUInfo, error) {
	_, err := lookCLI("npu-smi")
	return probeCards(ctx, accelerator.VendorAscend, p.hostRoot, err == nil || p.runner != nil, p.list, nil)
}

// list is the chips npu-smi lists, each with its health detail.
func (p *AscendProber) list(ctx context.Context) ([]proto.GPUInfo, error) {
	chips, err := p.chips(ctx)
	if err != nil {
		// npu-smi could not be asked (on 198.51.100.31 it answers "dcmi
		// module initialize failed"), so nothing is known about any card.
		// The eight 910B4 in the machine are still a fact.
		return nil, err
	}
	enrichAscendHealthDetails(ctx, chips, p.command)
	gpus := make([]proto.GPUInfo, len(chips))
	for i, c := range chips {
		gpus[i] = c.gpu
	}
	return gpus, nil
}

// chipAddress is how npu-smi addresses the chip a device index names, read
// from the card table (ascendChipAddress).
func (p *AscendProber) chipAddress(ctx context.Context, index int) (npu, chip int) {
	chips, err := p.chips(ctx)
	if err != nil {
		return index, 0
	}
	return ascendChipAddressFromChips(chips, index)
}

func (p *AscendProber) Topology(ctx context.Context) string {
	out, err := p.command(ctx, "info", "-t", "topo")
	if err != nil {
		return ""
	}
	return out
}

func (p *AscendProber) Metrics(ctx context.Context) ([]Metric, error) {
	chips, err := p.chips(ctx)
	if err != nil {
		return nil, err
	}
	return parseAscendMetricsFromChips(chips), nil
}

func (p *AscendProber) info(ctx context.Context) (string, error) {
	p.infoMu.Lock()
	defer p.infoMu.Unlock()
	ttl := p.infoTTL
	if ttl <= 0 {
		ttl = ascendInfoCacheTTL
	}
	if p.infoErr != nil {
		ttl = p.infoFailureTTL
		if ttl <= 0 {
			ttl = ascendInfoFailureTTL
		}
	}
	if !p.infoAt.IsZero() && time.Since(p.infoAt) < ttl {
		return p.infoOut, p.infoErr
	}
	out, err := p.command(ctx, "info")
	p.infoOut, p.infoErr, p.infoAt = out, err, time.Now()
	return out, err
}

// command runs a read-only npu-smi query, which a slow driver may answer
// from the last result (see QueryVendorCLI). Commands that change state, and
// the reads that verify them, use runNPU.
func (p *AscendProber) command(ctx context.Context, args ...string) (string, error) {
	if p.runner != nil {
		return p.runner(ctx, args...)
	}
	return queryLogged(ctx, accelerator.VendorAscend, "npu-smi", args...)
}

func (p *AscendProber) RuntimeInjection(indexes []int) RuntimeInjection {
	if len(indexes) == 0 {
		return RuntimeInjection{}
	}
	idx := make([]string, len(indexes))
	for i, g := range indexes {
		idx[i] = strconv.Itoa(g)
	}
	hostDevices := strings.Join(idx, ",")
	containerDevices := compactVisibleDevices(len(indexes))
	return RuntimeInjection{
		Env: map[string]string{
			// Ascend Docker Runtime consumes host logical indexes and injects
			// only those devices. Torch-NPU then sees a compact 0..N-1 list.
			accelerator.AscendEnvVisibleDevices:   hostDevices,
			accelerator.AscendEnvRTVisibleDevices: containerDevices,
			accelerator.AscendEnvNPUVisible:       containerDevices,
		},
		// Ascend Docker Runtime is the preferred path on the 910B4 hosts. It
		// handles /dev/davinci* and driver mounts; per-device visibility is env.
		Grant: runtime.DeviceGrant{RuntimeClass: "ascend"},
	}
}

// ascendSharedDeviceNodes are the per-host device nodes an Ascend container
// needs beyond its own /dev/davinciN. Which of them a host has depends on its
// driver generation, so each is passed only when it is there: asking a
// runtime for a device node that does not exist fails the container outright.
// The davinciN nodes themselves are not optional: a card the scheduler chose
// has to be handed over or the launch is wrong.
var ascendSharedDeviceNodes = []string{
	"/dev/davinci_manager",
	"/dev/devmm_svm",
	"/dev/hisi_hdc",
	"/dev/ummu",
	"/dev/uburma",
}

// resolveDeviceNodes returns the concrete device node paths for a host path:
// single device nodes return []string{path}; directory-shaped device trees
// (such as Ascend 950DT's /dev/uburma/udmac* and /dev/ummu/tid) are expanded
// recursively to their sorted non-directory entries so nerdctl (which rejects
// directory `--device` values with "not a device node") and Kubernetes CRI
// device plugins receive concrete device paths. Missing paths and empty
// directories return nil; directory read errors are logged as warnings.
//
// Overridden in tests so the offline suite does not depend on the build host's
// /dev. Uses statTool/readDirTool so a containerized agent inspects the host's
// live /dev.
var resolveDeviceNodes = resolveHostDeviceNodes

func resolveHostDeviceNodes(path string) []string {
	fi, err := statTool(path)
	if err != nil {
		return nil
	}
	if !fi.IsDir() {
		return []string{path}
	}
	const maxDeviceDirDepth = 8
	var out []string
	var walk func(dir string, depth int)
	walk = func(dir string, depth int) {
		if depth > maxDeviceDirDepth {
			slog.Warn("ascend device directory recursion limit reached", "vendor", accelerator.VendorAscend, "path", dir)
			return
		}
		entries, err := readDirTool(dir)
		if err != nil {
			slog.Warn("failed to read ascend device directory", "vendor", accelerator.VendorAscend, "path", dir, "err", err)
			return
		}
		for _, entry := range entries {
			child := filepath.Join(dir, entry.Name())
			isDir := entry.IsDir()
			if !isDir && entry.Type()&os.ModeSymlink != 0 {
				if cfi, err := statTool(child); err == nil && cfi.IsDir() {
					isDir = true
				}
			}
			if isDir {
				walk(child, depth+1)
				continue
			}
			out = append(out, child)
		}
	}
	walk(path, 0)
	sort.Strings(out)
	return out
}

// hostPathExists is the test seam for optional host driver library paths
// (such as /usr/lib64/urma on Ascend 950DT).
var hostPathExists = func(path string) bool {
	_, err := statTool(path)
	return err == nil
}

func ascendOptionalHostMounts() []RuntimeMount {
	var mounts []RuntimeMount
	for _, m := range ascendOptionalDriverMounts {
		if hostPathExists(m.Source) {
			mounts = append(mounts, m)
		}
	}
	return mounts
}

// ascendNerdctlDriverMounts are the host driver/DCMI paths that the Ascend
// Docker Runtime plugin normally injects implicitly. nerdctl/containerd has
// no equivalent plugin, so they must be bind-mounted explicitly. Real-machine
// verified on 198.51.100.32 (nerdctl 1.7.6, CANN driver 26.0.rc1): raw
// /dev/davinciN passthrough plus these five mounts is sufficient for
// torch.npu.is_available() to return true — no CANN toolkit mount is needed
// beyond what the inference image itself bakes in.
//
// npu-smi is mounted from wherever the host has it: driver packages put it in
// /usr/local/bin or /usr/local/sbin (openEuler 24.03, driver 25.5.1).
// Generation-specific libraries (ascendOptionalDriverMounts, e.g. URMA on
// Ascend 950DT) are appended read-only only when present on the host.
func ascendNerdctlDriverMounts() []RuntimeMount {
	smi := "/usr/local/bin/npu-smi"
	if p, err := lookCLI("npu-smi"); err == nil && filepath.IsAbs(p) {
		smi = p
	}
	opt := ascendOptionalHostMounts()
	mounts := make([]RuntimeMount, 0, 1+len(ascendDriverMounts)+len(opt))
	mounts = append(mounts, RuntimeMount{Source: smi, Target: smi, ReadOnly: true})
	mounts = append(mounts, ascendDriverMounts...)
	mounts = append(mounts, opt...)
	return mounts
}

var ascendDriverMounts = []RuntimeMount{
	{Source: "/usr/local/dcmi", Target: "/usr/local/dcmi", ReadOnly: true},
	{Source: "/usr/local/Ascend/driver/lib64", Target: "/usr/local/Ascend/driver/lib64", ReadOnly: true},
	{Source: "/usr/local/Ascend/driver/version.info", Target: "/usr/local/Ascend/driver/version.info", ReadOnly: true},
	{Source: "/etc/ascend_install.info", Target: "/etc/ascend_install.info", ReadOnly: true},
}

var ascendOptionalDriverMounts = []RuntimeMount{
	{Source: "/usr/lib64/urma", Target: "/usr/lib64/urma", ReadOnly: true},
}

// RuntimeInjectionForDriver implements DriverAwareInjector. A runtime where
// Ascend Docker Runtime injects the devices keeps the shape from
// RuntimeInjection, with compact container ordinals. Rootless execution,
// which sees the host's devices, resolves host logical IDs for ACL. A
// runtime that gives a container only what it was granted and has no such
// plugin gets the device nodes themselves plus explicit driver/DCMI mounts
// instead of --runtime ascend: nerdctl
// (docs/dev/ledgers/engineering-log.md "Ascend device injection for the nerdctl runtime driver"),
// and kube, which hands the nodes to the pod through the agent's device
// plugin and the mounts as host paths. Device paths are passed unrenamed
// (--device /dev/davinciN, not /dev/davinciN:/dev/davinci0) because renaming
// fails outright on this nerdctl/containerd combination — confirmed on
// 198.51.100.32.
func (p *AscendProber) RuntimeInjectionForDriver(indexes []int, target runtime.Target) RuntimeInjection {
	base := p.RuntimeInjection(indexes)
	if target.View == runtime.ViewHost && len(indexes) > 0 {
		visible, err := p.rootlessVisibleDevices(indexes)
		if err != nil {
			return RuntimeInjection{UnsupportedReason: err.Error()}
		}
		base.Env[accelerator.AscendEnvRTVisibleDevices] = visible
		base.Env[accelerator.AscendEnvNPUVisible] = visible
		base.Mounts = append(base.Mounts, ascendOptionalHostMounts()...)
		return base
	}
	// A runtime with the vendor's plugin, or one nothing is known about,
	// gets the plugin's form; one that isolates devices without it is
	// handed the device nodes.
	if target.View != runtime.ViewGranted || accelerator.RuntimeGPUPlugin(accelerator.VendorAscend, target.Name) != "" || len(indexes) == 0 {
		return base
	}
	containerDevices := compactVisibleDevices(len(indexes))
	devices := make([]runtime.Device, 0, len(indexes)+len(ascendSharedDeviceNodes))
	for _, idx := range indexes {
		devices = append(devices, runtime.Device{Path: fmt.Sprintf("/dev/davinci%d", idx)})
	}
	for _, node := range ascendSharedDeviceNodes {
		for _, resolved := range resolveDeviceNodes(node) {
			devices = append(devices, runtime.Device{Path: resolved})
		}
	}
	return RuntimeInjection{
		Env: map[string]string{
			// No Ascend Docker Runtime plugin reads ASCEND_VISIBLE_DEVICES
			// here; the exact host devices are already chosen by the --device
			// args above, so it is omitted rather than set to a value nothing
			// consumes. ASCEND_RT_VISIBLE_DEVICES/NPU_VISIBLE_DEVICES are read
			// directly by the ACL/torch_npu userspace runtime independent of
			// the container runtime, so they still apply here.
			accelerator.AscendEnvRTVisibleDevices: containerDevices,
			accelerator.AscendEnvNPUVisible:       containerDevices,
		},
		Grant:  runtime.DeviceGrant{Devices: devices},
		Mounts: ascendNerdctlDriverMounts(),
	}
}

// ascendChipTarget addresses one Ascend chip for `npu-smi <verb> -t <type>`
// calls. Devices such as Ascend 950DT reject `-c` (exit 215); once a chip 0
// call is rejected that way, omitChip stays set for the remaining calls on
// that target so follow-up commands omit `-c` directly.
type ascendChipTarget struct {
	npu      int
	chip     int
	omitChip bool
}

func (t ascendChipTarget) args(verb, queryType string, extra ...string) []string {
	args := []string{verb, "-t", queryType, "-i", strconv.Itoa(t.npu)}
	if !t.omitChip {
		args = append(args, "-c", strconv.Itoa(t.chip))
	}
	return append(args, extra...)
}

func (t *ascendChipTarget) run(ctx context.Context, runner ascendCommandRunner, verb, queryType string, extra ...string) (string, error) {
	out, err := runner(ctx, t.args(verb, queryType, extra...)...)
	if t.chip == 0 && !t.omitChip && npuRejectsChipFlag(out, err) {
		t.omitChip = true
		out, err = runner(ctx, t.args(verb, queryType, extra...)...)
	}
	return out, err
}

func (t ascendChipTarget) manualSetDeviceShare() string {
	return "npu-smi " + strings.Join(t.args("set", "device-share", "-d", "1"), " ")
}

// EnsureDeviceShare makes the host driver state required for more than one
// logical container on a chip explicit and idempotent. Query and set address
// the chip the device index names (-i <npu> -c <chip>): chip 0 of the card on
// one-chip cards, the chip itself on multi-chip ones. Newer single-chip
// devices such as Ascend 950DT reject -c (exit 215) and are retried with -i
// alone.
func (p *AscendProber) EnsureDeviceShare(ctx context.Context, index int) (bool, error) {
	npu, chip := p.chipAddress(ctx, index)
	target := ascendChipTarget{npu: npu, chip: chip}
	out, err := target.run(ctx, runNPU, "info", "device-share")
	if err == nil && strings.Contains(strings.ToLower(out), "true") {
		return false, nil
	}
	setOut, setErr := target.run(ctx, runNPU, "set", "device-share", "-d", "1")
	if setErr != nil {
		return false, fmt.Errorf("enable Ascend device-share for card %d: %w%s; run: %s", index, setErr, npuOutputDetail(setOut), target.manualSetDeviceShare())
	}
	verified, verifyErr := target.run(ctx, runNPU, "info", "device-share")
	if verifyErr != nil || !strings.Contains(strings.ToLower(verified), "true") {
		return false, fmt.Errorf("Ascend device-share for card %d did not become enabled; run: %s", index, target.manualSetDeviceShare())
	}
	return true, nil
}

func npuRejectsChipFlag(out string, err error) bool {
	if err == nil {
		return false
	}
	return strings.Contains(strings.ToLower(out), "does not support input parameter of -c")
}

func npuOutputDetail(out string) string {
	out = strings.TrimSpace(out)
	if out == "" {
		return ""
	}
	const limit = 400
	if len(out) > limit {
		out = "..." + out[len(out)-limit:]
	}
	return ": " + strings.Join(strings.Fields(out), " ")
}

// PartitionHardwareID returns the VDie/DDie ID format required by vcann-rt's
// shared-memory ledger. Some driver-only 910B4 hosts reject the board query;
// callers deliberately fall back to a stable physical-card identifier there.
// The query addresses the chip the device index names, whose VDie differs
// from its sibling's on a multi-chip card; Ascend 950DT rejects -c and reports
// a DDie ID when queried with -i alone.
func (p *AscendProber) PartitionHardwareID(ctx context.Context, index int) string {
	npu, chip := p.chipAddress(ctx, index)
	target := ascendChipTarget{npu: npu, chip: chip}
	out, err := target.run(ctx, runNPUQuiet, "info", "board")
	if err != nil {
		return ""
	}
	for _, raw := range strings.Split(out, "\n") {
		line := strings.TrimSpace(strings.Trim(raw, "|"))
		key, value, ok := strings.Cut(line, ":")
		lowerKey := strings.ToLower(key)
		if !ok || (!strings.Contains(lowerKey, "vdie") && !strings.Contains(lowerKey, "ddie")) {
			continue
		}
		return strings.Join(strings.Fields(strings.TrimSpace(value)), "-")
	}
	return ""
}

func compactVisibleDevices(count int) string {
	values := make([]string, count)
	for i := range values {
		values[i] = strconv.Itoa(i)
	}
	return strings.Join(values, ",")
}

func runNPU(ctx context.Context, args ...string) (string, error) {
	out, err := runNPUQuiet(ctx, args...)
	if err != nil {
		slog.Warn("gpu command failed", "vendor", accelerator.VendorAscend, "args", args, "err", err)
	}
	return out, err
}

func runNPUQuiet(ctx context.Context, args ...string) (string, error) {
	slog.Debug("gpu command", "vendor", accelerator.VendorAscend, "args", args)
	var stdin io.Reader
	if len(args) > 0 && args[0] == "set" {
		// npu-smi 26.x prompts "Are you sure ... (Y/N)" for persistent
		// device-share mutations and exits 200 on EOF. Supplying confirmation
		// here preserves direct argv execution without involving a shell.
		stdin = strings.NewReader("Y\n")
	}
	return RunVendorCLI(ctx, stdin, "npu-smi", args...)
}
