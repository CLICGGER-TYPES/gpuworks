#!/usr/bin/env python3
"""GPUWORKS callable adapter for Project Maya's DeepSeek engine (maya-ds4).

The platform starts the container as

    gpuworks-entrypoint.sh --model <model mount> --host <bind> --port <api port>
        --served-model-name <name> [template args] [user args]

and this script turns that into Maya's own two steps, which `maya.py` setup does
interactively (it cannot run here: it needs nvcc, compiles and calibrates):

  1. tools/ds4/pack_gguf.py writes the *pack*, the engine's index of the model
     files (the weights stay where they are), into a writable state folder;
  2. serve/server.py --engine maya --config <json> runs the OpenAI-compatible
     server, which starts maya-ds4 and listens only once the engine is READY.

Model layout (the Hugging Face repository peasantsmith/DeepSeek-V4.1-Flash-1214-Maya-GGUF):

    <model>/Maya-XS/*-0000N-of-0000M.gguf   model shards (and the Engram tables)
    <model>/dspark/dspark-xs2.{json,bin}    DSpark drafter           (optional)
    <model>/vision/vision.{json,bin}        vision tower, BF16       (optional)

Options of this adapter (everything else is handed to maya-ds4 unchanged):

  --model PATH             the model mount (the first --model that is a path)
  --host HOST --port PORT  where the server listens
  --served-model-name N    name of the model in /v1/models. The DeepSeek 1214
                           prompt encoder is chosen by "1214" in the name, the
                           model folder or the GGUF's general.name; a name
                           without it gets the model's own, deepseek-v4.1-flash-1214
  --max-context N          context tokens per conversation (aliases --context,
                           --context-length, --max-model-len); default 16384
  --parallel N             conversations decoded together, 1..8; default 1
                           (KV is about 1126 B x context x cards x parallel)
  --dspark on|off|none     the DSpark drafter. on: speculate; off and none:
                           the drafter is not loaded; default none (upstream's
                           setup writes none until its calibration finds that
                           drafting pays - with most experts on CPU or SSD it
                           can be slower)
  --vision on|off          the vision tower (about 1 GB of RAM); default: on
                           when the model has a vision/ folder
  --api-key KEY            require this key on /v1/*
  --state-dir DIR          writable folder for packs, configs and logs; default
                           $GPUWORKS_MAYA_STATE or /var/cache/maya
  --gpu / --gpus           ignored: the cards are the ones the platform assigned
                           (CUDA_VISIBLE_DEVICES), the engine uses all of them
  anything else            engine arguments of maya-ds4 (--vram-experts, --reserve-mib,
                           --cpu-threads, --ssd-cache, --mmap-experts, --prefill-chunk,
                           ...); the last one wins over the adapter's own (--tp,
                           --threads, --cpu-threads)

CPU threads: when the container's cgroup CPU quota (cpu.max, or cpu.cfs_quota_us on
cgroup v1) is below half the CPUs the container can see, the adapter passes
--cpu-threads <quota>. The engine otherwise sizes its CPU lane from the visible
CPUs (up to half of them) and is throttled: on a 24-CPU quota with 208 visible CPUs
single-stream decode fell from ~146 to ~45 tok/s. A quota of at least half the
visible CPUs is left to the engine.

With such a quota the adapter also sets MAYA_DS4_STREAM=0 (unless the container
sets it): no expert streams from RAM over PCIe, every expert outside VRAM runs on
the CPU lane. On the first start in a fresh state directory the engine times both
lanes and, on a 24-CPU quota, kept streaming on: 11,214 experts in VRAM instead of
12,511 and single-stream decode 57-124 tok/s against 93-172 with streaming off,
same prompts (RTX 5090 96 GB, Maya-XS, DSpark, parallel 4).

Environment: MAYA_* settings set on the container reach the engine as they do
for maya.py. The adapter never writes a `gpu` key, which would override
CUDA_VISIBLE_DEVICES.
"""
from __future__ import annotations

import argparse
import hashlib
import json
import os
import re
import shutil
import subprocess
import sys
from pathlib import Path

