# AMD gfx1151 inference templates

These opt-in profiles target one Linux AMD gfx1151 GPU on one node. None of these profiles are shipped in the built-in catalog until their exact configurations complete end-to-end hardware validation. The placement request uses the GPU capacity reported by the agent. On a 395 with a 64 GiB public GPU pool and 48 GiB GTT, the scheduler uses the verified GPU pool; a deployment with a 57.6 GiB scheduling budget cannot admit a 64 GiB profile.

| Model | Engine and weights | Import file | GPU memory requested |
| --- | --- | --- | ---: |
| Qwen3.8-27B | Halogen HT4 | `halogen-models.yaml` | 32 GiB |
| Qwen3.8-27B | vLLM 0.34.0 BF16 | `rocm-models.yaml` | 64 GiB |
| Qwen3.8-27B | SGLang 0.5.24.dev2437 BF16 | `rocm-models.yaml` | 64 GiB |
| Inkling-2-Mini | Halogen HGN | `halogen-models.yaml` | 48 GiB |
| Inkling-2-Mini | CIRU / vLLM 0.34.0 fitted experts | `rocm-models.yaml` | 88 GiB |
| Qwen3.8-Flash-Next | Halogen HGN v2 | `halogen-models.yaml` | 96 GiB |
| Qwen3.8-Flash-Next | Crucible 0.39.0 EXL3 | `rocm-models.yaml` | 96 GiB |

1. In **Inference Templates**, import `halogen-models.yaml` to add the three Halogen profiles and/or `rocm-models.yaml` to add the four SWR profiles.
2. Choose the model and format from the table. The two native BF16 engines share the same pinned weights. HGN, CIRU and EXL3 each require the checkpoint repository and revision declared in their template.
3. Select a matching online node, review its GPU budget and the resolved image, and create the deployment. Register local weights if already available; otherwise reserve enough disk for the full repository.
4. Once a replica is ready, select its served name in the Playground. CIRU supports per-chunk usage reporting. Crucible omits this stream option.

The vLLM and SGLang specs reference prebuilt `gpuworks-runner` SWR images (`catalog: false` in `build/runner-images/matrix.yaml`) by tag and manifest digest; the CIRU and Crucible specs pin their SWR images by manifest digest. The Halogen specs reference official GHCR images by manifest digest. vLLM and SGLang leave maximum context, batching and graph execution to their engines. Each Halogen template sets a 32K context and eight slots. Crucible sets two streams and a 16K context, reserves 11 GiB host memory and places PLE on the host. CIRU keeps its launcher's defaults, including its 52 GiB KV allocation. Admission on a node with sufficient capacity still requires a compatible host driver and runtime.

## Validation

The hardware checks on 2026-12-02 and 2026-12-03 used one Ryzen AI Max+ 395 (`gfx1151`) with a 64 GiB HIP pool and a 57.6 GiB scheduling budget.

| Profile | Image pinned by the template | Hardware evidence |
| --- | --- | --- |
| Qwen3.8-27B Halogen HT4 | [Official GHCR 0.21.0](halogen-models.yaml) | The official image completed chat on the four-slot site profile. The eight-slot site run used a metadata-wrapped image. The shipped eight-slot configuration on the official image still needs a rerun. |
| Qwen3.8-27B vLLM BF16 | [SWR vLLM 0.34.0](rocm-models.yaml) | The site profile used a fixed 4K context. Running the pinned SWR image with the imported profile's engine defaults is pending. |
| Qwen3.8-27B SGLang BF16 | [SWR SGLang 0.5.24.dev2437](rocm-models.yaml) | The site profile used a fixed 4K context. Running the pinned SWR image with the imported profile's engine defaults is pending. |
| Inkling-2-Mini Halogen HGN | [Official GHCR Inkling preview](halogen-models.yaml) | The site profile produced text and image replies. Six of twelve single-user requests completed without visible text. |
| Inkling-2-Mini CIRU | [SWR CIRU vLLM 0.34.0](rocm-models.yaml) | The site profile produced a Playground reply. An end-to-end run of the pinned SWR image is pending. |
| Qwen3.8-Flash-Next Halogen HGN v2 | [Official GHCR 0.21.0](halogen-models.yaml) | Web evaluation rejected the 96 GiB request on this node. Generation needs a node with at least 96 GiB of schedulable GPU memory. |
| Qwen3.8-Flash-Next Crucible EXL3 | [SWR Crucible 0.39.0](rocm-models.yaml) | The published image differs from the site build. Generation with the pinned image needs a node with at least 96 GiB of schedulable GPU memory. |

On 2026-12-09, anonymous GHCR pulls verified every layer of both Halogen images. Anonymous SWR checks verified the four pinned manifests and their Linux amd64 configs. Full SWR layer pulls remain pending.
