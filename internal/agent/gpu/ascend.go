package gpu

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"gpuworks.ai/gpuworks/internal/accelerator"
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

	// dockerRuntime* caches whether the local Docker daemon registers the
	// optional "ascend" OCI runtime and tracks launch-failure fallback
	// cooldowns (ascend_runtime.go).
	dockerRuntimeMu     sync.Mutex
	dockerHasAscend     bool
	dockerChecked       bool
	dockerCheckedAt     time.Time
	dockerFailedAt      time.Time
	dockerFallbackUntil time.Time
	dockerRuntimeTTL    time.Duration
	dockerFailureTTL    time.Duration
	dockerFallbackTTL   time.Duration
	dockerRuntimeFn     func(context.Context) (bool, error)
}

var ascendFrameworkProbeMiss sync.Once

func (p *AscendProber) Vendor() string { return accelerator.VendorAscend }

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
