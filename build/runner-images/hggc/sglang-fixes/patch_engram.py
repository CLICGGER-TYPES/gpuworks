#!/usr/bin/env python3
"""Fix 1: Engram shared/per_node memfd host/cgroup OOM guard & deadlock-safe registration."""

import py_compile
from pathlib import Path

from _common import prepare_patch_target

ENGRAM_MARKER_V2 = "# [GPUWORKS-HGGC-FIX1] shmem OOM guard (v2)"
ENGRAM_OLD_MARKERS = ("# [GPUWORKS-HGGC-FIX1] shmem OOM guard",)


def patch_engram(sgl: Path, allow_missing: bool = False, create_backup: bool = True) -> None:
    path = sgl / "srt/layers/engram.py"
    if not path.is_file():
        if allow_missing:
            print("[SKIP] %s not present (older SGLang)" % path)
            return
        raise FileNotFoundError(str(path))
    if prepare_patch_target(path, ENGRAM_MARKER_V2, ENGRAM_OLD_MARKERS, create_backup=create_backup):
        print(f"[SKIP] {path} already patched (Fix 1 v2)")
        return
    src = path.read_text(encoding="utf-8")

    helper_anchor = "class _HostTable:"
    if src.count(helper_anchor) != 1:
        raise RuntimeError(f"Expected exactly 1 occurrence of {helper_anchor!r} in {path}, found {src.count(helper_anchor)}")

    helper_code = '''# [GPUWORKS-HGGC-FIX1] shmem OOM guard (v2)
def _hggc_read_cgroup_stat_field(stat_path: str, field_names) -> int:
    """Read the first matching integer field from a cgroup memory.stat file."""
    try:
        with open(stat_path, "r", encoding="utf-8") as fh:
            values = {}
            for line in fh:
                parts = line.split()
                if len(parts) >= 2 and parts[1].isdigit():
                    values[parts[0]] = int(parts[1])
            for name in field_names:
                if name in values:
                    return values[name]
    except OSError:
        pass
    return 0


def _hggc_available_host_mem_bytes(
    meminfo_path: str = "/proc/meminfo",
    cg2_dir: str = "/sys/fs/cgroup",
    cg1_dir: str = "/sys/fs/cgroup/memory",
) -> int:
    """Return min(host MemAvailable, cgroup remaining + reclaimable file cache) in bytes, or -1."""
    limits = []
    try:
        with open(meminfo_path, "r", encoding="utf-8") as f:
            for line in f:
                if line.startswith("MemAvailable:"):
                    limits.append(int(line.split()[1]) * 1024)
                    break
    except OSError:
        pass
    # cgroup v2: add back reclaimable inactive_file from memory.stat, capped at memory.max
    try:
        with open(os.path.join(cg2_dir, "memory.max"), "r", encoding="utf-8") as f:
            max_s = f.read().strip()
        if max_s.isdigit():
            limit_v2 = int(max_s)
            with open(os.path.join(cg2_dir, "memory.current"), "r", encoding="utf-8") as f:
                cur_v2 = int(f.read().strip())
            reclaim_v2 = _hggc_read_cgroup_stat_field(
                os.path.join(cg2_dir, "memory.stat"), ("inactive_file",)
            )
            limits.append(min(limit_v2, max(0, limit_v2 - cur_v2 + reclaim_v2)))
    except (OSError, ValueError):
        pass
    # cgroup v1: add back reclaimable total_inactive_file from memory.stat, capped at limit
    try:
        with open(os.path.join(cg1_dir, "memory.limit_in_bytes"), "r", encoding="utf-8") as f:
            lim_s = f.read().strip()
        with open(os.path.join(cg1_dir, "memory.usage_in_bytes"), "r", encoding="utf-8") as f:
            use_s = f.read().strip()
        if lim_s.isdigit() and use_s.isdigit() and int(lim_s) < (1 << 60):
            limit_v1 = int(lim_s)
            use_v1 = int(use_s)
            reclaim_v1 = _hggc_read_cgroup_stat_field(
                os.path.join(cg1_dir, "memory.stat"), ("total_inactive_file", "inactive_file")
            )
            limits.append(min(limit_v1, max(0, limit_v1 - use_v1 + reclaim_v1)))
    except (OSError, ValueError):
        pass
    return min(limits) if limits else -1


def _hggc_prefault_mmap_chunks(mm: mmap.mmap, nbytes: int, chunk_bytes: int = 64 * 1024 * 1024) -> None:
    """Touch every page of an mmap in bounded chunks to avoid a single huge fault spike."""
    buf = np.frombuffer(mm, dtype=np.uint8)
    step = mmap.PAGESIZE
    for off in range(0, nbytes, chunk_bytes):
        end = min(nbytes, off + chunk_bytes)
        buf[off:end:step] = 0


def _hggc_static_host_mem_limit_bytes(
    meminfo_path: str = "/proc/meminfo",
    cg2_dir: str = "/sys/fs/cgroup",
    cg1_dir: str = "/sys/fs/cgroup/memory",
) -> int:
    """Return static MemTotal bounded by cgroup v2/v1 hard limit (identical across ranks)."""
    limits = []
    try:
        with open(meminfo_path, "r", encoding="utf-8") as fh:
            for line in fh:
                if line.startswith("MemTotal:"):
                    limits.append(int(line.split()[1]) * 1024)
                    break
    except OSError:
        pass
    try:
        with open(os.path.join(cg2_dir, "memory.max"), "r", encoding="utf-8") as fh:
            max_s = fh.read().strip()
        if max_s.isdigit():
            limits.append(int(max_s))
    except OSError:
        pass
    try:
        with open(os.path.join(cg1_dir, "memory.limit_in_bytes"), "r", encoding="utf-8") as fh:
            lim_s = fh.read().strip()
        if lim_s.isdigit() and int(lim_s) < (1 << 60):
            limits.append(int(lim_s))
    except OSError:
        pass
    return min(limits) if limits else -1


def _hggc_broadcast_error_or_raise(err_msg, group, src: int = 0) -> None:
    """Coordinate a rank-local error check across group so peer ranks never hang in barrier()."""
    world_size = getattr(group, "world_size", 1) if group is not None else 1
    if world_size > 1 and group is not None:
        if hasattr(group, "broadcast_object"):
            err_msg = group.broadcast_object(err_msg, src=src)
        elif getattr(group, "cpu_group", None) is not None:
            _box = [err_msg]
            _ranks = getattr(group, "ranks", None)
            _global_src = _ranks[src] if _ranks else src
            torch.distributed.broadcast_object_list(_box, src=_global_src, group=group.cpu_group)
            err_msg = _box[0]
        elif getattr(group, "device_group", None) is not None:
            _box = [err_msg]
            _ranks = getattr(group, "ranks", None)
            _global_src = _ranks[src] if _ranks else src
            torch.distributed.broadcast_object_list(_box, src=_global_src, group=group.device_group)
            err_msg = _box[0]
    if err_msg:
        raise RuntimeError(err_msg)


def _hggc_register_host_table(data_ptr: int, nbytes: int, group, is_shared: bool) -> None:
    """Register Engram host memfd; serialize on tight-RAM hosts, auto-parallelize on >=4x RAM hosts."""
    mode = os.environ.get("SGLANG_ENGRAM_SERIAL_HOST_REGISTER", "auto").strip().lower()
    if mode in ("0", "false", "no", "off"):
        serial = False
    elif mode in ("1", "true", "yes", "on"):
        serial = is_shared
    else:
        # Rank-consistent static decision (all ranks see identical MemTotal / cgroup max).
        static_lim = _hggc_static_host_mem_limit_bytes()
        serial = is_shared and (static_lim <= 0 or static_lim < int(nbytes * 4))
    world_size = getattr(group, "world_size", 1) if group is not None else 1
    rank = getattr(group, "rank_in_group", 0) if group is not None else 0
    if serial and world_size > 1:
        for r in range(world_size):
            _reg_err = None
            if rank == r:
                try:
                    err = torch.cuda.cudart().cudaHostRegister(data_ptr, nbytes, 0)
                    if int(err) != 0:
                        _reg_err = f"cudaHostRegister({nbytes} bytes) failed on rank {r}: {err}"
                except Exception as _exc:
                    _reg_err = f"cudaHostRegister({nbytes} bytes) raised on rank {r}: {_exc}"
            _hggc_broadcast_error_or_raise(_reg_err, group, src=r)
            group.barrier()
    else:
        err = torch.cuda.cudart().cudaHostRegister(data_ptr, nbytes, 0)
        if int(err) != 0:
            raise RuntimeError(f"cudaHostRegister({nbytes} bytes) failed: {err}")


class _HostTable:'''

    src = src.replace(helper_anchor, helper_code, 1)

    # Variant A: layout == "shared" / "per_rank"
    anchor_r1 = '''        if layout == "per_rank":
            # Cached checkpoint pages, left by a previous server or by the loader,
            # make the 512 MiB huge-page faults fall back, so empty them first.
            _drop_page_cache_once("before pre-faulting the per-rank shard")
            np.frombuffer(self.mm, dtype=np.uint8)[:: mmap.PAGESIZE] = 0
        if layout == "shared":
            # Every rank holds the fd before rank 0 continues; the /proc path only
            # resolves while rank 0 keeps its descriptor.
            group.barrier()
        err = torch.cuda.cudart().cudaHostRegister(self.bytes.data_ptr(), nbytes, 0)
        if int(err) != 0:
            raise RuntimeError(f"cudaHostRegister({nbytes} bytes) failed: {err}")'''

    repl_r1 = '''        _safe_reg = os.environ.get("SGLANG_ENGRAM_SHMEM_SAFE_REGISTER", "1") != "0"
        if layout == "per_rank":
            # Cached checkpoint pages, left by a previous server or by the loader,
            # make the 512 MiB huge-page faults fall back, so empty them first.
            _drop_page_cache_once("before pre-faulting the per-rank shard")
            _hggc_prefault_mmap_chunks(self.mm, nbytes)
        if layout == "shared":
            # Every rank holds the fd before rank 0 continues; the /proc path only
            # resolves while rank 0 keeps its descriptor.
            group.barrier()
            if _safe_reg:
                _err_msg = None
                if getattr(group, "rank_in_group", 0) == 0:
                    try:
                        _avail = _hggc_available_host_mem_bytes()
                        _need_drop = (
                            _avail <= 0
                            or _avail < int(nbytes * 2.5)
                            or os.environ.get("SGLANG_ENGRAM_FORCE_DROP_CACHE", "0") == "1"
                        )
                        if _need_drop:
                            _drop_page_cache_once("before pre-faulting the shared engram memfd")
                            _avail = _hggc_available_host_mem_bytes()
                        if _avail > 0 and nbytes > int(_avail * 0.92):
                            _err_msg = (
                                f"Insufficient host/cgroup memory for shared Engram memfd: "
                                f"need {nbytes / (1024**3):.2f} GiB, available {_avail / (1024**3):.2f} GiB. "
                                f"Set SGLANG_DSV41_ENGRAM_HOST_TABLE_LAYOUT=per_rank or raise container memory.max."
                            )
                        elif _need_drop:
                            _hggc_prefault_mmap_chunks(self.mm, nbytes)
                    except Exception as _exc:
                        _err_msg = str(_exc)
                _hggc_broadcast_error_or_raise(_err_msg, group, src=0)
                if getattr(group, "world_size", 1) > 1:
                    group.barrier()
        _hggc_register_host_table(self.bytes.data_ptr(), nbytes, group, is_shared=(layout == "shared"))'''

    # Variant B: per_node boolean layout
    anchor_per_node = '''        if not per_node:
            # Cached checkpoint pages, left by a previous server or by the loader,
            # make the 512 MiB huge-page faults fall back, so empty them first.
            _drop_page_cache_once("before pre-faulting the per-rank shard")
            np.frombuffer(self.mm, dtype=np.uint8)[:: mmap.PAGESIZE] = 0
        if per_node:
            # Every rank holds the fd before rank 0 continues; the /proc path only
            # resolves while rank 0 keeps its descriptor.
            group.barrier()
        err = torch.cuda.cudart().cudaHostRegister(self.bytes.data_ptr(), nbytes, 0)
        if int(err) != 0:
            raise RuntimeError(f"cudaHostRegister({nbytes} bytes) failed: {err}")'''

    repl_per_node = '''        _safe_reg = os.environ.get("SGLANG_ENGRAM_SHMEM_SAFE_REGISTER", "1") != "0"
        if not per_node:
            # Cached checkpoint pages, left by a previous server or by the loader,
            # make the 512 MiB huge-page faults fall back, so empty them first.
            _drop_page_cache_once("before pre-faulting the per-rank shard")
            _hggc_prefault_mmap_chunks(self.mm, nbytes)
        if per_node:
            # Every rank holds the fd before rank 0 continues; the /proc path only
            # resolves while rank 0 keeps its descriptor.
            group.barrier()
            if _safe_reg:
                _err_msg = None
                if getattr(group, "rank_in_group", 0) == 0:
                    try:
                        _avail = _hggc_available_host_mem_bytes()
                        _need_drop = (
                            _avail <= 0
                            or _avail < int(nbytes * 2.5)
                            or os.environ.get("SGLANG_ENGRAM_FORCE_DROP_CACHE", "0") == "1"
                        )
                        if _need_drop:
                            _drop_page_cache_once("before pre-faulting the shared engram memfd")
                            _avail = _hggc_available_host_mem_bytes()
                        if _avail > 0 and nbytes > int(_avail * 0.92):
                            _err_msg = (
                                f"Insufficient host/cgroup memory for per_node Engram memfd: "
                                f"need {nbytes / (1024**3):.2f} GiB, available {_avail / (1024**3):.2f} GiB. "
                                f"Use per_rank/sharded replication or raise container memory.max."
                            )
                        elif _need_drop:
                            _hggc_prefault_mmap_chunks(self.mm, nbytes)
                    except Exception as _exc:
                        _err_msg = str(_exc)
                _hggc_broadcast_error_or_raise(_err_msg, group, src=0)
                if getattr(group, "world_size", 1) > 1:
                    group.barrier()
        _hggc_register_host_table(self.bytes.data_ptr(), nbytes, group, is_shared=per_node)'''

    if src.count(anchor_r1) == 1:
        src = src.replace(anchor_r1, repl_r1, 1)
        variant = "layout=shared/per_rank"
    elif src.count(anchor_per_node) == 1:
        src = src.replace(anchor_per_node, repl_per_node, 1)
        variant = "per_node-boolean"
    else:
        raise RuntimeError(f"Could not uniquely locate _HostTable.__init__ anchor in {path}")

    # Guard _open_shared_fd on rank 0 BEFORE ftruncate(fd, nbytes): drop page cache first, then re-sample.
    # On multi-rank groups, defer raising to _HostTable.__init__'s coordinated collective so peer ranks
    # waiting on the shared-fd broadcast never deadlock (memfd_create + ftruncate allocates 0 physical pages).
    ftrunc_anchor = "            fd = os.memfd_create(name, 0)\n            os.ftruncate(fd, nbytes)"
    ftrunc_repl = '''            if os.environ.get("SGLANG_ENGRAM_SHMEM_SAFE_REGISTER", "1") != "0":
                _avail = _hggc_available_host_mem_bytes()
                if (
                    _avail <= 0
                    or _avail < int(nbytes * 2.5)
                    or os.environ.get("SGLANG_ENGRAM_FORCE_DROP_CACHE", "0") == "1"
                ):
                    _drop_page_cache_once("before creating shared engram memfd")
                    _avail = _hggc_available_host_mem_bytes()
                _g_open = getattr(locals().get("self"), "group", locals().get("group"))
                _ws_open = getattr(_g_open, "world_size", 1) if _g_open is not None else 1
                if _avail > 0 and nbytes > int(_avail * 0.92) and _ws_open <= 1:
                    raise RuntimeError(
                        f"Insufficient host/cgroup memory before memfd_create({name}): "
                        f"need {nbytes / (1024**3):.2f} GiB, available {_avail / (1024**3):.2f} GiB. "
                        f"Switch to per_rank layout or increase container memory.max."
                    )
            fd = os.memfd_create(name, 0)
            os.ftruncate(fd, nbytes)'''
    if src.count(ftrunc_anchor) != 1:
        raise RuntimeError(f"Expected exactly 1 memfd_create anchor in {path}, found {src.count(ftrunc_anchor)}")
    src = src.replace(ftrunc_anchor, ftrunc_repl, 1)

    path.write_text(src, encoding="utf-8")
    py_compile.compile(str(path), doraise=True)
    print(f"[PATCHED] Fix 1 v2 applied to {path} ({variant}) + py_compile OK")
