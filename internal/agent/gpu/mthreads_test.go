package gpu

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"

	"gpuworks.ai/gpuworks/internal/accelerator"
	agentruntime "gpuworks.ai/gpuworks/internal/agent/runtime"
)

type mthreadsDeviceInfo struct {
	os.FileInfo
	major, minor int
	mode         os.FileMode
	size         int64
}

func (f mthreadsDeviceInfo) Mode() os.FileMode { return f.mode }
func (f mthreadsDeviceInfo) Size() int64       { return f.size }
func (f mthreadsDeviceInfo) IsDir() bool       { return f.mode.IsDir() }
func (f mthreadsDeviceInfo) Sys() any {
	st := &syscall.Stat_t{}
	value := reflect.ValueOf(st).Elem().FieldByName("Rdev")
	if value.CanUint() {
		value.SetUint(uint64(f.major<<8 | f.minor))
	} else {
		value.SetInt(int64(f.major<<8 | f.minor))
	}
	return st
}

// mthreadsHost models the eight-card MTT S4000 host the fixture was captured
// on: the tool's answer, the two sysfs device mappings per card, and the two
// character devices each card is reached through. Every field a test wants to
// break is reachable, so a failure is injected rather than assumed.
type mthreadsHost struct {
	// bdfs is each card's PCI address in the tool's index order.
	bdfs []string
	// renderMinor and miscMinor are the device minors of card i.
	renderMinor, miscMinor []int
	// driverOf is the kernel driver each address is bound to.
	driverOf map[string]string
	// answer is what the tool returns; err replaces it when set.
	answer string
	err    error
	// topoAnswer is what `mthreads-gmi topo -m` returns; topoErr replaces it when set.
	topoAnswer string
	topoErr    error
	// missingNode, when set, is a /dev path that does not exist.
	missingNode string
	// regularNode, when set, is a /dev path that is a regular file.
	regularNode string
	// driverTree models the host's installed MUSA user space, as measured on
	// the S4000 host: a path maps to "" when it is a regular file and to its
	// target when it is a symlink. A test removes or rewrites an entry to
	// model a host whose driver is installed differently.
	driverTree map[string]string
}

// mooreThreadsMeasuredDriverTree is the MUSA driver user space of the MTT
// S4000 host measured 2026-12-02 (driver 5.2.0-server), with the symlink
// chains it really has. The injection mounts the real file at every name on a
// chain, so the shape matters as much as the set.
// mthreadsDirEntry marks a driver-tree entry that is a directory rather than
// a file or a symlink, and mthreadsEmptyEntry one that exists but is empty -
// the vendor's own placeholder, which a host carries beside its real
// libraries for the driver versions it is not running.
const (
	mthreadsDirEntry   = "<dir>"
	mthreadsEmptyEntry = "<empty>"
)

func mooreThreadsMeasuredDriverTree() map[string]string {
	const dir = "/usr/lib/x86_64-linux-gnu/"
	tree := map[string]string{
		dir + "libmusa.so":                   "libmusa.so.1",
		dir + "libmusa.so.1":                 "libmusa.so.5.2.0",
		dir + "libmusa.so.5.2.0":             "",
		dir + "libsrv_um_MUSA.so":            "libsrv_um_MUSA.so.1.0.0",
		dir + "libsrv_um_MUSA.so.1.0.0":      "",
		dir + "libusc_MUSA.so":               "libusc_MUSA.so.1.0.0",
		dir + "libusc_MUSA.so.1.0.0":         "",
		dir + "libufwriter_MUSA.so":          "libufwriter_MUSA.so.1.0.0",
		dir + "libufwriter_MUSA.so.1.0.0":    "",
		dir + "librogue2d_api_MUSA.so":       "librogue2d_api_MUSA.so.1.0.0",
		dir + "librogue2d_api_MUSA.so.1.0.0": "",
		dir + "libmusa_dri_support.so":       "libmusa_dri_support.so.1.0.0",
		dir + "libmusa_dri_support.so.1.0.0": "",
		dir + "libmusadebugger.so":           "",
		dir + "libmtperf_target.so":          "",
		dir + "libMT_SPIRV-Tools.so":         "",
		dir + "libSPIRV-Tools-shared.so":     "libMT_SPIRV-Tools.so",
		"/etc/musa.ini":                      "",
		"/usr/bin/mthreads-gmi":              "",
		"/usr/local/include/musa/mtml.bc":    "",
		"/usr/lib/firmware/mthreads":         mthreadsDirEntry,
	}
	return tree
}

