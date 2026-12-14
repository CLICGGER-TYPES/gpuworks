package gpu

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	goruntime "runtime"
	"sort"
	"strconv"
	"strings"
	"syscall"

	"gpuworks.ai/gpuworks/internal/accelerator"
	agentruntime "gpuworks.ai/gpuworks/internal/agent/runtime"
	"gpuworks.ai/gpuworks/internal/proto"
)

// Moore Threads cards reach a container through two unrelated device nodes,
// and which one is needed depends on what the workload does with the card.
// Measured 2026-12-02 on an eight-card MTT S4000 host, with /dev replaced by
// a tree holding a chosen subset of nodes:
//
//   - the MUSA compute runtime opens only the DRM render nodes. torch_musa
//     allocated on two cards from a /dev that held their two render nodes
//     and no /dev/mtgpu.* at all.
//   - the management library behind mthreads-gmi opens only the misc nodes.
//     In that same /dev it failed with "failed to load driver"; adding the
//     cards' /dev/mtgpu.N made it answer again.
//
// Both are granted: the render node because the workload cannot compute
// without it, the misc node so that the engine, a smoke check or an
// operator in the container can ask the vendor tool about the cards the
// workload was actually given.
//
// THE DEVICE ORDINAL IS NOT THE HOST'S. The runtime numbers the cards it
// can see from zero, in ascending render-node minor order - measured by
// presenting renderD133 before renderD131 in readdir order and watching
// logical 0 land on renderD131's card. A container given the host's cards 3
// and 5 therefore sees devices 0 and 1, and in-container mthreads-gmi
// renumbers the same way while still printing each card's true UUID and PCI
// address. So MUSA_VISIBLE_DEVICES is written with the container's own
// ordinals, never the host indexes the scheduler chose, and every identity
// check and metric attribution keys on UUID and PCI address instead of on
// an index that means different things on the two sides of the boundary.
func (p *MooreThreadsProber) RuntimeInjection(indexes []int) RuntimeInjection {
	return p.RuntimeInjectionForDriver(indexes, agentruntime.Target{})
}

func (p *MooreThreadsProber) RuntimeInjectionForDriver(indexes []int, target agentruntime.Target) RuntimeInjection {
	return p.runtimeInjectionForDriver(context.Background(), indexes, target)
}

// mthreadsDevice is one selected card and the two nodes it is reached
// through, with the render minor that decides its ordinal in the container.
type mthreadsDevice struct {
	hostIndex   int
	uuid, bdf   string
	renderNode  string
	renderMinor int
	miscNode    string
}

