# gpuworks-runner: Project Maya

`gpuworks/gpuworks-runner:cuda13.0-maya<version>-rN` is [Project Maya](https://github.com/mw00/project-maya)
(MIT) at a release commit, with only its `maya-ds4` engine (DeepSeek-V4.1-Flash; the vision tower and the DSpark
drafter are part of that binary) compiled for CUDA 13.0, on `nvidia/cuda:13.0.3-runtime-ubuntu24.04` (compiled with the 13.0.0 devel image, as upstream does), with the
server's Python environment and a GPUWorks callable adapter as the entrypoint. The matrix entry is
`cuda13.0-maya1.2.19` in [../runner-images/matrix.yaml](../runner-images/matrix.yaml) (`catalog: false`: the image
holds one model family's engine, so inference templates reference it by `image` instead of the system image
catalog).

The compile follows upstream's `docker/Dockerfile` (`docs/DOCKER.md`): `-DMAYA_ENABLE_CUDA=ON`,
`CMAKE_CUDA_ARCHITECTURES=75;80;86;89;120` (RTX 20 / A100 / RTX 30 and A-series / RTX 40 / RTX 50 and PRO 6000),
`-DMAYA_NATIVE_EXPERTS=ON -DMAYA_PORTABLE=ON` (an AVX2 CPU baseline), llama.cpp at the commit `setup.py` pins. The
host needs an R580 driver or newer and an x86-64 CPU with AVX2. `maya.py` setup does not run in the image (it needs
nvcc and calibrates); the adapter does the two steps the setup does non-interactively.

## Adapter

`/opt/maya/gpuworks-entrypoint.sh` (`gpuworks_adapter.py`) is started as

```
gpuworks-entrypoint.sh --model <model mount> --host <bind> --port <api port> --served-model-name <name> [options]
```

- The model mount is the repository `peasantsmith/DeepSeek-V4.1-Flash-1214-Maya-GGUF`: `Maya-XS/*.gguf`,
  `dspark/`, `vision/`.
- `--max-context N` (default 16384; aliases `--context`, `--context-length`, `--max-model-len`), `--parallel N`
  (1..8, default 1), `--dspark on|off|none` (default none; off and none do not load the drafter), `--vision on|off`
  (default on when `vision/` is there), `--api-key K`, `--state-dir D`.
- Any other `--flag [value]` goes to `maya-ds4` (`--vram-experts`, `--reserve-mib`, `--cpu-threads`, `--ssd-cache`,
  `--mmap-experts`, `--prefill-chunk`, ...) and replaces the adapter's own value of the same flag (`--tp`,
  `--threads`, `--cpu-threads`).
- CPU threads: when the container's cgroup CPU quota is below half the CPUs it can see, the adapter passes
  `--cpu-threads <quota>`; the engine would otherwise size its CPU lane from the visible CPUs and be throttled
  (single-stream decode on a 96 GB RTX 5090 with a 24-CPU quota and 208 visible CPUs: ~45 tok/s instead of ~146).
  With such a quota it also sets `MAYA_DS4_STREAM=0` (unless the container sets it), so no expert streams from RAM
  over PCIe: on a fresh state directory the engine otherwise kept streaming on and decoded 57–124 tok/s instead of
  93–172 on the same prompts.
- `--served-model-name` becomes the server's model name. The DeepSeek 1214 prompt encoder is selected by "1214" in
  that name (or the model folder, or the GGUF's `general.name`), so a name without it gets
  `deepseek-v4.1-flash-1214`.
- Steps: (1) `tools/ds4/pack_gguf.py` writes the pack (the engine's index of the model files; about a minute) under
  `$GPUWORKS_MAYA_STATE` (default `/var/cache/maya`), reused when the model files, the drafter/vision parts and the
  pack tool are unchanged; (2) the server's config JSON is written (no `gpu` key, which would override
  `CUDA_VISIBLE_DEVICES`); (3) `serve/server.py --engine maya --config ...` runs in the foreground. The server
  listens only after the engine prints READY, so `/health` answers once the model is loaded: give the template a long
  `start_timeout_sec`. The engine's log is followed to the container output.
- Memory: the engine pins the experts it keeps in RAM, so run with an unlimited memlock (`memlock_unlimited`).
  Mount a managed directory at `/var/cache/maya` to keep the pack and what the engine learns (expert profile, lane
  times) across container re-creation.
- Prometheus text is at `/metrics/prometheus` (`llamacpp:*` and `maya:*` names).

`python3 -B build/maya-runner/test_adapter.py` tests the argument handling, the config and the pack reuse offline.

## Build and publish

```sh
TAG=cuda13.0-maya1.2.19-r4
docker build -t gpuworks/gpuworks-runner:$TAG build/maya-runner
for ref in docker.io quay.io swr.cn-southwest-2.myhuaweicloud.com; do
  docker tag gpuworks/gpuworks-runner:$TAG $ref/gpuworks/gpuworks-runner:$TAG
  docker push $ref/gpuworks/gpuworks-runner:$TAG
done
```

The build compiles `maya-ds4` for five architectures (`--build-arg JOBS=N` sets the compile jobs: nvcc takes 2-4 GB
a job) and caches its objects with ccache in a BuildKit cache mount, so a changed adapter or recipe revision rebuilds
in minutes. The source is fetched by commit (`--build-arg MAYA_COMMIT=...` with the matching
`LLAMA_CPP_COMMIT` from that release's `setup.py`). After publishing, pin the digest in the matrix entry's `artifact`
and run `make image-manifest`.
