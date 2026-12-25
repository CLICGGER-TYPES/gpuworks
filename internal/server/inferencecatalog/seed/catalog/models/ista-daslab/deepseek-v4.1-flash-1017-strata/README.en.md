# DeepSeek-V4.1-Flash-1017 (Strata)

This template provides **ISTA-DAS 2.00 bpw (GSQ-RCO IQ2_XXS)** through the separate `strata-dsv41` engine. Experts span VRAM, RAM and SSD; Engram rows are read from RAM or SSD. Input is text only, with vision disabled.

`quay.io/gpuworks/gpuworks-runner:cuda13.0-strata0.1.59-r5` uses **Strata application release v0.2.13**, source commit `d2f096475817d4666c364c820b0ca830f751cfc5`, with the **0.1.59 native `strata-dsv41` engine**. The application release and native engine have separate version numbers. Later upstream application/setup versions no longer start DeepSeek; this runner prepares and serves the pinned inputs independently. Its current GPU selector covers only RTX 8000 and RTX 3080; other GPUs and quantizations are not registered. The entrypoint is separate from existing Qwen Strata deployments.

The community document uses the DeepSeek-V4.1-Flash family name. Its pinned [ISTA-DAS 2.00 bpw recipe](https://github.com/Niko1221/Strata/blob/d2f096475817d4666c364c820b0ca830f751cfc5/setup.py) selects `DeepSeek-V4.1-Flash-1017-GSQ-RCO-GGUF`, matching this template.

## Tested configuration

Quay and Docker Hub publish r5 at manifest digest `sha256:d4b3454c31294edd3db35883ac77d380915c43173557bce084442afde6fac1e9`. The adapter uses the r4 runtime with manifest digest `sha256:e1baa913b829ac6187834c0963bed66bbf2bffdd0585a2c9eedf8a5588cc7408`.

On r5, the RTX 3080 20 GiB + RTX 8000 48 GiB configuration completed a cold start and two streaming chats in GPUWorks Web. In that Docker run the container exited with code 0, 2.866 seconds after the stop request.

On RTX 3080 20 GiB + RTX 8000 48 GiB, explicit `--mmap-experts off` completed the GPUWorks Web deployment and chat flow. All 9,041 remaining CPU experts were copied to RAM (77.1 GB). Three 64-token replies had TTFT of 3.35 / 2.52 / 2.40 seconds and native decode rates of 4.43 / 4.76 / 4.64 tokens/s. The host had a Xeon Silver 4208, 123 GiB RAM and separate HDDs for backbone and Engram. Settings were 8K context, parallel 1, default 8 CPU threads, all 6 routed experts, a 12-CPU quota and an 84 GiB container limit with no swap; periodic inference health checks were disabled. Memory reached the 84 GiB limit with reclaim pressure but no OOM.

For this tested two-card configuration, use `off` after checking available host RAM and the container limit. The template keeps upstream automatic placement by default for other memory budgets. A single 20 GiB RTX 3080 with automatic placement generated 0.57–0.62 tokens/s with 13.25–30.91 second TTFT and a 72.14 GiB peak: slow HDD expert reads make that configuration unsuitable for interactive chat. Disabling the RAM expert store did not improve the single-card trial. The two-card result meets a 5-second TTFT target but not 10 tokens/s generation.

These short, single-user measurements are from the 2026-11-17 r4 validation. Long context, concurrency, cancellation recovery and acquisition on an empty node remain untested.

## Weights and storage

GPUWorks acquires six pinned weight files and mounts their directories read-only. The image includes the fixed 5,780,589-byte Engram metadata GGUF and checks its pinned SHA-256 before use. This zero-tensor file is not a complete model and must not be registered as one. The image entrypoint creates writable indexes and a run configuration. Preparation does not copy the complete weights, but indexes, logs and engine caches still need additional space. Keep the external inputs on local NVMe: slow reads of uncached experts and Engram rows reduce speed.

| File group | Bytes |
|---|---:|
| Four IQ2_XXS shards | 138,238,893,056 |
| Shared Engram IQ4_NL | 110,595,290,816 |
| DSpark Q8_0 | 7,976,914,240 |
| External weights subtotal | 256,811,098,112 |
| Engram metadata included in image | 5,780,589 |
| Total input bytes | 256,816,878,701 |

The model and Engram come from the [pinned ISTA-DASLab revision](https://huggingface.co/ISTA-DASLab/DeepSeek-V4.1-Flash-1017-GSQ-RCO-GGUF/tree/cb02422c900df489cea5833e8a92171224059b3c); DSpark and the image's metadata come from the [pinned Unsloth revision](https://huggingface.co/unsloth/DeepSeek-V4.1-Flash-1017-GGUF/tree/8a6ec9cf118e785a362ea94ee123c61c70553be6). ISTA stores several quantizations in a flat repository, so the template selects individual files. Its primary `weight_bytes` describes only shard one; storage planning adds the other five external components to obtain the external subtotal above. Original safetensors cannot replace these GGUF inputs.

To adopt existing local weights, keep the complete four-shard backbone, Engram and DSpark in three separate directories. A directory mixing the backbone and Engram contains two recognized entries and is rejected by local registration. Use the six template artifacts, identified by repository, revision and exact file path, then choose **Register existing path** for each artifact. All four backbone artifact rows may refer to the same complete four-shard directory; associate Engram and DSpark with their own directories. The six components retain separate read-only mounts. Repeated local registrations with the same source ID do not create separate artifact identities and can replace the recorded path.

Each assigned GPU needs at least 12 GiB VRAM, enforced as an admission floor. Host RAM is not part of that admission check: upstream marks configurations below approximately 40 GB RAM as untested and potentially slow, with more expert reads from SSD when RAM is limited. This is not a measured peak for this template. Leave room for the OS, context and other processes, and select suitable nodes as described in [known issue T109](https://github.com/flitai-io/gpuworks/blob/master/known-issues.md#t109-strata-的宿主机内存不参与准入). The measured container peaks were 72.14 GiB on a single RTX 3080 with automatic placement and 84 GiB on the RTX 3080 + RTX 8000 node with `--mmap-experts off`. Use those peaks to size similar deployments.

## Deployment and runtime parameters

Deploy each instance on one Linux amd64 node. Multiple GPUs on that node are supported. Verify that the installed NVIDIA driver is at least 580.65 before deploying the CUDA 13 runner.

The template allows **7200 seconds** for startup, including cold weight reads. You can override this limit for a deployment. The image defaults to **600 seconds** for index preparation. Set `--pack-timeout SECONDS` as well if index preparation needs more time. The image allows **60 seconds** for pack inspection and **3600 seconds** for engine READY.

The entrypoint prepares the pinned inputs and starts the service directly; it does not run setup to download missing weights. A missing component fails explicitly. GPUWorks sets `CUDA_VISIBLE_DEVICES`, and the engine uses those assigned cards. Do not override it through extra environment variables. The built-in template passes `--host ${API_HOST}` so the runtime selects the bind address, and serves under the deployment name in OpenAI responses. For standalone bridged Docker, bind the service to `0.0.0.0` inside the container and publish the API port on host loopback.

| Parameter | Default | Meaning |
|---|---|---|
| `--context N` | 8192 | Serving context; input plus output must fit |
| `--parallel N` | 1 | Concurrent conversations; more consume additional VRAM |
| `--mmap-experts MODE` | Omitted; engine auto | CPU expert placement: `auto`, `on` or `off` |
| `--cpu-threads N` | Engine default | Threads for CPU expert computation |
| `--ssd-cache N` | Engine automatic | RAM expert-store budget in decimal GB; 0 disables this store |
| `--max-queue N`, `--queue-timeout N` | Server default | Native queue limits; `max-queue` is 0..4096, and `queue-timeout` requires it |

Append these options through deployment custom arguments. The model's native context limit is 1,048,576. The template starts at 8K; longer contexts have not been validated with this image. Longer contexts use VRAM otherwise available to the expert cache. No measured KV bytes/token value is declared, so the platform does not invent a token capacity.

The template omits `--mmap-experts` by default, preserving upstream's automatic placement. Explicit `auto` requests that behavior; `on` keeps CPU expert reads backed by the model files, with caching still managed by the engine. `off` copies as many experts as fit in RAM after GPU loading, retaining upstream's 8 GiB margin. If they do not all fit, the engine copies the hottest subset and leaves the rest backed by the model files. The engine may also adjust prompt chunks, buffers and expert placement for the selected mode, so comparisons do not isolate the copy mechanism alone. This engine budget does not add GPUWorks host-RAM admission or reserve memory. Check available node memory and container limits before selecting `off`.

`--ssd-cache 0` disables the engine RAM expert store, not the OS page cache. With `--mmap-experts auto` in this trial, CPU experts remained file-backed; native hot-page preloading and lookahead can still run. Combining this option with `--mmap-experts off` still allows copying the hottest experts to RAM. It does not alter quantization or the routed expert count. It is a different cache policy, not an SSD filesystem size setting.

## API and observation

Text requests use streaming `POST /v1/chat/completions`; health is exposed at `/health`. `/metrics/prometheus` supplies running/waiting request counts, processed prompt tokens, generated tokens and DSpark draft counters. Prompt tokens count newly processed tokens; the engine records cache reuse separately. `strata:requests_total` includes finished requests such as cancellations and is not mapped to successful requests.

The final reply's `timings.prompt_ms` and `timings.predicted_ms` map to engine prefill and decode seconds. No engine queue duration is declared. This template does not use the queue patch restricted to the old Qwen 0.1.38 server.

The GGUF mounts do not contain an independent standard tokenizer file. Benchmark fallback names the official model repository's pinned `tokenizer.json`. Check engine usage and client tokenizer counts separately; declaring the source does not establish measured parity.

See the [Strata v0.2.13 DeepSeek documentation](https://github.com/Niko1221/Strata/blob/d2f096475817d4666c364c820b0ca830f751cfc5/docs/DEEPSEEK41.md) for the pinned engine and preparation flow.
