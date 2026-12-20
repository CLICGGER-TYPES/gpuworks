package gpu

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/accelerator"
	agentruntime "gpuworks.ai/gpuworks/internal/agent/runtime"
)

func readIluvatarFixture(t *testing.T, name string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// Recorded on this host on 2026-12-07 (ixsmi 5.0.0): sixteen MR-V100 cards.
func TestParseIluvatarInfoReadsTheRecordedInventory(t *testing.T) {
	gpus, err := parseIluvatarInfo(readIluvatarFixture(t, "iluvatar-query-gpu-info.csv"))
	if err != nil || len(gpus) != 16 {
		t.Fatalf("parseIluvatarInfo() = %d cards, %v; want 16", len(gpus), err)
	}
	first := gpus[0]
	if first.Index != 0 || first.UUID != "GPU-6dafae55-b361-5d63-8c98-5a9eab85580b" || first.PCIeBDF != "0000:1b:00.0" {
		t.Fatalf("card 0 identity = %+v", first)
	}
	if first.Name != "MR-V100" || first.ArchID != "MR-V100" || first.Vendor != accelerator.VendorIluvatar {
		t.Fatalf("card 0 name = %q, arch = %q, vendor = %q", first.Name, first.ArchID, first.Vendor)
	}
	if first.MemoryTotalBytes != 32768*1024*1024 || first.PowerLimitWatts != 150 || first.DriverVersion != "5.0.0" {
		t.Fatalf("card 0 facts = %+v", first)
	}
	if !first.Healthy || first.HealthStatus != accelerator.HealthOK {
		t.Fatalf("a card with no errors = %+v", first)
	}
}

func TestParseIluvatarInfoRefusesAnIncompleteListing(t *testing.T) {
	good := readIluvatarFixture(t, "iluvatar-query-gpu-info.csv")
	lines := strings.Split(strings.TrimRight(good, "\n"), "\n")
	cases := map[string]string{
		"a truncated row":        strings.Join(lines[:1], "\n") + "\n1, Iluvatar MR-V100\n",
		"a repeated index":       strings.Join([]string{lines[0], strings.Replace(lines[1], "\n", "", 1)}, "\n") + "\n" + strings.Replace(lines[1], "1,", "0,", 1),
		"a repeated PCI address": lines[0] + "\n" + strings.Replace(lines[1], "00000000:1C:00.0", "00000000:1B:00.0", 1),
		"a non-numeric index":    strings.Replace(lines[0], "0, Iluvatar", "x, Iluvatar", 1),
	}
	for name, out := range cases {
		if gpus, err := parseIluvatarInfo(out); err == nil {
			t.Errorf("%s: parsed %d cards, want a refused listing", name, len(gpus))
		}
	}
}

func TestParseIluvatarInfoFlagsUncorrectedMemoryErrors(t *testing.T) {
	row := "3, Iluvatar MR-V100, GPU-12b46904-de51-5d6c-83ac-7de06e5c2e1b, 00000000:20:00.0, 32768, 150, 5.0.0, 2, 0"
	gpus, err := parseIluvatarInfo(row)
	if err != nil || len(gpus) != 1 {
		t.Fatalf("parseIluvatarInfo() = %+v, %v", gpus, err)
	}
	if gpus[0].HealthCode != accelerator.HealthMemoryUncorrectable || gpus[0].Healthy {
		t.Fatalf("a card with volatile uncorrected errors = %+v", gpus[0])
	}
	history := strings.Replace(row, ", 2, 0", ", 0, 4", 1)
	gpus, err = parseIluvatarInfo(history)
	if err != nil || len(gpus) != 1 {
		t.Fatalf("parseIluvatarInfo(history) = %+v, %v", gpus, err)
	}
	if gpus[0].HealthCode != accelerator.HealthMemoryErrorHistory || !gpus[0].Healthy {
		t.Fatalf("a card with lifetime errors only = %+v", gpus[0])
	}
}

func TestParseIluvatarMetricsReadsMemoryInBytes(t *testing.T) {
	metrics, err := parseIluvatarMetrics(readIluvatarFixture(t, "iluvatar-query-gpu-metrics.csv"))
	if err != nil || len(metrics) != 16 {
		t.Fatalf("parseIluvatarMetrics() = %d rows, %v; want 16", len(metrics), err)
	}
	m := metrics[0]
	if m.Index != 0 || m.Vendor != accelerator.VendorIluvatar {
		t.Fatalf("metric 0 = %+v", m)
	}
	if m.Values["gpuworks_gpu_memory_total_bytes"] != 32768*1024*1024 {
		t.Fatalf("total memory = %v", m.Values["gpuworks_gpu_memory_total_bytes"])
	}
	if m.Values["gpuworks_gpu_memory_used_bytes"] != 30826*1024*1024 {
		t.Fatalf("used memory = %v", m.Values["gpuworks_gpu_memory_used_bytes"])
	}
}

// Probe runs ixsmi through the PATH it finds it on: the same path the
// agent uses on a host, so this exercises the real listing and the baseline.
func TestIluvatarProbePublishesTheIdentitiesAGrantIsCheckedAgainst(t *testing.T) {
	useIxsmi(t)

	p := &IluvatarProber{hostRoot: t.TempDir()}
	gpus, err := p.Probe(context.Background())
	if err != nil || len(gpus) != 16 || gpus[1].UUID != "GPU-e3ae6845-d569-5ee2-9c14-fe839a169248" {
		t.Fatalf("Probe() = %d cards, %v", len(gpus), err)
	}
	if got := p.seen.all(); len(got) != 16 {
		t.Fatalf("baseline holds %d cards, want 16", len(got))
	}
}

// fakeIluvatarHost describes the host a grant is checked against: the cards
// ixsmi lists are the fixture's sixteen, each node is a character device whose
// major:minor matches the driver's sysfs mapping, and the runtime control node
// and host driver libraries are present.
type fakeIluvatarHost struct {
	t                *testing.T
	sysfs            map[string]string
	devices          map[string]os.FileInfo
	missingLibraries map[string]bool
}

type fakeDevice struct {
	mode os.FileMode
	rdev uint64
}

func (f fakeDevice) Name() string       { return "" }
func (f fakeDevice) Size() int64        { return 0 }
func (f fakeDevice) Mode() os.FileMode  { return f.mode }
func (f fakeDevice) ModTime() time.Time { return time.Time{} }
func (f fakeDevice) IsDir() bool        { return false }
func (f fakeDevice) Sys() any           { return fakeDeviceStat(f.rdev) }

func newFakeIluvatarHost(t *testing.T) *fakeIluvatarHost {
	h := &fakeIluvatarHost{t: t, sysfs: map[string]string{}, devices: map[string]os.FileInfo{}, missingLibraries: map[string]bool{}}
	for i := 0; i < 16; i++ {
		h.sysfs["/sys/class/iluvatar-sys/iluvatar"+strconv.Itoa(i)+"/dev"] = "234:" + strconv.Itoa(i) + "\n"
		h.devices["/dev/iluvatar"+strconv.Itoa(i)] = fakeDevice{mode: os.ModeDevice | os.ModeCharDevice, rdev: 234<<8 | uint64(i)}
	}
	h.devices["/dev/itrctl"] = fakeDevice{mode: os.ModeDevice | os.ModeCharDevice, rdev: 511 << 8}
	return h
}

func (h *fakeIluvatarHost) prober() *IluvatarProber {
	return &IluvatarProber{
		hostRoot:    h.t.TempDir(),
		hostRuntime: func() accelerator.HostRuntime { return accelerator.HostRuntime{OS: "linux", Arch: "amd64"} },
		readFile: func(path string) ([]byte, error) {
			if raw, ok := h.sysfs[path]; ok {
				return []byte(raw), nil
			}
			return nil, os.ErrNotExist
		},
		stat: func(path string) (os.FileInfo, error) {
			for _, library := range iluvatarDriverLibraries {
				if path != library {
					continue
				}
				if h.missingLibraries[library] {
					return nil, os.ErrNotExist
				}
				return fakeDevice{mode: 0}, nil
			}
			if info, ok := h.devices[path]; ok {
				return info, nil
			}
			return nil, os.ErrNotExist
		},
	}
}

// useIxsmi points PATH at an ixsmi that lists the fixture cards, the way the
// probe sees them.
func useIxsmi(t *testing.T) {
	t.Helper()
	useIxsmiListing(t, filepath.Join(wd(t), "testdata", "iluvatar-query-gpu-info.csv"))
}

// useIxsmiListing points PATH at an ixsmi that lists the given file, so a test
// can change what the driver reports between probe and grant.
func useIxsmiListing(t *testing.T, listing string) {
	t.Helper()
	bin := t.TempDir()
	script := "#!/bin/sh\ncase \"$1\" in\n--query-gpu=index,name,uuid*) /bin/cat " + listing + " ;;\n*) exit 2 ;;\nesac\n"
	if err := os.WriteFile(filepath.Join(bin, "ixsmi"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
}

// A grant names the selected cards' nodes, the runtime control node and the
// host driver libraries, and exposes the selection through CUDA_VISIBLE_DEVICES.
// Docker sees only the granted nodes, so the selection names their positions.
func TestIluvatarGrantsSelectedCardsWithTheRuntimeDevices(t *testing.T) {
	useIxsmi(t)
	h := newFakeIluvatarHost(t)
	inj := h.prober().RuntimeInjectionForDriver([]int{0, 3}, agentruntime.TargetNamed(accelerator.RuntimeDocker))
	if inj.UnsupportedReason != "" {
		t.Fatalf("RuntimeInjection refused: %s", inj.UnsupportedReason)
	}
	want := []agentruntime.Device{
		{Path: "/dev/iluvatar0", Access: agentruntime.DeviceAccessAll},
		{Path: "/dev/iluvatar3", Access: agentruntime.DeviceAccessAll},
		{Path: "/dev/itrctl", Access: agentruntime.DeviceAccessAll},
	}
	if len(inj.Grant.Devices) != len(want) {
		t.Fatalf("Devices = %+v, want %+v", inj.Grant.Devices, want)
	}
	for i := range want {
		if inj.Grant.Devices[i] != want[i] {
			t.Fatalf("Devices[%d] = %+v, want %+v", i, inj.Grant.Devices[i], want[i])
		}
	}
	if inj.Grant.RuntimeClass != agentruntime.PlainRuntimeClass {
		t.Fatalf("RuntimeClass = %q, want the plain runtime", inj.Grant.RuntimeClass)
	}
	if inj.Env[accelerator.EnvCUDAVisibleDevices] != "0,1" {
		t.Fatalf("CUDA_VISIBLE_DEVICES = %q, want container numbers 0,1", inj.Env[accelerator.EnvCUDAVisibleDevices])
	}
	if len(inj.Mounts) != len(iluvatarDriverLibraries) {
		t.Fatalf("Mounts = %+v, want %d host libraries", inj.Mounts, len(iluvatarDriverLibraries))
	}
	for i, library := range iluvatarDriverLibraries {
		if got := inj.Mounts[i]; got.Source != library || got.Target != library || !got.ReadOnly {
			t.Fatalf("Mounts[%d] = %+v, want %s read-only at its own path", i, got, library)
		}
	}
	if len(inj.Grant.Replaces.Devices) != 17 {
		t.Fatalf("Replaces.Devices = %d entries, want the sixteen cards and the control node", len(inj.Grant.Replaces.Devices))
	}
}

// Docker passes only the selected nodes, so Corex numbers them in host order
// from zero; the selection must name those container numbers.
func TestIluvatarDockerNamesCompactIndexes(t *testing.T) {
	useIxsmi(t)
	h := newFakeIluvatarHost(t)
	p := h.prober()
	inj := p.RuntimeInjectionForDriver([]int{4, 5, 6, 7}, agentruntime.TargetNamed(accelerator.RuntimeDocker))
	if inj.UnsupportedReason != "" {
		t.Fatalf("docker: refused: %s", inj.UnsupportedReason)
	}
	if got := inj.Env[accelerator.EnvCUDAVisibleDevices]; got != "0,1,2,3" {
		t.Fatalf("docker: CUDA_VISIBLE_DEVICES = %q, want 0,1,2,3", got)
	}
}

// Every shortfall refuses the whole grant: the container must not start with
// some of its cards.
func TestIluvatarRefusesAnUnverifiableGrant(t *testing.T) {
	useIxsmi(t)
	cases := map[string]func(h *fakeIluvatarHost, p *IluvatarProber) []int{
		"an index the host does not list": func(*fakeIluvatarHost, *IluvatarProber) []int { return []int{16} },
		"an index selected twice":         func(*fakeIluvatarHost, *IluvatarProber) []int { return []int{1, 1} },
		"a card whose node is missing": func(h *fakeIluvatarHost, _ *IluvatarProber) []int {
			delete(h.devices, "/dev/iluvatar2")
			return []int{2}
		},
		"a node whose minor the driver disagrees with": func(h *fakeIluvatarHost, _ *IluvatarProber) []int {
			h.sysfs["/sys/class/iluvatar-sys/iluvatar2/dev"] = "234:9\n"
			return []int{2}
		},
		"no runtime control node": func(h *fakeIluvatarHost, _ *IluvatarProber) []int {
			delete(h.devices, "/dev/itrctl")
			return []int{0}
		},
		"no host libcuda": func(h *fakeIluvatarHost, _ *IluvatarProber) []int {
			h.missingLibraries[iluvatarDriverLibrary] = true
			return []int{0}
		},
		"no host libixml": func(h *fakeIluvatarHost, _ *IluvatarProber) []int {
			h.missingLibraries[iluvatarPlatformLibrary] = true
			return []int{0}
		},
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			h := newFakeIluvatarHost(t)
			p := h.prober()
			indexes := setup(h, p)
			inj := p.RuntimeInjectionForDriver(indexes, agentruntime.TargetNamed(accelerator.RuntimeDocker))
			if inj.UnsupportedReason == "" {
				t.Fatalf("RuntimeInjection granted %v: %+v", indexes, inj)
			}
			if len(inj.Grant.Devices) != 0 || len(inj.Env) != 0 || len(inj.Mounts) != 0 {
				t.Fatalf("a refused grant still carried a device, env or mount: %+v", inj)
			}
		})
	}
}

// A card that was replaced after probe is a different card, even at the same
// index: the grant names only what the probe saw.
func TestIluvatarRefusesACardThatChangedSinceProbe(t *testing.T) {
	listing := filepath.Join(t.TempDir(), "ixsmi.csv")
	raw := readIluvatarFixture(t, "iluvatar-query-gpu-info.csv")
	if err := os.WriteFile(listing, []byte(raw), 0o644); err != nil {
		t.Fatal(err)
	}
	useIxsmiListing(t, listing)

	h := newFakeIluvatarHost(t)
	p := h.prober()
	if _, err := p.Probe(context.Background()); err != nil {
		t.Fatalf("Probe: %v", err)
	}

	swapped := strings.Replace(raw,
		"GPU-6dafae55-b361-5d63-8c98-5a9eab85580b, 00000000:1B:00.0",
		"GPU-00000000-0000-5000-8000-000000000000, 00000000:21:00.0", 1)
	if swapped == raw {
		t.Fatal("fixture card 0 not found")
	}
	if err := os.WriteFile(listing, []byte(swapped), 0o644); err != nil {
		t.Fatal(err)
	}

	inj := p.RuntimeInjectionForDriver([]int{0}, agentruntime.TargetNamed(accelerator.RuntimeDocker))
	if inj.UnsupportedReason == "" || len(inj.Grant.Devices) != 0 {
		t.Fatalf("a card that changed since probe was granted: %+v", inj)
	}
	if inj := p.RuntimeInjectionForDriver([]int{1}, agentruntime.TargetNamed(accelerator.RuntimeDocker)); inj.UnsupportedReason != "" {
		t.Fatalf("an unchanged card was refused: %s", inj.UnsupportedReason)
	}
}

func TestIluvatarRejectsUnsupportedHostBeforeDeviceGrant(t *testing.T) {
	p := newFakeIluvatarHost(t).prober()
	p.hostRuntime = func() accelerator.HostRuntime { return accelerator.HostRuntime{OS: "darwin", Arch: "arm64"} }
	inj := p.RuntimeInjectionForDriver([]int{0}, agentruntime.TargetNamed(accelerator.RuntimeDocker))
	if inj.Failure == nil || inj.Failure.OS != "darwin" || inj.Failure.RequiredOS != "linux" || len(inj.Grant.Devices) != 0 {
		t.Fatalf("unsupported host did not receive the platform rejection: %+v", inj)
	}
}

// A runtime Iluvatar cards are not declared for gets nothing, whatever it asks.
func TestIluvatarRefusesARuntimeItDoesNotDeclare(t *testing.T) {
	useIxsmi(t)
	for _, name := range []string{accelerator.RuntimeNerdctl, accelerator.RuntimeKube, "udocker"} {
		h := newFakeIluvatarHost(t)
		inj := h.prober().RuntimeInjectionForDriver([]int{0}, agentruntime.TargetNamed(name))
		if inj.UnsupportedReason == "" || len(inj.Grant.Devices) != 0 {
			t.Fatalf("%s was granted Iluvatar cards: %+v", name, inj)
		}
	}
}

func TestIluvatarRuntimeInjectionOfNothingGrantsNothing(t *testing.T) {
	p := &IluvatarProber{}
	if inj := p.RuntimeInjection(nil); inj.UnsupportedReason != "" || len(inj.Env) != 0 || len(inj.Mounts) != 0 {
		t.Fatalf("RuntimeInjection(nil) = %+v, want an empty grant", inj)
	}
}

func wd(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	return dir
}