ROOT = Path(os.environ.get("GPUWORKS_MAYA_HOME") or Path(__file__).resolve().parent)
DEFAULT_MODEL_NAME = "deepseek-v4.1-flash-1214"   # maya.py DS4_1214_MODEL_NAME
DEFAULT_CONTEXT = 16384
# upstream's QUANT_SAMPLING[("deepseek", "1214-maya-xs")] and DS4_EFFORT: the Balanced preset
SAMPLING = {"temperature": 0.6, "top_p": 0.95, "top_k": 20, "min_p": 0.0}
REASONING_EFFORT = "high"
CONTEXT_ALIASES = ("--max-context", "--context", "--context-length", "--max-model-len")
IGNORED_WITH_VALUE = ("--gpu", "--gpus")
STAMP = ".gpuworks-pack.json"
PACK_TOOL_FILES = ("tools/ds4/pack_gguf.py", "tools/ds4/chat_template.jinja")


class UsageError(SystemExit):
    def __init__(self, message: str):
        super().__init__(f"gpuworks-maya: {message}")


def say(message: str) -> None:
    print(f"[gpuworks-maya] {message}", flush=True)


# ---------------------------------------------------------------- arguments

def parse_args(argv: list[str]) -> tuple[argparse.Namespace, list[str]]:
    """The adapter's own options, and the rest in order (maya-ds4's)."""
    ap = argparse.ArgumentParser(add_help=False, allow_abbrev=False)
    ap.add_argument("--model", action="append", default=[])
    ap.add_argument("--host", default="0.0.0.0")
    ap.add_argument("--port", type=int, default=8080)
    ap.add_argument("--served-model-name", default="")
    ap.add_argument("--max-context", "--context", "--context-length", "--max-model-len", dest="max_context",
                    type=int, default=DEFAULT_CONTEXT)
    ap.add_argument("--parallel", type=int, default=1)
    ap.add_argument("--dspark", default="none")
    ap.add_argument("--vision", default=None)
    ap.add_argument("--api-key", default="")
    ap.add_argument("--state-dir", default="")
    ap.add_argument("--quant", default="")
    ap.add_argument("--gpu", "--gpus", dest="ignored_gpus", action="append", default=[])
    ns, rest = ap.parse_known_args(argv)
    return ns, rest


def flag_groups(tokens: list[str]) -> list[tuple[str, list[str]]]:
    """`--flag v1 v2 --other` -> [("--flag", [v1, v2]), ("--other", [])]. A token that
    does not start with "--" before the first flag is an error: nothing to attach it to."""
    groups: list[tuple[str, list[str]]] = []
    for tok in tokens:
        if tok.startswith("--") and len(tok) > 2:
            if "=" in tok:
                flag, _, value = tok.partition("=")
                groups.append((flag, [value]))
            else:
                groups.append((tok, []))
        elif groups:
            groups[-1][1].append(tok)
        else:
            raise UsageError(f"unexpected argument {tok!r} (engine arguments start with --)")
    return groups


def on_off(value: str, name: str) -> bool:
    v = value.strip().lower()
    if v in ("on", "yes", "true", "1"):
        return True
    if v in ("off", "no", "false", "0", "none"):
        return False
    raise UsageError(f"{name} takes on or off, not {value!r}")


def visible_gpu_count(env: dict[str, str], smi=None) -> int:
    """Cards the engine will see. CUDA_VISIBLE_DEVICES when the runtime set it to
    numbers or UUIDs, else what nvidia-smi lists, else one."""
    cvd = env.get("CUDA_VISIBLE_DEVICES", "").strip()
    if cvd and cvd.lower() not in ("all", "void", "none", "no_dev_files"):
        return len([p for p in cvd.split(",") if p.strip()])
    smi = smi or nvidia_smi_listing
    listing = smi()
    count = len([ln for ln in listing.splitlines() if ln.startswith("GPU ")])
    return max(count, 1)


def nvidia_smi_listing() -> str:
    try:
        return subprocess.run(["nvidia-smi", "-L"], capture_output=True, text=True, timeout=20).stdout
    except (OSError, subprocess.SubprocessError):
        return ""


# ------------------------------------------------------------------- layout

class Layout:
    """Where the model's parts are."""

    def __init__(self, root: Path, gguf_dir: Path, drafter: Path | None, vision: Path | None):
        self.root, self.gguf_dir, self.drafter, self.vision = root, gguf_dir, drafter, vision

    def source_files(self) -> list[Path]:
        files = sorted(self.gguf_dir.glob("*.gguf"))
        if self.drafter:
            files += [self.drafter, self.drafter.with_suffix(".bin")]
        if self.vision:
            files += [self.vision / "vision.json", self.vision / "vision.bin"]
        return [f for f in files if f.exists()]


