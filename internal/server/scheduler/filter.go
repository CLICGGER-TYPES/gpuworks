package scheduler

import (
	"gpuworks.ai/gpuworks/internal/accelerator"
	"gpuworks.ai/gpuworks/internal/engines"
)

// runFilters applies the hard admission filters in order. Returns the first
// failure reason, or ok=true.
func runFilters(req Request, node NodeSnapshot) (bool, Reason) {
	if node.ServingUnavailable {
		return false, Reason{Code: ReasonServingUnavailable}
	}

	if missing := accelerator.Unsupported(node.Vendor, req.Features...); len(missing) > 0 {
		return false, UnsupportedFeature(node.Vendor, missing[0])
	}
	if req.StorageRefusal != nil {
		return false, *req.StorageRefusal
	}
	if req.KVDiskMinKernel != "" {
		if below, known := engines.KernelBelow(node.Kernel, req.KVDiskMinKernel); known && below {
			return false, Reason{Code: ReasonKVDiskKernelTooOld, Params: map[string]any{"kernel": node.Kernel, "min_kernel": req.KVDiskMinKernel}}
		}
	}
	if !node.DtypeSupported {
		if node.DtypeReason != "" {
			return false, Reason{Code: ReasonDtypeUnsupportedDetail, Params: map[string]any{"detail": node.DtypeReason}}
		}
		return false, Reason{Code: ReasonDtypeUnsupported}
	}
	// A pin is what the request may use; the cards it does not name say
	// nothing about it (pinnedGPUs).
	gpus := pinnedGPUs(node.GPUs, req)
	if req.PerGPULimitBytes > 0 {
		partitionReady := false
		for _, gpu := range gpus {
			if gpu.takesWorkFor(req) && contains(gpu.PartitionBackends, req.PartitionBackend) {
				partitionReady = true
				break
			}
		}
		if req.PartitionBackend == "" {
			return false, Reason{Code: ReasonPartitionUnavailable}
		}
		if !partitionReady {
			if countTaking(gpus, req) == 0 {
				// None of the cards takes this request at all: that, not
				// the backend, is what the operator must act on.
				return false, noSchedulableGPUReason(req, node.UUID, gpus)
			}
			return false, Reason{Code: ReasonPartitionUnavailable}
		}
	}
	if req.DiskNeedBytes > 0 && node.DiskAvailBytes > 0 && node.DiskAvailBytes < req.DiskNeedBytes {
		return false, Reason{Code: ReasonInsufficientDisk}
	}
	if req.RuntimeDiskNeedBytes > 0 && node.RuntimeDiskAvailBytes > 0 && node.RuntimeDiskAvailBytes < req.RuntimeDiskNeedBytes {
		return false, Reason{Code: ReasonInsufficientRuntimeDisk}
	}
	if req.ManagedDirNeedBytes > 0 && node.ManagedDirDiskAvailBytes > 0 && node.ManagedDirDiskAvailBytes < req.ManagedDirNeedBytes {
		return false, Reason{Code: ReasonInsufficientManagedDirDisk}
	}
	if countTaking(gpus, req) == 0 {
		return false, noSchedulableGPUReason(req, node.UUID, gpus)
	}
	if countFree(gpus, req) == 0 {
		return false, Reason{Code: ReasonNoFreeGPU}
	}
	return true, Reason{}
}

// featureReason names each platform feature's refusal.
var featureReason = map[accelerator.Feature]string{
	accelerator.FeatureEngineSleep:      ReasonSleepUnsupportedOnNode,
	accelerator.FeatureMultiNode:        ReasonMultiNodeUnsupportedOnNode,
	accelerator.FeaturePD:               ReasonPDUnsupportedOnNode,
	accelerator.FeatureKVDiskTier:       ReasonKVDiskUnsupportedOnNode,
	accelerator.FeaturePipelineParallel: ReasonAcceleratorFeatureUnsupported,
	accelerator.FeatureDataParallel:     ReasonAcceleratorFeatureUnsupported,
	accelerator.FeatureExternalKVCache:  ReasonKVBackendUnsupportedOnNode,
	accelerator.FeatureCPUWeightOffload: ReasonAcceleratorFeatureUnsupported,
}

