package gpu

import (
	"context"
	"os"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/accelerator"
	"gpuworks.ai/gpuworks/internal/agent/runtime"
	"gpuworks.ai/gpuworks/internal/proto"
)

// The grant was measured on an eight-card MXC550 host on 2026-12-12: a
// container given /dev/mxcd and one card's DRM render node sees exactly that
// card and cannot open another card's node. The fixtures below describe two
// of those cards, with the DRM numbering that host really has: GPU#3 is
// 0000:5a:00.0, whose nodes are card4 and renderD131.
const metaxGrantList = `mx-smi  version: 3.100.0
GPU#0    MXC550      0000:0f:00.0   Available (UUID: GPU-00000000-0000-4000-8000-000000000001)
GPU#3    MXC550      0000:5a:00.0   Available (UUID: GPU-00000000-0000-4000-8000-000000000004)
`

const metaxGrantSummary = `GPU#0  MXC550  0000:0f:00.0
    Memory
        vram total                            : 67108864 KB
GPU#3  MXC550  0000:5a:00.0
    Memory
        vram total                            : 67108864 KB
`

const metaxGrantVersion = "KMD : 3.100.0\nMACA : 3.8.5.14\n"

// metaxDev encodes a device number the way Linux does, so that a fixture node
// carries the major and minor sysfs names for it.
func metaxDev(major, minor uint64) uint64 {
	return (major&0xfff)<<8 | (major&^0xfff)<<32 | (minor & 0xff) | (minor&^0xff)<<12
}

// metaxFakeNode is a device node a fixture describes: its mode says whether
// it is a character device, and its device number is what stat(2) reports.
type metaxFakeNode struct {
	name         string
	major, minor uint64
	char         bool
}

func metaxFakeStat(major, minor uint64) any {
	stat := &syscall.Stat_t{}
	field := reflect.ValueOf(stat).Elem().FieldByName("Rdev")
	if field.CanUint() {
		field.SetUint(metaxDev(major, minor))
	} else {
		field.SetInt(int64(metaxDev(major, minor)))
	}
	return stat
}

func (n metaxFakeNode) Name() string       { return n.name }
func (n metaxFakeNode) Size() int64        { return 0 }
func (n metaxFakeNode) ModTime() time.Time { return time.Time{} }
func (n metaxFakeNode) IsDir() bool        { return false }
func (n metaxFakeNode) Sys() any           { return metaxFakeStat(n.major, n.minor) }
func (n metaxFakeNode) Mode() os.FileMode {
	if n.char {
		return os.ModeCharDevice | 0o660
	}
	return 0o660
}

type metaxFakeEntry struct{ name string }

func (e metaxFakeEntry) Name() string               { return e.name }
func (e metaxFakeEntry) IsDir() bool                { return true }
func (e metaxFakeEntry) Type() os.FileMode          { return os.ModeDir }
func (e metaxFakeEntry) Info() (os.FileInfo, error) { return metaxFakeNode{name: e.name}, nil }

// metaxGrantFixture describes what mx-smi, sysfs and /dev say about a host.
type metaxGrantFixture struct {
	list  string
	files map[string]string
	dirs  map[string][]os.DirEntry
	nodes map[string]metaxFakeNode
}

