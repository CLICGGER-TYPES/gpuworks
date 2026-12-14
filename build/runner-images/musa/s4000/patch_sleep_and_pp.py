import pathlib, shutil

SITE = pathlib.Path("/usr/local/lib/python3.10/dist-packages")

# 1. Patch cuda_wrapper.py to support libmusart on MUSA
cw = SITE / "vllm/distributed/device_communicators/cuda_wrapper.py"
if not cw.with_suffix(".py.orig").exists():
    shutil.copy2(cw, cw.with_suffix(".py.orig"))
src = cw.with_suffix(".py.orig").read_text()

old_map = '''    cuda_to_hip_mapping = {
        "cudaSetDevice": "hipSetDevice",'''
new_map = '''    cuda_to_musa_mapping = {
        "cudaSetDevice": "musaSetDevice",
        "cudaDeviceSynchronize": "musaDeviceSynchronize",
        "cudaDeviceReset": "musaDeviceReset",
        "cudaGetErrorString": "musaGetErrorString",
        "cudaMalloc": "musaMalloc",
        "cudaFree": "musaFree",
        "cudaMemset": "musaMemset",
        "cudaMemcpy": "musaMemcpy",
        "cudaIpcGetMemHandle": "musaIpcGetMemHandle",
        "cudaIpcOpenMemHandle": "musaIpcOpenMemHandle",
    }

    cuda_to_hip_mapping = {
        "cudaSetDevice": "hipSetDevice",'''
assert old_map in src, "cuda_to_hip_mapping not found"
src = src.replace(old_map, new_map, 1)

old_init = '''            so_file = (
                find_loaded_library(
                    "libamdhip64" if current_platform.is_rocm() else "libcudart"
                )
                or envs.VLLM_CUDART_SO_PATH  # fallback to env var
            )'''
new_init = '''            _lib_prefix = (
                "libamdhip64"
                if current_platform.is_rocm()
                else ("libmusart" if getattr(current_platform, "is_musa", lambda: False)() else "libcudart")
            )
            import os as _os
            so_file = find_loaded_library(_lib_prefix)
            if so_file and not _os.path.exists(so_file):
                so_file = None
            so_file = (
                so_file
                or ("/usr/local/musa/lib/libmusart.so" if _lib_prefix == "libmusart" else None)
                or envs.VLLM_CUDART_SO_PATH  # fallback to env var
            )'''
assert old_init in src, "so_file init not found"
src = src.replace(old_init, new_init, 1)

old_get = '''                f = getattr(
                    self.lib,
                    CudaRTLibrary.cuda_to_hip_mapping[func.name]
                    if current_platform.is_rocm()
                    else func.name,
                )'''
new_get = '''                _sym = (
                    CudaRTLibrary.cuda_to_hip_mapping[func.name]
                    if current_platform.is_rocm()
                    else (
                        CudaRTLibrary.cuda_to_musa_mapping[func.name]
                        if getattr(current_platform, "is_musa", lambda: False)()
                        else func.name
                    )
                )
                f = getattr(self.lib, _sym)'''
assert old_get in src, "getattr not found"
src = src.replace(old_get, new_get, 1)
cw.write_text(src)
print("Patched cuda_wrapper.py OK")

# 2. Patch vllm/platforms/musa.py: enable is_sleep_mode_available()
mp = SITE / "vllm/platforms/musa.py"
if not mp.with_suffix(".py.orig").exists():
    shutil.copy2(mp, mp.with_suffix(".py.orig"))
msrc = mp.with_suffix(".py.orig").read_text()
if "def is_sleep_mode_available" not in msrc:
    anchor = "    @classmethod\n    def is_pin_memory_available(cls) -> bool:"
    assert anchor in msrc, "musa.py anchor not found"
    msrc = msrc.replace(
        anchor,
        "    _graph_pool_counter = 0\n\n"
        "    @classmethod\n"
        "    def graph_pool_handle(cls):\n"
        "        # torch_musa 2.9.1 graph_pool_handle() allocates a temporary MemPool\n"
        "        # whose destructor hits captures_underway.empty() under CuMemAllocator.\n"
        "        cls._graph_pool_counter += 1\n"
        "        return (0, cls._graph_pool_counter)\n\n"
        "    def is_sleep_mode_available(self) -> bool:\n"
        "        return True\n\n" + anchor,
        1,
    )
    mp.write_text(msrc)
    print("Patched musa.py (is_sleep_mode_available=True) OK")
else:
    print("musa.py already has is_sleep_mode_available")

# 3. Patch vllm/platforms/interface.py: ensure is_sleep_mode_available also recognizes MUSA if called on base
iface = SITE / "vllm/platforms/interface.py"
if not iface.with_suffix(".py.orig").exists():
    shutil.copy2(iface, iface.with_suffix(".py.orig"))
