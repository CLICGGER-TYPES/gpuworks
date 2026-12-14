#!/usr/bin/env python3
"""Fetch pinned upstream Qwen4Exp files and apply the MUSA mp_22 patch.

Each downloaded file is verified against its pinned SHA-256 in
qwen4_upstream_manifest.json before qwen4_musa_mp22.patch is applied.
"""
from __future__ import annotations

import concurrent.futures
import hashlib
import json
import os
import pathlib
import shutil
import subprocess
import sys
import time
import urllib.request

RAW_DEFAULT = "https://raw.githubusercontent.com"


def fetch_with_retry(url: str, expected_sha256: str, retries: int = 4) -> bytes:
    last_err: Exception | None = None
    for attempt in range(1, retries + 1):
        try:
            req = urllib.request.Request(url, headers={"User-Agent": "gpuworks-runner-build"})
            with urllib.request.urlopen(req, timeout=30) as resp:
                data = resp.read()
            actual = hashlib.sha256(data).hexdigest()
            if actual != expected_sha256:
                raise ValueError(f"sha256 mismatch for {url}: got {actual}, want {expected_sha256}")
            return data
        except Exception as err:
            last_err = err
            if attempt < retries:
                time.sleep(attempt * 2)
    raise RuntimeError(f"failed to fetch {url} after {retries} attempts: {last_err}")


def main() -> None:
    if len(sys.argv) != 2:
        raise SystemExit(f"usage: {sys.argv[0]} <dest-dir>")
    src_dir = pathlib.Path(__file__).resolve().parent
    dest_dir = pathlib.Path(sys.argv[1]).resolve()
    raw_base = os.environ.get("GITHUB_RAW_BASE", RAW_DEFAULT).rstrip("/")

    manifest = json.loads((src_dir / "qwen4_upstream_manifest.json").read_text(encoding="utf-8"))
    if dest_dir.exists():
        shutil.rmtree(dest_dir)
    dest_dir.mkdir(parents=True, exist_ok=True)

    def download_entry(entry: dict[str, str]) -> str:
        rel = entry["path"]
        url = entry["url"]
        if raw_base != RAW_DEFAULT and url.startswith(RAW_DEFAULT):
            url = raw_base + url[len(RAW_DEFAULT):]
        data = fetch_with_retry(url, entry["sha256"])
        out = dest_dir / rel
        out.parent.mkdir(parents=True, exist_ok=True)
        out.write_bytes(data)
        return rel

    entries = manifest["files"]
    with concurrent.futures.ThreadPoolExecutor(max_workers=8) as ex:
        fetched = list(ex.map(download_entry, entries))
    print(f"[OK]   Fetched and verified {len(fetched)} pinned upstream files")

    patch_path = src_dir / "qwen4_musa_mp22.patch"
    subprocess.run(
        ["patch", "-p1", "--batch", "--forward", "-d", str(dest_dir), "-i", str(patch_path)],
        check=True,
    )
    print(f"[OK]   Applied {patch_path.name}")

    shutil.copy2(src_dir / "qsa_prepare_musa.py", dest_dir / "qsa_prepare_musa.py")
    print("[OK]   Installed qsa_prepare_musa.py")


if __name__ == "__main__":
    main()