func mthreadsFixture(t *testing.T) (*MooreThreadsProber, *mthreadsHost) {
	t.Helper()
	raw, err := os.ReadFile("testdata/mthreads-s4000-8cards.json")
	if err != nil {
		t.Fatal(err)
	}
	host := &mthreadsHost{
		bdfs:        []string{"0000:08:00.0", "0000:09:00.0", "0000:0e:00.0", "0000:11:00.0", "0000:32:00.0", "0000:38:00.0", "0000:3b:00.0", "0000:3c:00.0"},
		renderMinor: []int{128, 129, 130, 131, 132, 133, 134, 135},
		miscMinor:   []int{129, 130, 131, 132, 133, 134, 135, 136},
		driverOf:    map[string]string{},
		answer:      string(raw),
		driverTree:  mooreThreadsMeasuredDriverTree(),
	}
	for _, bdf := range host.bdfs {
		host.driverOf[bdf] = "mtgpu"
	}
	p := &MooreThreadsProber{
		platform: func() accelerator.HostRuntime { return accelerator.HostRuntime{OS: "linux", Arch: "amd64"} },
		lookPath: func(name string) (string, error) {
			if name != "mthreads-gmi" {
				t.Fatalf("looked up %q, not the vendor tool", name)
			}
			return "/usr/bin/mthreads-gmi", nil
		},
		command: func(ctx context.Context, args ...string) (string, error) {
			if err := ctx.Err(); err != nil {
				return "", err
			}
			if _, ok := ctx.Deadline(); !ok {
				t.Fatal("the vendor CLI was called without a deadline")
			}
			switch strings.Join(args, " ") {
			case "-q --json":
				if host.err != nil {
					return "", host.err
				}
				return host.answer, nil
			case "topo -m":
				if host.topoErr != nil {
					return "", host.topoErr
				}
				if host.topoAnswer != "" {
					return host.topoAnswer, nil
				}
				return "", errors.New("topo unsupported in fixture")
			default:
				return "", fmt.Errorf("unexpected mthreads-gmi arguments: %v", args)
			}
		},
	}
	p.readFile = func(path string) ([]byte, error) {
		for i, bdf := range host.bdfs {
			switch path {
			case "/sys/bus/pci/devices/" + bdf + "/numa_node":
				return []byte("-1\n"), nil
			case "/sys/bus/pci/devices/" + bdf + "/vendor":
				return []byte("0x1ed5\n"), nil
			}
			if path == fmt.Sprintf("/sys/class/drm/renderD%d/dev", host.renderMinor[i]) {
				return []byte(fmt.Sprintf("226:%d\n", host.renderMinor[i])), nil
			}
			if path == fmt.Sprintf("/sys/class/misc/mtgpu.%d/dev", i) {
				return []byte(fmt.Sprintf("10:%d\n", host.miscMinor[i])), nil
			}
		}
		if path == "/usr/local/musa/version.json" {
			return []byte(`{"musa_toolkits":{"version":"4.3.6"}}`), nil
		}
		return nil, os.ErrNotExist
	}
	p.glob = func(pattern string) ([]string, error) {
		if pattern == "/sys/class/misc/mtgpu.*" {
			var all []string
			for i := range host.bdfs {
				all = append(all, fmt.Sprintf("/sys/class/misc/mtgpu.%d", i))
			}
			return all, nil
		}
		for i, bdf := range host.bdfs {
			base := "/sys/bus/pci/devices/" + bdf
			switch pattern {
			case base + "/drm/renderD*":
				return []string{fmt.Sprintf("%s/drm/renderD%d", base, host.renderMinor[i])}, nil
			case base + "/misc/mtgpu.*":
				return []string{fmt.Sprintf("%s/misc/mtgpu.%d", base, i)}, nil
			}
		}
		return nil, nil
	}
	p.readLink = func(path string) (string, error) {
		if target, ok := host.driverTree[path]; ok {
			if target == "" || target == mthreadsDirEntry || target == mthreadsEmptyEntry {
				return "", fmt.Errorf("%s is not a symlink", path)
			}
			return target, nil
		}
		for _, bdf := range host.bdfs {
			if path == "/sys/bus/pci/devices/"+bdf+"/driver" {
				driver, ok := host.driverOf[bdf]
				if !ok {
					return "", os.ErrNotExist
				}
				return "../../../../bus/pci/drivers/" + driver, nil
			}
		}
		return "", os.ErrNotExist
	}
	p.stat = func(path string) (os.FileInfo, error) {
		if target, ok := host.driverTree[path]; ok {
			switch target {
			case "":
				return mthreadsDeviceInfo{mode: 0, size: 4096}, nil
			case mthreadsEmptyEntry:
				return mthreadsDeviceInfo{mode: 0, size: 0}, nil
			case mthreadsDirEntry:
				return mthreadsDeviceInfo{mode: os.ModeDir}, nil
			default:
				return mthreadsDeviceInfo{mode: os.ModeSymlink}, nil
			}
		}
		if path == host.missingNode {
			return nil, os.ErrNotExist
		}
		if path == host.regularNode {
			return mthreadsDeviceInfo{mode: 0}, nil
		}
		for i := range host.bdfs {
			if path == fmt.Sprintf("/dev/dri/renderD%d", host.renderMinor[i]) {
				return mthreadsDeviceInfo{major: 226, minor: host.renderMinor[i], mode: os.ModeDevice | os.ModeCharDevice}, nil
			}
			if path == fmt.Sprintf("/dev/mtgpu.%d", i) {
				return mthreadsDeviceInfo{major: 10, minor: host.miscMinor[i], mode: os.ModeDevice | os.ModeCharDevice}, nil
			}
		}
		return nil, os.ErrNotExist
	}
	return p, host
}

func TestMooreThreadsReadsEveryCardOfTheRealToolAnswer(t *testing.T) {
	p, host := mthreadsFixture(t)
	if !p.Available() {
		t.Fatal("the captured MTT S4000 answer was not recognized")
	}
	cards, err := p.Probe(t.Context())
	if err != nil || len(cards) != 8 {
		t.Fatalf("probe = %d cards, %v", len(cards), err)
	}
	wantUUIDs := []string{
		"6366c688-403f-0f20-0c29-2a9676143672", "7e6d788e-f252-b7d7-130b-8d47c2aae1a5",
		"0e1948f8-f2f5-2b81-9516-4fbe1b5e17f0", "d9133faf-4357-3d14-5b7f-11e32fb80a9b",
		"65196a1b-3609-b9d0-42ca-dfe788794eb2", "0f7d9094-77fa-f08b-dfb8-2c533e8a1cf3",
		"280b5e39-a4a0-635c-56a8-41b8303fd267", "04d7c4e7-09ad-83a9-ca2e-e5318a5d4093",
	}
	for i, card := range cards {
		if card.Index != i {
			t.Errorf("card %d reports index %d", i, card.Index)
		}
		if card.UUID != wantUUIDs[i] {
			t.Errorf("card %d UUID = %q, want %q", i, card.UUID, wantUUIDs[i])
		}
		if card.PCIeBDF != host.bdfs[i] {
			t.Errorf("card %d address = %q, want %q", i, card.PCIeBDF, host.bdfs[i])
		}
		if card.Vendor != accelerator.VendorMooreThreads || card.Name != "MTT S4000" {
			t.Errorf("card %d identity = %q/%q", i, card.Vendor, card.Name)
		}
		if card.ArchID != "mp_22" {
			t.Errorf("card %d arch = %q, want mp_22", i, card.ArchID)
		}
		if card.MemoryTotalBytes != 48<<30 {
			t.Errorf("card %d memory = %d, want %d", i, card.MemoryTotalBytes, int64(48)<<30)
		}
		if card.DriverVersion != "3.3.5-server" {
			t.Errorf("card %d driver = %q", i, card.DriverVersion)
		}
		if card.NUMANode != -1 {
			t.Errorf("card %d NUMA node = %d", i, card.NUMANode)
		}
		// Every power limit the S4000 reports is "N/A": a missing reading
		// must not be published as a zero limit either.
		if card.PowerLimitWatts != 0 {
			t.Errorf("card %d power limit = %v, want none", i, card.PowerLimitWatts)
		}
		if !card.Healthy || card.HealthStatus != accelerator.HealthOK || card.HealthCode != "" {
			t.Errorf("card %d health = %v/%q/%q, want a healthy card with no finding", i, card.Healthy, card.HealthStatus, card.HealthCode)
		}
	}
	if framework, version := p.Framework(t.Context()); framework != "musa" || version != "4.3.6" {
		t.Errorf("framework = %q/%q, want musa/4.3.6", framework, version)
	}
	if got := p.DriverVersion(t.Context()); got != "3.3.5-server" {
		t.Errorf("driver version = %q", got)
	}
}

