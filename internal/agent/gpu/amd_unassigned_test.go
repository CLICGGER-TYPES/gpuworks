package gpu

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/accelerator"
	"gpuworks.ai/gpuworks/internal/proto"
)

// radeonHost is the Radeon PRO W7900D host of the cloud pod report: eight
// gfx1100 cards at card1..card8, whose render nodes are renderD128..renderD135.
// sysfs always shows all eight; what a test varies is which nodes /dev/dri
// has and which cards KFD lists.
type radeonHost struct {
	devNodes map[string]bool // /dev/dri/renderDxxx present
	kfdNodes map[int]bool    // cards (1..8) with a KFD topology node
	hostRoot string          // PCI sysfs root handed to the roster, "" for none
}

func radeonBDF(card int) string { return fmt.Sprintf("0000:%02x:00.0", 0x40+card) }
func radeonRender(card int) int { return 127 + card }

func (h radeonHost) prober() *AMDProber {
	files := map[string]string{"/sys/class/kfd/kfd/dev": "235:0"}
	var cards []string
	for card := 1; card <= 8; card++ {
		dir := fmt.Sprintf("/sys/class/drm/card%d/device/", card)
		cards = append(cards, strings.TrimSuffix(dir, "/"))
		for name, value := range map[string]string{
			"vendor": "0x1002", "device": "0x744b", "revision": "0x00",
			"uevent":              "DRIVER=amdgpu\nPCI_SLOT_NAME=" + radeonBDF(card) + "\n",
			"unique_id":           fmt.Sprintf("%x", 0x1000+card),
			"mem_info_vram_total": "51522830336", // 48 GiB
			"numa_node":           "0",
			"gpu_busy_percent":    "37",
			fmt.Sprintf("drm/renderD%d/dev", radeonRender(card)): fmt.Sprintf("226:%d", radeonRender(card)),
		} {
			files[dir+name] = value
		}
		if h.kfdNodes[card] {
			files[fmt.Sprintf("/sys/class/kfd/kfd/topology/nodes/%d/properties", card)] = fmt.Sprintf(
				"vendor_id 4098\ndevice_id 29771\ndomain 0\nlocation_id %d\ndrm_render_minor %d\ngfx_target_version 110000\n",
				(0x40+card)<<8, radeonRender(card))
		}
	}
	p := testAMD(files)
	p.hostRoot = h.hostRoot
	if p.hostRoot == "" {
		p.hostRoot = "/nonexistent-amd-test-root"
	}
	p.glob = func(pattern string) ([]string, error) {
		switch {
		case pattern == "/sys/class/drm/card[0-9]*/device":
			return cards, nil
		case pattern == "/sys/class/kfd/kfd/topology/nodes/*/properties":
			var out []string
			for card := 1; card <= 8; card++ {
				if h.kfdNodes[card] {
					out = append(out, fmt.Sprintf("/sys/class/kfd/kfd/topology/nodes/%d/properties", card))
				}
			}
			return out, nil
		case strings.HasSuffix(pattern, "/drm/renderD*"):
			var card int
			if _, err := fmt.Sscanf(pattern, "/sys/class/drm/card%d/device/drm/renderD*", &card); err == nil {
				return []string{filepath.Join(filepath.Dir(pattern), fmt.Sprintf("renderD%d", radeonRender(card)))}, nil
			}
		}
		return nil, nil
	}
	p.stat = func(path string) (os.FileInfo, error) {
		if path == "/dev/kfd" {
			return amdTestDeviceInfo{rdev: 60160}, nil
		}
		var minor int
		if _, err := fmt.Sscanf(path, "/dev/dri/renderD%d", &minor); err == nil && h.devNodes[fmt.Sprintf("renderD%d", minor)] {
			return amdTestDeviceInfo{rdev: uint64(226<<8 | minor)}, nil
		}
		return nil, &os.PathError{Op: "lstat", Path: path, Err: os.ErrNotExist}
	}
	return p
}

func radeonCards(cards ...int) (nodes map[string]bool, kfd map[int]bool) {
	nodes, kfd = map[string]bool{}, map[int]bool{}
	for _, card := range cards {
		nodes[fmt.Sprintf("renderD%d", radeonRender(card))] = true
		kfd[card] = true
	}
	return nodes, kfd
}

func indexes(gpus []proto.GPUInfo) []int {
	out := make([]int, len(gpus))
	for i, g := range gpus {
		out[i] = g.Index
	}
	return out
}

func requireRadeonCard8(t *testing.T, g proto.GPUInfo) {
	t.Helper()
	if g.Index != 8 || g.ArchID != "gfx1100" || g.MemoryTotalBytes != 51522830336 || g.Name != "AMD Radeon PRO W7900D" ||
		!g.Healthy || g.HealthStatus != accelerator.HealthOK || g.PCIeBDF != radeonBDF(8) {
		t.Fatalf("the allocated card changed: %+v", g)
	}
}

