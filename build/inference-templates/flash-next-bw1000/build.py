"""Build the pinned Hygon SGLang patch for Qwen3.8-Flash-Next."""
import argparse
import gzip
import hashlib
import io
from pathlib import Path
import tarfile


HERE = Path(__file__).resolve().parent
ASSETS = (HERE.parents[2] / "internal/server/inferencecatalog/seed/catalog"
          / "models/qwen/qwen3.8-flash-next/assets")
OUTPUT = ASSETS / "qwen38-bw1000-patch.tar.gz"
FILES = ("apply_patch.py", "hc_mix.py", "moe_align.py", "qsa_scatter.py")


def build():
    """Ignore file owner, timestamps, umask and checkout line endings."""
    buf = io.BytesIO()
    with gzip.GzipFile(filename="", fileobj=buf, mode="wb", mtime=0, compresslevel=9) as gz:
        with tarfile.open(mode="w", fileobj=gz, format=tarfile.USTAR_FORMAT) as archive:
            for name in FILES:
                source = (HERE / name).read_text(encoding="utf-8")
                compile(source, name, "exec")
                payload = source.encode("utf-8")
                member = tarfile.TarInfo(name)
                member.mode = 0o644
                member.size = len(payload)
                archive.addfile(member, io.BytesIO(payload))
    return buf.getvalue()


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--check", action="store_true", help="verify the committed asset without writing")
    args = parser.parse_args()
    data = build()
    if args.check:
        if not OUTPUT.is_file() or OUTPUT.read_bytes() != data:
            raise SystemExit(f"Rebuild {OUTPUT.name} and update its size and digest in model.yaml")
    else:
        OUTPUT.parent.mkdir(exist_ok=True)
        OUTPUT.write_bytes(data)
    print(OUTPUT.name, len(data), hashlib.sha256(data).hexdigest())


if __name__ == "__main__":
    main()
