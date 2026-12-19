# MetaX MXC550 Qwen catalog package

This optional package adds one single-card text inference profile to the existing
model identity `qwen/qwen3-0.6b`. It does not replace the upstream built-in image
matrix or any other vendor's profile. See [中文说明](README.zh-CN.md).

## Import

1. Build the catalog archive: `python3 build/inference-templates/metax-mxc550/build.py --output /tmp/metax-mxc550-qwen.tgz`.
2. Make the pinned image available to the selected Docker nodes. The spec pins its
   manifest digest directly, so no image catalog import is needed. The image is
   publicly published on Harbor (`harbor.baai.ac.cn/flagrelease-public/...`, tag
   `202612041337`) and can be pulled without a vendor login.
3. In **Inference templates → Import**, upload `metax-mxc550-qwen.tgz`. The profile
   is a user profile named `bf16-vllm-metax-mxc550`; existing profiles are retained.
4. Select the profile under Qwen3-0.6B. Use Linux amd64, Docker and one whole
   MXC550 card.

The image is a public FlagOS build, pinned by manifest digest
`sha256:ed38012129a7dd777d010e3eed647d2c83ed58792a31e807faea21c950d4616b`
(config digest `sha256:c6ea72dcdea98747d856a4dd91712e8fb77fb5f7e311c1cd2511ee9370f797a6`).
The spec uses the direct entrypoint `/opt/conda/bin/vllm serve`; `image-lock.json`
records the image's own interpreter `/opt/conda/bin/python`.

Weights are the official original BF16 files. The revisions are pinned in the model
file: Hugging Face `Qwen/Qwen3-0.6B` at `c1899de289a04d12100db370d81485cdf75e47ca`
and ModelScope `Qwen/Qwen3-0.6B` at `d033240f3f8fbdda767f6c43ba6d856b6871eaa6`; both
were checked file by file against the deployed snapshot (1 519 209 873 bytes).

The profile states no card selection environment: which card a container gets is the
agent's grant, which writes `MACA_VISIBLE_DEVICES` and `CUDA_VISIBLE_DEVICES` itself.
It carries the settings the 2026-12-17 public-image run used: `USE_FLAGGEMS=0` in the
environment and `--trust-remote-code` plus `--enforce-eager` as engine flags. Eager
mode disables CUDA graph capture; the default graph-capture path was not verified on
this stack.

## Validation boundary

`internal/server/inferencecatalog/seed/metax_catalog_test.go` validates the package
archive, the locked image and entrypoint, the card predicate on both the reported
and the branded card name, the pinned weight revisions, the single-node single-card resolver
and the launch the platform assembles from it.

On 2026-12-17 an eight-card MXC550 host (mx-smi/KMD 3.100.0, host MACA 3.8.5.14,
Linux amd64, Docker) deployed the public image with these profile settings on
GPU#3 (a non-zero card, with only `/dev/mxcd` and that card's render node mounted):
vLLM 0.32.0 answered a real `/v1/chat/completions` through the GPUWorks gateway,
and stopping and deleting the deployment left no container, process or device use. The single-card
grant was earlier validated on GPU#0 with the vendor's vLLM 0.30.0 image on
2026-12-12. Only one card at a time was verified; multi-card, PD, dGPU and
performance tuning are out of scope, and the resolver refuses any other card
count or a multi-node deployment.

The digest-pinned public image is not a `gpuworks/gpuworks-runner` release.
`build/runner-images/maca/` holds the recipe for one; until it is published, this
package is the reproducible path.
