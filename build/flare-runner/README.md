# gpuworks-runner: Hyperflare

`gpuworks/gpuworks-runner:cuda<version>-flare<version>-rN` is the official
[Hyperflare](https://github.com/NVIDIA/hyperflare-inference) release (Apache-2.0)
on `ubuntu:24.04`: the native `flare` server from the release archive
(`flare-linux-amd64.tgz`, and from 0.7.5 also `flare-linux-arm64.tgz` under the same
index), unchanged, with the archive's licence files under `/usr/share/doc/flare`.
The matrix entries are `cuda13.2-flare0.5.3` (amd64) and `cuda13.2-flare0.7.5`
(amd64 and arm64) in [../runner-images/matrix.yaml](../runner-images/matrix.yaml).

Flare serves a prepared runtime core (weights, compiled SM120/SM121 kernels and
captured CUDA graphs). It needs no Python and no CUDA runtime libraries: it loads
`libcuda.so.1`, which the NVIDIA container runtime mounts from the host. Multi-host
cores also load `libibverbs.so.1` for their RoCE transport, so the 0.7.5 image carries
Ubuntu's `libibverbs1` and `ibverbs-providers` (with `libnl-3-200` and
`libnl-route-3-200`); the platform grants the RDMA devices. The release
binary needs glibc 2.39, hence Ubuntu 24.04. The CUDA version in the tag is the
user-mode driver the cores served with that release need: 13.2 for the RTX PRO 6000
cores of 0.5.3 and for the DGX Spark (GB10) cores of December 2026.

### The CUDA 13.2 forward-compatibility driver (0.7.5)

