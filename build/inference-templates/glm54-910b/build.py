#!/usr/bin/env python3
"""Rebuild or verify the offline GLM-5.4 Ascend 910B pre-start asset archive."""
import argparse
import gzip
import hashlib
import io
from pathlib import Path
import tarfile

HERE = Path(__file__).resolve().parent
ASSET = (
    HERE.parents[2]
    / "internal/server/inferencecatalog/seed/catalog/models/zai-org/glm-5.4"
    / "assets/runtime-910b-dflash2.tar.gz"
)

DIFF_ENTRIES = (
    ("models/glm54/config.py", "01_glm54_config.diff"),
    ("models/glm54/model.py", "02_glm54_model.diff"),
    ("models/glm54/multimodal.py", "03_glm54_multimodal.diff"),
    ("models/glm54/cache_config.py", "04_glm54_cache_config.diff"),
    ("worker/v2/model_runner.py", "05_v2_model_runner.diff"),
    ("models/qwen3_dflash2.py", "06_qwen3_dflash2.diff"),
    ("ops/fused_moe/token_dispatcher.py", "07_token_dispatcher.diff"),
    ("worker/v2/spec_decode/dflash/speculator.py", "08_dflash_speculator.diff"),
    ("distributed/kv_transfer/kv_pool/kv_offload/native/offloading_connector.py", "09_offloading_connector.diff"),
)


def split_combined_patch(source: bytes) -> dict[str, bytes]:
    marker = b"--- a/vllm_ascend/"
    chunks = source.split(marker)
    if len(chunks) != len(DIFF_ENTRIES) + 1 or chunks[0].strip():
        raise ValueError(
            f"Expected {len(DIFF_ENTRIES)} diffs in glm54_ascend_910b.patch, "
            f"found {len(chunks) - 1}"
        )
    by_rel: dict[str, bytes] = {}
    for chunk in chunks[1:]:
        first_line = chunk.split(b"\n", 1)[0].decode("utf-8").strip()
        by_rel[first_line] = marker + chunk

    entries: dict[str, bytes] = {}
    for rel, diff_name in DIFF_ENTRIES:
        if rel not in by_rel:
            raise ValueError(f"Missing diff for vllm_ascend/{rel}")
        entries[diff_name] = by_rel[rel]
    return entries


def build_archive_bytes() -> bytes:
    patch_bytes = (HERE / "glm54_ascend_910b.patch").read_text(encoding="utf-8").encode("utf-8")
    apply_bytes = (HERE / "apply.py").read_text(encoding="utf-8").encode("utf-8")
    entries = {"apply.py": apply_bytes}
    entries.update(split_combined_patch(patch_bytes))

    blob = io.BytesIO()
    with gzip.GzipFile(fileobj=blob, mode="wb", mtime=0, compresslevel=9) as gz:
        with tarfile.open(fileobj=gz, mode="w", format=tarfile.USTAR_FORMAT) as tar:
            for name in sorted(entries):
                data = entries[name]
                member = tarfile.TarInfo(name)
                member.mode = 0o644
                member.size = len(data)
                member.mtime = 0
                member.uid = 0
                member.gid = 0
                member.uname = ""
                member.gname = ""
                tar.addfile(member, io.BytesIO(data))
    return blob.getvalue()


def main() -> None:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--check", action="store_true", help="Verify checked-in archive matches rebuild")
    args = parser.parse_args()

    data = build_archive_bytes()
    digest = hashlib.sha256(data).hexdigest()

    if args.check:
        if not ASSET.is_file():
            raise SystemExit(f"Missing asset archive: {ASSET}")
        current = ASSET.read_bytes()
        if current != data:
            raise SystemExit(
                f"Asset mismatch for {ASSET}: checked-in SHA-256 "
                f"{hashlib.sha256(current).hexdigest()} != rebuilt {digest}"
            )
        print(f"OK {digest}  {len(data)} bytes  {ASSET.name}")
        return

    ASSET.parent.mkdir(parents=True, exist_ok=True)
    ASSET.write_bytes(data)
    print(f"{digest}  {len(data)} bytes  {ASSET.name}")


if __name__ == "__main__":
    main()