isrc = iface.with_suffix(".py.orig").read_text()
old_sleep = "return self._enum in (PlatformEnum.CUDA, PlatformEnum.ROCM, PlatformEnum.XPU)"
if old_sleep in isrc:
    isrc = isrc.replace(old_sleep, "return self._enum in (PlatformEnum.CUDA, PlatformEnum.ROCM, PlatformEnum.XPU, PlatformEnum.MUSA)", 1)
    iface.write_text(isrc)
    print("Patched interface.py (PlatformEnum.MUSA in is_sleep_mode_available) OK")

# 4. Patch vllm/v1/worker/gpu/pp_utils.py: Gloo CPU broadcast subgroup on MUSA (avoids MCCL pp_broadcast deadlock)
pp = SITE / "vllm/v1/worker/gpu/pp_utils.py"
if not pp.with_suffix(".py.orig").exists():
    shutil.copy2(pp, pp.with_suffix(".py.orig"))
psrc = pp.with_suffix(".py.orig").read_text()

# Replace PPHandler broadcast_group + receive + broadcast with CPU Gloo relay when current_platform.is_musa()
old_bg = '''        # Dedicated subgroup for the sampled-token broadcast.
        self.broadcast_group = get_pp_group().make_sibling_device_group(
            group_desc="pp_broadcast"
        )'''
new_bg = '''        # On MUSA, a sibling MCCL broadcast group deadlocks against inter-stage P2P
        # send/recv. Use a Gloo CPU subgroup instead (mirrors vllm-musa pp_cpu_broadcast).
        self._use_cpu_broadcast = getattr(current_platform, "is_musa", lambda: False)()
        if self._use_cpu_broadcast:
            pp_group = get_pp_group()
            sibling = None
            for ranks in pp_group.group_ranks:
                pg = torch.distributed.new_group(ranks, backend="gloo", group_desc="pp_broadcast")
                if pp_group.rank in ranks:
                    sibling = pg
            assert sibling is not None
            self.broadcast_group = sibling
        else:
            self.broadcast_group = get_pp_group().make_sibling_device_group(
                group_desc="pp_broadcast"
            )'''
assert old_bg in psrc, "pp_utils old_bg not found"
psrc = psrc.replace(old_bg, new_bg, 1)

old_recv = '''        num_reqs = input_batch.num_reqs
        with torch.cuda.stream(self.broadcast_stream):
            self.broadcast_stream.wait_stream(self.main_stream)
            sampled_tokens = torch.empty(
                num_reqs, self.max_sample_len, dtype=torch.int64, device=self.device
            )
            combined = torch.empty(2, num_reqs, dtype=torch.int32, device=self.device)
            torch.distributed.broadcast(
                sampled_tokens, src=self.last_rank, group=self.broadcast_group
            )
            torch.distributed.broadcast(
                combined, src=self.last_rank, group=self.broadcast_group
            )
            event = self.broadcast_stream.record_event()
            num_sampled, num_rejected = combined.unbind(dim=0)
            # Must record_stream since these were allocated on broadcast stream but
            # later used on the main stream.
            sampled_tokens.record_stream(self.main_stream)
            combined.record_stream(self.main_stream)'''
new_recv = '''        num_reqs = input_batch.num_reqs
        if self._use_cpu_broadcast:
            sampled_cpu = torch.empty(num_reqs, self.max_sample_len, dtype=torch.int64, device="cpu")
            combined_cpu = torch.empty(2, num_reqs, dtype=torch.int32, device="cpu")
            w1 = torch.distributed.broadcast(sampled_cpu, src=self.last_rank, group=self.broadcast_group, async_op=True)
            w2 = torch.distributed.broadcast(combined_cpu, src=self.last_rank, group=self.broadcast_group, async_op=True)
            event = (w1, w2, sampled_cpu, combined_cpu)
            sampled_tokens = torch.empty(num_reqs, self.max_sample_len, dtype=torch.int64, device=self.device)
            combined = torch.empty(2, num_reqs, dtype=torch.int32, device=self.device)
            num_sampled, num_rejected = combined.unbind(dim=0)
        else:
            with torch.cuda.stream(self.broadcast_stream):
                self.broadcast_stream.wait_stream(self.main_stream)
                sampled_tokens = torch.empty(
                    num_reqs, self.max_sample_len, dtype=torch.int64, device=self.device
                )
                combined = torch.empty(2, num_reqs, dtype=torch.int32, device=self.device)
                torch.distributed.broadcast(
                    sampled_tokens, src=self.last_rank, group=self.broadcast_group
                )
                torch.distributed.broadcast(
                    combined, src=self.last_rank, group=self.broadcast_group
                )
                event = self.broadcast_stream.record_event()
                num_sampled, num_rejected = combined.unbind(dim=0)
                sampled_tokens.record_stream(self.main_stream)
                combined.record_stream(self.main_stream)'''