def shard_set_complete(folder: Path) -> bool:
    """Every shard of a split GGUF is present (name-00001-of-0000N.gguf .. N); a single file counts as complete."""
    ggufs = [g.name for g in folder.glob("*.gguf")]
    split = [re.search(r"-(\d{5})-of-(\d{5})\.gguf$", n) for n in ggufs]
    split = [m for m in split if m]
    if not split:
        return bool(ggufs)
    total = int(split[0].group(2))
    return {int(m.group(1)) for m in split} == set(range(1, total + 1))


def find_layout(model: Path, quant: str = "") -> Layout:
    """<model>/Maya-XS/*.gguf (any Maya-* quant folder, or the .gguf files directly in
    <model>), with dspark/ and vision/ beside the quant folder. A repository can hold
    several quants, some of them partial: --quant names one; otherwise the only complete
    one is used."""
    if not model.is_dir():
        raise UsageError(f"the model folder {model} does not exist")
    candidates = sorted(p for p in model.iterdir() if p.is_dir() and p.name.startswith("Maya-") and any(p.glob("*.gguf")))
    if quant:
        named = [p for p in candidates if p.name == quant]
        if not named:
            raise UsageError(f"--quant {quant}: no {model}/{quant}/*.gguf (found: {', '.join(p.name for p in candidates) or 'none'})")
        candidates = named
    elif len(candidates) > 1:
        complete = [p for p in candidates if shard_set_complete(p)]
        if len(complete) != 1:
            raise UsageError(f"{model} holds more than one quant folder ({', '.join(p.name for p in candidates)}); "
                             "name one with --quant")
        candidates = complete
    if candidates and not shard_set_complete(candidates[0]):
        raise UsageError(f"{candidates[0]} is missing GGUF shards")
    if candidates:
        gguf_dir, base = candidates[0], model
    elif any(model.glob("*.gguf")):
        gguf_dir, base = model, model.parent if (model.parent / "dspark").is_dir() else model
    else:
        raise UsageError(f"no .gguf files under {model} (expected {model}/Maya-XS/*.gguf)")
    if not any(g.name.endswith(".gguf") for g in gguf_dir.glob("*.gguf")):
        raise UsageError(f"no .gguf files in {gguf_dir}")
    drafter = next(iter(sorted((base / "dspark").glob("*.json"))), None) if (base / "dspark").is_dir() else None
    vision = base / "vision" if (base / "vision" / "vision.json").is_file() else None
    return Layout(model, gguf_dir, drafter, vision)


# --------------------------------------------------------------------- pack

def tools_hash(root: Path) -> str:
    h = hashlib.sha256()
    for rel in PACK_TOOL_FILES:
        p = root / rel
        h.update(rel.encode())
        if p.is_file():
            h.update(p.read_bytes())
    return h.hexdigest()


def pack_signature(layout: Layout, root: Path) -> dict:
    """What the pack was built from. The pack holds where every tensor sits in the model
    files, so a file that changed (size or time) makes it wrong."""
    files = []
    for f in layout.source_files():
        st = f.stat()
        files.append({"path": str(f), "size": st.st_size, "mtime_ns": st.st_mtime_ns})
    return {"files": files, "tools": tools_hash(root), "drafter": bool(layout.drafter), "vision": bool(layout.vision)}


def pack_complete(pack: Path) -> bool:
    return all((pack / f).exists() for f in ("ds4.txt", "tensors.txt", "engram.bin", "tokenizer/vocab.json",
                                             "tokenizer/chat_template.jinja"))


def state_paths(state_dir: Path, model: Path) -> tuple[Path, Path, Path]:
    """(pack folder, config file, log file) for this model path. The pack names the
    model files by path, so one pack per path."""
    key = hashlib.sha256(str(model.resolve()).encode()).hexdigest()[:10]
    base = state_dir / f"{model.name or 'model'}-{key}"
    return base / "maya-ds4", base / "config.json", base / "maya.log"


def ensure_pack(layout: Layout, pack: Path, root: Path, run=subprocess.run) -> bool:
    """Build the pack unless one built from the same files is there. True when built."""
    sig = pack_signature(layout, root)
    stamp = pack / STAMP
    try:
        have = json.loads(stamp.read_text(encoding="utf-8"))
    except (OSError, ValueError):
        have = None
    if have == sig and pack_complete(pack):
        say(f"pack already built: {pack}")
        return False
    if pack.exists():
        # keep what the engine learned there (expert-profile.bin) only for a pack that is still valid
        shutil.rmtree(pack)
    pack.parent.mkdir(parents=True, exist_ok=True)
    cmd = [sys.executable, str(root / "tools/ds4/pack_gguf.py"), "--model", str(layout.gguf_dir), "--out", str(pack)]
    if layout.vision:
        cmd += ["--vision", str(layout.vision)]
    if layout.drafter:
        cmd += ["--drafter", str(layout.drafter)]
    say("indexing the model files (about a minute): " + " ".join(cmd[1:]))
    done = run(cmd, cwd=str(root))
    if done.returncode != 0:
        raise SystemExit(f"gpuworks-maya: the pack builder failed ({done.returncode})")
    if not pack_complete(pack):
        raise SystemExit(f"gpuworks-maya: the pack builder did not write a complete pack in {pack}")
    stamp.write_text(json.dumps(sig, indent=1), encoding="utf-8")
    seed_expert_profile(pack, root)
    return True


