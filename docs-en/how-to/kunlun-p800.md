# Kunlun P800 Deployment

## Current Capabilities

P800 PCIe / KL3 uses vendor `kunlunxin` and framework `xre`. Validated runtimes are Docker and nerdctl on Linux amd64; runveil is not enabled. This combination supports whole-card TP (Tensor Parallelism), PP (Pipeline Parallelism) and engine DP (Data Parallelism). The image and model must support the chosen combination; cross-node deployments also require the communication prerequisites below. PD, partitions, sleep and CPU weight offload (`cpu_offload_gb`) remain unavailable. Platform replicas, engine DP and cross-node TP are distinct topologies.

Reuse the host’s existing Docker daemon. Independent sockets/data roots do not isolate host networking. Do not launch another dockerd with `--bridge=none` in the same network namespace: it can remove the existing `docker0`. Image and inference testing does not require restarting Docker; offline probes use container-level `--network none`.

Native discovery uses `xpu-smi -q -x`. It repairs only the observed closing-tag typo within process_info; other malformed XML fails. Unknown ECC produces a telemetry warning without rejecting scheduling. Known uncorrectable ECC errors make that card unschedulable; peers remain reported. PCI inventory supplies cards omitted by the CLI. Inventory reads may use the command cache, but device injection freshly verifies UUID, PCI BDF, minor and sysfs character devices. The common compute-process inventory continuously reports occupancy.

Launch admission fails closed for unknown handwritten commands: when it cannot determine whether a command requests a restricted feature, evaluation/creation returns `LAUNCH_FEATURES_UNKNOWN` and the scheduler refuses with `launch_features_unknown`; an unknown command is not treated as requesting none of those features. Kunlun requires an explicit nonempty GPU selection rather than implicitly exposing every XPU. Device injection is authoritative for the current selection: managed XPU/XDR device mappings and conflicting runtime options from templates or user parameters are removed before the selected devices are injected, while unmanaged mappings such as `/dev/infiniband` are preserved.

GPUWorks single-node device injection verifies and exposes only the selected XPUs and control device. It does not require XDR, RDMA devices, IPC_LOCK or relaxed memlock. The image and local multi-card communication combination still require validation; this does not promise arbitrary image compatibility. Single-node multi-GPU BKCL collectives cannot use `lo`: launch assembly uses the real non-loopback interface reported on the node's management network, and the agent derives `BKCL_SOCKET_IFNAME`. A multi-GPU launch without a usable interface fails before container creation; single-GPU launches are unaffected.

## Images and Model Profiles

The **Images → System** catalog provides **vLLM · XRE**, with XRE `5.0.21.46`, vLLM `0.25.1`, and Linux amd64. Its immutable reference is `gpuworks/gpuworks-runner:xre5.0.21.46-vllm0.25.1-r1`; the catalog lists public copies, so these profiles do not require private-registry credentials. Complete the [image release requirements](../../build/runner-images/xre/README.md) before publishing this tier.

The built-in catalog includes P800 profiles for Qwen3-0.6B and Qwen3.8-27B. Search for the model and select Qwen to see **Kunlun P800 single GPU · BF16 weights / FP16 compute**. These profiles retain original BF16 weights and load them for FP16 computation. This is not weight quantization and does not claim that every operator supports BF16. Validate the model/image combination before changing precision. The 27B profile is marked **Text** and uses `--language-model-only`; it does not claim a verified vision path.

The single-card profiles use one 96 GiB `P800 PCIe`. For multi-card deployments, follow the node count, card count and transport requirements of the selected profile. P800 OAM is unverified; changing the card name or widening the predicate does not establish compatibility.

For a first deployment, choose the single-card General profile. Leave context length, maximum active sequences and batched tokens unset, or override each independently. The public r1 image uses vLLM’s automatic context sizing based on model limits and available device memory.

The P800 Qwen3-0.6B and Qwen3.8-27B profiles enable prefix caching by default. Leave the batch token budget unset for the general 27B profile. On public XRE r1 a manual budget must fit at least one 784-token Mamba alignment block.

Qwen3-0.6B requests automatic context sizing and lets the engine set the sequence and batch token limits. It enables prefix caching and uses the V1 model runner with `PIECEWISE` graph replay (single-GPU capture sizes `[1,2,4]`). On the tested PCIe node, the public r1 image with the V2 runner and `FULL_DECODE_ONLY` failed in the Kunlun attention operator during warmup.

Updating the catalog does not change existing deployments automatically. To revert to eager mode, restore the complete previous eager configuration and evaluate it again. Setting `enforce_eager` to On alone does not establish validation of its combination with the Graph configuration below.

For new deployments, the Qwen3.8-27B r1 profile defaults to `enforce_eager` Off and uses the PIECEWISE configuration below, including 18 `splitting_ops`. This default targets one 96 GiB P800 PCIe, with single-stream decode capture size `[1]`. The compilation backend named `eager` does not mean that `enforce_eager` is On.