func newMetaXGrantFixture() *metaxGrantFixture {
	return &metaxGrantFixture{
		list: metaxGrantList,
		files: map[string]string{
			"/sys/bus/pci/devices/0000:0f:00.0/vendor":             "0x9999\n",
			"/sys/bus/pci/devices/0000:0f:00.0/drm/renderD128/dev": "226:128\n",
			"/sys/bus/pci/devices/0000:5a:00.0/vendor":             "0x9999\n",
			"/sys/bus/pci/devices/0000:5a:00.0/drm/renderD131/dev": "226:131\n",
		},
		dirs: map[string][]os.DirEntry{
			"/sys/bus/pci/devices/0000:0f:00.0/drm": {metaxFakeEntry{"card1"}, metaxFakeEntry{"renderD128"}},
			"/sys/bus/pci/devices/0000:5a:00.0/drm": {metaxFakeEntry{"card4"}, metaxFakeEntry{"renderD131"}},
			"/dev/dri": {
				metaxFakeEntry{"card1"},
				metaxFakeEntry{"renderD128"},
				metaxFakeEntry{"card4"},
				metaxFakeEntry{"renderD131"},
				metaxFakeEntry{"card9"},
				metaxFakeEntry{"renderD200"},
			},
			"/dev/dri/by-path": {
				metaxFakeEntry{"pci-0000:0f:00.0-render"},
				metaxFakeEntry{"pci-0000:5a:00.0-render"},
			},
		},
		nodes: map[string]metaxFakeNode{
			"/dev/dri/renderD128": {name: "renderD128", major: 226, minor: 128, char: true},
			"/dev/dri/renderD131": {name: "renderD131", major: 226, minor: 131, char: true},
			"/dev/mxcd":           {name: "mxcd", major: 504, minor: 0, char: true},
		},
	}
}

func (f *metaxGrantFixture) prober() *MetaXProber {
	p := &MetaXProber{
		run: func(_ context.Context, args ...string) (string, error) {
			switch {
			case len(args) == 1 && args[0] == "-L":
				return f.list, nil
			case len(args) == 1 && args[0] == "-s":
				return metaxGrantSummary, nil
			case len(args) == 1 && args[0] == "--show-version":
				return metaxGrantVersion, nil
			}
			return "", os.ErrInvalid
		},
		lookPath: func(string) (string, error) { return "/usr/bin/mx-smi", nil },
		platform: func() accelerator.HostRuntime {
			return accelerator.HostRuntime{OS: "linux", Arch: "amd64"}
		},
		readFile: func(path string) ([]byte, error) {
			if value, ok := f.files[path]; ok {
				return []byte(value), nil
			}
			return nil, os.ErrNotExist
		},
		readDir: func(path string) ([]os.DirEntry, error) {
			if entries, ok := f.dirs[path]; ok {
				return entries, nil
			}
			return nil, os.ErrNotExist
		},
		stat: func(path string) (os.FileInfo, error) {
			if node, ok := f.nodes[path]; ok {
				return node, nil
			}
			return nil, os.ErrNotExist
		},
	}
	// The fixture models a host after a successful probe; each grant is
	// checked against the baseline the probe published.
	cards, _ := validatedMetaXList(metaxGrantList)
	p.seen.publish(cards)
	return p
}

func metaxGrantedTarget() runtime.Target {
	return runtime.Target{Name: "docker", View: runtime.ViewGranted}
}

func metaxRefused(t *testing.T, got RuntimeInjection, wantCode string) {
	t.Helper()
	if got.UnsupportedReason == "" {
		t.Fatalf("granted %+v, want a refusal", got)
	}
	if got.Failure == nil || got.Failure.Code != wantCode {
		t.Fatalf("failure = %+v, want %s", got.Failure, wantCode)
	}
	if !got.Grant.Empty() || len(got.Env) != 0 || len(got.ClearEnv) != 0 || len(got.Mounts) != 0 {
		t.Fatalf("a refusal left something behind: %+v", got)
	}
}