func (p *MooreThreadsProber) runtimeInjectionForDriver(ctx context.Context, indexes []int, target agentruntime.Target) RuntimeInjection {
	driver := target.Name
	if len(indexes) == 0 {
		return RuntimeInjection{}
	}
	fail := func(reason string) RuntimeInjection {
		return rejectedInjection(proto.RuntimeFailure{Code: proto.ErrorAcceleratorDeviceUnavailable, Vendor: p.Vendor()}, reason)
	}
	if err := ctx.Err(); err != nil {
		return fail(err.Error())
	}
	actual := accelerator.HostRuntime{OS: goruntime.GOOS, Arch: goruntime.GOARCH, Driver: driver}
	if p.platform != nil {
		actual = p.platform()
		actual.Driver = driver
	}
	if err := RuntimeRequirementError(p.Vendor(), actual); err != nil {
		return rejectedInjection(err.Failure, err.Error())
	}

	inv, err := p.inventoryWithFreshness(ctx, true)
	if err != nil {
		return rejectedInjection(proto.RuntimeFailure{Code: proto.ErrorAcceleratorInventoryUnavailable, Vendor: p.Vendor()}, "cannot verify Moore Threads inventory: "+err.Error())
	}
	cards := map[int]mthreadsCard{}
	for _, c := range inv.Cards {
		if c.invalid != "" {
			continue
		}
		if n, err := strconv.Atoi(c.Index); err == nil {
			cards[n] = c
		}
	}
	// Probe publishes a new immutable map; one generation is enough for all
	// selected cards and is read without holding its lock during file I/O.
	previous := p.seen.all()
	devices := make([]mthreadsDevice, 0, len(indexes))
	selected := map[int]bool{}
	for _, index := range indexes {
		card, ok := cards[index]
		if !ok || selected[index] {
			return fail("invalid or duplicate Moore Threads device selection")
		}
		selected[index] = true
		baseline, had := previous[index]
		if !had {
			return fail("Moore Threads injection requires a successful probe baseline")
		}
		if baseline.UUID != card.UUID || baseline.PCIeBDF != card.PCI.BusID {
			return fail("Moore Threads device identity changed since probe")
		}
		device, err := p.resolveMooreThreadsDevice(card)
		if err != nil {
			return fail(err.Error())
		}
		devices = append(devices, device)
	}
	if err := ctx.Err(); err != nil {
		return fail(err.Error())
	}
	// The ordinals are the runtime's own enumeration of the cards its
	// container can see, not the order the scheduler named them in, so the
	// grant is written in that enumeration order: the device list then reads
	// in the same order as the MUSA_VISIBLE_DEVICES ordinals beside it.
	// MUSA_DEVICE_ORDER below pins that enumeration to ascending PCI
	// address; the render minor only breaks a tie that a well-formed
	// inventory cannot produce, since two cards cannot share an address.
	sort.Slice(devices, func(i, j int) bool {
		if devices[i].bdf != devices[j].bdf {
			return devices[i].bdf < devices[j].bdf
		}
		return devices[i].renderMinor < devices[j].renderMinor
	})

	granted := make([]agentruntime.Device, 0, 2*len(devices))
	for _, device := range devices {
		granted = append(granted,
			agentruntime.Device{Path: device.renderNode, Access: agentruntime.DeviceAccessAll},
			agentruntime.Device{Path: device.miscNode, Access: agentruntime.DeviceAccessAll},
		)
	}
	ordinals, err := p.mooreThreadsVisibleOrdinals(devices, inv, target.View)
	if err != nil {
		return fail(err.Error())
	}
	managed, err := p.mooreThreadsManagedDevices(inv)
	if err != nil {
		return fail(err.Error())
	}
	mounts, err := p.mooreThreadsDriverMounts()
	if err != nil {
		return fail(err.Error())
	}
	return RuntimeInjection{
		// MTHREADS_VISIBLE_DEVICES is the vendor container toolkit's
		// variable. This grant passes the nodes itself and names the plain
		// runtime, so a value an image or template carries would select
		// cards nobody granted if the toolkit were installed: it is
		// cleared rather than translated.
		ClearEnv: []string{"MUSA_VISIBLE_DEVICES", "MTHREADS_VISIBLE_DEVICES", "MUSA_DEVICE_ORDER"},
		Env: map[string]string{
			"MUSA_VISIBLE_DEVICES": strings.Join(ordinals, ","),
			// The runtime's default enumeration order is not documented to
			// be the PCI one, and vllm-musa warns when this is unset on a
			// host with unlike cards. Pinning it makes the ordinals above
			// mean the cards in ascending PCI address order, which is the
			// order the devices were granted in. Measured 2026-12-02: with
			// it set and without it, logical 0 was the same card.
			"MUSA_DEVICE_ORDER": "PCI_BUS_ID",
		},
		Grant: agentruntime.DeviceGrant{
			// The plain runtime, so that a node whose default runtime
			// injects another vendor's devices cannot add them.
			RuntimeClass: agentruntime.PlainRuntimeClass,
			Devices:      granted,
			Replaces:     agentruntime.Replaced{Devices: managed},
		},
		// The host's driver user space, which the vendor's images leave as
		// placeholders for a container toolkit to fill in.
		Mounts: mounts,
	}
}

