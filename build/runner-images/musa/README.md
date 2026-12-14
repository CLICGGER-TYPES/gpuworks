# MUSA (Moore Threads) runner images

## Why the base is the vendor's image

The MUSA stack is not redistributable the way CUDA and ROCm are. `torch_musa`,
the MUSA toolkit, muDNN, MCCL and the vendor's flash-attention build are
installed inside the vendor's images; there is no public wheel index or apt
repository this directory could install them from. So the base is the vendor's
own public image, pinned by digest, and `musa/Dockerfile.vllm` adds only the
platform's self-description (`/opt/gpuworks/image.json`, the labels and the
`requires` gate).

`registry.mthreads.com` is a Harbor and its public projects pull anonymously:

```sh
token=$(curl -s "https://registry.mthreads.com/service/token?service=harbor-registry&scope=repository:mcconline/inference/vllm/vllm-openai:pull" | python3 -c 'import sys,json;print(json.load(sys.stdin)["token"])')
curl -s -H "Authorization: Bearer $token" https://registry.mthreads.com/v2/mcconline/inference/vllm/vllm-openai/tags/list
```

`mcconline/inference/vllm/vllm-openai` is the vendor's release channel (currently
built for MTT S5000 / `mp_31`). `presale/devtech/vllm_s4000` is the vendor's
MTT S4000 (`mp_22`) image channel, used as the digest-pinned base for the
hardware-validated S4000 runner recipes (`Dockerfile.vllm-s4000` and
`Dockerfile.vllm-omni-s4000`).

## The first release gate: the image is compiled for one card generation

A MUSA image carries kernels only for the architectures it was built for, and
the vendor builds a separate image per card generation. The release channel's
every tag sets `TORCH_MUSA_ARCH_LIST=31` and `MATE_MUSA_ARCH_LIST=3.1`, i.e.
arch 3.1 (Pinghu, MTT S5000) — that is what the `ph1` in the tag names. Run one
of those images on an MTT S4000, which is arch 2.2 (Chunxiao, `MP_22`), and
vLLM dies on its first device op whatever the driver version:

```
File ".../rotary_embedding/base.py", line 89, in _compute_inv_freq
  torch.arange(0, self.rotary_dim, 2, dtype=torch.float) / self.rotary_dim
RuntimeError: MUSA error: invalid device function
```

So before anything else, read the image's `TORCH_MUSA_ARCH_LIST` out of its
config and compare it with the host's arch id, which the prober already reports
(`mp_22` for an S4000). A mismatch is a failed verification; no model needs to
be run. S4000 runner images therefore pin the vendor's `presale/devtech/vllm_s4000`
`mp_22` base by digest and carry the S4000-specific native extensions and
compatibility patches under `musa/s4000/`.

## The second release gate: output quality, not startup