// The one card the scheduler chose is the one the container gets: the
// control node and that card's render node, the plain runtime, and the
// selection keys the container must read.
func TestMetaXGrantsTheSelectedCardOnly(t *testing.T) {
	p := newMetaXGrantFixture().prober()
	got := ResolveInjection(context.Background(), p, InjectionRequest{Indexes: []int{3}, Runtime: metaxGrantedTarget()})
	if got.UnsupportedReason != "" {
		t.Fatalf("refused: %s", got.UnsupportedReason)
	}
	if got.Grant.Vendor != accelerator.VendorMetaX {
		t.Fatalf("grant vendor = %q", got.Grant.Vendor)
	}
	if got.Grant.RuntimeClass != runtime.PlainRuntimeClass {
		t.Fatalf("runtime class = %q, want the plain runtime", got.Grant.RuntimeClass)
	}
	want := []runtime.Device{
		{Path: "/dev/mxcd", Access: runtime.DeviceAccessAll},
		{Path: "/dev/dri/renderD131", Access: runtime.DeviceAccessAll},
	}
	if len(got.Grant.Devices) != len(want) {
		t.Fatalf("devices = %+v, want %+v", got.Grant.Devices, want)
	}
	for i := range want {
		if got.Grant.Devices[i] != want[i] {
			t.Fatalf("devices = %+v, want %+v", got.Grant.Devices, want)
		}
	}
	if len(got.Mounts) != 0 {
		t.Fatalf("mounts = %+v, want none: the image carries its own MACA user space", got.Mounts)
	}
	if !got.Grant.Replaces.ToolkitRequest {
		t.Fatal("grant does not replace the workload's own --gpus request")
	}
	// Every device node the driver publishes is replaced among the
	// workload's own mappings, so that it cannot add another card's node.
	replaced := map[string]bool{}
	for _, path := range got.Grant.Replaces.Devices {
		replaced[path] = true
	}
	for _, path := range []string{
		"/dev/mxcd", "/dev/dri", "/dev/dri/by-path",
		"/dev/dri/by-path/pci-0000:0f:00.0-render",
		"/dev/dri/by-path/pci-0000:5a:00.0-render",
		"/dev/dri/renderD128", "/dev/dri/renderD131", "/dev/dri/card1", "/dev/dri/card4",
		"/dev/dri/renderD200", "/dev/dri/card9",
	} {
		if !replaced[path] {
			t.Fatalf("replaced = %v, want %s among them", got.Grant.Replaces.Devices, path)
		}
	}
	if len(got.Grant.OffEnv) != 0 {
		t.Fatalf("off values = %+v, want none: MetaX declares no device switch", got.Grant.OffEnv)
	}
}

// The workload's own device mappings and toolkit request are removed before
// the grant's devices are appended: a directory mount, a by-path alias, or
// --gpus all must not expose the other cards.
func TestMetaXGrantReplacesTheWholeDRMTree(t *testing.T) {
	fixture := newMetaXGrantFixture()
	got := fixture.prober().RuntimeInjectionForDriver([]int{3}, metaxGrantedTarget())
	if got.UnsupportedReason != "" {
		t.Fatalf("refused: %s", got.UnsupportedReason)
	}
	spec := runtime.WorkloadSpec{
		DockerArgs: []string{
			"--gpus", "all",
			"--device", "/dev/dri",
			"--device=/dev/dri/by-path/pci-0000:5a:00.0-render:/dev/dri/renderD131",
			"--device", "/dev/dri/renderD128:/dev/dri/renderD128:rwm",
			"--device", "/dev/infiniband/uverbs0",
			"--cap-add", "SYS_PTRACE",
		},
		Grant: got.Grant,
	}
	args := strings.Join(spec.OwnDockerArgs(), " ")
	for _, gone := range []string{"--gpus", "/dev/dri ", "/dev/dri/", "renderD128"} {
		if strings.Contains(args, gone) {
			t.Fatalf("OwnDockerArgs = %q, still contains %q", args, gone)
		}
	}
	for _, kept := range []string{"/dev/infiniband/uverbs0", "SYS_PTRACE"} {
		if !strings.Contains(args, kept) {
			t.Fatalf("OwnDockerArgs = %q, lost unrelated %q", args, kept)
		}
	}
}

