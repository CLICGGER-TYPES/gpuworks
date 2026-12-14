package accelerator

// mthreadsVendor is Moore Threads. Its cards are reached through two
// unrelated device nodes, which is what sets it apart from the other
// vendors: the MUSA compute runtime opens only the DRM render nodes
// (/dev/dri/renderD*), and the management library behind mthreads-gmi opens
// only the misc nodes (/dev/mtgpu.N). Measured 2026-12-02 on an eight-card
// MTT S4000 host: with /dev replaced by a tree holding two render nodes and
// no /dev/mtgpu.*, torch_musa allocated on both cards while mthreads-gmi
// failed with "failed to load driver"; neither tool honours any
// *_VISIBLE_DEVICES variable when choosing which nodes to open.
//
// PCI identity measured the same day on that host: MTT S4000 1ed5:0323
// class 0x0300 bound to mtgpu, eight cards. A second host carried
// 1ed5:0327, also class 0x0300 on mtgpu; upstream pci.ids names 0323, 0327
// and 0328 all "MTT S4000", so there is no pciModels entry to add.
//
// Its cards are given out whole (no dGPU backend). Features declared below
// were verified end-to-end through gpuworks server + agent on MTT S4000
// (mp_22, driver 5.2.0-server, S4000 vLLM 0.28.1 runner image): engine
// sleep/wake with MUSA Graph (reused MemPool), pipeline parallelism (Gloo
// CPU broadcast), and MooncakeConnector PD disaggregation (1P+1D).
// Multi-node is withheld until verified across two L3-reachable S4000 hosts.
var mthreadsVendor = vendorSpec{
	id:         VendorMooreThreads,
	brand:      "Moore Threads",
	frameworks: []string{"musa"},
	// "mtt s" rather than "mtt": every board is an MTT S-series part
	// (S3000, S4000, S5000), and a bare "mtt" is a substring of too much
	// else.
	// "moore" covers every spelling of the company (Moore Threads,
	// moore-threads, moorethreads).
	named:      contains("mthreads", "moore", "musa", "mtt s"),
	precedence: 90,
	domestic:   true,

	tool:          "mthreads-gmi -q --json",
	detectCommand: "mthreads-gmi",
	pciID:         MooreThreadsPCIVendorID,
	pci:           &pciVendor{classes: []uint32{pciClassVGA}, drivers: []string{MooreThreadsDriver}},
	arch:          mthreadsArch,

	runtimes:        []string{RuntimeDocker, RuntimeNerdctl, RuntimeUdocker},
	hostOS:          "linux",
	hostArch:        "amd64",
	explicitDevices: true,
	supports: []Feature{
		FeatureEngineSleep,
		FeaturePD,
		FeaturePipelineParallel,
	},
	ownCatalogImage: true,

	cardChecks: true,
	// The per-card runtime check runs on the host: a MUSA host carries the
	// driver's user space itself, so the check asks the driver for one card
	// instead of borrowing a runner image the way Ascend and PPU must
	// (internal/agent/gpu/mthreads_smoke.go). It is worth its own check
	// because mthreads-gmi reads the management node, which is a different
	// device node from the one the compute runtime opens.
	checks: []string{CheckRuntime},
}

// MooreThreadsPCIVendorID is Moore Threads on a PCI bus.
const MooreThreadsPCIVendorID = 0x1ed5

// MooreThreadsDriver is the kernel driver its cards bind to.
const MooreThreadsDriver = "mtgpu"

// MooreThreadsVendorHex is the vendor id as sysfs writes it.
const MooreThreadsVendorHex = "0x1ed5"
