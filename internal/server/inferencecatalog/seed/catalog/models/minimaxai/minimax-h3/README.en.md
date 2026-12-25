# MiniMax H3

MiniMax H3 generates audio and video. GPUWorks can submit an asynchronous video job from the Playground, poll its status, and download the completed result.

## Ascend profile

The current Ascend profile was verified on four 910B4 GPUs with 32 GiB each. The template selects the repository's `FL2VA` directory while preserving its repository-relative layout, then launches SGLang Diffusion with TP4 and SP1. Users do not need to enter these details manually.

Start with a 512-pixel short edge. A verified 896×512 video of about four seconds completed with approximately 29,424 MiB peak memory per GPU.

The current profile does not support 910C/A3. Upstream MiniMax H3's SGLang diffusion full-loop denoise still requires CUDA, and changing the attention backend only moves the failure into CUDA JIT; changing the context to NPU does not remove that dependency. A 910C profile should be added only after upstream provides a working NPU denoise path and it has been verified on real hardware.

## NVIDIA profiles

The NVIDIA profiles follow vLLM-Omni's own MiniMax H3 recipes. Each profile pins its GPU count:

| Profile | GPUs | Cards | Topology | Steps | Image |
|---|---:|---|---|---:|---|
| General | 1 | Ampere and newer | Layerwise offload of the DiT and text encoder (capacity path, slow) | 50 | GPUWorks vLLM-Omni 0.30 runner |
| Blackwell | 4 | Blackwell | Ulysses 4, no offload | 50 | Same |
| RTX 4090 | 2 | RTX 4090 | TP2 with distributed layerwise offload, 12 resident DiT blocks | 50 | Same |
| RTX 5090 | 2 | RTX 5090 | TP2 with distributed layerwise offload, 20 resident DiT blocks | 50 | Same |
| RTX PRO 5000 | 4 | RTX PRO 5000 | TP2 × Ulysses 2, no offload | 50 | Same |
| Turbo 4-step · 2 GPUs | 2 | Ampere and newer, at least 24 GB each (3090, 4090, 5090, A100, L40S, …) | TP2 with distributed layerwise offload: 20 resident DiT blocks on cards of 32 GB and more, 12 on 24 GB cards; LightX2V Turbo LoRA | 4 | `vllm/vllm-omni:minimax-h3-image` |
| Turbo 4-step · 1 GPU | 1 | Ampere and newer, at least 32 GB (5090, A100, L40S, RTX 6000 Ada, …) | Single-GPU distributed layerwise offload, 12 resident DiT blocks, Turbo LoRA | 4 | Same |
| FastH3 Omni NVFP4 · 1 GPU | 1 | Blackwell, at least 32 GB (5090, RTX PRO 6000, B200, DGX Spark, …) | FastVideo's NVFP4 distilled checkpoint, layerwise offload of the DiT and text encoder | 8 | Same |

### Choosing a profile

Each number is the end-to-end time of one request producing H.264 with an audio track:

| Profile | Measured on | 1344×768 · 5 s | 832×480 · 15 s | 1344×768 · 15 s |
|---|---|---:|---:|---:|
| RTX 5090 · 2 GPUs (50 steps) | 2 × RTX 5090 | About 13 minutes (about 15 s per step) | — | Over 30 minutes |
| Turbo 4-step · 2 GPUs | 2 × RTX 5090 | 68 s | — | 274 s |
| Turbo 4-step · 2 GPUs | 2 × RTX 3090 | 184 s | 225 s | Out of memory on 24 GB (768p · 10 s works, 507 s) |
| Turbo 4-step · 1 GPU | 1 × RTX 5090 | 113 s | 108 s | Out of memory on 32 GB |
| FastH3 Omni NVFP4 · 1 GPU | 1 × RTX 5090 | 52 s | 68 s | Out of memory on 32 GB |

