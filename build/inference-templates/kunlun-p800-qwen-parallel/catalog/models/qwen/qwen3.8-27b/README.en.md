# Qwen3.8-27B on P800 PCIe

Start with the single-card General profile, original BF16 weights and the public XRE r1 runner. This text profile computes in FP16.

| Web option | Requirements | Evidence |
| --- | --- | --- |
| Two nodes with one GPU each, TP2 or PP2 | Public XRE r1 and the same weight revision on both nodes | Configuration, creation and rank commands tested. Hardware generation with this image is pending |
| Two nodes with two GPUs each, TP4 or TP2×PP2 | Same as above | Same as above |

Select two nodes, one replica and engine DP1. Enter the global TP and PP degrees. Each node needs XDR and an active host RDMA compute network. Check physical GPU indexes, network interface and BKCL_RDMA_NICS for each rank. The general profile allows overrides for context, active sequences and batched tokens.

New deployments of the site TP8 and TP2 profiles pass `--max-model-len auto` by default. vLLM chooses the maximum active sequences and batched tokens per scheduler step when the corresponding Web fields are empty. Enter a number to override any of the three settings. The hardware runs below used 2048 tokens. Check the length reported by the engine after startup on the target nodes when using auto.

Site TP8 (four GPUs per node) returned 42 through Web with registry.example.invalid/gpuworks/qwen-tp8:20261026. Web applies one set of four physical GPU indexes to both hosts. This profile requires a qualified group with identical indexes on both. The recorded run used GPUs 4–7 on both hosts. For different wiring, check xpu-smi topo -m and run all-reduce with the selected GPUs, image and interfaces before choosing the group in Web. Site TP2 (one GPU per node) served 8/8 requests at 25.18 output tok/s with registry.example.invalid/gpuworks/qwen-rdma-tp2:20261018 and the bundled communicator.