assert old_recv in psrc, "pp_utils old_recv not found"
psrc = psrc.replace(old_recv, new_recv, 1)

old_wait = "        self.main_stream.wait_event(slot.event)"
new_wait = '''        if isinstance(slot.event, tuple):
            w1, w2, sampled_cpu, combined_cpu = slot.event
            w1.wait()
            w2.wait()
            slot.sampled_tokens.copy_(sampled_cpu, non_blocking=True)
            slot.num_sampled.copy_(combined_cpu[0], non_blocking=True)
            slot.num_rejected.copy_(combined_cpu[1], non_blocking=True)
        else:
            self.main_stream.wait_event(slot.event)'''
assert old_wait in psrc, "pp_utils old_wait not found"
psrc = psrc.replace(old_wait, new_wait, 1)

old_bcast = '''        with torch.cuda.stream(self.broadcast_stream):
            self.broadcast_stream.wait_stream(self.main_stream)
            torch.distributed.broadcast(
                sampled_token_ids.contiguous(),
                src=self.last_rank,
                group=self.broadcast_group,
            )
            combined = torch.stack((num_sampled, num_rejected), dim=0)
            torch.distributed.broadcast(
                combined, src=self.last_rank, group=self.broadcast_group
            )
            for tensor in (sampled_token_ids, num_sampled, num_rejected):
                tensor.record_stream(self.broadcast_stream)'''
new_bcast = '''        if self._use_cpu_broadcast:
            self.main_stream.synchronize()
            sampled_cpu = sampled_token_ids.contiguous().cpu()
            combined_cpu = torch.stack((num_sampled, num_rejected), dim=0).to(torch.int32).cpu()
            torch.distributed.broadcast(sampled_cpu, src=self.last_rank, group=self.broadcast_group)
            torch.distributed.broadcast(combined_cpu, src=self.last_rank, group=self.broadcast_group)
        else:
            with torch.cuda.stream(self.broadcast_stream):
                self.broadcast_stream.wait_stream(self.main_stream)
                torch.distributed.broadcast(
                    sampled_token_ids.contiguous(),
                    src=self.last_rank,
                    group=self.broadcast_group,
                )
                combined = torch.stack((num_sampled, num_rejected), dim=0)
                torch.distributed.broadcast(
                    combined, src=self.last_rank, group=self.broadcast_group
                )
                for tensor in (sampled_token_ids, num_sampled, num_rejected):
                    tensor.record_stream(self.broadcast_stream)'''
assert old_bcast in psrc, "pp_utils old_bcast not found"
psrc = psrc.replace(old_bcast, new_bcast, 1)

# Also make sure when exclude_mask.all() on CPU broadcast we still wait() so Gloo work doesn't leak!
old_excl = '''            if exclude_mask.all():
                # No states require update anymore.
                return None'''
new_excl = '''            if exclude_mask.all():
                if isinstance(slot.event, tuple):
                    slot.event[0].wait()
                    slot.event[1].wait()
                return None'''
assert old_excl in psrc, "pp_utils old_excl not found"
psrc = psrc.replace(old_excl, new_excl, 1)

pp.write_text(psrc)
print("Patched pp_utils.py (Gloo CPU broadcast on MUSA) OK")

# 5. Patch vllm/device_allocator/cumem.py: PRoot-safe lib_name + guard MemPool.snapshot()
cm = SITE / "vllm/device_allocator/cumem.py"
if not cm.with_suffix(".py.orig").exists():
    shutil.copy2(cm, cm.with_suffix(".py.orig"))
csrc = cm.with_suffix(".py.orig").read_text()
old_ln = '    lib_name = find_loaded_library("cumem_allocator")'
new_ln = '''    import os as _os
    import vllm.cumem_allocator as _ca_mod
    lib_name = find_loaded_library("cumem_allocator")
    if not lib_name or not _os.path.exists(lib_name):
        lib_name = _ca_mod.__file__'''
assert old_ln in csrc, "cumem.py lib_name not found"
csrc = csrc.replace(old_ln, new_ln, 1)
old_snap = '''                allocations = data[0].snapshot()
                for allocation in allocations:
                    if allocation["allocated_size"] == 0:
                        handle = self._python_free_callback(allocation["address"])
                        unmap_and_release(handle)'''
new_snap = '''                if hasattr(data[0], "snapshot"):
                    allocations = data[0].snapshot()
                    for allocation in allocations:
                        if allocation["allocated_size"] == 0:
                            handle = self._python_free_callback(allocation["address"])
                            unmap_and_release(handle)'''