// Every ECC and retired-page counter on this card answers "N/A". Reading one
// of those as a counted zero would make a card that cannot report its memory
// errors indistinguishable from one that reports none, and reading it as a
// number would publish a fault that was never measured.
func TestMooreThreadsUnreportedECCCountersAreNotAVerdict(t *testing.T) {
	p, _ := mthreadsFixture(t)
	cards, err := p.Probe(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, card := range cards {
		if card.HealthCode != "" || card.HealthMessage != "" {
			t.Fatalf("card %d carries finding %q (%q) although every counter is N/A", card.Index, card.HealthCode, card.HealthMessage)
		}
	}
	if _, ok := mthreadsCount("N/A"); ok {
		t.Error(`mthreadsCount("N/A") reported a count`)
	}
	if _, ok := mthreadsValue("N/A", "W"); ok {
		t.Error(`mthreadsValue("N/A") reported a reading`)
	}
	if value, ok := mthreadsCount("3"); !ok || value != 3 {
		t.Errorf(`mthreadsCount("3") = %d, %v`, value, ok)
	}
}

func TestMooreThreadsCountedMemoryFaultsBecomeFindings(t *testing.T) {
	for _, tc := range []struct {
		name, field, value, want string
	}{
		{"uncorrectable DRAM errors", `"DRAM Uncorrectable": "N/A"`, `"DRAM Uncorrectable": "4"`, accelerator.HealthMemoryUncorrectable},
		{"pages waiting to be retired", `"Pending Page Blacklist": "N/A"`, `"Pending Page Blacklist": "2"`, accelerator.HealthMemoryRepairPending},
		{"pages already retired for double-bit errors", `"Double Bit ECC": "N/A"`, `"Double Bit ECC": "1"`, accelerator.HealthMemoryErrorHistory},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, host := mthreadsFixture(t)
			if !strings.Contains(host.answer, tc.field) {
				t.Fatalf("the fixture no longer contains %s", tc.field)
			}
			host.answer = strings.Replace(host.answer, tc.field, tc.value, 1)
			cards, err := p.Probe(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			if cards[0].HealthCode != tc.want {
				t.Fatalf("card 0 finding = %q, want %q", cards[0].HealthCode, tc.want)
			}
			if cards[1].HealthCode != "" {
				t.Fatalf("card 1 finding = %q; one card's fault must not spread", cards[1].HealthCode)
			}
		})
	}
}

