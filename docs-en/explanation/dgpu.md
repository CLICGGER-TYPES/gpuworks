# What dGPU Is and Is Not

dGPU (dynamic GPU) injects GPU memory budgets and the required runtime libraries into containers, constraining multiple instances on the same physical GPU to their respective memory limits.
It does not virtualize the GPU into two PCIe devices with independent failure domains, fixed bandwidth, and fixed compute capacity.

```mermaid
flowchart TB
  gpu["Physical Accelerator (GPU / NPU / PPU / DCU)"] --> shim
  subgraph shim["Vendor Slicing Layer"]
    direction LR
    nv["NVIDIA<br/>HAMi-core (libvgpu.so)"]
    asc["Ascend<br/>vcann-rt (libvruntime.so)"]
    ppu["PPU / AMD<br/>slicing-shim + /dev/shm ledger"]
    hyg["Hygon<br/>Native driver vdev"]
  end
  shim --> c1["Instance Container A<br/>Sees only its memory quota"]
  shim --> c2["Instance Container B<br/>Sees only its memory quota"]
```

Implementations and upstreams per backend: NVIDIA uses [HAMi-core](https://github.com/Project-HAMi/HAMi-core) (`libvgpu.so`); Ascend uses vcann-rt from openEuler [ubs-virt](https://atomgit.com/openeuler/ubs-virt) (`libvruntime.so`), a software-level logical quota rather than the driver-level vNPU partitioning of Ascend `npu-smi`; PPU and AMD use ppu-slicing-shim (hooking the PPU HGGC runtime and HGML) and rocm-slicing-shim (`libvrocm.so`); Hygon uses native driver vdevs. Pinned upstream revisions and this repository's patches are listed in `build/runtime-assets/manifest.json`; for the HAMi libvgpu binaries, see `build/runtime-assets/libvgpu/README.md`.

- NVIDIA uses HAMi-core: libvgpu.so and CUDA environment variables. The quota is a hard GPU memory limit. HAMi enforces its compute cap by throttling kernel launches,
  which caps ordinary kernels, but does not constrain the CUDA graphs and cuBLAS used by vLLM by default. With multiple inference instances sharing one GPU, it cannot allocate compute proportionally,
  so the platform does not expose a compute cap.
- Under long-context, high-concurrency workloads, PPU ppu-slicing-shim can turn a 20/80 configuration into busy-time throughput weights close to the target. It borrows spare capacity when the other instance
  is idle, so this is not fixed SM partitioning. Docker and Kubernetes are supported; the cross-process ledger always lives in the host's /dev/shm, at
  an unchanging path — other runtimes rely on `--ipc=host` to give the container the host's /dev/shm directly, while on Kubernetes the agent's own
  /dev/shm is its pod's private tmpfs, so the agent pre-creates that file through the host root and hostPath-mounts that same host path into the
  instance pod.
- Ascend vcann-rt/device-share depends on the combination of host permissions and runtime. The current Gitee cloud environment proves only node
  probes or full GPU chat; a cloud-side rejection cannot be reported as a dGPU pass.
- Hygon Z100 / K100_AI / BW uses native vdevs (experimental), with one GPU per instance. The memory quota also determines the CU allocation; compute cannot be adjusted independently, and inference throughput is not guaranteed to scale with the memory quota. Docker or runveil/udocker on x86_64 is supported, with the native helper, host libraries, and a passing per-GPU behavioral probe. Devices reporting only K100, or other unsupported models, remain full-GPU only.
- AMD uses rocm-slicing-shim (libvrocm.so) (experimental, user space, interposed at the HIP runtime layer). The quota is a hard GPU memory limit. ROCm enforces its compute quota in hardware
  through `HSA_CU_MASK`, below anything a preloaded library can see or verify, so the platform does not expose a compute cap for AMD either — the same
  outcome as NVIDIA's "cannot be enforced proportionally," reached by a different mechanism. Docker, nerdctl, Kubernetes, or runveil on x86_64 is supported.
  dGPU has been tested on MI300X (gfx942) under Docker and runveil; other models and combinations remain unverified. The ledger reaches the instance
  pod the same way as PPU's: always a host /dev/shm path, pre-created through the host root and hostPath-mounted only on Kubernetes.

> [!WARNING] Never silently falls back to whole-GPU deployment
> The server derives partition capability status/reason from hardware facts, assets, and behavioral probes; the agent does not declare ready on its own. When capability requirements are not met, full-GPU deployment remains available, but a request with a dGPU memory limit fails explicitly (for example, `partition_unavailable`) rather than silently dropping the quota. NVIDIA and AMD are exempt from behavioral probes but must still meet asset, architecture, and runtime requirements; Ascend, PPU, and Hygon must pass a per-GPU behavioral probe. For platform and environment boundaries, see the [Support Matrix](../reference/support-matrix.md).

> [!NOTE] Known image restriction: `cann9.2-910b-vllm0.32.0rc1-r1`
> The image catalog marks this image as unsupported for dGPU memory quotas (with older agents and slicing libraries on Ascend 910B4, the per-card probe passed while the inference worker still budgeted against full device memory and exceeded an 8 GiB limit). Running instances continue to serve after a catalog update, while restarts, failovers, scale-outs, or edits that create new instances return `DGPU_QUOTA_IMAGE_UNSUPPORTED`. Choose another image or disable the quota to create new instances (the image remains supported for full-device deployments).

On a PPU, `GPU 0` in the container log refers to the first device visible inside that container. When troubleshooting memory errors, check the device UUID against the host PPU index assigned to the instance. The numeric suffix of the device file can also differ from the host index.

With HGGC 13, check both the probe result and the total in the vLLM startup log entry `Free memory on device`. For example, a worker assigned an 8 GiB slice of a 96 GiB card should see 8 GiB in total. If it still sees the entire card, upgrade the compute node agent and recreate the instance so that new processes load the updated slicing library.

## Quota Changes: Immediate on the Platform, Engine-Dependent in Use

HAMi reads the current limit from the instance's shared area on every allocation and every query for total GPU memory. Platform quota changes therefore take effect immediately: the instance's desired state and scheduling accounting
use the new limit, and the agent writes it to the shared area ([Adjust dGPU Quotas](../how-to/dgpu.md#调整-dgpu-配额)).

Whether the engine can use it depends on the engine:
vLLM and SGLang size the KV cache once at startup based on the limit they see, so you must restart the instance to use an increase. Engines that allocate on demand can use it immediately. Lowering the limit below memory already occupied by the engine
would cause its next allocation to fail and the engine to exit, so such instances retain their original limit until they restart with the new one.

Ascend vcann-rt, PPU ppu-slicing-shim, and AMD rocm-slicing-shim read the limit only when the container
starts, so their instances also require a restart. Hygon Z100 / K100_AI / BW also requires an instance restart, releasing the old vdev before creating one with the new memory quota and CU count.

## How Scheduling Accounts for a dGPU Instance

A dGPU instance is charged against the physical GPU as "GPU memory limit + the portion the backend allows outside the limit." Scheduling admission and
allocated GPU memory on the GPU page use the same number. NVIDIA HAMi-core changes the total GPU memory visible to the engine to the limit, so the engine's own
reservations (CUDA graphs, activations, and so on) all come from within that limit. Only the CUDA context, which HAMi cannot see, remains outside it: measurements show about
400 MiB per process, accounted as 512 MiB. Backends whose overhead outside the quota has not yet been measured (Ascend, PPU, Hygon, and AMD) still use the engine reservation for full GPU deployments, preferring
a slightly larger deduction over overselling a GPU.

If the request does not specify a backend, the selected node uses its own ready backend (preferring its vendor's backend when both that and the NVIDIA backend are available).
If one is specified, only that backend can be used. Automatic placement does not know the selected node in advance, so it never specifies a backend.
With automatic placement, the deployment form determines whether dGPU can be enabled from the backends available on candidate nodes, not from the node chosen by the scheduler:
when every GPU already has an instance, full GPU deployment cannot find a node, which is exactly when partitioning is needed most.

<!-- translation-source-sha256: 2788d4797768dde81254867674e6d298ec198709d8c2992ce158dd9a9e0051b9 # What dGPU Is and Is Not -->

<!-- translation-source-sha256: 543be05d41f0c90eb1a9a4a2f57ddeac69a700a145fdaccd7a69bb56a34eac9d ## Quota Changes: Immediate on the Platform, Engine-Dependent in Use -->

<!-- translation-source-sha256: fa2d2249f99fe8dd74fc8b773f0e8ae1e2a6d4019745919d6c24d8899aa67b26 ## How Scheduling Accounts for a dGPU Instance -->

<!-- translation-localized-code-block: 4470fd7aaa466ab623fc952d847d7a80670e076697c2e5a06a0f4606e6c8e252 4ffa6b24627c138d444a13bae4b8d9ec7607f993fd206aae150fa98c5b9de5d3 -->
