"""Pack an exported Hub snapshot without contacting the Hub or handling keys.

Run with Python 3 and a directory containing signed streams and releases.
GPUWorks verifies the publisher, signatures, freshness and all files on import.
"""

import argparse
import base64
import hashlib
import io
import json
from pathlib import Path
import re
import zipfile

LIMIT = 128 << 20
DOCUMENT_LIMIT = 16 << 20


def pack(source: Path) -> bytes:
    root = source.resolve(strict=True)
    total = 0
    data = io.BytesIO()

    def add(name: str) -> bytes:
        nonlocal total
        path = root / name
        if path.resolve(strict=True) != path or not path.is_file():
            raise ValueError(f"expected a regular file at {name}")
        with path.open("rb") as src:
            raw = src.read(DOCUMENT_LIMIT + 1)
        total += len(raw)
        if not raw or len(raw) > DOCUMENT_LIMIT or total > LIMIT:
            raise ValueError(f"empty file or size limit exceeded at {name}")
        archive.writestr(zipfile.ZipInfo(name), raw)
        return raw

    # Select only the signed stream files and the exact release pairs. A
    # working directory can also contain trust.json or unrelated releases.
    with zipfile.ZipFile(data, "w") as archive:
        add("keys.json")
        add("revocations.json")
        envelope = json.loads(add("index.json"))
        index = json.loads(base64.urlsafe_b64decode(envelope["payload"] + "==="))
        plans = index["plans"]
        if not isinstance(plans, list) or 3 + 2 * len(plans) > 10000:
            raise ValueError("invalid number of catalog entries")
        seen = set()
        for plan in plans:
            release, kind = plan["release_id"], plan["format"]
            if not re.fullmatch(r"[A-Za-z0-9][A-Za-z0-9._+-]{0,127}", release) or release in seen:
                raise ValueError("invalid or duplicate release ID")
            seen.add(release)
            if kind not in ("yaml", "tar.gz"):
                raise ValueError("unknown release format")
            add(f"releases/{release}/manifest.json")
            raw = add(f"releases/{release}/template.{kind}")
            if len(raw) != plan["size"] or "sha256:" + hashlib.sha256(raw).hexdigest() != plan["file_sha"]:
                raise ValueError(f"original does not match the index for {release}")
    if data.tell() > LIMIT:
        raise ValueError("archive exceeds 128 MiB")
    return data.getvalue()


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("source", type=Path)
    parser.add_argument("output", type=Path)
    args = parser.parse_args()
    try:
        data = pack(args.source)
        with args.output.open("xb") as out:
            out.write(data)
    except (OSError, KeyError, TypeError, ValueError) as error:
        parser.error(str(error))


if __name__ == "__main__":
    main()