def seed_expert_profile(pack: Path, root: Path) -> Path | None:
    """The shipped most-routed-experts profile, copied into the pack when its geometry
    (layers x routed experts x 4 bytes) matches; the engine adds what this machine routes
    to it (maya.py ds4_seed_profile)."""
    src, dst = root / "data" / "expert-profile-ds4.bin", pack / "expert-profile.bin"
    if dst.exists() or not src.is_file():
        return None
    geo: dict[str, str] = {}
    try:
        for line in (pack / "ds4.txt").read_text(encoding="utf-8").splitlines():
            k, _, v = line.partition(" ")
            geo[k] = v.strip()
        want = int(geo["num_hidden_layers"]) * int(geo["n_routed_experts"]) * 4
    except (OSError, KeyError, ValueError):
        return None
    if src.stat().st_size != want:
        return None
    shutil.copyfile(src, dst)
    return dst


# ------------------------------------------------------------------- config

def cgroup_cpu_quota(root: Path = Path("/sys/fs/cgroup")) -> float | None:
    """The container's CPU quota in CPUs, or None when there is none or it cannot be read."""
    try:
        fields = (root / "cpu.max").read_text().split()
        if fields and fields[0] != "max":
            return int(fields[0]) / int(fields[1] if len(fields) > 1 else 100000)
        if fields:
            return None
    except (OSError, ValueError, ZeroDivisionError):
        pass
    for v1 in (root / "cpu", root / "cpu,cpuacct", root):
        try:
            quota = int((v1 / "cpu.cfs_quota_us").read_text())
            period = int((v1 / "cpu.cfs_period_us").read_text())
        except (OSError, ValueError):
            continue
        return quota / period if quota > 0 and period > 0 else None
    return None


def visible_cpus() -> int:
    try:
        return len(os.sched_getaffinity(0))
    except (AttributeError, OSError):
        return os.cpu_count() or 1


def quota_threads(quota: float | None, cpus: int) -> int | None:
    """--cpu-threads for a quota below half the visible CPUs (the engine's own choice can
    reach half of them), else None."""
    if quota is None or quota >= cpus / 2:
        return None
    return max(1, int(quota))


def engine_args(ns: argparse.Namespace, pack: Path, layout: Layout, extra: list[str], gpus: int,
                cpu_threads: int | None = None) -> list[str]:
    """maya-ds4's arguments in maya.py's order: --pack --max-context --tp [--threads on]
    [--vision off] --dspark, then --parallel, [--cpu-threads] and the user's. A flag given
    again replaces the adapter's value in place."""
    parallel = ns.parallel
    if not 1 <= parallel <= 8:
        raise UsageError(f"--parallel takes 1 to 8, not {parallel}")
    if ns.max_context < 1:
        raise UsageError(f"--max-context must be positive, not {ns.max_context}")
    groups: list[tuple[str, list[str]]] = [("--pack", [str(pack)]), ("--max-context", [str(ns.max_context)]),
                                           ("--tp", ["1"])]
    if gpus <= 1:
        groups.append(("--threads", ["on"]))
    vision_on = layout.vision is not None if ns.vision is None else on_off(ns.vision, "--vision")
    if vision_on and layout.vision is None:
        raise UsageError("--vision on, but the model has no vision/ folder")
    if not vision_on:
        groups.append(("--vision", ["off"]))
    groups.append(("--dspark", ["on" if on_off(ns.dspark, "--dspark") and layout.drafter else "none"]))
    groups.append(("--parallel", [str(parallel)]))
    if cpu_threads:
        groups.append(("--cpu-threads", [str(cpu_threads)]))
    managed = {f for f, _ in groups}
    for flag, values in flag_groups(extra):
        if flag in IGNORED_WITH_VALUE:
            continue
        if flag in CONTEXT_ALIASES:
            flag = "--max-context"
        if flag in managed:
            groups = [(f, values if f == flag else v) for f, v in groups]
        else:
            groups.append((flag, values))
            managed.add(flag)
    return [tok for f, v in groups for tok in [f, *v]]


