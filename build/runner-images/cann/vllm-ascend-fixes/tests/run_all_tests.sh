#!/usr/bin/env bash
# Turnkey Correctness + Performance Regression Suite for AscendC Long-Context Indexer Kernels
# Covers:
#   1. VllmAscendQuantLightningIndexerV2  (npu_quant_lightning_indexer_v3)
#   2. FusedQuantLightningIndexerManage   (npu_fused_quant_lightning_indexer_manage, KV-Offload)
#
# Usage (on an Ascend 910B host OR inside the vllm-ascend container):
#   bash run_all_tests.sh [--mode verify|baseline] [--tag <name>] [--quick]
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
MODE="verify"
TAG="current"
QUICK=0

while [[ $# -gt 0 ]]; do
  case "$1" in
    --mode) MODE="$2"; shift 2 ;;
    --tag)  TAG="$2"; shift 2 ;;
    --quick) QUICK=1; shift ;;
    *) echo "Unknown arg: $1" >&2; exit 2 ;;
  esac
done

# If invoked on host (outside container), delegate to ${ASCEND_TEST_CONTAINER:-ascendc_qli_dev} (strictly NPU 6 only)
if [[ ! -d "/vllm-workspace/vllm-ascend" ]]; then
  echo "[host] Delegating to container ${ASCEND_TEST_CONTAINER:-ascendc_qli_dev} (NPU 6 isolated)..."
  docker cp "${SCRIPT_DIR}/." ${ASCEND_TEST_CONTAINER:-ascendc_qli_dev}:/root/ascendc_test_suite/
  exec docker exec ${ASCEND_TEST_CONTAINER:-ascendc_qli_dev} bash /root/ascendc_test_suite/run_all_tests.sh \
    --mode "${MODE}" --tag "${TAG}" $([[ "${QUICK}" == "1" ]] && echo "--quick")
fi

export ASCEND_CUSTOM_OPP_PATH=/vllm-workspace/vllm-ascend/vllm_ascend/_cann_ops_custom/vendors/custom_transformer
export LD_LIBRARY_PATH="${ASCEND_CUSTOM_OPP_PATH}/op_api/lib:${LD_LIBRARY_PATH:-}"
export PYTHONPATH="/vllm-workspace/vllm-ascend:${PYTHONPATH:-}"
export ASCEND_LAUNCH_BLOCKING=0

RESULTS_DIR="${SCRIPT_DIR}/results"
mkdir -p "${RESULTS_DIR}"

QLI_GOLDEN="${RESULTS_DIR}/golden_qli_v2.pt"
FQLIM_GOLDEN="${RESULTS_DIR}/golden_fqlim.pt"
QLI_BASE_JSON="${RESULTS_DIR}/base_qli_v2.json"
FQLIM_BASE_JSON="${RESULTS_DIR}/base_fqlim.json"

QLI_ITERS=12
FQLIM_ITERS=12
if [[ "${QUICK}" == "1" ]]; then
  QLI_ITERS=5
  FQLIM_ITERS=5
fi

echo "========================================================================"
echo " AscendC Long-Context Indexer Suite | mode=${MODE} | tag=${TAG}"
echo "========================================================================"

if [[ "${MODE}" == "baseline" ]]; then
  echo "[1/2] Running QLI V2 baseline + saving golden -> ${QLI_GOLDEN}"
  python3 "${SCRIPT_DIR}/test_qli_v2_correctness_perf.py" \
    --check-pytorch-ref \
    --save-golden "${QLI_GOLDEN}" \
    --out "${QLI_BASE_JSON}"

  echo "[2/2] Running FusedQuantLightningIndexerManage baseline + saving golden -> ${FQLIM_GOLDEN}"
  python3 "${SCRIPT_DIR}/test_fused_qli_manage_correctness_perf.py" \
    --iters "${FQLIM_ITERS}" \
    --save-golden "${FQLIM_GOLDEN}" \
    --out "${FQLIM_BASE_JSON}"
else
  QLI_OUT="${RESULTS_DIR}/run_${TAG}_qli_v2.json"
  FQLIM_OUT="${RESULTS_DIR}/run_${TAG}_fqlim.json"

  QLI_G_FLAG=()
  [[ -f "${QLI_GOLDEN}" ]] && QLI_G_FLAG=(--check-golden "${QLI_GOLDEN}")
  FQLIM_G_FLAG=()
  [[ -f "${FQLIM_GOLDEN}" ]] && FQLIM_G_FLAG=(--check-golden "${FQLIM_GOLDEN}")

  echo "[1/2] Verifying QLI V2 (PyTorch FP32 ref + golden + 32K..880K perf)..."
  python3 "${SCRIPT_DIR}/test_qli_v2_correctness_perf.py" \
    --check-pytorch-ref \
    "${QLI_G_FLAG[@]}" \
    --out "${QLI_OUT}"

  echo "[2/2] Verifying FusedQuantLightningIndexerManage (Native ref + golden + KV-offload perf)..."
  python3 "${SCRIPT_DIR}/test_fused_qli_manage_correctness_perf.py" \
    --iters "${FQLIM_ITERS}" \
    "${FQLIM_G_FLAG[@]}" \
    --out "${FQLIM_OUT}"

  # Print side-by-side speedup table if baselines exist
  python3 - "${QLI_BASE_JSON}" "${QLI_OUT}" "${FQLIM_BASE_JSON}" "${FQLIM_OUT}" "${RESULTS_DIR}/summary_${TAG}.md" <<'PYEOF'
import json, os, sys

qli_base_p, qli_cur_p, fq_base_p, fq_cur_p, md_out = sys.argv[1:6]
lines = ["# AscendC Correctness + Performance Regression Summary\n"]

def render_table(title, base_p, cur_p):
    if not (os.path.exists(base_p) and os.path.exists(cur_p)):
        return
    jb = json.load(open(base_p))
    jc = json.load(open(cur_p))
    b = jb.get("perf") or jb.get("perf_cases") or {}
    c = jc.get("perf") or jc.get("perf_cases") or {}
    lines.append(f"\n## {title}\n")
    lines.append("| Case | Baseline (ms) | Current (ms) | Speedup | Status |")
    lines.append("|------|--------------:|-------------:|--------:|:------:|")
    print(f"\n=== {title} (Baseline vs Current) ===")
    for k, cv in c.items():
        bv = b.get(k)
        b_ms = bv["ms"] if bv else 0.0
        c_ms = cv["ms"]
        sp = (b_ms / c_ms) if (b_ms > 0 and c_ms > 0) else 0.0
        st = "PASS" if cv.get("pass", True) else "FAIL"
        lines.append(f"| `{k}` | {b_ms:.3f} | {c_ms:.3f} | **{sp:.2f}x** | {st} |")
        print(f"  {k:34s} | base={b_ms:7.3f} ms -> cur={c_ms:7.3f} ms | {sp:5.2f}x | {st}")

render_table("1. VllmAscendQuantLightningIndexerV2 (Standard Long-Context Prefill)", qli_base_p, qli_cur_p)
render_table("2. FusedQuantLightningIndexerManage (KV-Cache CPU Offload)", fq_base_p, fq_cur_p)

with open(md_out, "w") as f:
    f.write("\n".join(lines) + "\n")
print(f"\nSummary Markdown saved to {md_out}")
PYEOF
fi

echo "========================================================================"
echo " SUITE COMPLETE (ALL PASSED)"
echo "========================================================================"
