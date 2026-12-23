#!/usr/bin/env python3
"""Build the deterministic Ovis2.5 PPU tokenizer overlay asset archives."""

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
    / "internal/server/inferencecatalog/seed/catalog/models/ath-maas/ovis2.5-9b/assets/ovis2.5-tokenizer-overlay.tar.gz",
    REPO_ROOT
    / "internal/server/inferencecatalog/seed/catalog/models/ath-maas/ovis2.5-9b-ppu/assets/ovis2.5-tokenizer-overlay.tar.gz",
]


def build_bytes() -> bytes:
    """Return a deterministic gzip-compressed USTAR archive of the overlay script."""
    files = {
        "ovis2.5_tokenizer_overlay.py": (
            HERE / "ovis2.5_tokenizer_overlay.py"
        ).read_bytes(),
    }
    buf = io.BytesIO()
    with gzip.GzipFile(filename="", mode="wb", fileobj=buf, mtime=0) as gz:
        with tarfile.open(fileobj=gz, mode="w", format=tarfile.USTAR_FORMAT) as tar:
            for name, content in sorted(files.items()):
                info = tarfile.TarInfo(name)
                info.size = len(content)
                info.mode = 0o644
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
        help="Verify committed asset archives match the deterministic build output.",
    )
    parser.add_argument(
        "--output",
        type=Path,
        action="append",
        help="Target archive path(s); defaults to both built-in Ovis2.5 catalog asset paths.",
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
