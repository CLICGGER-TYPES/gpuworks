# gpuworks-runner:cuda<version>-flare<version>-rN
#
# The official Hyperflare release (NVIDIA/hyperflare-inference, Apache-2.0): the
# native `flare` server, unchanged, on Ubuntu 24.04 (glibc 2.39, which the
# release binary needs), with NVIDIA's CUDA 13.2 forward-compatibility driver
# (cuda-compat-13-2). Flare loads libcuda.so.1 and no other CUDA library; the
# wrapper at /usr/local/bin/flare picks the compat libcuda on a host driver older
# than 595 and the host's own otherwise (README.md). libibverbs1 and
# ibverbs-providers are the RDMA user-space libraries multi-host RoCE serving loads.
# The published image is assembled with crane (see README.md); this Dockerfile
# builds the same layout with `docker build` (amd64 or arm64) for local tests.
ARG BASE=ubuntu:24.04
FROM ${BASE}
ARG FLARE_VERSION=0.7.5
ARG TARGETARCH=amd64
ARG FLARE_SHA256_amd64=2e654edc4751bef6605c6f6e6f66cb0235df6f01433dd939973664356ddce4e9
ARG FLARE_SHA256_arm64=df482934aeebe77a795a42ae2caf40e4ade1f230e40a6066fb25e5a9b11ade4d
ARG COMPAT_VERSION=595.58.03-1ubuntu1
ARG COMPAT_SHA256_amd64=a36dc8f34ae57deb8a20901d9f1b859696a0c2c175321cfcc920d628cd09f634
ARG COMPAT_SHA256_arm64=b6515cfb1be69a6e8bb7bcd5ad76c68096b0e5c3bfacadce51f011b5a7f9e543
ADD https://github.com/NVIDIA/hyperflare-inference/releases/download/v${FLARE_VERSION}/flare-linux-${TARGETARCH}.tgz /tmp/flare.tgz
RUN case "${TARGETARCH}" in \
      amd64) sum="${FLARE_SHA256_amd64}"; csum="${COMPAT_SHA256_amd64}"; repo=x86_64 ;; \
      arm64) sum="${FLARE_SHA256_arm64}"; csum="${COMPAT_SHA256_arm64}"; repo=sbsa ;; \
      *) echo "unsupported architecture ${TARGETARCH}" >&2; exit 1 ;; \
    esac \
    && echo "${sum}  /tmp/flare.tgz" | sha256sum -c - \
    && tar -xzf /tmp/flare.tgz -C /tmp \
    && install -Dm755 /tmp/flare/flare /opt/flare/flare \
    && mkdir -p /usr/share/doc/flare /usr/share/doc/cuda-compat-13-2 \
    && cp -r /tmp/flare/LICENSE /tmp/flare/NOTICE /tmp/flare/THIRD_PARTY_NOTICES.md \
       /tmp/flare/licenses /tmp/flare/third_party /usr/share/doc/flare/ \
    && apt-get update && apt-get install -y --no-install-recommends ca-certificates curl \
       libibverbs1 ibverbs-providers \
    && curl -fsSLo /tmp/compat.deb "https://developer.download.nvidia.com/compute/cuda/repos/ubuntu2404/${repo}/cuda-compat-13-2_${COMPAT_VERSION}_${TARGETARCH}.deb" \
    && echo "${csum}  /tmp/compat.deb" | sha256sum -c - \
    && dpkg-deb -x /tmp/compat.deb /tmp/compat \
    && cp -a /tmp/compat/usr/local/cuda-13.2 /usr/local/ \
    && ln -s cuda-13.2 /usr/local/cuda \
    && cp /tmp/compat/usr/share/doc/cuda-compat-13-2/copyright /usr/share/doc/cuda-compat-13-2/ \
    && apt-get purge -y curl && apt-get autoremove -y && rm -rf /var/lib/apt/lists/* \
    && rm -rf /tmp/flare /tmp/flare.tgz /tmp/compat /tmp/compat.deb
COPY flare-wrapper.sh /usr/local/bin/flare
# The platform probes /health and supervises the process; Flare keeps its trust
# store and caches under $HOME.
ENV HOME=/root
LABEL ai.gpuworks.runner.engine=callable \
      ai.gpuworks.runner.framework=flare \
      ai.gpuworks.runner.backend=cuda13.2
ENTRYPOINT ["/usr/local/bin/flare"]
CMD ["--help"]
