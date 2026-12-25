#!/usr/bin/env python3
"""Build the deterministic Ascend 910B vLLM-Ascend runtime patch archive for Hy4.1-flash."""

import argparse
import gzip
import hashlib
import io
from pathlib import Path
import sys
import tarfile

HERE = Path(__file__).resolve().parent
REPO_ROOT = HERE.parents[2]
DEFAULT_TARGETS = [
    REPO_ROOT
    / "internal/server/inferencecatalog/seed/catalog/models/tencent/hy4.1-flash/assets/hy41-flash-ascend-910b.tar.gz",
]


def iter_payload_files() -> list[tuple[str, Path]]:
    entries: list[tuple[str, Path]] = [("apply_patch.py", HERE / "apply_patch.py")]
    for sub in ("files", "patches"):
        root = HERE / sub
        if not root.is_dir():
            continue
        for path in sorted(root.rglob("*")):
            if path.is_file() and "__pycache__" not in path.parts and not path.name.endswith(".pyc"):
                entries.append((path.relative_to(HERE).as_posix(), path))
    entries.sort(key=lambda item: item[0])
    return entries


def build_bytes() -> bytes:
    """Return deterministic gzip-compressed USTAR archive of the Hy4.1-flash 910B overlay."""
    buf = io.BytesIO()
    with gzip.GzipFile(filename="", mode="wb", fileobj=buf, mtime=0) as gz:
        with tarfile.open(fileobj=gz, mode="w", format=tarfile.USTAR_FORMAT) as tar:
            for arcname, path in iter_payload_files():
                content = path.read_bytes()
                info = tarfile.TarInfo(arcname)
                info.size = len(content)
                info.mode = 0o755 if arcname == "apply_patch.py" else 0o444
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
        print(f"{digest}  {len(data)}  {target.relative_to(REPO_ROOT)}")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