// Missing by-path aliases do not block a healthy card: the directories are
// still replaced, and the selected card's own nodes are still verified.
func TestMetaXGrantWithoutByPathDirectory(t *testing.T) {
	fixture := newMetaXGrantFixture()
	delete(fixture.dirs, "/dev/dri/by-path")
	got := fixture.prober().RuntimeInjectionForDriver([]int{3}, metaxGrantedTarget())
	if got.UnsupportedReason != "" {
		t.Fatalf("refused without by-path directory: %s", got.UnsupportedReason)
	}
	replaced := map[string]bool{}
	for _, path := range got.Grant.Replaces.Devices {
		replaced[path] = true
	}
	if !replaced["/dev/dri"] || !replaced["/dev/dri/by-path"] {
		t.Fatalf("replaced = %v, want both DRM directories", got.Grant.Replaces.Devices)
	}
}

// A bad card the scheduler did not select must not block a healthy card's
// grant. The unhealthy card's device nodes that can still be read are replaced
// among the workload's mappings, but its sysfs or device errors are ignored.
func TestMetaXBadCardDoesNotBlockAHealthyGrant(t *testing.T) {
	for _, tc := range []struct {
		name    string
		prepare func(*metaxGrantFixture)
		// replaced lists the unselected card's nodes that are still collected.
		replaced []string
	}{
		{
			name: "unselected card's vendor cannot be verified",
			prepare: func(f *metaxGrantFixture) {
				delete(f.files, "/sys/bus/pci/devices/0000:0f:00.0/vendor")
			},
			replaced: []string{"/dev/dri/renderD128", "/dev/dri/card1"},
		},
		{
			name: "unselected card's render device mapping is broken",
			prepare: func(f *metaxGrantFixture) {
				f.files["/sys/bus/pci/devices/0000:0f:00.0/drm/renderD128/dev"] = "226:999\n"
			},
			replaced: []string{"/dev/dri/renderD128", "/dev/dri/card1"},
		},
		{
			name: "unselected card's DRM directory is missing",
			prepare: func(f *metaxGrantFixture) {
				// The fixture reports an undeclared directory as absent.
				delete(f.dirs, "/sys/bus/pci/devices/0000:0f:00.0/drm")
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newMetaXGrantFixture()
			tc.prepare(fixture)
			got := fixture.prober().RuntimeInjectionForDriver([]int{3}, metaxGrantedTarget())
			if got.UnsupportedReason != "" {
				t.Fatalf("healthy card refused because of an unselected bad card: %s", got.UnsupportedReason)
			}
			if len(got.Grant.Devices) != 2 || got.Grant.Devices[1].Path != "/dev/dri/renderD131" {
				t.Fatalf("devices = %+v, want the healthy card's render node", got.Grant.Devices)
			}
			replaced := map[string]bool{}
			for _, path := range got.Grant.Replaces.Devices {
				replaced[path] = true
			}
			for _, path := range append([]string{"/dev/mxcd", "/dev/dri/renderD131", "/dev/dri/card4"}, tc.replaced...) {
				if !replaced[path] {
					t.Fatalf("replaced = %v, want %s among them", got.Grant.Replaces.Devices, path)
				}
			}
		})
	}
}

// Docker passes only the granted nodes, so MACA numbers the card 0 inside the
// container; a runtime that shows the host's /dev keeps the host's number.
func TestMetaXGrantNumbersTheCardAsTheRuntimeSeesIt(t *testing.T) {
	p := newMetaXGrantFixture().prober()
	for _, tc := range []struct {
		view runtime.DeviceView
		want string
	}{
		{runtime.ViewGranted, "0"},
		{runtime.ViewHost, "3"},
	} {
		got := p.RuntimeInjectionForDriver([]int{3}, runtime.Target{Name: "docker", View: tc.view})
		if got.UnsupportedReason != "" {
			t.Fatalf("view %v refused: %s", tc.view, got.UnsupportedReason)
		}
		if got.Env[metaxVisibleDevices] != tc.want || got.Env[accelerator.EnvCUDAVisibleDevices] != tc.want {
			t.Fatalf("view %v env = %+v, want %s", tc.view, got.Env, tc.want)
		}
		if len(got.ClearEnv) != 2 {
			t.Fatalf("clear = %v, want both selection keys", got.ClearEnv)
		}
	}
}

