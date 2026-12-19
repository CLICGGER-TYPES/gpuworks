"""Build the K100 AI Engram setup asset reproducibly."""

import argparse
import gzip
import hashlib
import io
from pathlib import Path
import tarfile

HERE = Path(__file__).resolve().parent
ASSET = (HERE.parents[2] / "internal/server/inferencecatalog/seed/catalog/models"
         / "deepseek-ai/deepseek-v4.1-flash-1214/assets/k100-engram.tar.gz")


def build():
    script = HERE / "prepare_engram.py"
    data = script.read_bytes().replace(b"\r\n", b"\n")
    compile(data, script.name, "exec")
    out = io.BytesIO()
    with gzip.GzipFile(fileobj=out, mode="wb", mtime=0, compresslevel=9) as zipped:
        with tarfile.open(fileobj=zipped, mode="w") as archive:
            entry = tarfile.TarInfo(script.name)
            entry.size = len(data)
            archive.addfile(entry, io.BytesIO(data))
    return out.getvalue()


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--check", action="store_true")
    args = parser.parse_args()
    data = build()
    if args.check:
        if ASSET.read_bytes() != data:
            raise SystemExit("rebuild k100-engram.tar.gz and update model.yaml")
    else:
        ASSET.write_bytes(data)
    print(hashlib.sha256(data).hexdigest(), len(data))
