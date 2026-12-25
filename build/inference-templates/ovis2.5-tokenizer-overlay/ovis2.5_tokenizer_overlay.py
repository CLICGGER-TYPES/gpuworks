"""Build a writable Ovis2.5 model view with the required tokenizer tokens.

The model mount is read-only. vLLM's Ovis2_5Processor requires the eight Ovis
special tokens to be visible through the tokenizer. Transformers 5 only falls
back from ``additional_special_tokens`` to ``extra_special_tokens`` when the
latter is absent or falsy; a populated mapping replaces that fallback with
named model-specific tokens. This helper copies only ``tokenizer_config.json``
into a /tmp model view, symlinks every other top-level entry, and repairs the
token list. It fails loudly on missing or invalid inputs and is idempotent
across container restarts.
"""

import json
import os
from pathlib import Path
import sys
import tempfile

REQUIRED_TOKENS = (
    "<image>",
    "<video>",
    "<ovis_visual_atom>",
    "<ovis_image_start>",
    "<ovis_image_end>",
    "<ovis_video_start>",
    "<ovis_video_end>",
    "<|image_pad|>",
)
DEFAULT_SOURCE = "/model"
DEFAULT_DESTINATION = "/tmp/gpuworks-ovis2.5-model"


def _normalize_token_list(value, key):
    if value is None:
        value = []
    if not isinstance(value, list):
        raise ValueError(f"{key} must be a list, got {type(value).__name__}")
    merged = []
    for token in value:
        if not isinstance(token, str):
            raise ValueError(f"{key} contains a non-string token: {token!r}")
        if token not in merged:
            merged.append(token)
    return merged


def _merge_tokens(config, key):
    merged = _normalize_token_list(config.get(key), key)
    for token in REQUIRED_TOKENS:
        if token not in merged:
            merged.append(token)
    return merged


def repair_config(config):
    if not isinstance(config, dict):
        raise ValueError("tokenizer_config.json must contain a JSON object")
    tokens = _merge_tokens(config, "additional_special_tokens")
    extra = config.get("extra_special_tokens", {})
    if isinstance(extra, dict):
        if extra:
            # Transformers 5 treats a non-empty mapping as named special-token
            # attributes and does not fall back to additional_special_tokens.
            # We cannot safely synthesize named attributes without knowing the
            # checkpoint's intended model-specific names.
            raise ValueError(
                "non-empty extra_special_tokens mapping is unsupported; "
                "expected a token list"
            )
        config.pop("extra_special_tokens", None)
    elif isinstance(extra, list):
        merged = _normalize_token_list(extra, "extra_special_tokens")
        for token in tokens:
            if token not in merged:
                merged.append(token)
        config["extra_special_tokens"] = merged
    elif extra is None:
        config.pop("extra_special_tokens", None)
    else:
        raise ValueError(
            "extra_special_tokens must be a list or object, got "
            f"{type(extra).__name__}"
        )
    config["additional_special_tokens"] = tokens
    return config


def build_view(source, destination):
    source = Path(os.path.abspath(source))
    destination = Path(os.path.abspath(destination))
    source_config = source / "tokenizer_config.json"
    try:
        raw = source_config.read_text(encoding="utf-8")
    except FileNotFoundError as exc:
        raise ValueError(f"missing tokenizer_config.json in {source}") from exc
    try:
        config = json.loads(raw)
    except json.JSONDecodeError as exc:
        raise ValueError(f"invalid tokenizer_config.json: {exc}") from exc
    repair_config(config)

    destination.mkdir(parents=True, exist_ok=True)
    source_names = set()
    for entry in source.iterdir():
        source_names.add(entry.name)
        target = destination / entry.name
        if entry.name == "tokenizer_config.json":
            continue
        if target.is_symlink() or target.exists():
            if target.is_dir() and not target.is_symlink():
                raise ValueError(f"unexpected directory in writable view: {target}")
            target.unlink()
        os.symlink(entry, target)

    for entry in destination.iterdir():
        if entry.name not in source_names and entry.name != "tokenizer_config.json":
            if entry.is_dir() and not entry.is_symlink():
                raise ValueError(f"unexpected directory in writable view: {entry}")
            entry.unlink()

    payload = json.dumps(config, ensure_ascii=False, separators=(",", ":")) + "\n"
    with tempfile.NamedTemporaryFile(
        mode="w", encoding="utf-8", dir=destination, delete=False
    ) as staged:
        temporary = Path(staged.name)
        staged.write(payload)
        staged.flush()
        os.fsync(staged.fileno())
    os.replace(temporary, destination / "tokenizer_config.json")
    return destination


def main(argv):
    source = argv[1] if len(argv) > 1 else DEFAULT_SOURCE
    destination = argv[2] if len(argv) > 2 else DEFAULT_DESTINATION
    try:
        build_view(source, destination)
    except Exception as exc:
        print(f"ovis2.5 tokenizer overlay: {exc}", file=sys.stderr)
        return 1
    print(f"ovis2.5 tokenizer overlay: prepared {destination}")
    return 0


if __name__ == "__main__":
    raise SystemExit(main(sys.argv))