// A caller that does not say which container runtime starts the workload
// gets nothing, and no vendor CLI is run for it.
func TestMetaXGrantsNothingWithoutARuntime(t *testing.T) {
	p := &MetaXProber{run: func(context.Context, ...string) (string, error) {
		t.Fatal("injection invoked mx-smi")
		return "", nil
	}}
	got := p.RuntimeInjection([]int{3})
	if got.UnsupportedReason == "" || !got.Grant.Empty() || len(got.Env) != 0 || len(got.Mounts) != 0 {
		t.Fatalf("granted %+v without a runtime", got)
	}
	if got := p.RuntimeInjection(nil); got.UnsupportedReason != "" || !got.Grant.Empty() {
		t.Fatalf("empty selection = %+v", got)
	}
}

func TestMetaXGrantRefusals(t *testing.T) {
	for _, tc := range []struct {
		name    string
		prepare func(*metaxGrantFixture)
		indexes []int
		target  runtime.Target
		want    string
	}{
		{
			name:    "two cards: the container device view is verified for one",
			indexes: []int{0, 3},
			target:  metaxGrantedTarget(),
			want:    proto.ErrorAcceleratorDeviceUnavailable,
		},
		{
			name:    "an index the inventory does not list",
			indexes: []int{5},
			target:  metaxGrantedTarget(),
			want:    proto.ErrorAcceleratorDeviceUnavailable,
		},
		{
			name: "the render node is not the device sysfs names",
			prepare: func(f *metaxGrantFixture) {
				f.files["/sys/bus/pci/devices/0000:5a:00.0/drm/renderD131/dev"] = "226:132\n"
			},
			indexes: []int{3},
			target:  metaxGrantedTarget(),
			want:    proto.ErrorAcceleratorDeviceUnavailable,
		},
		{
			name: "the render node is not a character device",
			prepare: func(f *metaxGrantFixture) {
				node := f.nodes["/dev/dri/renderD131"]
				node.char = false
				f.nodes["/dev/dri/renderD131"] = node
			},
			indexes: []int{3},
			target:  metaxGrantedTarget(),
			want:    proto.ErrorAcceleratorDeviceUnavailable,
		},
		{
			name: "the control node is missing",
			prepare: func(f *metaxGrantFixture) {
				delete(f.nodes, "/dev/mxcd")
			},
			indexes: []int{3},
			target:  metaxGrantedTarget(),
			want:    proto.ErrorAcceleratorDeviceUnavailable,
		},
		{
			name: "the PCI function is another vendor's",
			prepare: func(f *metaxGrantFixture) {
				f.files["/sys/bus/pci/devices/0000:5a:00.0/vendor"] = "0x1234\n"
			},
			indexes: []int{3},
			target:  metaxGrantedTarget(),
			want:    proto.ErrorAcceleratorDeviceUnavailable,
		},
		{
			name: "two render nodes for one card",
			prepare: func(f *metaxGrantFixture) {
				f.dirs["/sys/bus/pci/devices/0000:5a:00.0/drm"] = []os.DirEntry{
					metaxFakeEntry{"card4"}, metaxFakeEntry{"renderD131"}, metaxFakeEntry{"renderD132"},
				}
			},
			indexes: []int{3},
			target:  metaxGrantedTarget(),
			want:    proto.ErrorAcceleratorDeviceUnavailable,
		},
		{
			name: "the card is unavailable",
			prepare: func(f *metaxGrantFixture) {
				f.list = `mx-smi  version: 3.100.0
GPU#3    MXC550      0000:5a:00.0   Unavailable (UUID: GPU-00000000-0000-4000-8000-000000000004) (reason: ECC)
`
			},
			indexes: []int{3},
			target:  metaxGrantedTarget(),
			want:    proto.ErrorAcceleratorDeviceUnavailable,
		},
		{
			name: "a truncated inventory",
			prepare: func(f *metaxGrantFixture) {
				f.list = `mx-smi  version: 3.100.0
GPU#3    MXC550      0000:5a:00.0   Available (UUID: GPU-00000000-0000-4000-8000-000000000004)
GPU#3    MXC550      0000:5a:00.0   Available (UUID: GPU-00000000-0000-4000-8000-000000000004)
`
			},
			indexes: []int{3},
			target:  metaxGrantedTarget(),
			want:    proto.ErrorAcceleratorInventoryUnavailable,
		},
		{
			name:    "a runtime the definition does not list",
			indexes: []int{3},
			target:  runtime.Target{Name: "nerdctl", View: runtime.ViewGranted},
			want:    proto.ErrorAcceleratorRuntimeUnsupported,
		},
		{
			name:    "an unknown device view",
			indexes: []int{3},
			target:  runtime.Target{Name: "docker", View: runtime.ViewUnknown},
			want:    proto.ErrorAcceleratorDeviceUnavailable,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newMetaXGrantFixture()
			if tc.prepare != nil {
				tc.prepare(fixture)
			}
			got := fixture.prober().RuntimeInjectionForDriver(tc.indexes, tc.target)
			metaxRefused(t, got, tc.want)
		})
	}
}

