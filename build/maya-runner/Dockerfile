# gpuworks-runner:cuda13.0-maya<version>-rN
#
# Project Maya (https://github.com/mw00/project-maya, MIT): the release tree and
# its `maya-ds4` engine (DeepSeek-V4.1-Flash; vision and DSpark are part of that
# binary), compiled from the release commit the way upstream's docker/Dockerfile
# does, on the CUDA 13.0 runtime, with the server's Python environment and the
# GPUWorks callable adapter as its entrypoint. Only maya-ds4 is built: the other
# engines (maya, maya-mm3) serve other models.
#
# The compile is the cost (nvcc for five architectures, tens of minutes on a
# dozen cores). BuildKit keeps ccache between builds in the `maya-ccache` cache
# mount, so a rebuild with a changed adapter or entrypoint only repeats the
# last layers.
# The compiler is the one upstream's Dockerfile builds with (13.0.0); the runtime
# carries cudart and cuBLAS, which are forward compatible within CUDA 13.0.
ARG CUDA_DEVEL_VERSION=13.0.0
ARG CUDA_RUNTIME_VERSION=13.0.3

# ---- the release tree, pinned by commit (the commit id is the integrity check)
FROM ubuntu:24.04 AS src
ARG MAYA_COMMIT=f8cbd3e0ba75bd661664dc146ea64ec5ea1017fb
# llama.cpp at the commit setup.py pins (LLAMA_CPP_COMMIT): ggml's CPU backend
# is compiled from it and its gguf-py reads the tokenizer when a pack is built.
ARG LLAMA_CPP_COMMIT=3cf03257f219afbe7334045ff7c6a06ac68c627d
RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates git \
    && rm -rf /var/lib/apt/lists/*
RUN git init -q /src && cd /src \
    && git remote add origin https://github.com/mw00/project-maya.git \
    && git fetch -q --depth 1 origin "${MAYA_COMMIT}" \
    && git checkout -q FETCH_HEAD \
    && test "$(git rev-parse HEAD)" = "${MAYA_COMMIT}" \
    && grep -q "^LLAMA_CPP_COMMIT = \"${LLAMA_CPP_COMMIT}\"" setup.py \
    && rm -rf .git
RUN git init -q /llama.cpp && cd /llama.cpp \
    && git remote add origin https://github.com/ggml-org/llama.cpp.git \
    && git fetch -q --depth 1 origin "${LLAMA_CPP_COMMIT}" \
    && git checkout -q FETCH_HEAD \
    && test "$(git rev-parse HEAD)" = "${LLAMA_CPP_COMMIT}" \
    && rm -rf .git

# ---- compile maya-ds4
FROM nvidia/cuda:${CUDA_DEVEL_VERSION}-devel-ubuntu24.04 AS build
ENV DEBIAN_FRONTEND=noninteractive
RUN apt-get update && apt-get install -y --no-install-recommends \
        ca-certificates ccache cmake ninja-build python3 \
    && rm -rf /var/lib/apt/lists/*
ENV CCACHE_DIR=/root/.cache/ccache CCACHE_MAXSIZE=30G CCACHE_COMPILERCHECK=content
# One cubin per architecture plus the PTX of the last: RTX 20 (75), A100 (80),
# RTX 30 / A-series (86), RTX 40 (89), RTX 50 / PRO 6000 (120).
ARG CUDA_ARCHITECTURES="75;80;86;89;120"
# nvcc takes 2-4 GB per job on the big kernels; the default is half the cores.
ARG JOBS=""
COPY --from=src /src /src
COPY --from=src /llama.cpp /llama.cpp
# MAYA_PORTABLE=ON: ggml's CPU code for an AVX2 baseline instead of the build
# machine's own CPU (Maya's AVX-512 kernels are compiled per file and picked at
# run time), so the image runs on CPUs without AVX-512.
RUN cmake -S /src -B /build -G Ninja -DCMAKE_BUILD_TYPE=Release \
        -DMAYA_ENABLE_CUDA=ON "-DCMAKE_CUDA_ARCHITECTURES=${CUDA_ARCHITECTURES}" \
        -DMAYA_NATIVE_EXPERTS=ON -DMAYA_BUILD_TESTS=OFF -DMAYA_PORTABLE=ON \
        -DMAYA_GGML_DIR=/llama.cpp \
        -DCMAKE_C_COMPILER_LAUNCHER=ccache -DCMAKE_CXX_COMPILER_LAUNCHER=ccache \
        -DCMAKE_CUDA_COMPILER_LAUNCHER=ccache
RUN --mount=type=cache,id=maya-ccache,target=/root/.cache/ccache \
    ccache --zero-stats >/dev/null; \
    jobs="${JOBS:-$(( $(nproc) / 2 ))}"; [ "$jobs" -ge 1 ] || jobs=1; \
    cmake --build /build --target maya-ds4 -j "$jobs" && ccache --show-stats
RUN mkdir -p /out/bin /out/image \
    && cp /build/maya-ds4 /out/bin/maya-ds4 \
    && grep -E '^(MAYA_PORTABLE|GGML_NATIVE|GGML_AVX[A-Z0-9_]*|GGML_FMA|GGML_F16C|GGML_BMI2|GGML_AMX_[A-Z0-9_]*):' \
         /build/CMakeCache.txt > /out/image/cpu-flags.txt \
    && sed -n 's/^CMAKE_CUDA_ARCHITECTURES:[A-Z]*=//p' /build/CMakeCache.txt > /out/image/cuda-architectures.txt

# ---- the runtime image
FROM nvidia/cuda:${CUDA_RUNTIME_VERSION}-runtime-ubuntu24.04
# MAYA_UPDATE_CHECK=0: the dashboard's self-update is a git fast-forward.
ENV DEBIAN_FRONTEND=noninteractive PYTHONUNBUFFERED=1 LANG=C.UTF-8 MAYA_UPDATE_CHECK=0
RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates python3 python3-venv \
    && rm -rf /var/lib/apt/lists/*
# The release's files less what only the tests, the benches and other builds use.
# The server (serve/server.py) and the pack builder (tools/ds4/pack_gguf.py) run
# from this tree.
COPY --from=src /src /opt/maya
RUN rm -rf /opt/maya/tests /opt/maya/bench /opt/maya/ref /opt/maya/third_party/wheels \
           /opt/maya/data/glm5-*-dumps* /opt/maya/docker
COPY --from=src /llama.cpp/gguf-py /opt/maya/third_party/llama.cpp/gguf-py
# setup.py's PY_PACKAGES, read from the release's own setup.py (cmake and ninja
# are build tools).
RUN mkdir -p /opt/maya/image && python3 - > /opt/maya/image/py-packages.txt <<'PY'
import ast, re
tree = ast.parse(open("/opt/maya/setup.py", encoding="utf-8").read())
found = [node.value for node in ast.walk(tree) if isinstance(node, ast.Assign)
         and any(isinstance(t, ast.Name) and t.id == "PY_PACKAGES" for t in node.targets)]
assert len(found) == 1, "setup.py: expected one PY_PACKAGES list"
packages = [p for p in ast.literal_eval(found[0])
            if re.split(r"[<>=!~;\[ ]", p, maxsplit=1)[0].lower() not in ("cmake", "ninja")]
assert "numpy" in packages, packages
print("\n".join(packages))
PY
RUN python3 -m venv /opt/maya/.venv \
    && /opt/maya/.venv/bin/pip install --no-cache-dir --upgrade pip \
    && /opt/maya/.venv/bin/pip install --no-cache-dir -r /opt/maya/image/py-packages.txt \
    && /opt/maya/.venv/bin/pip freeze > /opt/maya/image/pip-freeze.txt
COPY --from=build /out/bin/ /opt/maya/build/
COPY --from=build /out/image/ /opt/maya/image/

# The platform probes /health itself and supervises the process.
HEALTHCHECK NONE
ENV HOME=/root
WORKDIR /opt/maya
COPY gpuworks-entrypoint.sh gpuworks_adapter.py /opt/maya/
RUN chmod 0755 /opt/maya/gpuworks-entrypoint.sh /opt/maya/gpuworks_adapter.py
LABEL ai.gpuworks.runner.engine=callable \
      ai.gpuworks.runner.framework=maya \
      ai.gpuworks.runner.backend=cuda13.0 \
      org.opencontainers.image.source=https://github.com/mw00/project-maya \
      org.opencontainers.image.version=1.2.19 \
      org.opencontainers.image.revision=f8cbd3e0ba75bd661664dc146ea64ec5ea1017fb
ENTRYPOINT ["/opt/maya/gpuworks-entrypoint.sh"]