```json
{
  "mode": 3,
  "cudagraph_mode": "PIECEWISE",
  "backend": "eager",
  "cudagraph_capture_sizes": [
    1
  ],
  "pass_config": {
    "fuse_norm_quant": false,
    "fuse_act_quant": false
  },
  "splitting_ops": [
    "vllm::unified_attention_with_output",
    "vllm::unified_mla_attention_with_output",
    "vllm::mamba_mixer2",
    "vllm::mamba_mixer",
    "vllm::short_conv",
    "vllm::linear_attention",
    "vllm::plamo2_mamba_mixer",
    "vllm::qwen_gdn_attention_core",
    "vllm::gdn_attention_core_xpu",
    "vllm::olmo_hybrid_gdn_full_forward",
    "vllm::kda_attention",
    "vllm::sparse_attn_indexer",
    "vllm::rocm_aiter_sparse_attn_indexer",
    "vllm::deepseek_v4_attention",
    "vllm::hpc_rope_norm_forward",
    "vllm::unified_kv_cache_update",
    "vllm::unified_mla_kv_cache_update",
    "vllm::gdn_attention_core"
  ]
}
```

Register the model directory containing `config.json` and weight shards, using the profile's repository identity: `Qwen/Qwen3-0.6B` or `Qwen/Qwen3.8-27B`. Registration does not extract archives or copy weights. In Deploy, select that model and Kunlunxin, confirm the profile, image and precision, then evaluate and create. The catalog does not bundle image layers or weights; offline nodes must prepare both.

For Qwen3-0.6B with the private image, use the [importable package](../../build/inference-templates/kunlun-p800/README.md) through **Inference Templates → Import Templates**. Do not upload a Docker image archive there. The package adds a user profile pinned to a private image digest; it neither replaces built-in profiles nor registers an image series. To register another validated image, use **Images → Custom → Add Custom Image** and select vLLM, XRE, its actual framework version, and amd64. System and custom catalogs have separate tabs.

1. Prepare the same verified image on both nodes. Record immutable digests, engine version and the actual Python/entrypoint paths. CUDA-compatible fields do not establish native runtime support.
2. Register local weights with their full repository identity, such as `deepseek-ai/DeepSeek-R1-Distill-Qwen-7B`. A short directory name is not a repository identity. Existing files can be registered correctly without copying or downloading them.
3. A spec’s `weights.sources[].repo_id` must match the model’s `source_id`; set `gpus.vendor` to `kunlunxin` and match the `P800 PCIe` card name. Missing specs or mismatched identities leave the Web form without a compatible profile.
4. Use the image's verified direct entrypoint `/opt/vllm025-venv/bin/vllm serve` with explicit dtype, context and memory settings. The agent injects container-logical `XPU_VISIBLE_DEVICES`, and the template's `CUDA_VISIBLE_DEVICES=${LOCAL_VISIBLE_DEVICES}` also uses container-logical indexes. Do not mistake host indexes for container-logical indexes.
5. A single-card spec may fix TP=1. A cross-node placement resolver checks local card count but leaves global TP to the deployment: two nodes with two cards each use TP=4, PP=1, nnodes=2, not TP=2 from the resolver.

## Single-Node PP and DP

PP partitions one model by layer, passing intermediate activations between stages. DP starts multiple model replicas and distributes requests; each replica still shards its weights by TP × PP. vLLM requires TP × PP × DP GPUs in total. Increasing DP does not reduce per-replica weight memory. Platform replica count controls independent deployment units, not engine DP.

In Web, first select two free whole GPUs. PP2 uses TP=1, PP=2 and DP=1. DP2 uses TP=1, PP=1 and DP=2 (the data-parallel size in advanced parameters). Confirm evaluation allocates two GPUs and the command preview carries those degrees before creating. Neither single-node mode requires XDR. Multi-node mode retains XDR and compute-network checks even with DP.

The DP image must handle rank-sharded device mappings correctly: when `assigned_physical_gpu_ids` is set, it must not apply the DP offset to the local index again. Otherwise the second rank looks up index 1 in a one-device mapping and fails. Use an exact image containing this fix; enabling the platform capability does not repair the image. Single-node entrypoints must not inherit the build host's interface name. The agent validates and injects the BKCL interface uniformly; the template no longer sets BKCL communication parameters.

## Two-Node Communication Prerequisites