// A Kubernetes pod allocated one of eight Radeon cards sees /dev/kfd, one
// render node, and all eight cards in sysfs. Only the allocated card is this
// node's GPU, whether KFD lists just that card's node or all of them.
func TestAMDPodWithOneOfEightCardsReportsOnlyTheAllocatedCard(t *testing.T) {
	for name, kfdCards := range map[string][]int{
		"kfd lists only the allocated node": {8},
		"kfd lists every node":              {1, 2, 3, 4, 5, 6, 7, 8},
	} {
		t.Run(name, func(t *testing.T) {
			nodes, _ := radeonCards(8)
			_, kfd := radeonCards(kfdCards...)
			p := radeonHost{devNodes: nodes, kfdNodes: kfd}.prober()
			gs, err := p.Probe(context.Background())
			if err != nil || len(gs) != 1 {
				t.Fatalf("pod reported %v, %v", indexes(gs), err)
			}
			requireRadeonCard8(t, gs[0])
			if !p.Available() {
				t.Fatal("the pod's own card is not available")
			}
			ms, err := p.Metrics(context.Background())
			if err != nil || len(ms) != 1 || ms[0].Index != 8 {
				t.Fatalf("telemetry of cards the pod was not given: %+v, %v", ms, err)
			}
			if inj := p.RuntimeInjection([]int{3}); inj.UnsupportedReason == "" {
				t.Fatal("a card the pod was not given can be selected")
			}
		})
	}
}

// The PCI roster must not bring the other tenants' cards back as cards the
// driver "could not bring up".
func TestAMDPodDoesNotRosterCardsItWasNotGiven(t *testing.T) {
	var fns []pciFunction
	for card := 1; card <= 8; card++ {
		fns = append(fns, pciFunction{bdf: radeonBDF(card), vendor: "0x1002", device: "0x744b", class: "0x038000", driver: "amdgpu"})
	}
	nodes, kfd := radeonCards(8)
	p := radeonHost{devNodes: nodes, kfdNodes: kfd, hostRoot: pciHost(t, fns...)}.prober()
	gs, err := p.Probe(context.Background())
	if err != nil || len(gs) != 1 {
		t.Fatalf("roster re-added cards the pod was not given: %+v, %v", gs, err)
	}
	requireRadeonCard8(t, gs[0])
}

// Bare metal with every node present is unchanged: all eight are reported.
func TestAMDBareMetalWithEveryRenderNodeReportsAllCards(t *testing.T) {
	nodes, kfd := radeonCards(1, 2, 3, 4, 5, 6, 7, 8)
	gs, err := radeonHost{devNodes: nodes, kfdNodes: kfd}.prober().Probe(context.Background())
	if err != nil || len(gs) != 8 {
		t.Fatalf("bare metal reported %v, %v", indexes(gs), err)
	}
	for _, g := range gs {
		if !g.Healthy || g.ArchID != "gfx1100" {
			t.Fatalf("healthy card degraded: %+v", g)
		}
	}
}

// A card whose render node is present but whose KFD mapping is broken is a
// fault of this node, never an unassigned card.
func TestAMDBrokenKFDMappingWithRenderNodeStaysAFault(t *testing.T) {
	nodes, kfd := radeonCards(1, 2, 3, 4, 5, 6, 7, 8)
	delete(kfd, 5)
	gs, err := radeonHost{devNodes: nodes, kfdNodes: kfd}.prober().Probe(context.Background())
	if err != nil || len(gs) != 8 {
		t.Fatalf("bare metal reported %v, %v", indexes(gs), err)
	}
	for _, g := range gs {
		if g.Index == 5 {
			if g.Healthy || g.HealthCode != accelerator.HealthDriverInitFailed || !strings.Contains(g.HealthMessage, "KFD compute identity") {
				t.Fatalf("broken card = %+v", g)
			}
		} else if !g.Healthy {
			t.Fatalf("healthy card %d degraded: %+v", g.Index, g)
		}
	}
}

// Without any AMD render node in /dev/dri nothing says the container was given
// a subset (devices not passed, driver not ready), so every card stays a fault
// instead of the node quietly reporting no GPU.
func TestAMDWithNoRenderNodesAtAllKeepsReportingFaults(t *testing.T) {
	_, kfd := radeonCards(1, 2, 3, 4, 5, 6, 7, 8)
	gs, err := radeonHost{kfdNodes: kfd}.prober().Probe(context.Background())
	if err != nil || len(gs) != 8 {
		t.Fatalf("reported %v, %v", indexes(gs), err)
	}
	for _, g := range gs {
		if g.Healthy || g.HealthCode != accelerator.HealthDriverInitFailed || !strings.Contains(g.HealthMessage, "render device") {
			t.Fatalf("card %d = %+v", g.Index, g)
		}
	}
}

// A failure to look at /dev/dri other than "no such file" is not evidence that
// the card was not given.
func TestAMDRenderNodeStatErrorIsNotUnassigned(t *testing.T) {
	nodes, kfd := radeonCards(1, 8)
	p := radeonHost{devNodes: nodes, kfdNodes: kfd}.prober()
	stat := p.stat
	p.stat = func(path string) (os.FileInfo, error) {
		if path == "/dev/dri/renderD129" {
			return nil, &os.PathError{Op: "lstat", Path: path, Err: os.ErrPermission}
		}
		return stat(path)
	}
	gs, err := p.Probe(context.Background())
	var kept bool
	for _, g := range gs {
		if g.Index == 2 {
			kept = true
			if g.Healthy {
				t.Fatalf("unreadable render node reported healthy: %+v", g)
			}
		}
	}
	if err != nil || !kept {
		t.Fatalf("card with an unreadable render node was hidden: %v, %v", indexes(gs), err)
	}
}
