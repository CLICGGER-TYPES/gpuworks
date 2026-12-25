# llama.cpp (llama-server) on ROCm, compiled with the ROCm SDK that the
# upstream vLLM ROCm base already ships (python wheels under
# _rocm_sdk_devel/_core), so the result shares every base layer with the vLLM
# runner of the same base and adds one thin layer under /usr/local.
#
# The GPU targets follow the base's PYTORCH_ROCM_ARCH. Inference templates
# start the engine through the callable engine (`llama-server ...`).
ARG BASE_IMAGE
FROM ${BASE_IMAGE} AS build
USER root
ARG ENGINE_VERSION
ARG LLAMA_CPP_SHA256
ARG GPU_TARGETS
# The base already carries cmake, ninja and curl (vLLM builds with them).
RUN set -eux; \
    curl -fsSL -o /tmp/llama.tgz \
      "https://github.com/ggml-org/llama.cpp/archive/refs/tags/${ENGINE_VERSION}.tar.gz"; \
    echo "${LLAMA_CPP_SHA256}  /tmp/llama.tgz" | sha256sum -c -; \
    mkdir /src && tar -xzf /tmp/llama.tgz -C /src --strip-components=1
# The SDK's hipcc expects clang from its own LLVM; gcc cannot link the static
# HIP pieces (missing __truncsfbf2), so the whole tree is built with that clang.
# The web UI is left out: its assets are downloaded at configure time.
# GGML_NATIVE=OFF: the default compiles the CPU backend for the build machine, and
# r1, built on an AVX-512 CPU, died with an illegal instruction on every host without
# it. Off means AVX2/FMA/F16C/BMI2; the disassembly check keeps AVX-512 out.
RUN set -eux; \
    LLVM="${SDK_DEV}/lib/llvm/bin"; \
    HIPCXX="${LLVM}/clang" cmake -S /src -B /build -G Ninja \
      -DGGML_NATIVE=OFF -DGGML_HIP=ON -DGPU_TARGETS="${GPU_TARGETS}" \
      -DCMAKE_C_COMPILER="${LLVM}/clang" -DCMAKE_CXX_COMPILER="${LLVM}/clang++" \
      -DCMAKE_BUILD_TYPE=Release -DBUILD_SHARED_LIBS=ON \
      -DLLAMA_CURL=OFF -DLLAMA_OPENSSL=OFF -DLLAMA_BUILD_UI=OFF \
      -DLLAMA_BUILD_TESTS=OFF -DLLAMA_BUILD_EXAMPLES=OFF \
      -DLLAMA_BUILD_NUMBER="${ENGINE_VERSION#b}" \
      -DCMAKE_INSTALL_RPATH='$ORIGIN/../lib'; \
    cmake --build /build -j "$(nproc)" --target llama-server llama-bench llama-cli; \
    "${LLVM}/llvm-objdump" -d /build/bin/libggml-cpu.so > /tmp/cpu.s; \
    grep -q ymm /tmp/cpu.s; if grep -q zmm /tmp/cpu.s; then exit 1; fi; rm /tmp/cpu.s; \
    mkdir -p /out/usr/local/bin /out/usr/local/lib; \
    cp /build/bin/llama-server /build/bin/llama-bench /build/bin/llama-cli /out/usr/local/bin/; \
    find /build -path '*/CMakeFiles' -prune -o \( -name '*.so*' \( -type f -o -type l \) \) -print \
      | xargs -I{} cp -a {} /out/usr/local/lib/

FROM ${BASE_IMAGE}
USER root
ARG ENGINE_VERSION
ARG FRAMEWORK_VERSION
ARG IMAGE_ID
ARG IMAGE_REVISION
ARG REQUIRES=""
ARG GPU_TARGETS
COPY --from=build /out/ /
COPY rocm/write_manifest.py /opt/gpuworks/rocm/write_manifest.py
# rocBLAS and hipBLASLt look for their kernel libraries next to their own
# shared objects by default; the SDK wheels keep them in _rocm_sdk_libraries.
ENV LD_LIBRARY_PATH=/usr/local/lib:${LD_LIBRARY_PATH} \
    ROCBLAS_TENSILE_LIBPATH=/usr/local/lib/python3.12/dist-packages/_rocm_sdk_libraries/lib/rocblas/library \
    HIPBLASLT_TENSILE_LIBPATH=/usr/local/lib/python3.12/dist-packages/_rocm_sdk_libraries/lib/hipblaslt/library \
    GPUWORKS_EXPECT_ENGINE=llama.cpp GPUWORKS_EXPECT_ENGINE_VERSION=${ENGINE_VERSION}
# Every shared library resolves, the kernel library paths exist, and the binary
# reports the pinned build. No GPU is needed for --version.
RUN set -eux; \
    test -d "${ROCBLAS_TENSILE_LIBPATH}"; test -d "${HIPBLASLT_TENSILE_LIBPATH}"; \
    if ldd /usr/local/bin/llama-server | grep 'not found'; then exit 1; fi; \
    llama-server --version 2>&1 | tee /tmp/version; \
    grep -q "(build ${ENGINE_VERSION#b}," /tmp/version; rm /tmp/version; \
    ENGINE=llama.cpp python3 /opt/gpuworks/rocm/write_manifest.py
ENTRYPOINT ["llama-server"]
CMD []
LABEL org.opencontainers.image.title="gpuworks-runner" \
      org.opencontainers.image.vendor="gpuworks" \
      org.opencontainers.image.revision="${IMAGE_REVISION}" \
      io.gpuworks.image.id="${IMAGE_ID}" \
      io.gpuworks.engine="llama.cpp" \
      io.gpuworks.engine.version="${ENGINE_VERSION}" \
      io.gpuworks.framework="rocm" \
      io.gpuworks.framework.version="${FRAMEWORK_VERSION}" \
      io.gpuworks.gpu_targets="${GPU_TARGETS}" \
      io.gpuworks.requires="${REQUIRES}"
