#!/usr/bin/env python3
"""Build the deterministic YOLOX-S callable runtime archive for the built-in catalog."""

import argparse
import gzip
import hashlib
import io
from pathlib import Path
import re
import sys
import tarfile

HERE = Path(__file__).resolve().parent
REPO_ROOT = HERE.parents[2]
MODEL_DIR = REPO_ROOT / "internal/server/inferencecatalog/seed/catalog/models/megvii/yolox-s"
DEFAULT_TARGETS = [MODEL_DIR / "assets/gpuworks-yolo-runtime.tar.gz"]
SOURCE_FILES = ("yolo_serve.py", "yolox_model.py")


def build_bytes() -> bytes:
    """Return deterministic gzip-compressed USTAR archive of the YOLOX runtime."""
    buf = io.BytesIO()
    with gzip.GzipFile(filename="", mode="wb", fileobj=buf, mtime=0) as gz:
        with tarfile.open(fileobj=gz, mode="w", format=tarfile.USTAR_FORMAT) as tar:
            for name in sorted(SOURCE_FILES):
                content = (HERE / name).read_bytes()
                info = tarfile.TarInfo(name)
                info.size = len(content)
                info.mode = 0o444
                info.mtime = 0
                info.uid = 0
                info.gid = 0
                info.uname = ""
                info.gname = ""
                tar.addfile(info, io.BytesIO(content))
    return buf.getvalue()


def main(argv=None) -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument(
        "--check",
        action="store_true",
        help="Verify committed asset archive matches the deterministic build output.",
    )
    parser.add_argument(
        "--update-manifest",
        action="store_true",
        help="Update the sha256 references in model.yaml after writing the archive.",
    )
    parser.add_argument(
        "--output",
        type=Path,
        action="append",
        help="Target archive path(s); defaults to the built-in catalog asset path.",
    )
    args = parser.parse_args(argv)
    targets = args.output if args.output else DEFAULT_TARGETS
    data = build_bytes()
    digest = hashlib.sha256(data).hexdigest()

    if args.check:
        ok = True
        for target in targets:
            if not target.is_file():
                print(f"MISSING {target}", file=sys.stderr)
                ok = False
                continue
            existing = target.read_bytes()
            if existing != data:
                print(
                    f"DRIFT {target}: expected sha256={digest} ({len(data)} bytes), "
                    f"got sha256={hashlib.sha256(existing).hexdigest()} ({len(existing)} bytes)",
                    file=sys.stderr,
                )
                ok = False
        return 0 if ok else 1

    for target in targets:
        target.parent.mkdir(parents=True, exist_ok=True)
        target.write_bytes(data)
        try:
            shown = target.relative_to(REPO_ROOT)
        except ValueError:
            shown = target
        print(f"{digest}  {len(data)}  {shown}")

    if args.update_manifest:
        manifest = MODEL_DIR / "model.yaml"
        updated, count = re.subn(
            r"(file: assets/gpuworks-yolo-runtime\.tar\.gz\n\s+sha256: )[0-9a-f]{64}",
            lambda match: match[1] + digest,
            manifest.read_text(encoding="utf-8"),
        )
        if count == 0:
            raise ValueError("expected at least one gpuworks-yolo-runtime.tar.gz reference in model.yaml")
        manifest.write_text(updated, encoding="utf-8")
        print(f"updated {count} sha256 references in {manifest.relative_to(REPO_ROOT)}")

    return 0


if __name__ == "__main__":
    raise SystemExit(main())
