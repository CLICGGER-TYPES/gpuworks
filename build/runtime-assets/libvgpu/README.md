# HAMi-core libvgpu assets

The NVIDIA dGPU backend embeds one HAMi-core `libvgpu.so` per agent
architecture. Each agent binary carries only the build for its own `GOOS` and
`GOARCH`; the files below live on disk as the full set.

| File | Architecture | sha256 |
|---|---|---|
| `internal/assets/bin/libvgpu.so` | linux/amd64 (x86-64 ELF) | `9a2f12fab82031d46e1ac063cc2a68708f0e2f41f7231693ad547d4888dfa4b8` |
| `internal/assets/bin/libvgpu-arm64.so` | linux/arm64 (AArch64 ELF) | `2460a8ff841d22e95e25fa08ec1ea0b275512f400fa6135efe38b018da8b6236` |

Both are checked by `make check-libvgpu`, which runs
`scripts/check_libvgpu_compat.sh` once per file (GLIBC symbol baseline,
required dynamic dependencies, and the sha256 in
`internal/assets/bin/manifest.sha256`). CI runs the same target.

## amd64

The existing asset, unchanged by the arm64 addition: HAMi-core commit
`5496322`, built on Rocky 8.4 against the GLIBC_2.17 symbol baseline. The
commit is the version string the binary itself reports.

## arm64

Taken from the official HAMi image:

- image: `projecthami/hami:v2.11.0`
- OCI index digest: `sha256:caab978ed50e53163c31ed7c4650c4e6e5d8facf157f377c26e021ff5fa3e5ce`
- linux/arm64 manifest digest: `sha256:8efcf26c2964896bdb81066a71bfe408341269388e86c1b773262b5431c948e8`
- image config digest: `sha256:0bdab29026eef477934de4c3c7c72eb9d260d3f4cb1777e8adc8d69a04fa3bc9`
- HAMi revision (image label `org.opencontainers.image.revision`): `de6be6a042a2fd1f4e46ad71cdf87270db3c382a`
- HAMi-core submodule `libvgpu` at that revision: `17212525d27ac156955ab940c5d51df33d9e0d09`
- path in the image: `/k8s-vgpu/lib/nvidia/libvgpu.so.v2.11.0`

Extraction (the digests make the artifact retrievable byte-for-byte; this is
not a source build):

```sh
docker pull --platform linux/arm64 \
  projecthami/hami@sha256:8efcf26c2964896bdb81066a71bfe408341269388e86c1b773262b5431c948e8
cid=$(docker create --platform linux/arm64 \
  projecthami/hami@sha256:8efcf26c2964896bdb81066a71bfe408341269388e86c1b773262b5431c948e8)
docker cp "$cid:/k8s-vgpu/lib/nvidia/libvgpu.so.v2.11.0" libvgpu-arm64.so
docker rm "$cid"
sha256sum libvgpu-arm64.so  # 2460a8ff841d22e95e25fa08ec1ea0b275512f400fa6135efe38b018da8b6236
```

Measured properties of the extracted file:

- ELF 64-bit LSB, AArch64.
- Highest required GLIBC symbol version: `GLIBC_2.17` (`objdump -T`).
- `NEEDED`: `libcuda.so.1`, `libnvidia-ml.so.1`, `libpthread.so.0`, `libc.so.6`.
- The HAMi shared-region ABI is unchanged from the amd64 asset's commit:
  magic `19920718`, major/minor `1`/`2`, and
  `shared_region_t`/`shrreg_proc_slot_t` have the same fields in the same
  order, so `internal/agent/dgpucache` reads both builds with the same offsets.

Rebuilding from source instead of extracting would additionally pin the
HAMi-core commit above, the build image digest, the toolchain, and the build
flags, and must re-run the checks below on the new artifact.

## License

Both builds come from the Apache-2.0 Project-HAMi/HAMi project (HAMi-core);
`LICENSES/HAMi-core-NOTICE.txt` carries the upstream NOTICE, and the top-level
`LICENSE` is the Apache-2.0 text. The arm64 build needs no further license
text.

## Verification performed for the arm64 asset

- `scripts/check_libvgpu_compat.sh` on both files: GLIBC_2.17, required
  dependencies and manifest sha256 pass.
- `internal/assets` tests with `GOARCH=arm64` on a GB10 (NVIDIA RTX Spark N1X,
  aarch64): `TestExtractLibvgpuConcurrent`, `TestEmbedKeepsOnlyThisArchitecture`
  and `TestVerifyMatchesThisBinary` pass, extracting the 851,936-byte asset.
- Container-level limit enforcement on the same node: with
  `LD_PRELOAD=libvgpu-arm64.so` and `CUDA_DEVICE_MEMORY_LIMIT_0`, CUDA driver
  API, libcudart, `cuGetProcAddress`/`cudaGetDriverEntryPoint` and torch
  allocations all stop at the limit; the dGPU partition then reports `ready`
  and a 20 GiB-limited sglang deployment serves `/health`,
  `/v1/models` and `/v1/chat/completions` at 200.
