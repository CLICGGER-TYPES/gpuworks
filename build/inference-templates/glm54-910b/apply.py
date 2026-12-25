# SPDX-License-Identifier: Apache-2.0
"""Install the GLM-5.4 Ascend 910B DFlash2 and Triton optimizations before engine start."""
import hashlib
import importlib.util
import os
from pathlib import Path
import shutil
import subprocess
import tempfile

FILES = (
    ("models/glm54/config.py", "01_glm54_config.diff",
     "6b40cbf5330fb352c9ec10bcdf32b8ca00ed4ba5ac176e1a2f6a88122d2b5d17",
     "a66cde801484f6344c5e8e360c01c6579b8b590c56196cd733f66941c6fb290c"),
    ("models/glm54/model.py", "02_glm54_model.diff",
     "3da0c712ada2fd93a32aa5d11a9781cb781e4c13e969f9c45d89eee2ceb2de7c",
     "a2fed384d3dc7fa7ce999b79ee082ede0035c16f34afacabb00e2c0bdb88610c"),
    ("models/glm54/multimodal.py", "03_glm54_multimodal.diff",
     "f05ab6f985b8c8fee8af69fc174b5bd61927ee10320876db2809eb878dabbc39",
     "b4c97f58e0db2531692b636c21182919a76485318ca556a1e1f5cd331c79cb57"),
    ("models/glm54/cache_config.py", "04_glm54_cache_config.diff",
     "bd8a240ea98d3ac5f9f671461fdd59cbb9b9e40b40f8c634a8009982f8e96e68",
     "4442c04cc23242e240ea774577f43c12f53b242d187605700466b5c196866a3c"),
    ("worker/v2/model_runner.py", "05_v2_model_runner.diff",
     "1aefa5ad421f608b0a8187bcf60bf494a9033e8d35528cba686899d64fd4f228",
     "342b3024af1612c53e64aee85b300a111c0fdb742e3f2de6309ed3accc946b0c"),
    ("models/qwen3_dflash2.py", "06_qwen3_dflash2.diff",
     "4f5fb33350d8b8c6202fc11eefa44e9c97c58451b1c344d06032291783eeeec2",
     "8704b767cedc605a9a26cc211664805fc217f4f624a1f1ed37f6277e6816e567"),
    ("ops/fused_moe/token_dispatcher.py", "07_token_dispatcher.diff",
     "d0b47fb69615c58e5dac10f04c340211d1bc916ef04c2d448bda96b44217b6d7",
     "9b1d257570d218ed075d2a94f28aaf507c9327dd710d77edfbb58deaf74de50b"),
    ("worker/v2/spec_decode/dflash/speculator.py", "08_dflash_speculator.diff",
     "42de3440185e2a773f6148a7842299579d3cd4cfead3c807430adb23ef2e5555",
     "82d34214e4fc50473cca099fb3e76c25b38117da5bf6a383d769abad8eb89f91"),
    ("distributed/kv_transfer/kv_pool/kv_offload/native/offloading_connector.py", "09_offloading_connector.diff",
     "53c5f32380d0e613ea180139ee74f4af5e5daab4760d3097718ace5d4d944b36",
     "0e2c08d0be9e34b7236c696329fd6dd16af4f774fe4930625b6e54084803def8"),
)


def digest(path: Path) -> str:
    return hashlib.sha256(path.read_bytes()).hexdigest()


def _resolve_package_root() -> Path:
    spec = importlib.util.find_spec("vllm_ascend")
    if spec is None or spec.origin is None:
        raise SystemExit("Unable to locate installed vllm_ascend package")
    return Path(spec.origin).parent


def apply_patches(package: Path, patch_dir: Path) -> int:
    pending = []
    for relative, patch_name, original, patched in FILES:
        target = package / relative
        if not target.is_file():
            raise SystemExit(f"Missing vllm_ascend source file: {target}")
        actual = digest(target)
        if actual == patched:
            continue
        if actual != original:
            raise SystemExit(
                f"Unsupported vllm_ascend source {target}: SHA-256 {actual} "
                f"(expected {original})"
            )
        pending.append((target, patch_dir / patch_name, patched))

    for target, patch_file, patched in pending:
        with tempfile.TemporaryDirectory(dir=target.parent) as tmp:
            candidate = Path(tmp) / target.name
            shutil.copy2(target, candidate)
            subprocess.run(
                ["patch", "--batch", "--forward", "--fuzz=0", str(candidate), str(patch_file)],
                check=True,
            )
            if digest(candidate) != patched:
                raise SystemExit(
                    f"Unexpected patch result for {target}: got {digest(candidate)}, "
                    f"expected {patched}"
                )
            os.replace(candidate, target)
        pycache = target.parent / "__pycache__"
        if pycache.is_dir():
            for pyc in pycache.glob(f"{target.stem}.*.pyc"):
                pyc.unlink(missing_ok=True)
    return len(pending)


def main() -> None:
    applied = apply_patches(_resolve_package_root(), Path(__file__).resolve().parent)
    print(f"glm54-910b patch applied ({applied} file(s) updated, {len(FILES) - applied} already patched)")


if __name__ == "__main__":
    main()