- Both nodes need working XDR compatible with their kernels, and this is a hard prerequisite for multi-node: `/dev/xdrdrv` must be a real character device, and a rank whose host lacks it fails during device injection with `accelerator runtime unavailable: Kunlun multi-node runtime requires XDR`, taking the whole multi-node unit with it. Such a node still comes online, is probed and is scheduled, and single-node work on it is unaffected, so an unmet prerequisite shows up only in multi-node. Confirm `modinfo xdr` answers and `/dev/xdrdrv` exists on every node before looking elsewhere. The agent only checks and exposes devices; it does not install, compile or load drivers, or alter KASLR/boot entries.
- Configure a reachable compute network and verify the inventory’s mapping among RDMA ports, interfaces and IPs. Inventory neither changes networking nor establishes measured bandwidth.
- The common network layer supplies `/dev/infiniband`, unlimited memlock, `IPC_LOCK` and `GLOO_SOCKET_IFNAME` for a host RDMA compute network. The Kunlun prober injects the selected XPUs, control device and XDR, derives the BKCL XDR/verbs switches and `BKCL_SOCKET_IFNAME`, and does not enumerate all HCAs or duplicate network arguments. The deployment environment must also provide `BKCL_RDMA_NICS`, the selected cards' RDMA netdev list. XDR must be a real character device. Multi-node launches explicitly refuse missing resolved resources or netdevs and finite memlock limits.
- `IPC_LOCK` and memlock relaxation serve communication-memory registration. Templates and host mounts use the common administrator trust model; do not add other GPUs or device directories.

Images must supply the corresponding RDMA userspace libraries and verified communication parameters. The platform does not introduce global defaults that bypass driver checks or modify kernel boot arguments. Check the supplier’s supported kernel, driver and image combinations before use.

The public XRE r1 single-node Qwen3.8-27B TP8 profile and two-node General TP/PP profile live in the opt-in test catalog package `build/inference-templates/kunlun-p800-qwen-parallel/` while hardware generation is pending (they are not shipped in the built-in catalog). After importing the package, the single-node TP8 profile accepts one host with eight explicitly selected 96 GiB P800 PCIe cards (TP8, PP1, engine DP1; verify eight-rank all-reduce first), and the two-node General profile accepts TP2 or PP2 with one GPU per node, or TP4 or TP2×PP2 with two per node. Creation and rank command checks cover these configurations, and context, active sequences, and batched tokens may be left unset. Evaluation displays each rank’s allocated physical GPUs, compute interface, RDMA rails and global degrees. It identifies the node when host RDMA or a usable port is missing, or a current agent reports XDR unavailable. Older agents still check XDR at launch.

The 27B two-node site-image TP8 (four GPUs per node) and TP2 (one per node) profiles use automatic context sizing and leave the active sequence and batch token limits to vLLM. Each setting can be overridden in Web. Verify the four-card group on each host with the target image and network. Select the same validated indexes on both nodes.

## Validation and Boundaries

The built-in single-GPU configuration does not establish validation of multi-GPU or cross-node model and communication combinations. PP and engine DP are enabled capabilities, but the selected topology still requires validation. PD, sleep/wake and runveil are currently outside this image's supported scope.

For real-hardware acceptance, verify each node on one card first, then collective communication and two-node deployment. In Web, choose the correct profile, two nodes and TP=4/PP=1; check each rank’s command and model/image acquisition source, then health, ordinary HTTP, SSE DONE and visible response text. A handshake or HTTP 200 alone does not prove a valid text response.

See the [vendor support matrix](../reference/support-matrix.md) for related boundaries.

The hardware catalog displays `Kunlunxin P800 PCIe` and stores vendor `kunlunxin`; `NormalizeGPUName` removes the brand before spec matching, so the reviewed `^P800 PCIe$` predicate still matches. Hardware identity feeds capability selection as runtime and model combinations are validated. Partition availability comes from the dynamic partition capability check; there is no static Partition feature axis. The engine Profile still defines engine PD modes. Vendor restrictions are defined only in the accelerator capability table; `ProfileForTarget` derives the modes available on that target from it.

Both Hugging Face and ModelScope sources pin original, unquantized weights to a revision. The built-in Qwen3.8-27B model declares `input_modalities: [text, image]`. The Playground image upload button therefore stays enabled even when you select a P800 deployment launched with `--language-model-only`. This deployment accepts only text, so send your message without attaching images.

<!-- translation-source-sha256: 7086d2fdebb1ac9fdf605e47cfe21bfc1899c159a23d00276789151f152be7ba # Kunlun P800 Deployment -->

<!-- translation-source-sha256: 7c94217e7c58d84cddbba35cd1d81faa3b0d15f6a20b5e528329a94d0b48f731 ## Current Capabilities -->

<!-- translation-source-sha256: 15a0e2d455a6bb730bd92d9598326582de7ccc3123a48a0cef096bff015e6df3 ## Images and Model Profiles -->

<!-- translation-source-sha256: a241e31c521891471db7a989f7852f23a75fe0b0da56263727aa66459467d28c ## Single-Node PP and DP -->

<!-- translation-source-sha256: 1de821ad627024c804b345d0e13fa841a009b4e49eb6388f577dc4a3f39283b5 ## Two-Node Communication Prerequisites -->

<!-- translation-source-sha256: b000f4fa3987250dee88ca82522d16e7bbe73e1888d2c687c8f67e252c150ac3 ## Validation and Boundaries -->