// resolveMooreThreadsDevice binds one listed card to the two device nodes it
// is reached through, through sysfs rather than by arithmetic on its index.
// On the host measured, mtgpu.N's suffix and the render minor both happened
// to follow the tool's index; none of that is relied on here, because a card
// lent to a virtual machine renumbers the rest.
func (p *MooreThreadsProber) resolveMooreThreadsDevice(card mthreadsCard) (mthreadsDevice, error) {
	base := "/sys/bus/pci/devices/" + card.PCI.BusID
	vendor, err := p.read(base + "/vendor")
	if err != nil || !accelerator.SysfsVendorIs(p.Vendor(), string(vendor)) {
		return mthreadsDevice{}, errors.New("Moore Threads PCI vendor cannot be verified: " + card.PCI.BusID)
	}
	if driver, err := p.linkName(base + "/driver"); err != nil || driver != accelerator.MooreThreadsDriver {
		return mthreadsDevice{}, errors.New("Moore Threads card is not bound to its kernel driver: " + card.PCI.BusID)
	}
	renderNode, renderMinor, err := p.mooreThreadsRenderNode(base)
	if err != nil {
		return mthreadsDevice{}, err
	}
	miscNode, err := p.mooreThreadsMiscNode(base)
	if err != nil {
		return mthreadsDevice{}, err
	}
	index, _ := strconv.Atoi(card.Index)
	return mthreadsDevice{hostIndex: index, uuid: card.UUID, bdf: card.PCI.BusID, renderNode: renderNode, renderMinor: renderMinor, miscNode: miscNode}, nil
}

// mooreThreadsRenderNode is the card's DRM render node: the device the MUSA
// runtime computes through. A card with no render node, or with more than
// one, is refused rather than guessed at.
func (p *MooreThreadsProber) mooreThreadsRenderNode(base string) (string, int, error) {
	matches, err := p.match(base + "/drm/renderD*")
	if err != nil || len(matches) != 1 {
		return "", 0, errors.New("Moore Threads DRM render node is not uniquely mapped in sysfs: " + base)
	}
	name := filepath.Base(matches[0])
	major, minor, err := p.sysfsDevNumbers(filepath.Join("/sys/class/drm", name, "dev"))
	if err != nil {
		return "", 0, err
	}
	node := "/dev/dri/" + name
	if err := p.verifyCharDevice(node, major, minor); err != nil {
		return "", 0, err
	}
	return node, minor, nil
}

// mooreThreadsMiscNode is the card's /dev/mtgpu.N: the device the management
// library opens, and the only one it opens.
func (p *MooreThreadsProber) mooreThreadsMiscNode(base string) (string, error) {
	matches, err := p.match(base + "/misc/mtgpu.*")
	if err != nil || len(matches) != 1 {
		return "", errors.New("Moore Threads misc device is not uniquely mapped in sysfs: " + base)
	}
	name := filepath.Base(matches[0])
	major, minor, err := p.sysfsDevNumbers(filepath.Join("/sys/class/misc", name, "dev"))
	if err != nil {
		return "", err
	}
	node := "/dev/" + name
	if err := p.verifyCharDevice(node, major, minor); err != nil {
		return "", err
	}
	return node, nil
}

// mooreThreadsManagedDevices are every device node this backend decides
// about on the node: each bound card's two nodes. A workload's own mapping
// of one of them is replaced by the grant, while unrelated device access it
// asked for stays.
func (p *MooreThreadsProber) mooreThreadsManagedDevices(inv mthreadsInventory) ([]string, error) {
	misc, err := p.match("/sys/class/misc/mtgpu.*")
	if err != nil {
		return nil, errors.New("cannot list Moore Threads misc devices")
	}
	managed := make([]string, 0, len(misc)+len(inv.Cards))
	for _, path := range misc {
		managed = append(managed, "/dev/"+filepath.Base(path))
	}
	for _, card := range inv.Cards {
		if card.PCI.BusID == "" {
			continue
		}
		render, err := p.match("/sys/bus/pci/devices/" + card.PCI.BusID + "/drm/renderD*")
		if err != nil {
			continue
		}
		for _, path := range render {
			managed = append(managed, "/dev/dri/"+filepath.Base(path))
		}
	}
	sort.Strings(managed)
	return managed, nil
}