func TestMooreThreadsAmbiguousIdentityDegradesEveryRowThatSharesIt(t *testing.T) {
	p, host := mthreadsFixture(t)
	// Card 1 now claims card 0's UUID: neither row can be acted on.
	host.answer = strings.Replace(host.answer, "7e6d788e-f252-b7d7-130b-8d47c2aae1a5", "6366c688-403f-0f20-0c29-2a9676143672", 1)
	cards, err := p.Probe(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, index := range []int{0, 1} {
		if cards[index].HealthCode != accelerator.HealthInventoryInvalid {
			t.Errorf("card %d finding = %q, want %q", index, cards[index].HealthCode, accelerator.HealthInventoryInvalid)
		}
		if cards[index].UUID != "" {
			t.Errorf("card %d still publishes the ambiguous UUID %q", index, cards[index].UUID)
		}
	}
	if cards[2].HealthCode != "" {
		t.Errorf("card 2 finding = %q; an ambiguity between two other rows must not reach it", cards[2].HealthCode)
	}
}

func TestMooreThreadsShortInventoryIsReportedAsIncomplete(t *testing.T) {
	p, host := mthreadsFixture(t)
	host.answer = strings.Replace(host.answer, `"Attached GPUs": "8"`, `"Attached GPUs": "9"`, 1)
	cards, err := p.Probe(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, card := range cards {
		if card.HealthCode != accelerator.HealthInventoryIncomplete {
			t.Fatalf("card %d finding = %q, want %q", card.Index, card.HealthCode, accelerator.HealthInventoryIncomplete)
		}
		if !strings.Contains(card.HealthMessage, "9") {
			t.Fatalf("card %d evidence = %q, want the count the tool stated", card.Index, card.HealthMessage)
		}
	}
}

// A tool that cannot be asked says nothing about the cards. The probe must
// not publish an empty inventory as "no cards": the PCI roster answers
// instead, and the error reaches the caller.
func TestMooreThreadsUnansweredToolClaimsNoCards(t *testing.T) {
	p, host := mthreadsFixture(t)
	host.err = errors.New("mthreads-gmi: failed to load driver")
	cards, err := p.Probe(t.Context())
	if err == nil {
		t.Fatal("a tool failure was reported as a successful probe")
	}
	for _, card := range cards {
		if card.Healthy {
			t.Fatalf("card %d is healthy although the tool never answered", card.Index)
		}
	}
	if p.Available() {
		t.Fatal("Available() is true although the tool never answered")
	}
}

func TestMooreThreadsMalformedToolAnswerIsAnError(t *testing.T) {
	p, host := mthreadsFixture(t)
	host.answer = `{"GPU": [` // truncated mid-answer
	if _, err := p.Probe(t.Context()); err == nil {
		t.Fatal("a truncated answer was accepted")
	}
}

func TestMooreThreadsMetricsCarryTheReadingsOfTheRealAnswer(t *testing.T) {
	p, _ := mthreadsFixture(t)
	if _, err := p.Probe(t.Context()); err != nil {
		t.Fatal(err)
	}
	metrics, err := p.Metrics(t.Context())
	if err != nil || len(metrics) != 8 {
		t.Fatalf("metrics = %d rows, %v", len(metrics), err)
	}
	first := metrics[0]
	if first.Index != 0 || first.UUID != "6366c688-403f-0f20-0c29-2a9676143672" || first.Vendor != accelerator.VendorMooreThreads {
		t.Fatalf("first metric identity = %+v", first)
	}
	for key, want := range map[string]float64{
		"gpuworks_gpu_memory_total_bytes":  float64(int64(48) << 30),
		"gpuworks_gpu_memory_used_bytes":   0,
		"gpuworks_gpu_utilization":         0,
		"gpuworks_gpu_temperature_celsius": 55,
		"gpuworks_gpu_power_watts":         264.48,
		"gpuworks_gpu_sm_clock_mhz":        1575,
	} {
		got, ok := first.Values[key]
		if !ok {
			t.Errorf("%s is missing from the first card's readings", key)
			continue
		}
		if got != want {
			t.Errorf("%s = %v, want %v", key, got, want)
		}
	}
}

// The tool is asked again when metrics are read, long after the probe that
// published the baseline. An index that now names another card must carry no
// readings rather than attribute them to the card that used to be there.
func TestMooreThreadsMetricsDropACardThatChangedSinceTheProbe(t *testing.T) {
	p, host := mthreadsFixture(t)
	if _, err := p.Probe(t.Context()); err != nil {
		t.Fatal(err)
	}
	host.answer = strings.Replace(host.answer, "6366c688-403f-0f20-0c29-2a9676143672", "aaaaaaaa-403f-0f20-0c29-2a9676143672", 1)
	metrics, err := p.Metrics(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, metric := range metrics {
		if metric.Index == 0 {
			t.Fatalf("index 0 still carries readings after its card changed: %+v", metric)
		}
	}
	if len(metrics) != 7 {
		t.Fatalf("metrics = %d rows, want the seven unchanged cards", len(metrics))
	}
}

func TestMooreThreadsMemoryUsedAboveCapacityIsDropped(t *testing.T) {
	p, host := mthreadsFixture(t)
	host.answer = strings.Replace(host.answer, `"Used": "0MiB"`, `"Used": "99999MiB"`, 1)
	if _, err := p.Probe(t.Context()); err != nil {
		t.Fatal(err)
	}
	metrics, err := p.Metrics(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := metrics[0].Values["gpuworks_gpu_memory_used_bytes"]; ok {
		t.Fatal("a used-memory reading above the card's capacity was published")
	}
	if _, ok := metrics[0].Values["gpuworks_gpu_memory_total_bytes"]; !ok {
		t.Fatal("the capacity reading was dropped with it")
	}
}

// The devices a container is given and the ordinals it will see them under.
// This is the one place the two numbering schemes meet, so it is asserted
// exactly: the grant names each card's render node (the MUSA runtime's) and
// its misc node (the vendor tool's), in ascending PCI address order, and
// MUSA_VISIBLE_DEVICES names the container's own ordinals rather than the
// host indexes the scheduler chose.
func TestMooreThreadsGrantNamesBothNodesAndTheContainersOwnOrdinals(t *testing.T) {
	p, _ := mthreadsFixture(t)
	if _, err := p.Probe(t.Context()); err != nil {
		t.Fatal(err)
	}
	// Asked for host cards 5 and 3, in that order.
	injection := p.RuntimeInjectionForDriver([]int{5, 3}, agentruntime.TargetNamed("docker"))
	if injection.UnsupportedReason != "" {
		t.Fatalf("injection refused: %s", injection.UnsupportedReason)
	}
	want := []agentruntime.Device{
		{Path: "/dev/dri/renderD131", Access: agentruntime.DeviceAccessAll},
		{Path: "/dev/mtgpu.3", Access: agentruntime.DeviceAccessAll},
		{Path: "/dev/dri/renderD133", Access: agentruntime.DeviceAccessAll},
		{Path: "/dev/mtgpu.5", Access: agentruntime.DeviceAccessAll},
	}
	if !reflect.DeepEqual(injection.Grant.Devices, want) {
		t.Fatalf("granted devices = %+v, want %+v", injection.Grant.Devices, want)
	}
	if got := injection.Env["MUSA_VISIBLE_DEVICES"]; got != "0,1" {
		t.Fatalf("MUSA_VISIBLE_DEVICES = %q, want the container's own ordinals 0,1", got)
	}
	if got := injection.Env["MUSA_DEVICE_ORDER"]; got != "PCI_BUS_ID" {
		t.Fatalf("MUSA_DEVICE_ORDER = %q, want PCI_BUS_ID", got)
	}
	for _, name := range []string{"MUSA_VISIBLE_DEVICES", "MTHREADS_VISIBLE_DEVICES", "MUSA_DEVICE_ORDER"} {
		if !containsString(injection.ClearEnv, name) {
			t.Errorf("%s is not cleared before the grant's own value is applied", name)
		}
	}
	if injection.Grant.RuntimeClass != agentruntime.PlainRuntimeClass {
		t.Errorf("runtime class = %q, want the plain one", injection.Grant.RuntimeClass)
	}
	// Every card's two nodes are this backend's to decide about, so a
	// workload's own mapping of any of them is replaced.
	for _, path := range []string{"/dev/mtgpu.0", "/dev/mtgpu.7", "/dev/dri/renderD128", "/dev/dri/renderD135"} {
		if !containsString(injection.Grant.Replaces.Devices, path) {
			t.Errorf("%s is not among the devices the grant replaces", path)
		}
	}
}

func TestMooreThreadsGrantRefusals(t *testing.T) {
	for _, tc := range []struct {
		name   string
		break_ func(*MooreThreadsProber, *mthreadsHost)
		want   string
	}{
		{"a card whose identity changed since the probe", func(p *MooreThreadsProber, host *mthreadsHost) {
			host.answer = strings.Replace(host.answer, "d9133faf-4357-3d14-5b7f-11e32fb80a9b", "bbbbbbbb-4357-3d14-5b7f-11e32fb80a9b", 1)
		}, "identity changed"},
		{"a card the tool no longer lists", func(p *MooreThreadsProber, host *mthreadsHost) {
			host.answer = strings.Replace(host.answer, `"Index": "3"`, `"Index": "33"`, 1)
		}, "invalid or duplicate"},
		{"a card whose kernel driver is not the vendor's", func(p *MooreThreadsProber, host *mthreadsHost) {
			host.driverOf["0000:11:00.0"] = "vfio-pci"
		}, "not bound to its kernel driver"},
		{"a card whose character device is missing", func(p *MooreThreadsProber, host *mthreadsHost) {
			host.missingNode = "/dev/dri/renderD131"
		}, "character device unavailable"},
		{"a path that is a regular file rather than a device", func(p *MooreThreadsProber, host *mthreadsHost) {
			host.regularNode = "/dev/mtgpu.3"
		}, "character device unavailable"},
		{"a tool that cannot be asked at injection time", func(p *MooreThreadsProber, host *mthreadsHost) {
			host.err = errors.New("failed to load driver")
		}, "cannot verify Moore Threads inventory"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, host := mthreadsFixture(t)
			if _, err := p.Probe(t.Context()); err != nil {
				t.Fatal(err)
			}
			tc.break_(p, host)
			injection := p.RuntimeInjectionForDriver([]int{3}, agentruntime.TargetNamed("docker"))
			if injection.UnsupportedReason == "" {
				t.Fatalf("the grant was allowed; devices = %+v", injection.Grant.Devices)
			}
			if !strings.Contains(injection.UnsupportedReason, tc.want) {
				t.Fatalf("refusal = %q, want it to say %q", injection.UnsupportedReason, tc.want)
			}
			if len(injection.Grant.Devices) != 0 || len(injection.Env) != 0 {
				t.Fatalf("a refused grant still handed something over: %+v / %+v", injection.Grant, injection.Env)
			}
		})
	}
}

func TestMooreThreadsGrantNeedsAProbeBaseline(t *testing.T) {
	p, _ := mthreadsFixture(t)
	injection := p.RuntimeInjectionForDriver([]int{0}, agentruntime.TargetNamed("docker"))
	if !strings.Contains(injection.UnsupportedReason, "probe baseline") {
		t.Fatalf("refusal = %q, want it to name the missing baseline", injection.UnsupportedReason)
	}
}

func TestMooreThreadsGrantRefusesADuplicateSelection(t *testing.T) {
	p, _ := mthreadsFixture(t)
	if _, err := p.Probe(t.Context()); err != nil {
		t.Fatal(err)
	}
	injection := p.RuntimeInjectionForDriver([]int{3, 3}, agentruntime.TargetNamed("docker"))
	if !strings.Contains(injection.UnsupportedReason, "invalid or duplicate") {
		t.Fatalf("refusal = %q", injection.UnsupportedReason)
	}
}

// The vendor's cards are admitted on three container runtimes and on no
// other. A node reporting one this vendor has not been verified on is
// refused here, before any device is touched.
func TestMooreThreadsGrantRefusesAnUnlistedRuntimeDriver(t *testing.T) {
	p, _ := mthreadsFixture(t)
	if _, err := p.Probe(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, driver := range []string{"docker", "nerdctl", "udocker"} {
		if injection := p.RuntimeInjectionForDriver([]int{3}, agentruntime.TargetNamed(driver)); injection.UnsupportedReason != "" {
			t.Errorf("%s refused: %s", driver, injection.UnsupportedReason)
		}
	}
	injection := p.RuntimeInjectionForDriver([]int{3}, agentruntime.TargetNamed("kube"))
	if injection.UnsupportedReason == "" {
		t.Fatal("the kube runtime was admitted although the definition does not list it")
	}
	if injection.Failure == nil || injection.Failure.Code == "" {
		t.Fatalf("the refusal carries no failure code: %+v", injection.Failure)
	}
}

func TestMooreThreadsGrantIsEmptyWithoutASelection(t *testing.T) {
	p, _ := mthreadsFixture(t)
	if injection := p.RuntimeInjectionForDriver(nil, agentruntime.TargetNamed("docker")); !injection.Grant.Empty() || injection.UnsupportedReason != "" {
		t.Fatalf("an empty selection produced %+v", injection)
	}
}

func TestMooreThreadsGrantStopsOnACancelledContext(t *testing.T) {
	p, _ := mthreadsFixture(t)
	if _, err := p.Probe(t.Context()); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	injection := p.runtimeInjectionForDriver(ctx, []int{3}, agentruntime.TargetNamed("docker"))
	if injection.UnsupportedReason == "" {
		t.Fatal("a cancelled caller still received a grant")
	}
	if len(injection.Grant.Devices) != 0 {
		t.Fatalf("a cancelled grant handed devices over: %+v", injection.Grant.Devices)
	}
}

// The render node is the one device the compute runtime opens, so a card
// whose sysfs does not map exactly one of them cannot be handed over.
func TestMooreThreadsGrantRefusesAnAmbiguousRenderNode(t *testing.T) {
	p, _ := mthreadsFixture(t)
	if _, err := p.Probe(t.Context()); err != nil {
		t.Fatal(err)
	}
	p.glob = func(pattern string) ([]string, error) {
		if strings.HasSuffix(pattern, "/drm/renderD*") {
			return []string{"/a/drm/renderD131", "/a/drm/renderD199"}, nil
		}
		if pattern == "/sys/class/misc/mtgpu.*" {
			return []string{"/sys/class/misc/mtgpu.3"}, nil
		}
		return nil, nil
	}
	injection := p.RuntimeInjectionForDriver([]int{3}, agentruntime.TargetNamed("docker"))
	if !strings.Contains(injection.UnsupportedReason, "render node is not uniquely mapped") {
		t.Fatalf("refusal = %q", injection.UnsupportedReason)
	}
}

func TestMooreThreadsTopologyPrefersTopoMatrix(t *testing.T) {
	p, host := mthreadsFixture(t)
	host.topoAnswer = "         GPU0     GPU1     CPU Affinity   NUMA Affinity\n" +
		"GPU0     X        MPB      0-31,64-95     0\n" +
		"GPU1     MPB      X        0-31,64-95     0\n"
	topology := p.Topology(t.Context())
	if topology != host.topoAnswer {
		t.Fatalf("topology = %q, want topo -m matrix", topology)
	}
}

func TestMooreThreadsTopologyFallsBackOnUnparseableTopoOutput(t *testing.T) {
	p, host := mthreadsFixture(t)
	host.topoAnswer = "mthreads-gmi: topo is not supported on this driver\n"
	topology := p.Topology(t.Context())
	if !strings.HasPrefix(topology, "GPU\tBDF\tNUMA\n") {
		t.Fatalf("topology = %q, want GPU/BDF/NUMA fallback when topo -m output is unparseable", topology)
	}
	if lines := strings.Count(strings.TrimSpace(topology), "\n"); lines != 8 {
		t.Errorf("topology has %d card rows, want 8", lines)
	}
}

func TestMooreThreadsTopologyNamesEveryCardsAddress(t *testing.T) {
	p, _ := mthreadsFixture(t)
	topology := p.Topology(t.Context())
	if !strings.HasPrefix(topology, "GPU\tBDF\tNUMA\n") {
		t.Fatalf("topology = %q", topology)
	}
	for _, bdf := range []string{"0000:08:00.0", "0000:3c:00.0"} {
		if !strings.Contains(topology, bdf) {
			t.Errorf("topology does not name %s", bdf)
		}
	}
	if lines := strings.Count(strings.TrimSpace(topology), "\n"); lines != 8 {
		t.Errorf("topology has %d card rows, want 8", lines)
	}
}

func TestMooreThreadsFrameworkWithoutTheSDKMarker(t *testing.T) {
	p, _ := mthreadsFixture(t)
	p.readFile = func(string) ([]byte, error) { return nil, os.ErrNotExist }
	framework, version := p.Framework(t.Context())
	if framework != "musa" || version != "" {
		t.Fatalf("framework = %q/%q, want musa with no version", framework, version)
	}
}

func TestMooreThreadsHostRootedPathsStayUnderTheFixtureTree(t *testing.T) {
	root := t.TempDir()
	p := &MooreThreadsProber{hostRoot: root}
	if got := p.hostPath("/sys/class/misc/mtgpu.0"); got != filepath.Join(root, "sys/class/misc/mtgpu.0") {
		t.Fatalf("hostPath = %q", got)
	}
	// A path already inside the tree is not rooted twice.
	inside := filepath.Join(root, "sys")
	if got := p.hostPath(inside); got != inside {
		t.Fatalf("hostPath(%q) = %q", inside, got)
	}
}

func containsString(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

// mthreadsMountTargets indexes a grant's mounts by target, so an assertion
// names the path a container looks a library up at rather than a slice index.
func mthreadsMountTargets(mounts []RuntimeMount) map[string]RuntimeMount {
	byTarget := make(map[string]RuntimeMount, len(mounts))
	for _, mount := range mounts {
		byTarget[mount.Target] = mount
	}
	return byTarget
}

// The vendor's images ship every driver file as a zero-byte placeholder and
// expect a container toolkit to bind-mount the host's real one over it, so a
// grant that hands over only device nodes produces a container whose engine
// dies on "libmusa.so.1: file too short". The grant carries the host's driver
// user space, and it carries the real file at EVERY name on the host's
// symlink chain: the image's own chain ends at a placeholder named for the
// driver version it was built against (5.1.0 against this host's 5.2.0), so
// mounting only the host's versioned name would leave the SONAME the loader
// opens pointing at the empty file.
func TestMooreThreadsGrantCarriesTheHostsDriverUserSpace(t *testing.T) {
	p, _ := mthreadsFixture(t)
	if _, err := p.Probe(t.Context()); err != nil {
		t.Fatal(err)
	}
	inj := p.RuntimeInjectionForDriver([]int{0}, agentruntime.TargetNamed("docker"))
	if inj.UnsupportedReason != "" {
		t.Fatalf("injection refused: %s", inj.UnsupportedReason)
	}
	const dir = "/usr/lib/x86_64-linux-gnu/"
	byTarget := mthreadsMountTargets(inj.Mounts)
	for _, target := range []string{dir + "libmusa.so", dir + "libmusa.so.1", dir + "libmusa.so.5.2.0"} {
		mount, ok := byTarget[target]
		if !ok {
			t.Fatalf("no mount at %s; the loader following that name would find the image's placeholder", target)
		}
		if mount.Source != dir+"libmusa.so.5.2.0" {
			t.Errorf("mount at %s comes from %s, want the host's real library", target, mount.Source)
		}
		if !mount.ReadOnly {
			t.Errorf("mount at %s is writable; the host's driver must not be modifiable from a container", target)
		}
	}
	// A chain that crosses library names resolves the same way.
	if mount, ok := byTarget[dir+"libSPIRV-Tools-shared.so"]; !ok || mount.Source != dir+"libMT_SPIRV-Tools.so" {
		t.Errorf("libSPIRV-Tools-shared.so mounts %q, want the host's libMT_SPIRV-Tools.so", mount.Source)
	}
	// The driver's non-library files come over at their own paths: musa.ini
	// configures the driver, the firmware is loaded per card generation, and
	// mthreads-gmi with mtml.bc is what answers a question from inside.
	for _, target := range []string{"/etc/musa.ini", "/usr/lib/firmware/mthreads", "/usr/bin/mthreads-gmi", "/usr/local/include/musa/mtml.bc"} {
		mount, ok := byTarget[target]
		if !ok {
			t.Errorf("no mount at %s", target)
			continue
		}
		if mount.Source != target {
			t.Errorf("mount at %s comes from %s, want the same host path", target, mount.Source)
		}
	}
	// The graphics libraries the vendor toolkit also injects are not granted:
	// no compute path reaches them, and each one is a host file a container
	// would otherwise see for no reason.
	for _, target := range []string{dir + "libEGL_mtgpu.so.0.0.0", dir + "libGLESv2_MUSA_MESA.so.1.0.0", dir + "dri/mtgpu_dri.so"} {
		if _, ok := byTarget[target]; ok {
			t.Errorf("mount at %s was granted; the compute path does not use it", target)
		}
	}
	// No target is mounted twice, which a chain walk could produce when two
	// libraries share a link.
	if len(byTarget) != len(inj.Mounts) {
		t.Errorf("%d mounts cover only %d distinct targets", len(inj.Mounts), len(byTarget))
	}
}

// A host without the driver's core libraries cannot run a MUSA container at
// all, and a grant that stayed silent about it would be reported as a
// container that started and then failed on import. The injection refuses.
func TestMooreThreadsGrantRefusesAHostMissingTheDriverLibraries(t *testing.T) {
	for _, missing := range []string{"libmusa.so", "libsrv_um_MUSA.so", "libusc_MUSA.so"} {
		t.Run(missing, func(t *testing.T) {
			p, host := mthreadsFixture(t)
			if _, err := p.Probe(t.Context()); err != nil {
				t.Fatal(err)
			}
			delete(host.driverTree, "/usr/lib/x86_64-linux-gnu/"+missing)
			inj := p.RuntimeInjectionForDriver([]int{0}, agentruntime.TargetNamed("docker"))
			if inj.UnsupportedReason == "" {
				t.Fatalf("a host without %s was granted cards anyway", missing)
			}
			if !strings.Contains(inj.UnsupportedReason, missing) {
				t.Errorf("refusal %q does not name %s", inj.UnsupportedReason, missing)
			}
			if !inj.Grant.Empty() {
				t.Error("the refusal still handed over devices")
			}
		})
	}
}

// Driver releases do not all ship the same optional libraries, and a host
// without one of them still runs the compute path. Those are skipped rather
// than refused, and the core set still comes over.
func TestMooreThreadsGrantSkipsOptionalDriverFilesAHostLacks(t *testing.T) {
	p, host := mthreadsFixture(t)
	if _, err := p.Probe(t.Context()); err != nil {
		t.Fatal(err)
	}
	const dir = "/usr/lib/x86_64-linux-gnu/"
	for _, gone := range []string{dir + "libmusadebugger.so", dir + "libmtperf_target.so", "/usr/bin/mthreads-gmi", "/usr/lib/firmware/mthreads"} {
		delete(host.driverTree, gone)
	}
	inj := p.RuntimeInjectionForDriver([]int{0}, agentruntime.TargetNamed("docker"))
	if inj.UnsupportedReason != "" {
		t.Fatalf("injection refused over optional driver files: %s", inj.UnsupportedReason)
	}
	byTarget := mthreadsMountTargets(inj.Mounts)
	for _, gone := range []string{dir + "libmusadebugger.so", "/usr/bin/mthreads-gmi"} {
		if _, ok := byTarget[gone]; ok {
			t.Errorf("mounted %s, which the host does not have", gone)
		}
	}
	if _, ok := byTarget[dir+"libmusa.so.1"]; !ok {
		t.Error("the core library stopped coming over once an optional one was missing")
	}
}

// A broken driver install - a dangling link, a loop, or a name that is a
// directory where a library belongs - must refuse rather than mount
// something that leaves the image's placeholder in place, because the
// resulting failure surfaces much later as a truncated library.
func TestMooreThreadsGrantRefusesABrokenDriverLink(t *testing.T) {
	const dir = "/usr/lib/x86_64-linux-gnu/"
	cases := map[string]func(map[string]string){
		"dangling": func(tree map[string]string) {
			delete(tree, dir+"libmusa.so.5.2.0")
		},
		"loop": func(tree map[string]string) {
			tree[dir+"libmusa.so.5.2.0"] = "libmusa.so.1"
		},
		"self loop": func(tree map[string]string) {
			tree[dir+"libmusa.so"] = "libmusa.so"
		},
		"directory": func(tree map[string]string) {
			tree[dir+"libmusa.so.5.2.0"] = mthreadsDirEntry
		},
	}
	for name, break_ := range cases {
		t.Run(name, func(t *testing.T) {
			p, host := mthreadsFixture(t)
			if _, err := p.Probe(t.Context()); err != nil {
				t.Fatal(err)
			}
			break_(host.driverTree)
			inj := p.RuntimeInjectionForDriver([]int{0}, agentruntime.TargetNamed("docker"))
			if inj.UnsupportedReason == "" {
				t.Fatal("a broken driver install was granted cards anyway")
			}
			if !inj.Grant.Empty() || len(inj.Mounts) != 0 {
				t.Error("the refusal still handed over devices or mounts")
			}
		})
	}
}

// A host carries placeholders of its own. Measured on an MTT S4000 host
// running driver 3.3.5-server: beside the real libmusa.so.4.3.5 it has empty
// libmusa.so.4.3.6 and libmusa.so.5.1.0 files, and its libmusadebugger.so,
// libcapture_musa and libencode_musa are empty too, while
// libMT_SPIRV-Tools.so is absent altogether. Mounting one of those over an
// image that ships the real library would break a container that worked, so
// an empty host file counts as a library the host does not have - and the
// chain is still followed through a version name that differs from this
// host's, which is the whole reason the rule walks links instead of guessing
// file names.
func TestMooreThreadsGrantIgnoresThePlaceholdersAHostCarries(t *testing.T) {
	p, host := mthreadsFixture(t)
	if _, err := p.Probe(t.Context()); err != nil {
		t.Fatal(err)
	}
	const dir = "/usr/lib/x86_64-linux-gnu/"
	// Re-shape the fixture into the 3.3.5 host that was measured.
	host.driverTree[dir+"libmusa.so.1"] = "libmusa.so.4.3.5"
	host.driverTree[dir+"libmusa.so.4.3.5"] = ""
	host.driverTree[dir+"libmusa.so.4.3.6"] = mthreadsEmptyEntry
	host.driverTree[dir+"libmusa.so.5.1.0"] = mthreadsEmptyEntry
	host.driverTree[dir+"libmusadebugger.so"] = mthreadsEmptyEntry
	delete(host.driverTree, dir+"libmusa.so.5.2.0")
	delete(host.driverTree, dir+"libMT_SPIRV-Tools.so")
	delete(host.driverTree, dir+"libSPIRV-Tools-shared.so")

	inj := p.RuntimeInjectionForDriver([]int{0}, agentruntime.TargetNamed("docker"))
	if inj.UnsupportedReason != "" {
		t.Fatalf("injection refused on a 3.3.5 host: %s", inj.UnsupportedReason)
	}
	byTarget := mthreadsMountTargets(inj.Mounts)
	// The chain resolves to this host's own version name.
	for _, target := range []string{dir + "libmusa.so", dir + "libmusa.so.1", dir + "libmusa.so.4.3.5"} {
		mount, ok := byTarget[target]
		if !ok {
			t.Fatalf("no mount at %s", target)
		}
		if mount.Source != dir+"libmusa.so.4.3.5" {
			t.Errorf("mount at %s comes from %s, want this host's real libmusa.so.4.3.5", target, mount.Source)
		}
	}
	// None of the host's own empty files is handed over.
	for _, placeholder := range []string{dir + "libmusa.so.4.3.6", dir + "libmusa.so.5.1.0", dir + "libmusadebugger.so"} {
		if mount, ok := byTarget[placeholder]; ok {
			t.Errorf("mounted the host's empty %s (from %s); an image shipping the real library would be overwritten with nothing", placeholder, mount.Source)
		}
	}
	if _, ok := byTarget[dir+"libMT_SPIRV-Tools.so"]; ok {
		t.Error("mounted libMT_SPIRV-Tools.so, which this driver release does not install")
	}
}

// An empty file where a required library belongs is a broken install, not an
// optional one: the container would start and die on import, so it refuses.
func TestMooreThreadsGrantRefusesAnEmptyRequiredDriverLibrary(t *testing.T) {
	const dir = "/usr/lib/x86_64-linux-gnu/"
	for _, path := range []string{dir + "libmusa.so.5.2.0", dir + "libsrv_um_MUSA.so.1.0.0", "/etc/musa.ini"} {
		t.Run(path, func(t *testing.T) {
			p, host := mthreadsFixture(t)
			if _, err := p.Probe(t.Context()); err != nil {
				t.Fatal(err)
			}
			host.driverTree[path] = mthreadsEmptyEntry
			inj := p.RuntimeInjectionForDriver([]int{0}, agentruntime.TargetNamed("docker"))
			if inj.UnsupportedReason == "" {
				t.Fatalf("an empty %s was granted cards anyway", path)
			}
			if !inj.Grant.Empty() || len(inj.Mounts) != 0 {
				t.Error("the refusal still handed over devices or mounts")
			}
		})
	}
}

// MUSA_VISIBLE_DEVICES means different things on the two sides of a device
// boundary, and the runtime says which side the container is on.
//
// Under runtime.ViewGranted (docker, nerdctl) the container holds only the
// granted nodes and the vendor's library counts them from zero, so a
// container given host cards 5 and 3 addresses them as 0 and 1.
//
// Under runtime.ViewHost (runveil/udocker, which is PRoot and binds the
// host's whole /dev) there is no boundary: the library counts every card on
// the host, so the selection has to name the host's own cards. Measured
// 2026-12-02 inside a running MUSA container on the eight-card S4000 host:
// /dev/mtgpu.0 through /dev/mtgpu.7 were all visible although a single card
// was granted. Writing 0 and 1 there would compute on two cards nobody
// granted, and on cards another workload may hold.
func TestMooreThreadsVisibleDevicesFollowTheRuntimesDeviceView(t *testing.T) {
	// The fixture's addresses in ascending order, which is the host's own
	// enumeration under MUSA_DEVICE_ORDER=PCI_BUS_ID:
	//   0000:08 0000:09 0000:0e 0000:11 0000:32 0000:38 0000:3b 0000:3c
	//        0       1       2       3       4       5       6       7
	for _, tc := range []struct {
		runtime string
		want    string
	}{
		{"docker", "0,1"},
		{"nerdctl", "0,1"},
		{"udocker", "3,5"},
	} {
		t.Run(tc.runtime, func(t *testing.T) {
			p, _ := mthreadsFixture(t)
			if _, err := p.Probe(t.Context()); err != nil {
				t.Fatal(err)
			}
			inj := p.RuntimeInjectionForDriver([]int{5, 3}, agentruntime.TargetNamed(tc.runtime))
			if inj.UnsupportedReason != "" {
				t.Fatalf("injection refused: %s", inj.UnsupportedReason)
			}
			if got := inj.Env["MUSA_VISIBLE_DEVICES"]; got != tc.want {
				t.Errorf("MUSA_VISIBLE_DEVICES = %q, want %q for a %s container", got, tc.want, tc.runtime)
			}
			// Either way the grant names the same two cards' nodes, in
			// ascending PCI order, and the ordinals read in that order.
			want := []string{"/dev/dri/renderD131", "/dev/mtgpu.3", "/dev/dri/renderD133", "/dev/mtgpu.5"}
			if len(inj.Grant.Devices) != len(want) {
				t.Fatalf("granted %d device nodes, want %d", len(inj.Grant.Devices), len(want))
			}
			for i, path := range want {
				if inj.Grant.Devices[i].Path != path {
					t.Errorf("device %d is %s, want %s", i, inj.Grant.Devices[i].Path, path)
				}
			}
		})
	}
}

// A host view's ordinals are the host's own, so granting every card has to
// produce every host index rather than a count that happens to match.
func TestMooreThreadsHostViewNamesEveryCardsHostOrdinal(t *testing.T) {
	p, _ := mthreadsFixture(t)
	if _, err := p.Probe(t.Context()); err != nil {
		t.Fatal(err)
	}
	inj := p.RuntimeInjectionForDriver([]int{7, 6, 5, 4, 3, 2, 1, 0}, agentruntime.TargetNamed("udocker"))
	if inj.UnsupportedReason != "" {
		t.Fatalf("injection refused: %s", inj.UnsupportedReason)
	}
	if got := inj.Env["MUSA_VISIBLE_DEVICES"]; got != "0,1,2,3,4,5,6,7" {
		t.Errorf("MUSA_VISIBLE_DEVICES = %q, want every host ordinal in PCI order", got)
	}
}
