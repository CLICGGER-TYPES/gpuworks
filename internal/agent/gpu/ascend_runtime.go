package gpu

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"gpuworks.ai/gpuworks/internal/accelerator"
	"gpuworks.ai/gpuworks/internal/agent/runtime"
)

const (
	ascendDockerRuntimeCheckTimeout = 5 * time.Second
	ascendDockerFallbackCooldown    = 5 * time.Minute
)

var _ LaunchFallbackInjector = (*AscendProber)(nil)

// DetectRuntimePlugin reports the Ascend Docker Runtime on a runtime that
// supports it (either required or optional); on the others GPUWorks always
// injects the devices and driver mounts itself and there is no plugin to look
// for.
func (p *AscendProber) DetectRuntimePlugin(ctx context.Context, driver string) runtime.PluginInfo {
	if accelerator.RuntimeGPUPlugin(accelerator.VendorAscend, driver) != accelerator.PluginAscendDockerRuntime &&
		accelerator.OptionalRuntimeGPUPlugin(accelerator.VendorAscend, driver) != accelerator.PluginAscendDockerRuntime {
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
	if ok, err := p.detectDockerAscendRuntime(ctx); err == nil && ok {
		return runtime.PluginInfo{Name: accelerator.PluginAscendDockerRuntime, Installed: true}
	}
	return runtime.PluginInfo{Name: accelerator.PluginAscendDockerRuntime}
}

func (p *AscendProber) dockerHasAscendRuntime(ctx context.Context) bool {
	p.dockerRuntimeMu.Lock()
	defer p.dockerRuntimeMu.Unlock()
	now := time.Now()
	if now.Before(p.dockerFallbackUntil) {
		return false
	}
	ttl := p.dockerRuntimeTTL
	if ttl <= 0 {
		ttl = ascendInfoCacheTTL
	}
	if !p.dockerCheckedAt.IsZero() && now.Sub(p.dockerCheckedAt) < ttl {
		return p.dockerHasAscend
	}
	failTTL := p.dockerFailureTTL
	if failTTL <= 0 {
		failTTL = ascendInfoFailureTTL
	}
	if !p.dockerFailedAt.IsZero() && now.Sub(p.dockerFailedAt) < failTTL {
		if p.dockerChecked {
			return p.dockerHasAscend
		}
		return false
	}
	ok, err := p.detectDockerAscendRuntime(ctx)
	if err != nil {
		p.dockerFailedAt = time.Now()
		if p.dockerChecked {
			return p.dockerHasAscend
		}
		return false
	}
	p.dockerHasAscend = ok
	p.dockerChecked = true
	p.dockerCheckedAt = time.Now()
	p.dockerFailedAt = time.Time{}
	return ok
}

func (p *AscendProber) markDockerAscendRuntimeFailed() {
	p.dockerRuntimeMu.Lock()
	defer p.dockerRuntimeMu.Unlock()
	cooldown := p.dockerFallbackTTL
	if cooldown <= 0 {
		cooldown = ascendDockerFallbackCooldown
	}
	p.dockerFallbackUntil = time.Now().Add(cooldown)
}

func (p *AscendProber) detectDockerAscendRuntime(ctx context.Context) (bool, error) {
	if p.dockerRuntimeFn != nil {
		return p.dockerRuntimeFn(ctx)
	}
	return detectDockerAscendRuntime(ctx)
}

func detectDockerAscendRuntime(ctx context.Context) (bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	out, err := RunTracked(ctx, "docker-ascend-runtime", ascendDockerRuntimeCheckTimeout, func(runCtx context.Context) *exec.Cmd {
		cmd := cliCommand(runCtx, "docker", "info", "--format", "{{json .Runtimes}}")
		cmd.Stderr = io.Discard
		return cmd
	})
	if err != nil {
		return false, err
	}
	var runtimes map[string]struct {
		Path string `json:"path"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &runtimes); err != nil {
		return false, err
	}
	entry, ok := runtimes["ascend"]
	if !ok {
		return false, nil
	}
	if entry.Path != "" {
		// Non-root agents in the docker group may hit EACCES when probing a
		// root-only Ascend install directory even though root-owned dockerd
		// can execute it. Only treat non-permission errors as a stale entry.
		if _, err := lookCLI(entry.Path); err != nil && !errors.Is(err, os.ErrPermission) {
			return false, nil
		}
	}
	return true, nil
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
		// Ascend Docker Runtime is the preferred path when configured on the
		// Docker daemon. It handles /dev/davinci* and driver mounts; per-device
		// visibility is env.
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

// ascendDirectDriverMounts are the host driver/DCMI paths that the Ascend
// Docker Runtime plugin normally injects implicitly. Plain runc under Docker,
// nerdctl/containerd, and Kubernetes have no such plugin, so they must be
// bind-mounted explicitly. Real-machine verified on 910B4 hosts (both Docker
// with --runtime=runc and nerdctl 1.7.6): raw /dev/davinciN passthrough plus
// these five mounts is sufficient for torch.npu.is_available() to return true
// — no CANN toolkit mount is needed beyond what the inference image itself
// bakes in.
//
// npu-smi is located from wherever the host installs it (/usr/local/bin or
// /usr/local/sbin on openEuler) and always mounted at /usr/local/bin/npu-smi
// so it is on the default container PATH even for non-root users.
// Generation-specific libraries (ascendOptionalDriverMounts, e.g. URMA on
// Ascend 950DT) are appended read-only only when present on the host.
func ascendDirectDriverMounts() []RuntimeMount {
	smi := "/usr/local/bin/npu-smi"
	if p, err := lookCLI("npu-smi"); err == nil && filepath.IsAbs(p) {
		smi = p
	}
	opt := ascendOptionalHostMounts()
	mounts := make([]RuntimeMount, 0, 1+len(ascendDriverMounts)+len(opt))
	mounts = append(mounts, RuntimeMount{Source: smi, Target: "/usr/local/bin/npu-smi", ReadOnly: true})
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

func ascendDirectDeviceInjection(indexes []int, runtimeClass string) RuntimeInjection {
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
		Grant:  runtime.DeviceGrant{RuntimeClass: runtimeClass, Devices: devices},
		Mounts: ascendDirectDriverMounts(),
	}
}

// RuntimeInjectionForDriver implements DriverAwareInjector.
//
// Layer 1 (preferred on Docker): when the Docker daemon registers the optional
// "ascend" runtime and it has not recently failed container creation, keep the
// plugin shape from RuntimeInjection (--runtime ascend + ASCEND_VISIBLE_DEVICES).
//
// Layer 2 (automatic fallback): when the optional Ascend Docker Runtime is
// absent, stale, or degraded on Docker, pin runtime.PlainRuntimeClass ("runc")
// and pass /dev/davinciN, present shared device nodes, and read-only host
// driver/DCMI mounts directly. nerdctl (no runtime pin; nerdctl already runs
// runc) and kube (device plugin + hostPath mounts) always use direct passthrough.
// Rootless execution (ViewHost / udocker) resolves host logical IDs for ACL.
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
	if target.View != runtime.ViewGranted || accelerator.RuntimeGPUPlugin(accelerator.VendorAscend, target.Name) != "" || len(indexes) == 0 {
		return base
	}
	runtimeClass := ""
	if accelerator.OptionalRuntimeGPUPlugin(accelerator.VendorAscend, target.Name) == accelerator.PluginAscendDockerRuntime {
		if p.dockerHasAscendRuntime(context.Background()) {
			return base
		}
		// Docker without a working optional Ascend Docker Runtime pins the
		// plain OCI runtime so a daemon whose default runtime injects another
		// vendor's devices cannot add them (ADR 0129 decision 8).
		runtimeClass = runtime.PlainRuntimeClass
	}
	return ascendDirectDeviceInjection(indexes, runtimeClass)
}

// FallbackInjectionOnRunError implements LaunchFallbackInjector. When a Layer 1
// Docker launch using --runtime ascend fails because of the Ascend OCI runtime
// or its prestart hook (and the workload did not request ascend-docker-runtime
// exclusive options such as vNPU carving), record a cooldown so subsequent
// launches go straight to Layer 2 and return the plain runc direct-passthrough
// injection for an immediate single retry.
func (p *AscendProber) FallbackInjectionOnRunError(req InjectionRequest, failedGrant runtime.DeviceGrant, runErr error) (RuntimeInjection, bool) {
	if failedGrant.RuntimeClass != "ascend" || req.Runtime.View != runtime.ViewGranted || len(req.Indexes) == 0 {
		return RuntimeInjection{}, false
	}
	if accelerator.OptionalRuntimeGPUPlugin(accelerator.VendorAscend, req.Runtime.Name) != accelerator.PluginAscendDockerRuntime {
		return RuntimeInjection{}, false
	}
	if strings.TrimSpace(req.Env["ASCEND_VNPU_SPECS"]) != "" || strings.TrimSpace(req.Env["ASCEND_RUNTIME_OPTIONS"]) != "" {
		return RuntimeInjection{}, false
	}
	if !errors.Is(runErr, runtime.ErrRuntimeClassLaunchFailed) {
		return RuntimeInjection{}, false
	}
	p.markDockerAscendRuntimeFailed()
	inj := ascendDirectDeviceInjection(req.Indexes, runtime.PlainRuntimeClass)
	inj.ClearEnv = []string{accelerator.AscendEnvVisibleDevices}
	return inj, true
}
