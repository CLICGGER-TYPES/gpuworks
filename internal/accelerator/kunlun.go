package accelerator

// KunlunSDKBinDir is the XRE SDK's CLI directory on the host.
const KunlunSDKBinDir = "/usr/local/xpu/bin"

// KunlunXDRDevice is the host character device BKCL needs across nodes.
const KunlunXDRDevice = "/dev/xdrdrv"

// KunlunRDMANICsEnv names the per-rank netdev list used by BKCL across hosts.
const KunlunRDMANICsEnv = "BKCL_RDMA_NICS"

const kunlunControlDevice = "/dev/xpuctrl"

// KunlunPrecheckCommand lists cards on an SSH target before agent installation.
// Intel also ships xpu-smi. Check for the driver and prefer the SDK's binary
// when both vendors' tools are installed.
const KunlunPrecheckCommand = `test -c ` + kunlunControlDevice + ` && {
  smi=` + KunlunSDKBinDir + `/xpu-smi
  if [ ! -x "$smi" ]; then smi=xpu-smi; fi
  cards="$("$smi" -L 2>/dev/null)" &&
  printf '%s\n' "$cards" | grep -E '^[[:space:]]*XPU[[:space:]]+[0-9]+:[[:space:]]+[^[:space:]]'
}`

// kunlunVendor is Kunlunxin. PCI identity measured 2026-10-28: P800
// 2057:3686 class 0x0780 bound to kunlun, eight cards on each of two hosts
// (the node11 and node12 captures in internal/agent/gpu/testdata).
var kunlunVendor = vendorSpec{
	id:            VendorKunlunxin,
	brand:         "Kunlunxin",
	frameworks:    []string{"xre"},
	named:         either(contains("kunlunxin", "kunlun"), exactly("xre")),
	precedence:    10,
	namePrefixes:  []string{"kunlunxin"},
	domestic:      true,
	modelNameHint: matchesPattern(`(?i)(?:^|[^a-z0-9])(?:p800)(?:[^a-z0-9]|$)`),

	// xpu-smi is not a detectCommand: Intel uses that name too.
	tool:           "xpu-smi -q -x",
	controlDevices: []string{kunlunControlDevice},
	pciID:          0x2057,
	pci:            &pciVendor{classes: []uint32{pciClassOtherCommunication}, drivers: []string{"kunlun"}},
	arch:           kunlunArch,

	runtimes:        []string{RuntimeDocker, RuntimeNerdctl, RuntimeKube},
	hostOS:          "linux",
	hostArch:        "amd64",
	explicitDevices: true,
	// Engine sleep, PD and CPU weight offload are not offered on the P800.
	supports:            []Feature{FeatureMultiNode, FeatureKVDiskTier, FeaturePipelineParallel, FeatureDataParallel, FeatureExternalKVCache},
	collectiveInterface: true,
	crossHost:           &CrossHostTransport{Device: KunlunXDRDevice, NICsEnv: KunlunRDMANICsEnv, NeedsHostRDMA: true},
	ownCatalogImage:     true,

	cardChecks:  true,
	healthGuide: kunlunHealthGuide,
}
