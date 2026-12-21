# gpuworks-runner: 1CatRT (V100)

`gpuworks/gpuworks-runner:cuda12.8-v100-onecat<version>-rN` is [1CatRT](https://github.com/1CatAI/1CatRT), the
Tesla V100 / SM70 inference engine formerly released as 1Cat-vLLM, from its official portable release archive
(`1catrt-<version>-linux-x86_64-sm70.tar.gz`, checked against the release's SHA-256) on `ubuntu:22.04`. The matrix
entry is `cuda12.8-v100-onecat2.0.0` in [../runner-images/matrix.yaml](../runner-images/matrix.yaml) (`catalog: false`:
only Volta templates reference it, by `image`).

- **What is in it.** `/opt/1catrt/bin/onecat` (a native Rust binary), `/opt/1catrt/lib/lib1cat_sm70.so` (the
  ahead-of-time SM70 kernels; the pair checks its C ABI at start) and the CUDA 12 runtime libraries the archive
  bundles (cudart, cuBLAS, cuBLASLt, NVIDIA CUDA EULA). No Python, PyTorch or Triton. The host needs an NVIDIA
  driver for CUDA 12; the image runs on V100 / V100S only (the kernels are sm_70 cubins).
- **License.** 1CatRT v2.0.0 is Apache-2.0; `LICENSE`, `NOTICE` and `CUDA_EULA_NOTICE.txt` are in
  `/usr/share/doc/1catrt/`. Later upstream commits moved the project to another license; a new version of this image
  must check the license of the release it packs.
- **No adapter.** The entrypoint is `onecat`; inference templates use `engine: callable` and pass `serve` with the
  platform's facts: `--model ${GPUWORKS_MODEL_PATH} --served-name ${GPUWORKS_SERVED_MODEL_NAME} --host
  ${GPUWORKS_API_HOST} --port ${GPUWORKS_API_PORT} --tp ${GPUWORKS_GPU_COUNT}`. `onecat` sees the cards the
  platform assigned through `CUDA_VISIBLE_DEVICES`.
- **Weight cache.** On the first start `onecat` streams the checkpoint (Safetensors or GGUF) into a `.1cw` pack for
  the chosen tensor-parallel layout. Templates keep it in a managed directory (`dirs`, mounted at
  `/var/cache/onecat`, passed as `--cache-dir`), so a restarted instance finds it; size the directory as the source
  weights plus 2 GiB per layout.
- **Endpoints.** `/health` answers once the process listens; `/ready` returns `"ready": true` after the model is
  loaded (templates probe `/ready`). OpenAI Chat / Completions / Responses, Anthropic Messages, `/tokenize`,
  Prometheus `/metrics` and `/v1/1cat/status`.

## Build and publish

```sh
TAG=cuda12.8-v100-onecat2.0.0-r1
docker build -t gpuworks/gpuworks-runner:$TAG build/onecat-runner
for ref in docker.io quay.io swr.cn-southwest-2.myhuaweicloud.com; do
  docker tag gpuworks/gpuworks-runner:$TAG $ref/gpuworks/gpuworks-runner:$TAG
  docker push $ref/gpuworks/gpuworks-runner:$TAG
done
```

The build downloads the release archive from GitHub (`--build-arg ONECAT_URL=...` points it at a local copy; the
SHA-256 check stays). After publishing, pin the SWR digest in the matrix entry's `artifact` and run
`make image-manifest`.