- **The cost is the step count.** The 50-step 2-GPU profile takes about 15 s per step, and it still takes 15 s per step with the DiT quantized to FP8 and fully resident: attention compute is the bottleneck, and the layerwise-offload transfers already overlap it. Distilling to 4 or 8 steps is an order-of-magnitude speedup; the output is not identical to 50 steps. Spreading one instance over more consumer GPUs is not faster: TP4 on four GPUs is slower than two.
- **Host memory, not GPU count, limits how many instances a machine runs.** The 2-GPU Turbo profile pins about 190 GiB of host memory, the 1-GPU Turbo profile about 150 GiB, and FastH3 NVFP4 about 65 GiB. On an 8-GPU machine with 512 GiB, starting a second 2-GPU offload instance exhausted memory while it loaded and killed the first one. Run one 2-GPU offload instance on such a machine; on Blackwell cards, give the remaining GPUs to FastH3 NVFP4 single-GPU instances (four of them serving at once took 54–74 s per request).
- **The Turbo profiles** load the FL2VA 4-step v1.3 LoRA from [LightX2V MiniMax-H3 Turbo](https://huggingface.co/lightx2v/Minimax-h3-Turbo). Requests that omit the step count get 4 steps at guidance 1. They accept text alone or a first-frame reference image, and are trained at 768p: the template offers 1344×768, 832×480 and their portrait sizes, and the output follows `size`. Durations must be 4–15 s. The engine requires `aspect_ratio` on a text-only request; the Playground sends the template default `16:9`, and API callers must send it themselves.
- **FastH3 Omni NVFP4** is the Ref2VA checkpoint [FastVideo](https://huggingface.co/FastVideo/FastH3-Omni-NVFP4-QAD) produced with quantization-aware distillation. It runs a fixed 8 steps and **requires a reference image** (no text-only generation), and its NVFP4 kernels exist only on Blackwell. The template also downloads MiniMax-H3's `Ref2VA/video_vae` and `Ref2VA/audio_vae` and the 8-layer NVFP4 video decoder, and builds an offline Hugging Face cache entry in the container before the engine starts.
- The Turbo and FastH3 profiles use `vllm/vllm-omni:minimax-h3-image` (vLLM 0.33.0 with vLLM-Omni), which upstream released with MiniMax-H3-Image. Neither the GPUWorks 0.30 runner nor upstream v0.32.0 accepts the FastH3 Omni checkpoint.
- The offload profiles keep most weights in pinned host memory, and the template lifts the `memlock` limit for them. Container nodes without Docker (udocker/runveil) do not apply that setting and use the host process's existing limit; they also pass large results between processes slowly, so long videos can time out.

## Moore Threads MTT S4000 profiles

| Profile | GPUs | Topology | Steps | Image |
| --- | ---: | --- | ---: | --- |
| `bf16-vllm-mthreads-s4000-4x` | 4 | TP4 + module CPU offload + `TORCH_SDPA` | 50 | `musa5.1.0-s4000-vllm-omni0.30.0-r2` |
| `bf16-vllm-mthreads-s4000-fasth3-8x` | 8 | TP2 × Ulysses 4 × Ring 1, 50-layer DiT resident + pinned TE/VAE staging + `FLASH_ATTN` | 4 | `musa5.2.0-s4000-vllm-omni0.31.0-r1` |

- **`bf16-vllm-mthreads-s4000-4x`**: verified on 4 × MTT S4000 48 GiB (MUSA 5.1.0, host driver `5.2.0-server`). Downloads only `FL2VA` (144.05 GB). Measured (2026-12-09): cold start 252 s; `640×360`, `16:9`, 4 s, 24 fps H.264 + 32 kHz stereo AAC (107 frames, 1.9 MB) completed in **344 s** (50 DiT steps at 3.32 s/step, 10 s VideoVAE, 0.66 s CPU AudioVAE) with **25,105 MiB** peak VRAM per GPU.
- **`bf16-vllm-mthreads-s4000-fasth3-8x`**: verified on 8 × MTT S4000 48 GiB (4+4 PCIe switch topology, MUSA 5.2.0, host driver `5.2.0-server`). Mounts `MiniMax-H3/FL2VA` and `FastVideo/FastVideo-FastH3-4-step-Preview-v1-LoRA` (`dense-datafree`), runs offline LoRA fusion once into the managed `/var/cache/fasth3` directory, and reuses the fused shards on restart. The image ships 50-layer resident DiT with 4 GiB pinned slab staging, the 3.88× MUSA `flash_attn_varlen_func` fix, zero-spin P2P IPC DMA `TP=2` AllReduce (`39 GB/s`), single-pass `mp_22` `fused_qk_norm_rope`, and three-tier lossless VideoVAE acceleration (FP16+Triton, 8-GPU Ring P2P AllGather, and 2-chunk joint tiling `B=7`).
  - Measured (2026-12-23, `1344×768`, 8 s, 24 fps, 4 dense BF16 steps): warm end-to-end **74.57 s** (**1.56× / -35.8%** vs the 116.19 s stock baseline on the same host; `encode_prompt` 0.67 s, 4-step DiT 63.18 s at `15.57 s/step`, `video_vae` 7.58 s, `audio_vae` 0.43 s, mux 1.15 s), peak VRAM **43.28 GiB / 47.90 GiB**; cold and warm MP4 outputs are byte-identical (SHA-256 matched).
- Output frame rate is fixed at `24 fps`, duration must be `4–15 s`, and text-only requests require `aspect_ratio` (the Playground sends `16:9` by default).

## T-Head PPU-ZW810E profiles

With 96 GiB HBM3 per card (384 GiB on 4 cards, 768 GiB on 8 cards), PPU-ZW810E keeps the entire MiniMax-H3 FL2VA pipeline (33B DiT + Qwen3-VL-32B text encoder + Video/Audio VAEs) resident in HBM with zero CPU offload. All three profiles run SGLang 1.0.0 (`gpuworks/gpuworks-runner:hggc13.3-sglang1.0.0-r2`) with SM 8.0 native `flash_attn 2.8.2` fallback, SM 8.0 Triton VSA-H3 block-sparse attention (`VSA_sparsity=0.8`), and OpenAI `/v1/videos` Playground compatibility (both text-to-video `t2va` and first-frame `fl2va`):

| Profile | GPUs | Topology | Steps | 1344×768 · 5 s | 1344×768 · 8 s | 1344×768 · 15 s | 864×480 · 15 s | Peak HBM / GPU |
| --- | ---: | --- | ---: | ---: | ---: | ---: | ---: | ---: |
| `bf16-sglang-ppu-810e-fasth3-8x` | 8 | TP1 × USP8, static-fused FastH3 + VSA-H3 0.8 | 4 | **16.58 s** | **30.38 s** | **67.19 s** | **20.66 s** | 83.4–86.8 GiB |
| `bf16-sglang-ppu-810e-fasth3-4x` | 4 | TP2 × USP2, static-fused FastH3 + VSA-H3 0.8 | 4 | **30.94 s** | **63.64 s** | **136.53 s** | **42.13 s** | 57.9–65.7 GiB |
| `bf16-sglang-ppu-810e-8x` | 8 | TP1 × USP8, native 50-step + VSA-H3 0.8 + Cache-DiT TaylorSeer | 50 | **58.61 s** | **106.91 s** | — | — | 82.7–84.6 GiB |

- **`bf16-sglang-ppu-810e-fasth3-8x` / `bf16-sglang-ppu-810e-fasth3-4x`**: mount `MiniMax-H3/FL2VA` and `FastVideo/FastVideo-FastH3-4-step-Preview-v1-LoRA` (`dense-datafree`), fuse the 343 DiT tensors once into the persistent `/var/cache/fasth3` directory (~90 s on first launch, reused across restarts), and eliminate runtime LoRA overhead. The 4-GPU recipe leaves ~30 GiB headroom per card so an 8-card node can host two independent 4-GPU replicas.
- **`bf16-sglang-ppu-810e-8x`**: serves the unmodified 50-step BF16 checkpoint with SM 8.0 VSA-H3 (`0.8`) and Cache-DiT TaylorSeer (order 2), bringing 50-step 768p 5 s generation under one minute (**58.61 s**).
- **Topology note**: keep 4-GPU deployments inside a single 4-card full-mesh ICN clique and 8-GPU deployments inside a single CPU socket.

## Known boundaries

- This profile accepts exactly four 910B4 GPUs with at least 32 GiB each. Other GPU counts and models are not inferred from a single machine result.
- A 768-pixel short edge may run out of memory during the final VAE decode.
- TP8 caused excessive host-memory pressure before weight sharding and is not published as a supported profile.
- The template downloads only the required `FL2VA` repository directory. If the same revision of the complete repository is already cached on the node, GPUWorks reuses it.

## GPUWorks benchmark results

### Ampere+ · BF16 · 2 GPUs · Turbo 4-step (`bf16-vllm-nvidia-2x-turbo4`) · GeForce RTX 3090 × 2 (24.0 GiB per device)

Measurement recorded on 2026-12-08 (UTC+8). Engine `vllm` (framework version unlabelled by the image), image `vllm/vllm-omni:minimax-h3-image`. Deployment parallelism was `TP=2`. Profile launch options include `--tensor-parallel-size 2`, `--enforce-eager`, `--gpu-memory-utilization 0.98`.

Weights came from `MiniMax/MiniMax-H3` on ModelScope. The recorded weight revision was `57559a6720dd`. Requests went through the GPUWorks gateway. A successful probe preceded the per-point warm-ups (1 at concurrency 1).

Video generation (including polling and artifact retrieval)
Requested resolution `1344x768`, Requested video duration (s) `5`, Requested aspect ratio `16:9`.

| Client concurrency | Valid requests | End-to-end latency p50 | End-to-end throughput | Mean end-to-end latency | Max end-to-end latency | Batch wall time |
| ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 1 | 3 | 176.415 s | 0.006 req/s | 176.230 s | 176.621 s | 528.695 s |

In the measurement, concurrency 1 submitted 3 and kept 3. All measured requests succeeded. P50 summarizes the small samples shown in the table.

The mounted Turbo LoRA was `minimax_h3_fl2v_turbo_4step_v1.3_768p_bf16.safetensors` from Hugging Face `lightx2v/Minimax-h3-Turbo` at pin `30f485ed874a`. Its SHA-256 was verified.