// sysfsDevNumbers reads a "major:minor" sysfs dev attribute.
func (p *MooreThreadsProber) sysfsDevNumbers(path string) (int, int, error) {
	raw, err := p.read(path)
	if err != nil {
		return 0, 0, errors.New("Moore Threads sysfs device mapping unavailable: " + path)
	}
	majorText, minorText, ok := strings.Cut(strings.TrimSpace(string(raw)), ":")
	if !ok {
		return 0, 0, errors.New("Moore Threads sysfs device mapping invalid: " + path)
	}
	major, majorErr := strconv.Atoi(majorText)
	minor, minorErr := strconv.Atoi(minorText)
	if majorErr != nil || minorErr != nil || major <= 0 || minor < 0 {
		return 0, 0, errors.New("Moore Threads sysfs device mapping invalid: " + path)
	}
	return major, minor, nil
}

// verifyCharDevice confirms the node on disk is the character device sysfs
// says it is, so a regular file or another vendor's node left at that path
// is never handed to a workload.
func (p *MooreThreadsProber) verifyCharDevice(node string, major, minor int) error {
	info, err := p.inspect(node)
	if err != nil || info.Mode()&os.ModeSymlink != 0 || info.Mode()&os.ModeCharDevice == 0 {
		return errors.New("Moore Threads character device unavailable: " + node)
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("cannot inspect Moore Threads character device identity: %s", node)
	}
	dev := uint64(st.Rdev)
	actualMajor := ((dev >> 8) & 0xfff) | ((dev >> 32) & 0xfffff000)
	if actualMajor != uint64(major) || unixMinor(dev) != uint64(minor) {
		return fmt.Errorf("Moore Threads character device major/minor mismatch: %s", node)
	}
	return nil
}

// linkName is the base name a sysfs symlink points at (the bound driver).
// rawLink is the symlink's target as written, unlike linkName, which reduces
// it to a basename because the sysfs links it reads point out of their own
// directory and only the last element names the driver.
func (p *MooreThreadsProber) rawLink(path string) (string, error) {
	if p.readLink != nil {
		return p.readLink(path)
	}
	return os.Readlink(p.hostPath(path))
}

func (p *MooreThreadsProber) linkName(path string) (string, error) {
	if p.readLink != nil {
		resolved, err := p.readLink(path)
		if err != nil {
			return "", err
		}
		return filepath.Base(resolved), nil
	}
	resolved, err := os.Readlink(p.hostPath(path))
	if err != nil {
		return "", err
	}
	return filepath.Base(resolved), nil
}

// The MUSA user space a container needs is the HOST's, not the image's. The
// vendor's images ship every driver file as a zero-byte placeholder at the
// exact versioned path, with the symlink chain already in place, and leave it
// to the vendor container toolkit to bind-mount the host's real files over
// them. Measured 2026-12-02 on an MTT S4000 host (driver 5.2.0-server) with
// the vendor's vLLM 0.28 image: the image carries
//
//	libmusa.so -> /usr/lib/x86_64-linux-gnu/libmusa.so.1
//	libmusa.so.1 -> libmusa.so.5.1.0
//	libmusa.so.5.1.0                          0 bytes
//
// against the host's real libmusa.so.5.2.0 of 16 MB, and nineteen such
// placeholders in all. Without the mounts the engine dies on import with
// "libmusa.so.1: file too short"; with them, in-container mthreads-gmi lists
// the granted card by its true UUID and torch_musa computes correctly on it.
//
// This is also the mechanism behind vllm-musa#195, where an image whose
// libmusa.so.1 pointed at a 5.1.0 placeholder served wrong numbers on a
// 3.3.5 host: the placeholder's name states the driver version the image was
// built against, and a host whose driver differs is a mismatched pair, not a
// missing file. The mounts make the library present; only the output-quality
// check in build/runner-images/musa/README.md shows it is the right one.
//
// The set is declared rather than discovered, because a discovered set would
// depend on the image and injection is computed without one. The graphics
// libraries the toolkit also injects (EGL, GLES, GLX, gbm, dri, video,
// capture, encode) are left out: no compute path reaches them.
var mooreThreadsDriverLibs = []struct {
	name     string
	required bool
}{
	{"libmusa.so", true},
	{"libsrv_um_MUSA.so", true},
	{"libusc_MUSA.so", true},
	{"libufwriter_MUSA.so", false},
	{"librogue2d_api_MUSA.so", false},
	{"libmusa_dri_support.so", false},
	{"libmusadebugger.so", false},
	{"libmtperf_target.so", false},
	{"libMT_SPIRV-Tools.so", false},
	{"libSPIRV-Tools-shared.so", false},
}