Once the kernels match the card, a MUSA user space paired with a host driver it
was not built for **does not fail loudly**. It starts, serves, and answers —
with wrong numbers. Upstream
[vllm-musa#195](https://github.com/MooreThreads/vllm-musa/issues/195) is the
reference case: on eight MTT S4000 cards with driver `3.3.5-server` and MUSA
SDK 4.3.5, an image whose `libmusa.so.1` pointed at `libmusa.so.5.1.0` ran
Qwen2.5-72B, Qwen3.5-27B, Qwen3.6-27B and Qwen3.8-27B in BF16 TP8 and returned
`17*23 = 340`, or a string of zeroes, while matmul, softmax and layernorm each
checked out in isolation. The fault was in the flash-attention kernel, reached
only through the engine.

So "it started and replied" is not evidence for this backend. Acceptance needs
a numeric check against a reference that does not run on the card:

1. Record the host's driver version and the image's MUSA version together:
   `mthreads-gmi -q --json | python3 -c 'import json,sys; print(json.load(sys.stdin)["Driver Version"])'`
   on the host, and `cat /usr/local/musa/version.json` inside the image. A
   mismatched pair is a failed verification, whatever the model answers.
2. Compare one forward pass of the same weights on a card and on the CPU, and
   assert on the logits rather than on the text. A BF16 pass on the card and an
   FP32 one on the CPU do not produce the same bits, so the assertion has to
   separate rounding from a broken kernel:

   - the top-1 token must be the same;
   - cosine similarity against the CPU pass must exceed `0.999`;
   - a token may swap rank inside the top 5 only where the CPU reference did
     not separate it from the token it displaced by more than that pass's own
     maximum absolute deviation.

   Requiring identical top-5 tokens instead is too strict and fails a healthy
   stack: measured on an MTT S4000 (driver 5.2.0-server, image MUSA 5.1.0),
   Qwen3-0.6B gave cosine `0.999914` with a deviation of `0.25` on logits of
   magnitude 17.5, and the fifth-ranked token swapped between two tokens the
   reference had separated by less than that. Three prompts, English and
   Chinese, passed on the criteria above. The same model on driver 3.3.5-server
   with MUSA 4.3.6 gave the same cosine to six digits.
3. Only then run the serving and chat cases, at every parallel size the tag
   claims.
4. For a pooling model — an embedding or a reranker — assert on a batch, not
   on single requests. Fill one batch with the same input repeated: the
   embeddings must then have pairwise cosine 1, the reranker scores must all
   be equal, and both must match what a batch of one returns. This needs no
   reference model and costs one request, and it catches what per-request
   smoke tests cannot: measured on an MTT S4000 with the vendor's vLLM
   0.28 build, `bge-reranker-v2-m3` returns 0.1490 for a batch of one at
   every input length but 0.1518 / 0.1511 / 0.1494 / 0.1177 for four
   identical documents, and `bge-m3` gives pairwise cosine 0.9968 for eight
   identical texts.
5. A batch that is self-consistent is still not a correct one, so also check
   that the model discriminates. Score one clearly relevant and one clearly
   unrelated document against the same query, each on its own, and compare
   with the same weights on the CPU. On that S4000 the reranker scored a
   relevant English sentence 0.1088 and an unrelated one about organelles
   0.1092 — no separation, and the wrong order — while the CPU reference
   gave 0.999045 for the relevant pair at every batch size. A pooling model
   that cannot separate those two is unusable whatever its throughput, and
   nothing short of this check reveals it.

## Known MUSA behaviour the recipe and the templates have to account for

Measured on eight MTT S4000 (driver 3.3.5-server, MUSA 4.3.6, the vendor's
vLLM 0.24.1 build), 2026-12-02:

- **Full CUDA-graph capture in the unpatched vendor image fails.** The vendor's
  unpatched flash-attention `vllm_interface` calls `.item()` on a device tensor
  inside the capture, aborting with `MUSA error: operation not permitted when
  stream is capturing`. `musa/s4000/patch_flash_attn.py` removes that capture-time
  sync so single-card S4000 recipes can use `FULL_DECODE_ONLY` MUSA Graph;
  unpatched bases must keep `cudagraph_mode=PIECEWISE`. Multi-GPU S4000 TP
  models use `--enforce-eager` to avoid multi-rank MUSA Graph replay hangs.
- **The default KV block size costs an order of magnitude of throughput.** The
  S4000's fused flash-attention accepts one page size only, 32, and vLLM's KV
  cache block size defaults to 16. On a mismatch the vendor's
  `flash_attn/vllm_interface.py` re-pages the whole sequence's KV cache from
  16-token pages into 32-token pages on every call, in every layer, at every
  decode step — `O(context)` work plus a `.item()` device sync — and falls back
  to a pure-PyTorch reference attention if the fused kernel then throws. Both
  the assertion that would have reported the mismatch and every `print` on the
  fallback path are commented out in the image, so nothing in the log says this
  is happening: the output stays numerically correct and only throughput
  collapses. Measured on one MTT S4000 (driver 5.2.0-server, vLLM
  0.28.1.dev29), Qwen3-0.6B, one request, 64 output tokens:

  | prompt | `--block-size 16` | `--block-size 32` |
  |---|---|---|
  | 128 | 8.21 tok/s | 79.02 tok/s |
  | 1024 | 1.68 tok/s | 53.19 tok/s |
  | 4096 | 0.45 tok/s | 24.30 tok/s |

  A template must set `block_size: 32`. Because the symptom is silent, hardware
  acceptance has to measure throughput at several prompt lengths, not at one:
  a single slow number reads as "the card is slow".
- **The default memory fraction does not fit.** At
  `--gpu-memory-utilization 0.9` the KV cache took 44 GiB of the card's 48 GiB
  and the sampler's top-k sort then failed to allocate 150 MiB during warm-up.
  0.80 starts.
- **The image carries its own device selection.** The vendor images set
  `MUSA_VISIBLE_DEVICES=0,1,...,7`, `CUDA_VISIBLE_DEVICES=0,...,7` and
  `MTHREADS_VISIBLE_DEVICES=all` in the image config. The agent's device grant
  clears all three (`internal/agent/gpu/mthreads_devices.go`); a recipe that
  reintroduces them would make a container given two cards address eight.
- **The container's device ordinals are its own.** They are assigned from zero
  over the device nodes the container can see, in ascending PCI address order,
  so `MUSA_VISIBLE_DEVICES` inside a container is `0..n-1` and never the host
  indexes the scheduler chose.

## S4000 runner recipes (`musa/s4000/`)

- **`Dockerfile.vllm-s4000`** (`musa5.1.0-s4000-vllm0.28.1.dev29-r2`): layers
  native `mp_22` C++/MUSA extensions (`cumem_allocator` for `engine_sleep` and
  `_musa_fast_quant` for fused W4A16 GPTQ / FP8 block-scale kernels), the
  `PyNccl` MCCL (`libmccl.so.2`) collective backend, `mooncake-transfer-engine-musa`
  0.3.14 for PD disaggregation, Gloo CPU broadcast for pipeline parallelism,
  and Qwen4Exp hybrid QSA/GDN support (fetched at build time from digest-pinned
  upstream vLLM/Transformers commits in `qwen4_upstream_manifest.json` plus
  `qwen4_musa_mp22.patch`) on top of the digest-pinned S4000 vLLM 0.28.1 base.
- **`Dockerfile.vllm-omni-s4000`** (`musa5.1.0-s4000-vllm-omni0.30.0-r2`):
  layers `vllm-omni==0.30.0`, CPU `torchaudio==2.9.1+cpu`, pinned pure-Python
  diffusion/audio dependencies, and MUSA diffusion compatibility patches
  (`patch_omni_musa_028.py`) directly on top of
  `musa5.1.0-s4000-vllm0.28.1.dev29-r2` so all base MUSA/vLLM layers deduplicate
  across registries.

## Publication contract

1. Verify the pinned base's manifest and config digests before building, and
   keep its provenance and third-party notices with the revision.
2. Build with `./build.sh --backend musa`, then `./verify.sh` for the manifest,
   the labels and the `requires` gate.
3. Run the hardware acceptance above on a host whose driver matches the image's
   MUSA version. Record the pair in the revision's evidence.
4. Publish the exact artifact under the immutable revision tag in Docker Hub,
   Quay and SWR, then `make image-manifest-verify`: every platform and blob
   must be readable anonymously.
5. The matrix entry stays `catalog: false` until step 3 has passed and an
   inference template references the tag. A tag nobody has run on real hardware
   must not reach the built-in catalog.
