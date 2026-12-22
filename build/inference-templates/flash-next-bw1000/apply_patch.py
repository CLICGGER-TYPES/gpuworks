"""BW1000 Qwen3.8-Flash-Next runtime patch for the pinned Hygon SGLang build."""
import argparse
import os
import stat
from importlib.metadata import version
from importlib.util import find_spec
from pathlib import Path
from tempfile import NamedTemporaryFile


EXPECTED_BUILD = "0.5.18+dtk2604.torch2110.2610211227.g414c32"
ASSETS = Path(__file__).resolve().parent


HC_DISPATCH = """    rows, k = hyper_input_normed.shape
    if (
        0 < rows <= 4 and k == 10240 and hc == 4 and hs == 2560
        and hyper_input_normed.is_cuda and torch.version.hip is not None
        and hyper_input_normed.device == w_down.device == w_up.device
        and hyper_input_normed.is_contiguous() and w_down.is_contiguous() and w_up.is_contiguous()
        and hyper_input_normed.dtype == w_down.dtype == w_up.dtype == torch.bfloat16
        and w_down.shape == (320, 10240) and w_up.shape == (10240, 320)
        and torch.cuda.get_device_properties(hyper_input_normed.device).gcnArchName.split(":")[0] == "gfx936"
    ):
        return _bw_hc(hyper_input_normed, w_down, w_up)
"""

QSA_DISPATCH = """    if (
        torch.version.hip is not None and buffer.is_cuda and buffer.is_contiguous()
        and loc.ndim == 1 and loc.dtype in (torch.int32, torch.int64)
        and 16 <= loc.numel() and values.ndim > 1 and buffer.ndim == values.ndim
        and values.dtype == buffer.dtype and loc.shape[0] == values.shape[0]
        and not torch.cuda.is_current_stream_capturing()
        and values.device == buffer.device == loc.device
        and values.shape[1:] == buffer.shape[1:] and buffer.shape[0] > 0
        and 0 < values[0].numel() * values.element_size() <= 4096
        and torch.cuda.get_device_properties(buffer.device).gcnArchName.split(":")[0] == "gfx936"
    ):
        _bw_scatter(buffer, loc, values)
        return
    for i in range(loc.shape[0]):
        buffer[loc[i]] = values[i]
"""

ORIGINAL_ALIGN = """        fmc.moe_align_block_size_triton(
            topk_ids,
            num_experts,
            block_size,
            sorted_ids,
            expert_ids,
            num_tokens_post_pad,
        )
"""

MOE_DISPATCH = """        n = topk_ids.numel()
        if (
            0 < n <= 128 and num_experts == 129 and topk_ids.is_contiguous()
            and topk_ids.is_cuda and torch.version.hip is not None
            and topk_ids.dtype in (torch.int32, torch.int64)
            and torch.cuda.get_device_properties(topk_ids.device).gcnArchName.split(":")[0] == "gfx936"
        ):
            _bw_align_small[(1,)](
                topk_ids, sorted_ids, expert_ids, num_tokens_post_pad,
                n, triton.next_power_of_2(n), block_size, num_warps=4,
            )
        else:
            fmc.moe_align_block_size_triton(
                topk_ids, num_experts, block_size, sorted_ids, expert_ids, num_tokens_post_pad
            )
"""


def apply(srt, *, w4a8_moe=False):
    # Validate all of the expected source fragments before writing any file.
    originals, changes = {}, {}

    def update_runtime_file(relative_path, before, after):
        path = srt / relative_path
        if path not in originals:
            originals[path] = path.read_text(encoding="utf-8")
        source = changes.get(path, originals[path])
        if source.count(after) == 1:
            return
        if source.count(before) != 1 or after in source:
            raise SystemExit(f"Unexpected Hygon SGLang source in {relative_path}")
        changes[path] = source.replace(before, after)

    def insert(module, anchor, filename):
        code = (ASSETS / filename).read_text(encoding="utf-8").strip()
        update_runtime_file(module, anchor, code + "\n\n\n" + anchor)

    insert('layers/hc_mix_triton.py', 'def fused_hc_mix(\n', 'hc_mix.py')

    update_runtime_file(
        'layers/hc_mix_triton.py',
        '    rows, k = hyper_input_normed.shape\n',
        HC_DISPATCH,
    )

    insert('mem_cache/qsa_kv_pool.py', 'def _scatter_rows(', 'qsa_scatter.py')

    update_runtime_file(
        'mem_cache/qsa_kv_pool.py',
        '    for i in range(loc.shape[0]):\n        buffer[loc[i]] = values[i]\n',
        QSA_DISPATCH,
    )

    if w4a8_moe:
        module = "layers/quantization/slimquant_w4a8_marlin.py"
        insert(module, "def _patch_moe_c_align_non_cub_to_triton() -> None:", "moe_align.py")
        update_runtime_file(module, ORIGINAL_ALIGN, MOE_DISPATCH)

    for path, text in changes.items():
        compile(text, str(path), "exec")
    for path, text in changes.items():
        with NamedTemporaryFile(mode="w", encoding="utf-8", dir=path.parent, delete=False) as out:
            out.write(text)
        try:
            os.chmod(out.name, stat.S_IMODE(path.stat().st_mode))
            os.replace(out.name, path)
        finally:
            Path(out.name).unlink(missing_ok=True)
    print(f"BW1000 Qwen runtime patch applied to {len(changes)} files")


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--w4a8-moe", action="store_true", help="Optimize small EP4 AITER routes for W4A8")
    args = parser.parse_args(argv)
    installed = version("sglang")
    if installed != EXPECTED_BUILD:
        raise SystemExit(f"Unsupported Hygon SGLang build {installed}, expected {EXPECTED_BUILD}")
    apply(Path(find_spec("sglang").origin).parent / "srt", w4a8_moe=args.w4a8_moe)


if __name__ == "__main__":
    main()
