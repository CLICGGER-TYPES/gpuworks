package gpu

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"gpuworks.ai/gpuworks/internal/proto"
)

// amdUnassignedCards finds the cards of this host that were not given to this
// container, given the sysfs device directories of its AMD cards.
//
// A container is handed device nodes, not sysfs: an "AMD Radeon cloud" pod
// that was allocated one of eight cards sees /dev/kfd and one /dev/dri/renderD*
// but still sees all eight cards under /sys/class/drm, because sysfs is not
// filtered per container. The other seven belong to other tenants' pods;
// reporting them would show seven "faulty" GPUs (render node missing, KFD
// mapping unavailable) and their utilization and power.
//
// The rule is deliberately narrow, so that a genuinely broken card on a bare
// host keeps being a fault:
//
//   - the card has exactly one render node in sysfs (so its /dev/dri name is
//     known; zero or several is a driver problem, reported as before), and
//     that node is absent from /dev/dri (errors.Is ErrNotExist; a permission
//     or I/O error is not evidence of absence), and
//   - at least one other AMD card's render node IS present in /dev/dri. A
//     /dev/dri that holds some AMD render nodes but not this one is a
//     container that was granted a subset. If no AMD render node is present
//     at all, nothing says the container was given a subset: /dev/dri may be
//     missing wholesale (no devices passed, devtmpfs not mounted, an agent
//     started before the driver was ready), which is a fault of this node
//     and stays reported on every card.
//
// A card whose render node is present is never unassigned, however its KFD
// mapping fares, and that is where bare-metal faults show up. The remaining
// ambiguity, a bare host losing one render node while its siblings keep
// theirs, is indistinguishable from a subset grant by /dev alone; the card is
// then left out of this node's roster and the cards it does list stay
// accurate.
//
// A DaemonSet agent on Kubernetes reads the host's /dev (see lstatTool), where
// every card's render node exists, so it never classifies a card this way.
func (p *AMDProber) amdUnassignedCards(devicePaths []string) map[string]bool {
	var missing []string
	anyPresent := false
	for _, path := range devicePaths {
		renders, err := p.match(filepath.Join(path, "drm/renderD*"))
		if err != nil || len(renders) != 1 {
			continue
		}
		name := filepath.Base(renders[0])
		if _, parseErr := strconv.ParseUint(strings.TrimPrefix(name, "renderD"), 10, 32); parseErr != nil || !strings.HasPrefix(name, "renderD") {
			continue
		}
		_, statErr := p.inspect(filepath.Join("/dev/dri", name))
		switch {
		case statErr == nil:
			anyPresent = true
		case errors.Is(statErr, os.ErrNotExist):
			missing = append(missing, path)
		}
	}
	if !anyPresent {
		return nil
	}
	out := make(map[string]bool, len(missing))
	for _, path := range missing {
		out[path] = true
	}
	return out
}

// withoutUnassignedCards drops the roster's rows for cards this node was not
// given. The PCI roster would otherwise bring them back as unlisted cards the
// driver "could not bring up"; it does not see a container's bus, but an
// agent reading a host root (hostRoot set) can see a bus its /dev does not
// match.
func withoutUnassignedCards(gpus []proto.GPUInfo, bdfs map[string]bool) []proto.GPUInfo {
	if len(bdfs) == 0 {
		return gpus
	}
	kept := make([]proto.GPUInfo, 0, len(gpus))
	for _, gpu := range gpus {
		if gpu.PCIeBDF != "" && bdfs[gpu.PCIeBDF] {
			continue
		}
		kept = append(kept, gpu)
	}
	return kept
}