// FeatureReason returns the scheduler refusal code for an unsupported
// platform feature. Planning uses the same mapping when explaining candidate
// nodes before running a full schedule.
func FeatureReason(feature accelerator.Feature) string {
	return featureReason[feature]
}

func contains(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

func countFree(gpus []GPU, req Request) int {
	n := 0
	for _, g := range gpus {
		if g.takesWorkFor(req) && g.unclaimed() > 0 {
			n++
		}
	}
	return n
}

// countTaking counts the cards that may host this request at all
// (GPU.takesWorkFor).
func countTaking(gpus []GPU, req Request) int {
	n := 0
	for _, g := range gpus {
		if g.takesWorkFor(req) {
			n++
		}
	}
	return n
}

func countSchedulable(gpus []GPU) int {
	n := 0
	for _, g := range gpus {
		if g.Schedulable {
			n++
		}
	}
	return n
}

// noSchedulableGPUReason says why a node none of whose cards takes work
// cannot take this request, naming what an operator would act on. A node
// whose runtime does not carry the cards is named first: no decision about
// a card places work on it. A card held outside the platform comes next,
// before a fault: freeing it is the quicker remedy, and it is not
// something a health alert would show. A partition that could share such
// a card but sleeps is told that instead. Cards an extension holds come
// next, also before a fault; such a card is not named for its outside
// processes, since enabling scheduling on it, which that refusal suggests,
// is refused while it is held.
func noSchedulableGPUReason(req Request, node string, gpus []GPU) Reason {
	if len(gpus) == 0 {
		return Reason{Code: ReasonNoOwnedGPU}
	}
	if reason, ok := runtimeRefusedReason(gpus); ok {
		return reason
	}
	for _, g := range gpus {
		if (g.HeldOutsidePlatform || g.withheld > 0) && !g.HeldByHolder {
			return heldReason(req, node, gpus, g)
		}
	}
	if reason, ok := holderHeldReason(node, gpus); ok {
		return reason
	}
	return Reason{Code: ReasonNoHealthyGPU}
}

// runtimeRefusedReason names the cards this node's runtime does not carry
// (GPU.RuntimeRefusal), when there are any among gpus. The refusal is the
// snapshot's own, with the facts the node reported against what the vendor
// requires.
func runtimeRefusedReason(gpus []GPU) (Reason, bool) {
	for _, g := range gpus {
		if g.RuntimeRefusal != nil {
			return *g.RuntimeRefusal, true
		}
	}
	return Reason{}, false
}

// holderHeldReason names the cards an extension holds out of scheduling
// (GPU.HeldByHolder), when there are any among gpus.
func holderHeldReason(node string, gpus []GPU) (Reason, bool) {
	var held []GPU
	for _, g := range gpus {
		if g.HeldByHolder {
			held = append(held, g)
		}
	}
	if len(held) == 0 {
		return Reason{}, false
	}
	params := cardListParams(held)
	params["node"] = node
	return Reason{Code: ReasonGPUsHeld, Params: params}, true
}

// usableGPUs returns the GPUs that can host the request at the given per-GPU
// need. A need of zero asks for structural eligibility only, which is what the
// planner starts from before a placement contract has had its say.
func usableGPUs(gpus []GPU, req Request, need int64) []GPU {
	var out []GPU
	for _, g := range gpus {
		if g.UsableFor(req, need) {
			out = append(out, g)
		}
	}
	return out
}

// UnsupportedFeature is the shared structured refusal for a target capability.
func UnsupportedFeature(vendor string, feature accelerator.Feature) Reason {
	code := FeatureReason(feature)
	if code == "" {
		code = ReasonAcceleratorFeatureUnsupported
	}
	return Reason{Code: code, Params: map[string]any{"vendor": accelerator.VendorBrand(vendor), "feature": string(feature)}}
}