DGX OS ships the R580 driver (CUDA 13.0). The GB10 cores replay CUDA graphs whose
kernel nodes carry a launch attribute (id 11, all zero) that the R580 user-mode driver
does not know, so `flare run` stops at "Prepare execution" with
`cuGraphKernelNodeSetAttribute failed (1, CUDA_ERROR_INVALID_VALUE)`. Upstream
resolves this with NVIDIA's forward-compatibility libraries
([hyperflare-inference#397](https://github.com/NVIDIA/hyperflare-inference/pull/397)).
The 0.7.5 image therefore carries `cuda-compat-13-2` 595.58.03 (the CUDA repository's
package, unchanged) under `/usr/local/cuda-13.2/compat`, with `/usr/local/cuda`
pointing at it, and installs the release binary at `/opt/flare/flare` behind a
wrapper at `/usr/local/bin/flare` ([flare-wrapper.sh](flare-wrapper.sh)). The wrapper
reads the host kernel driver version from `/proc/driver/nvidia/version` and, when it
is older than 595, puts the compat directory first on `LD_LIBRARY_PATH`; on 595 or
newer Flare uses the host's libcuda as before. `FLARE_CUDA_COMPAT=0` turns the compat
path off.

There is no adapter: inference templates start `flare run` directly with the
platform's launch facts (see the `fp4-flare-…` profiles of
`deepseek-ai/deepseek-v4.1-flash-1017` and `deepseek-ai/deepseek-v4.1-flash-1214`).
On one node, without `--gpus`, Flare takes the first N GPUs visible in the container,
N being the core's rank count, which are the GPUs the platform assigned. Across nodes,
each node runs its own rank with `--rank`, `--rendezvous` (rank 0's address) and
`--prestaged` (each node already holds its rank's files).

## Build and publish

The image is assembled with [crane](https://github.com/google/go-containerregistry)
from the release archives and the compat packages (each checked against its SHA-256)
and the pinned base, one image per platform joined in one index, so no Docker daemon
is needed:

```sh
V=0.7.5; TAG=cuda13.2-flare$V-r1; R=docker.io/gpuworks/gpuworks-runner
C=595.58.03-1ubuntu1; NV=https://developer.download.nvidia.com/compute/cuda/repos/ubuntu2404
# ubuntu:24.04 per platform
declare -A BASE=([amd64]=sha256:2cdbdced2e493da98397988c0b9d4da21e8d4e4294a9bda51ee17d2df95e246a
                 [arm64]=sha256:90aa95dc2dc1c90f4757324b71c82f19bcafc69e46b22ac44fa3aeef7541a563)
declare -A SUM=([amd64]=2e654edc4751bef6605c6f6e6f66cb0235df6f01433dd939973664356ddce4e9
                [arm64]=df482934aeebe77a795a42ae2caf40e4ade1f230e40a6066fb25e5a9b11ade4d)
declare -A CSUM=([amd64]=a36dc8f34ae57deb8a20901d9f1b859696a0c2c175321cfcc920d628cd09f634
                 [arm64]=b6515cfb1be69a6e8bb7bcd5ad76c68096b0e5c3bfacadce51f011b5a7f9e543)
declare -A REPO=([amd64]=x86_64 [arm64]=sbsa)
# RDMA user space from Ubuntu noble-updates: rdma-core 50.0-2ubuntu0.2, libnl3 3.7.0-0.3build1.1
DEBS="r/rdma-core/libibverbs1_50.0-2ubuntu0.2 r/rdma-core/ibverbs-providers_50.0-2ubuntu0.2
      libn/libnl3/libnl-3-200_3.7.0-0.3build1.1 libn/libnl3/libnl-route-3-200_3.7.0-0.3build1.1"
for a in amd64 arm64; do
  U=http://ports.ubuntu.com/ubuntu-ports; [ $a = amd64 ] && U=http://archive.ubuntu.com/ubuntu
  curl -fsSLo flare-$a.tgz https://github.com/NVIDIA/hyperflare-inference/releases/download/v$V/flare-linux-$a.tgz
  echo "${SUM[$a]}  flare-$a.tgz" | sha256sum -c -
  curl -fsSLo compat-$a.deb $NV/${REPO[$a]}/cuda-compat-13-2_${C}_$a.deb
  echo "${CSUM[$a]}  compat-$a.deb" | sha256sum -c -
  rm -rf x c layer && mkdir x c && tar -xzf flare-$a.tgz -C x && dpkg-deb -x compat-$a.deb c
  mkdir -p layer/opt/flare layer/usr/local/bin layer/usr/share/doc/flare layer/usr/share/doc/cuda-compat-13-2
  install -m 0755 x/flare/flare layer/opt/flare/flare
  install -m 0755 flare-wrapper.sh layer/usr/local/bin/flare
  cp -r x/flare/LICENSE x/flare/NOTICE x/flare/THIRD_PARTY_NOTICES.md x/flare/licenses x/flare/third_party layer/usr/share/doc/flare/
  cp -a c/usr/local/cuda-13.2 layer/usr/local/ && ln -s cuda-13.2 layer/usr/local/cuda
  cp c/usr/share/doc/cuda-compat-13-2/copyright layer/usr/share/doc/cuda-compat-13-2/
  for d in $DEBS; do curl -fsSLo d.deb $U/pool/main/${d}_$a.deb && dpkg-deb -x d.deb layer; done
  tar --owner=0 --group=0 --numeric-owner --mtime=2026-12-17 -C layer -cf layer-$a.tar etc opt usr
  crane append --platform linux/$a -b index.docker.io/library/ubuntu@${BASE[$a]} -f layer-$a.tar -t $R:$TAG-stage-$a
  crane mutate $R:$TAG-stage-$a \
    --entrypoint /usr/local/bin/flare --cmd --help --env HOME=/root \
    -l ai.gpuworks.runner.engine=callable -l ai.gpuworks.runner.framework=flare \
    -l ai.gpuworks.runner.backend=cuda13.2 \
    -l org.opencontainers.image.source=https://github.com/NVIDIA/hyperflare-inference \
    -l org.opencontainers.image.version=v$V \
    -t $R:$TAG-$a
done
crane index append -t $R:$TAG -m $R:$TAG-amd64 -m $R:$TAG-arm64
crane copy $R:$TAG quay.io/gpuworks/gpuworks-runner:$TAG
crane copy $R:$TAG swr.cn-southwest-2.myhuaweicloud.com/gpuworks/gpuworks-runner:$TAG
# Remove the helper tags (on Docker Hub this deletes the tags, not the manifests the index uses).
```

The single-platform 0.5.3 image was built from `flare-linux-amd64.tgz` alone
(SHA-256 `295b73363cb186a64b1440c20dc3377620a96b135fd320db3a4ed961c61b198f`), with
the binary at `/usr/local/bin/flare`, no compat libraries, no index, and
`-l ai.gpuworks.runner.backend=cuda13.2`.

The equivalent [Dockerfile](Dockerfile) builds the same layout with `docker build`
for local tests. After publishing, pin the digest in the matrix entry's `artifact`
and run `make image-manifest`.

## Checking a core by hand

Without a container runtime (for example inside a rented GPU container), run the
binary from the release archive directly against a downloaded core; the
`--dangerously-*` pair accepts exactly the core publisher's key, which the first
start prints:

```sh
flare run /models/DeepSeek-V4.1-Flash-1017-FLARE/model.safetensors \
  --publisher-keys /models/DeepSeek-V4.1-Flash-1017-FLARE/publisher.json \
  --dangerously-approve-key <fingerprint> --dangerously-accept-publisher <namespace> \
  --host 0.0.0.0 --port 8000 --bypass-performance-check --embedding-table-storage ram
curl -s localhost:8000/metrics | grep -E '^flare_(generated_tokens|accepted_draft_tokens)_total'
```

`flare doctor` lists the host NVIDIA driver parameters Flare expects for tensor
parallelism over PCIe; `flare run` refuses to start without them unless given
`--bypass-performance-check`.