// mooreThreadsDriverFiles are the driver's non-library files, at the same
// paths inside the container. musa.ini is the driver's configuration, the
// firmware directory is loaded per card generation, and mthreads-gmi with
// mtml.bc is what answers a question about the cards from inside.
var mooreThreadsDriverFiles = []struct {
	path     string
	required bool
}{
	{"/etc/musa.ini", true},
	{"/usr/lib/firmware/mthreads", false},
	{"/usr/bin/mthreads-gmi", false},
	{"/usr/local/include/musa/mtml.bc", false},
}

// mooreThreadsLibDir is where the driver's user-space libraries live on a
// host installed from the vendor's packages.
const mooreThreadsLibDir = "/usr/lib/x86_64-linux-gnu"

// mooreThreadsDriverMounts resolves the host's driver files to bind mounts.
//
// Each library is mounted at every path along its host symlink chain, the
// real file included, so that a lookup inside the container lands on the real
// library whichever name it follows - and in particular so that the image's
// own chain, which ends at a placeholder named for a different driver
// version, is shadowed at the SONAME the loader actually opens.
func (p *MooreThreadsProber) mooreThreadsDriverMounts() ([]RuntimeMount, error) {
	mounts := make([]RuntimeMount, 0, 24)
	seen := map[string]bool{}
	add := func(target, source string) {
		if seen[target] {
			return
		}
		seen[target] = true
		mounts = append(mounts, RuntimeMount{Source: source, Target: target, ReadOnly: true})
	}
	for _, lib := range mooreThreadsDriverLibs {
		start := filepath.Join(mooreThreadsLibDir, lib.name)
		aliases, real, err := p.resolveMooreThreadsLib(start)
		if err != nil {
			if lib.required {
				return nil, fmt.Errorf("Moore Threads driver library %s is not installed on the host: %w", lib.name, err)
			}
			continue
		}
		for _, alias := range aliases {
			add(alias, real)
		}
	}
	for _, file := range mooreThreadsDriverFiles {
		info, err := p.inspect(file.path)
		// An empty file is the vendor's placeholder rather than the driver's,
		// the same way it is among the libraries above. A directory has no
		// meaningful size and is taken as it is.
		if err == nil && !info.IsDir() && info.Size() == 0 {
			err = fmt.Errorf("%s is empty: the host carries a placeholder", file.path)
		}
		if err != nil {
			if file.required {
				return nil, fmt.Errorf("Moore Threads driver file %s is unusable on the host: %w", file.path, err)
			}
			continue
		}
		add(file.path, file.path)
	}
	return mounts, nil
}

// resolveMooreThreadsLib walks a library's host symlink chain. It returns
// every path on the chain and the real file it ends at. A chain that does not
// end at a regular file, or that loops, is an error: mounting a dangling link
// would leave the image's placeholder in place and the failure would surface
// later as a truncated library.
func (p *MooreThreadsProber) resolveMooreThreadsLib(start string) ([]string, string, error) {
	const maxLinks = 8
	path := start
	aliases := make([]string, 0, maxLinks)
	for range maxLinks {
		info, err := p.inspect(path)
		if err != nil {
			return nil, "", err
		}
		aliases = append(aliases, path)
		if info.Mode()&os.ModeSymlink == 0 {
			if !info.Mode().IsRegular() {
				return nil, "", fmt.Errorf("%s is not a regular file", path)
			}
			// A host carries placeholders of its own. Measured 2026-12-02 on
			// an MTT S4000 host whose driver is 3.3.5-server: beside the real
			// libmusa.so.4.3.5 it has empty libmusa.so.4.3.6 and
			// libmusa.so.5.1.0, and its libmusadebugger.so, libcapture_musa
			// and libencode_musa are empty too. Mounting one of those over an
			// image that ships the real library would break a container that
			// worked, so an empty file counts as a library the host does not
			// have.
			if info.Size() == 0 {
				return nil, "", fmt.Errorf("%s is empty: the host carries a placeholder, not the library", path)
			}
			return aliases, path, nil
		}
		target, err := p.rawLink(path)
		if err != nil {
			return nil, "", err
		}
		if filepath.IsAbs(target) {
			path = filepath.Clean(target)
		} else {
			path = filepath.Join(filepath.Dir(path), target)
		}
		for _, had := range aliases {
			if had == path {
				return nil, "", fmt.Errorf("symlink loop at %s", start)
			}
		}
	}
	return nil, "", fmt.Errorf("symlink chain from %s is longer than %d links", start, maxLinks)
}

