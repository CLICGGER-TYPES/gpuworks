# Radeon PRO W7900 vLLM profiles

Import [qwen3.yaml](qwen3.yaml) in **Inference Templates → Import Template**.
The file supplies throughput profiles for Qwen3-0.6B and Qwen3-8B with pinned
BF16 weights. Both require one gfx1100 GPU on one node and use
`gpuworks/gpuworks-runner:rocm7.2.3-vllm0.30.0-r1`.
vLLM determines context length and batching for the available GPU memory.

The November 2026 control-plane checks used a simulated Radeon PRO W7900.
Physical device selection, HIP initialization, inference, and throughput are
pending on W7900 hardware. Follow the
[AMD hardware validation guide](../../../docs/dev/amd-hardware-validation.md)
to collect the runtime evidence.
