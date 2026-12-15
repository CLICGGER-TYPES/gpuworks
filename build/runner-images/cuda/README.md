# CUDA runner releases

## H20 hardware tag

The optional hardware field in the runner tag accepts `h20` for the Hopper H20
build. The generic CUDA 13.0 / SGLang 0.5.23 r2 tag already identifies a
different image. Reusing it would change the content of an immutable release.
The H20 field distinguishes the two digests while keeping both releases in
the GPUWorks runner repository. Model and deployment eligibility belong to
the inference template. Remove the hardware token only after every supported
H20 release and all template references to those tags have been retired.

## DeepSeek-V4.1-Flash-1017 H20 r2

GPUWorks packages the Linux amd64 runner for the eight-H20 1P1D template
from the SGLang fork at revision
[`b07c70112c175eb7ca3c157c7bbc7847cc398d7d`](https://github.com/SYChen123/sglang/tree/b07c70112c175eb7ca3c157c7bbc7847cc398d7d).
The measured November build reused the installed engine in base image ID
`sha256:683a087e57a95314365b22f0e12290268995b1b59e6a6b2cf9ceb932ec77de73`
with `REUSE_INSTALLED_ENGINE=1` and `IMAGE_REVISION=r2`. Decode uses that
engine. The installer makes a separate prefill package, applies six source
patches and installs the prefill runtime helpers. The install scripts,
patches and role profile ship under `/opt/gpuworks/deepseek-v41-pd/`.
The model weights are mounted separately. The recorded public build base
for a source rebuild is `lmsysorg/sglang@sha256:f7876bef696ccf9cf75a2bf7ccb82970f5fac577f082fb8ca95c9a59d2160eb5`.

The pinned SGLang fork carries the [Apache-2.0 license](https://github.com/SYChen123/sglang/blob/b07c70112c175eb7ca3c157c7bbc7847cc398d7d/LICENSE).
CUDA components are subject to the [NVIDIA CUDA license and redistribution terms](https://docs.nvidia.com/cuda/eula/index.html).
Other bundled packages retain their own licenses and notices.
For a new revision, check those notices and redistribution conditions against
the contents of that revision before publishing.

For r2, copy the matrix's prebuilt artifact by digest. Verify the public
SWR, Quay and Docker Hub manifests all have digest
`sha256:4f3a3ab324f7be989d2a111c29f061ea0385dc9b67367df541760e3a4ee8cad6`,
with amd64 config `sha256:257f5c28493fac98dc275230e43fbcbf5d629e49fc64b8b136fefc363fc2c391`.
Run `make test-inference-template-assets` for the template launcher. A changed engine or
runtime profile needs a new immutable revision and an eight-H20 template
run covering prefill, decode and the router. See the [model's measured
requests](../../../internal/server/inferencecatalog/seed/catalog/models/deepseek-ai/deepseek-v4.1-flash-1017/README.en.md#h20-3e-1p1d).