// mooreThreadsVisibleOrdinals is what MUSA_VISIBLE_DEVICES has to say, which
// depends on how many cards the container will see rather than on how many it
// was granted.
//
// Under runtime.ViewGranted the container holds only the nodes of the granted
// cards, so the vendor's library counts those from zero and the ordinals are
// 0..n-1 whatever the scheduler chose on the host.
//
// Under runtime.ViewHost there is no such boundary: PRoot binds the host's
// whole /dev (runveil.SystemBinds, udocker's sysdirs_list), so a container
// given one card still sees all eight nodes and the library counts every card
// on the host. Measured 2026-12-02 inside a running MUSA container on an
// eight-card S4000 host: /dev/mtgpu.0 through /dev/mtgpu.7 were all present
// although one card was granted. There the ordinals have to name the host's
// own cards, and under MUSA_DEVICE_ORDER=PCI_BUS_ID the host's enumeration is
// every card on the host in ascending PCI address order - not the vendor
// tool's index order, which is a different thing the inventory happens to
// agree with on this host.
//
// Writing 0..n-1 in a host view is the card-index bug in its most harmful
// form: a container granted host card 3 would compute on host card 0, quietly
// and on a card another workload may hold.
func (p *MooreThreadsProber) mooreThreadsVisibleOrdinals(devices []mthreadsDevice, inv mthreadsInventory, view agentruntime.DeviceView) ([]string, error) {
	ordinals := make([]string, 0, len(devices))
	switch view {
	case agentruntime.ViewGranted:
		for i := range devices {
			ordinals = append(ordinals, strconv.Itoa(i))
		}
		return ordinals, nil
	case agentruntime.ViewHost:
		rank, err := mooreThreadsHostPCIRank(inv)
		if err != nil {
			return nil, err
		}
		for _, device := range devices {
			at, ok := rank[device.bdf]
			if !ok {
				return nil, fmt.Errorf("Moore Threads card %s is not in the host's own enumeration", device.bdf)
			}
			ordinals = append(ordinals, strconv.Itoa(at))
		}
		return ordinals, nil
	default:
		// ViewNone has no container and ViewUnknown is a runtime this
		// backend never declared; RuntimeRequirementError refuses both
		// before this point, so reaching here is a programming error.
		return nil, fmt.Errorf("Moore Threads injection has no device view for this runtime")
	}
}

// mooreThreadsHostPCIRank maps every usable card's PCI address to its
// position in the host's ascending-PCI-address enumeration, which is what
// MUSA_DEVICE_ORDER=PCI_BUS_ID makes the vendor's library count.
func mooreThreadsHostPCIRank(inv mthreadsInventory) (map[string]int, error) {
	addresses := make([]string, 0, len(inv.Cards))
	for _, card := range inv.Cards {
		if card.invalid != "" {
			continue
		}
		addresses = append(addresses, card.PCI.BusID)
	}
	sort.Strings(addresses)
	rank := make(map[string]int, len(addresses))
	for at, address := range addresses {
		if _, had := rank[address]; had {
			return nil, fmt.Errorf("two Moore Threads cards report PCI address %s", address)
		}
		rank[address] = at
	}
	return rank, nil
}
