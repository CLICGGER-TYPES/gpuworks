# gpuworks-runner:cuda12.8-v100-onecat<version>-rN
#
# 1CatRT (https://github.com/1CatAI/1CatRT; the v2.0.0 release is Apache-2.0),
# the V100 / SM70 inference engine formerly released as 1Cat-vLLM: the official
# portable release archive, unchanged, on Ubuntu 22.04. The archive holds the
# native `onecat` server, its ahead-of-time SM70 kernel library lib1cat_sm70.so
# (both found through $ORIGIN, no LD_LIBRARY_PATH) and the CUDA 12 runtime
# libraries it loads (cudart, cuBLAS, cuBLASLt; NVIDIA CUDA EULA, see
# CUDA_EULA_NOTICE.txt). The host needs only an NVIDIA driver for CUDA 12.
#
# There is no Python and no adapter: inference templates start the image with
# `onecat serve` arguments (engine: callable), and keep the engine's packed
# weight cache (.1cw) in a template-managed directory passed as --cache-dir.
ARG BASE=ubuntu:22.04
FROM ${BASE}
ARG ONECAT_VERSION=2.0.0
ARG ONECAT_SHA256=9b0dbf0032e411695db3b934c48e8f3142643dadc63e804ada32f538874eba3f
ARG ONECAT_URL=https://github.com/1CatAI/1CatRT/releases/download/v${ONECAT_VERSION}/1catrt-${ONECAT_VERSION}-linux-x86_64-sm70.tar.gz
ADD ${ONECAT_URL} /tmp/1catrt.tar.gz
RUN echo "${ONECAT_SHA256}  /tmp/1catrt.tar.gz" | sha256sum -c - \
    && mkdir -p /opt/1catrt \
    && tar -xzf /tmp/1catrt.tar.gz -C /opt/1catrt --strip-components=1 \
    && rm /tmp/1catrt.tar.gz \
    && (cd /opt/1catrt && sha256sum -c SHA256SUMS) \
    && ln -s /opt/1catrt/bin/onecat /usr/local/bin/onecat \
    && mkdir -p /usr/share/doc/1catrt /var/cache/onecat \
    && cp /opt/1catrt/LICENSE /opt/1catrt/NOTICE /opt/1catrt/CUDA_EULA_NOTICE.txt /usr/share/doc/1catrt/
# The platform probes the template's health endpoint and supervises the process.
ENV HOME=/root
LABEL ai.gpuworks.runner.engine=callable \
      ai.gpuworks.runner.framework=onecat \
      ai.gpuworks.runner.backend=cuda12.8 \
      org.opencontainers.image.source=https://github.com/1CatAI/1CatRT \
      org.opencontainers.image.version=${ONECAT_VERSION} \
      org.opencontainers.image.licenses=Apache-2.0
ENTRYPOINT ["/opt/1catrt/bin/onecat"]
CMD ["doctor"]