def served_name(requested: str) -> str:
    """The server's model name. The 1214 prompt encoder is selected by "1214" in it (or in
    the model folder or the GGUF's general.name, which the pack records)."""
    name = requested.strip()
    return name if "1214" in name else DEFAULT_MODEL_NAME


def build_config(ns: argparse.Namespace, pack: Path, layout: Layout, extra: list[str], log: Path, gpus: int,
                 root: Path = ROOT, cpu_threads: int | None = None) -> dict:
    """The server's config JSON (maya.py write_config_ds4's schema), with no `gpu` key."""
    cfg = {"exe": str(root / "build" / "maya-ds4"),
           "args": engine_args(ns, pack, layout, extra, gpus, cpu_threads),
           "cwd": str(root),
           "tokenizer": str(pack / "tokenizer"),
           "model_name": served_name(ns.served_model_name),
           "sampling": dict(SAMPLING),
           "reasoning_effort": REASONING_EFFORT,
           "lib_dirs": [],
           "port": ns.port,
           "host": ns.host,
           "log": str(log)}
    if ns.api_key:
        cfg["api_key"] = ns.api_key
    return cfg


def server_command(ns: argparse.Namespace, config: Path, root: Path = ROOT) -> list[str]:
    venv = root / ".venv" / "bin" / "python"
    python = str(venv) if venv.exists() else sys.executable
    cmd = [python, str(root / "serve" / "server.py"), "--engine", "maya", "--config", str(config),
           "--host", ns.host, "--port", str(ns.port)]
    return cmd


def start_log_follower(log: Path, pid: int) -> None:
    """The engine's stderr goes to the config's log file only; show it in the container's
    output until the server (this process, after exec) ends."""
    try:
        subprocess.Popen(["tail", "-n", "0", "-F", f"--pid={pid}", str(log)], stdout=sys.stdout.fileno(),
                         stderr=subprocess.DEVNULL, stdin=subprocess.DEVNULL)
    except OSError as e:
        say(f"cannot follow {log} ({e}); the engine's output stays in that file")


def prepare(argv: list[str], env: dict[str, str], root: Path = ROOT, run=subprocess.run,
            cpu_quota=cgroup_cpu_quota, cpus=visible_cpus) -> tuple[list[str], dict]:
    """Everything up to the server start; returns (server command, environment)."""
    ns, extra = parse_args(argv)
    models = [m for m in ns.model if m]
    if not models:
        raise UsageError("--model <path to the model folder> is required")
    model = Path(next((m for m in models if "/" in m), models[0]))
    layout = find_layout(model, ns.quant)
    state = Path(ns.state_dir or env.get("GPUWORKS_MAYA_STATE") or "/var/cache/maya")
    pack, config, log = state_paths(state, model)
    state.mkdir(parents=True, exist_ok=True)
    ensure_pack(layout, pack, root, run=run)
    threads = quota_threads(cpu_quota(), cpus())
    cfg = build_config(ns, pack, layout, extra, log, visible_gpu_count(env), root, cpu_threads=threads)
    config.parent.mkdir(parents=True, exist_ok=True)
    config.write_text(json.dumps(cfg, indent=1), encoding="utf-8")
    if log.exists() and log.stat().st_size > 8 << 20:
        log.replace(log.with_suffix(".log.1"))
    log.touch()
    say(f"config: {config}; engine arguments: {' '.join(cfg['args'])}")
    child_env = dict(env)
    child_env["MAYA_SERVER_LOG"] = "0"          # the server's own lines stay on stdout; the engine's go to the log
    child_env.setdefault("MAYA_UPDATE_CHECK", "0")
    if threads:
        child_env.setdefault("MAYA_DS4_STREAM", "0")  # quota-bound CPU: streaming over PCIe measured slower
    if not ns.api_key:
        child_env.pop("MAYA_API_KEY", None)     # a key in the environment would lock the platform's own probes out
    return server_command(ns, config, root), child_env


def main(argv: list[str]) -> int:
    cmd, env = prepare(argv, dict(os.environ))
    log = Path(json.loads(Path(cmd[cmd.index("--config") + 1]).read_text())["log"])
    start_log_follower(log, os.getpid())
    sys.stdout.flush()
    os.chdir(ROOT)
    os.execve(cmd[0], cmd, env)
    return 0   # not reached


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