assert old_snap in csrc, "cumem.py snapshot not found"
csrc = csrc.replace(old_snap, new_snap, 1)
# On torch_musa 2.9.1, constructing a second MemPool(pluggable_allocator) hits
# MUSACachingAllocator.cpp:2354 (allocator == nullptr). Reuse one shared MemPool
# across tags (weights / kv_cache) while still tagging allocations via self.current_tag.
old_pool = '''            with use_memory_pool_with_allocator(
                self.python_malloc_callback, self.python_free_callback
            ) as data:
                # start to hit another PyTorch bug in PyTorch 2.6,
                # possibly because of gc-related issue w.r.t. the allocator
                # and the memory pool.
                # to avoid the issue, we keep a reference of the data.
                # see https://github.com/pytorch/pytorch/issues/146431 .
                self.allocator_and_pools[tag] = data
                yield'''
new_pool = '''            _shared = getattr(self, "_musa_shared_pool", None)
            if _shared is None:
                _alloc = get_pluggable_allocator(
                    self.python_malloc_callback, self.python_free_callback
                )
                _mp = torch.cuda.memory.MemPool(_alloc._allocator)
                _shared = (_mp, _alloc)
                self._musa_shared_pool = _shared
            data = _shared
            with torch.cuda.memory.use_mem_pool(data[0]):
                self.allocator_and_pools[tag] = data
                yield'''
assert old_pool in csrc, "cumem.py use_memory_pool_with_allocator not found"
csrc = csrc.replace(old_pool, new_pool, 1)
cm.write_text(csrc)
print("Patched cumem.py (PRoot lib_name + snapshot guard + single MemPool reuse) OK")

# 6. Patch vllm/v1/worker/gpu_model_runner.py: V1 runner PP prev_sampled_token_ids Gloo broadcast on MUSA
gmr = SITE / "vllm/v1/worker/gpu_model_runner.py"
if not gmr.with_suffix(".py.orig").exists():
    shutil.copy2(gmr, gmr.with_suffix(".py.orig"))
gsrc = gmr.with_suffix(".py.orig").read_text()
old_wait_v1 = '''        if self._pp_recv_work is not None:
            self._pp_recv_work.wait()
            self._pp_recv_work = None'''
new_wait_v1 = '''        if self._pp_recv_work is not None:
            if isinstance(self._pp_recv_work, tuple):
                _w, _recv_cpu, _recv_gpu = self._pp_recv_work
                _w.wait()
                _recv_gpu.copy_(_recv_cpu, non_blocking=True)
            else:
                self._pp_recv_work.wait()
            self._pp_recv_work = None'''
assert old_wait_v1 in gsrc, "gpu_model_runner _pp_recv_work.wait not found"
gsrc = gsrc.replace(old_wait_v1, new_wait_v1, 1)

old_bcast_v1 = '''        if not self._is_all_reqs_chunked_prefill():
            torch.distributed.broadcast(
                sampled_token_ids, src=pp.rank, group=pp.device_group
            )'''
new_bcast_v1 = '''        if not self._is_all_reqs_chunked_prefill():
            if getattr(current_platform, "is_musa", lambda: False)():
                torch.distributed.broadcast(
                    sampled_token_ids.cpu(), src=pp.rank, group=pp.cpu_group
                )
            else:
                torch.distributed.broadcast(
                    sampled_token_ids, src=pp.rank, group=pp.device_group
                )'''
assert old_bcast_v1 in gsrc, "gpu_model_runner _pp_broadcast not found"
gsrc = gsrc.replace(old_bcast_v1, new_bcast_v1, 1)

old_recv_v1 = '''        if not self._is_all_reqs_chunked_prefill():
            self._pp_recv_work = torch.distributed.broadcast(
                recv, src=pp.last_rank, group=pp.device_group, async_op=True
            )'''
new_recv_v1 = '''        if not self._is_all_reqs_chunked_prefill():
            if getattr(current_platform, "is_musa", lambda: False)():
                _recv_cpu = torch.empty_like(recv, device="cpu")
                _w = torch.distributed.broadcast(
                    _recv_cpu, src=pp.last_rank, group=pp.cpu_group, async_op=True
                )
                self._pp_recv_work = (_w, _recv_cpu, recv)
            else:
                self._pp_recv_work = torch.distributed.broadcast(
                    recv, src=pp.last_rank, group=pp.device_group, async_op=True
                )'''
assert old_recv_v1 in gsrc, "gpu_model_runner _pp_receive not found"
gsrc = gsrc.replace(old_recv_v1, new_recv_v1, 1)
gmr.write_text(gsrc)
print("Patched gpu_model_runner.py (V1 PP Gloo broadcast on MUSA) OK")