// A grant is refused when the index the scheduler chose no longer names the
// card the probe saw: the listing is read again for every launch and compared
// with the probe's baseline.
func TestMetaXGrantRefusesAnIndexThatChangedSinceProbe(t *testing.T) {
	fixture := newMetaXGrantFixture()
	p := fixture.prober()
	p.hostRoot = t.TempDir()
	if _, err := p.Probe(context.Background()); err != nil {
		t.Fatalf("probe: %v", err)
	}
	if got := p.RuntimeInjectionForDriver([]int{3}, metaxGrantedTarget()); got.UnsupportedReason != "" {
		t.Fatalf("the probed card was refused: %s", got.UnsupportedReason)
	}
	// The same index now lists another card.
	fixture.list = `mx-smi  version: 3.100.0
GPU#0    MXC550      0000:0f:00.0   Available (UUID: GPU-00000000-0000-4000-8000-000000000001)
GPU#3    MXC550      0000:5a:00.0   Available (UUID: GPU-00000000-0000-4000-8000-000000000005)
`
	metaxRefused(t, p.RuntimeInjectionForDriver([]int{3}, metaxGrantedTarget()), proto.ErrorAcceleratorDeviceUnavailable)
}

// A grant requires a published probe baseline, and the chosen index must be
// in it: an index the probe never listed may name a card the scheduler did
// not choose.
func TestMetaXGrantRequiresProbeBaseline(t *testing.T) {
	fixture := newMetaXGrantFixture()
	p := fixture.prober()
	p.seen = cardBaseline{}
	metaxRefused(t, p.RuntimeInjectionForDriver([]int{3}, metaxGrantedTarget()), proto.ErrorAcceleratorDeviceUnavailable)

	p = fixture.prober()
	p.seen.publish([]proto.GPUInfo{{Index: 0, UUID: "GPU-00000000-0000-4000-8000-000000000001", PCIeBDF: "0000:0f:00.0"}})
	metaxRefused(t, p.RuntimeInjectionForDriver([]int{3}, metaxGrantedTarget()), proto.ErrorAcceleratorDeviceUnavailable)
}

// The vendor CLI failing is not a grant: nothing is handed over on an
// inventory the agent could not read.
func TestMetaXGrantRefusesWhenTheInventoryCannotBeRead(t *testing.T) {
	p := newMetaXGrantFixture().prober()
	p.run = func(context.Context, ...string) (string, error) { return "", os.ErrDeadlineExceeded }
	metaxRefused(t, p.RuntimeInjectionForDriver([]int{3}, metaxGrantedTarget()), proto.ErrorAcceleratorInventoryUnavailable)
}
