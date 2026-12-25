package gpu

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"syscall"

	"gpuworks.ai/gpuworks/internal/accelerator"
)

// metaxDeviceDir holds the DRM nodes the driver publishes for each card.
const metaxDeviceDir = "/dev/dri"

// metaxDRMByPathDir holds the PCI-address aliases for the DRM nodes. A
// workload can name either an alias or the whole directory, so the grant
// manages the directory and every alias in it as well as the nodes themselves.
const metaxDRMByPathDir = metaxDeviceDir + "/by-path"

// metaxRenderNode and metaxPrimaryNode are the DRM nodes a MetaX card
// publishes under /sys/bus/pci/devices/<bdf>/drm. Measured on an eight-card
// MXC550 host on 2026-12-12: card4/renderD131 belong to 0000:5a:00.0, so the
// node number follows the DRM enumeration, not the card's mx-smi index (GPU#3
// is renderD131) and not even the PCI order (card0 belongs to another
// vendor's device).
var (
	metaxRenderNode  = regexp.MustCompile(`^renderD[0-9]+$`)
	metaxPrimaryNode = regexp.MustCompile(`^card[0-9]+$`)
)

// metaxCardNodes resolves one card's DRM nodes from its PCI address and
// verifies the render node a workload may be granted: the PCI function must
// be this vendor's, the driver must publish exactly one render node for it,
// and the node on disk must be the character device sysfs names for it.
//
// It returns the render node's path and every DRM node of the card, which
// the grant replaces among the workload's own device mappings.
func (p *MetaXProber) metaxCardNodes(bdf string) (string, []string, error) {
	base := "/sys/bus/pci/devices/" + accelerator.NormalizeBDF(bdf)
	vendor, err := p.read(base + "/vendor")
	if err != nil || !accelerator.SysfsVendorIs(p.Vendor(), string(vendor)) {
		return "", nil, fmt.Errorf("PCI vendor cannot be verified")
	}
	entries, err := p.listDir(base + "/drm")
	if err != nil {
		return "", nil, fmt.Errorf("DRM inventory unavailable")
	}
	var render string
	var managed []string
	for _, entry := range entries {
		name := entry.Name()
		switch {
		case metaxRenderNode.MatchString(name):
			if render != "" {
				return "", nil, fmt.Errorf("ambiguous render nodes")
			}
			node := filepath.Join(metaxDeviceDir, name)
			if err := p.verifyDeviceNode(filepath.Join(base, "drm", name), node); err != nil {
				return "", nil, err
			}
			render = node
			managed = append(managed, node)
		case metaxPrimaryNode.MatchString(name):
			managed = append(managed, filepath.Join(metaxDeviceDir, name))
		}
	}
	if render == "" {
		return "", nil, fmt.Errorf("no render node for this card")
	}
	return render, managed, nil
}

// metaxDRMPaths returns the DRM directories, the nodes under /dev/dri and the
// by-path aliases whose workload mappings the grant takes over. Node and alias
// collection is best effort: a host without /dev/dri/by-path still grants the
// selected card, and the directories themselves are still managed.
func (p *MetaXProber) metaxDRMPaths() []string {
	paths := []string{metaxDeviceDir, metaxDRMByPathDir}
	if entries, err := p.listDir(metaxDeviceDir); err == nil {
		for _, entry := range entries {
			name := entry.Name()
			if metaxRenderNode.MatchString(name) || metaxPrimaryNode.MatchString(name) {
				paths = append(paths, filepath.Join(metaxDeviceDir, name))
			}
		}
	}
	if entries, err := p.listDir(metaxDRMByPathDir); err == nil {
		for _, entry := range entries {
			name := entry.Name()
			if name == "" || name == "." || name == ".." {
				continue
			}
			paths = append(paths, filepath.Join(metaxDRMByPathDir, name))
		}
	}
	return paths
}

// metaxUniquePaths cleans, deduplicates and sorts managed device paths so
// the grant's replacement list is deterministic across filesystems.
func metaxUniquePaths(paths []string) []string {
	seen := make(map[string]bool, len(paths))
	out := make([]string, 0, len(paths))
	for _, path := range paths {
		cleaned := filepath.Clean(path)
		if cleaned == "." || seen[cleaned] {
			continue
		}
		seen[cleaned] = true
		out = append(out, cleaned)
	}
	sort.Strings(out)
	return out
}

// metaxCardDRMNodes collects the DRM nodes sysfs lists for one card without
// verifying them. The grant calls it for cards it is not granting, so that a
// bad card (an unreadable vendor file, a missing render node or a broken
// /dev entry) only leaves its own paths out instead of refusing a healthy
// card's grant. It returns nil when the card's sysfs directory is unreadable.
func (p *MetaXProber) metaxCardDRMNodes(bdf string) []string {
	base := "/sys/bus/pci/devices/" + accelerator.NormalizeBDF(bdf)
	entries, err := p.listDir(base + "/drm")
	if err != nil {
		return nil
	}
	var managed []string
	for _, entry := range entries {
		name := entry.Name()
		if metaxRenderNode.MatchString(name) || metaxPrimaryNode.MatchString(name) {
			managed = append(managed, filepath.Join(metaxDeviceDir, name))
		}
	}
	return managed
}

// verifyDeviceNode checks that node is the character device sysfs names for
// it: the same major and minor, and a character device on disk. A node that
// is itself a symbolic link is refused, so that a grant cannot be pointed at
// another card's device.
func (p *MetaXProber) verifyDeviceNode(sysfsDir, node string) error {
	raw, err := p.read(filepath.Join(sysfsDir, "dev"))
	if err != nil {
		return fmt.Errorf("sysfs device mapping unavailable")
	}
	major, minor, err := metaxParseDev(string(raw))
	if err != nil {
		return err
	}
	info, err := p.inspect(node)
	if err != nil {
		return fmt.Errorf("character device unavailable: %s", node)
	}
	if info.Mode()&os.ModeCharDevice == 0 {
		return fmt.Errorf("not a character device: %s", node)
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("cannot inspect character device %s", node)
	}
	dev := uint64(st.Rdev)
	actualMajor := ((dev >> 8) & 0xfff) | ((dev >> 32) & 0xfffff000)
	if actualMajor != uint64(major) || unixMinor(dev) != uint64(minor) {
		return fmt.Errorf("character device major/minor mismatch: %s", node)
	}
	return nil
}

// metaxParseDev reads a sysfs "major:minor" pair.
func metaxParseDev(raw string) (int, int, error) {
	parts := strings.Split(strings.TrimSpace(raw), ":")
	if len(parts) != 2 {
		return 0, 0, fmt.Errorf("sysfs device mapping malformed")
	}
	major, err := strconv.Atoi(parts[0])
	if err != nil || major <= 0 {
		return 0, 0, fmt.Errorf("sysfs major invalid")
	}
	minor, err := strconv.Atoi(parts[1])
	if err != nil || minor < 0 {
		return 0, 0, fmt.Errorf("sysfs minor invalid")
	}
	return major, minor, nil
}
