# Qwen3.8-27B on two P800 PCIe cards

The private registry name `registry.example.invalid` is a placeholder. Configure a site pull-source rule or enter your registry reference with the same manifest digest in the deployment form.

Import this catalog for a single-node, text-only TP2 deployment (`qwen/qwen3.8-27b`, spec `bf16-vllm-kunlun-pcie-tp2-interactive`, `require_spec_name: true`, last verified on 2026-10 P800 PCIe PIX pair). The original BF16 weights run with FP16 computation. The image is pinned to the private runner manifest used in the TP2 hardware test. Arrange access to that exact image on the target node before importing. The public XRE r1 and this runner have different image identities.

The profile replays PIECEWISE graphs for batch one. With one concurrent stream, the historical PCIe test measured a median 29.92 generated tokens/s, compared with 7.57 in eager execution. Each variant had three warmups and nine measured requests with 128, 512 or 1536 input tokens and a 128-token output budget. The 131072-token setting is the configured context ceiling. The timing sample covered short inputs. Those timings used prefix caching off and a 256-token batch budget. The current template enables prefix caching and uses 1024 batched tokens. Measure repeated prompts on the selected pair to quantify its cache benefit.

## Select and verify the card pair

Run `xpu-smi -L` and `xpu-smi topo -m` on the host. Look up the two physical cards you intend to allocate. In the successful run, physical cards 6 and 7 had a **PIX** path (at most one PCIe bridge). Both TP ranks loaded the model and served requests. The indices identify that host's pair; on another host, select by its own topology.

A second host exposed both allocated devices to the container, but its cards 0 and 1 had a **NODE** path (across PCIe host bridges within one NUMA node). Both ranks exited during collective initialization with `multiple devices are mapped to the same oam id`. A standalone two-rank all-reduce reproduced the error on that host. The earlier `check_xlink_active failed` warning also appeared on the successful host; use the subsequent rank and collective results to diagnose a launch.

On a new host, prefer an available PIX pair and pin those cards in the deployment. Check that a two-rank all-reduce succeeds with the intended runner and device assignment, then confirm readiness and a completion in Playground. On the tested NODE pair, use the built-in single-card profile. These observations cover two hosts with different drivers and do not establish a universal eligibility rule for PIX or NODE.

From the repository root:

```sh
go run ./cmd/gpuworks-pack-catalog --catalog build/inference-templates/kunlun-pcie-tp2/catalog --output kunlun-pcie-tp2.tgz
```
