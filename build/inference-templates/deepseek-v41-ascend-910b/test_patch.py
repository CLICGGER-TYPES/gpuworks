"""Unit tests for the Ascend 910B DeepSeek-V4.1-Flash-1214 runtime hooks."""

from __future__ import annotations

import dataclasses
from enum import Enum
import importlib.util
import os
from pathlib import Path
import tarfile
import tempfile
from types import MappingProxyType, SimpleNamespace
import unittest
from unittest.mock import patch

HERE = Path(__file__).resolve().parent


def _load_module(name: str, path: Path):
    spec = importlib.util.spec_from_file_location(name, path)
    assert spec is not None and spec.loader is not None
    mod = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(mod)
    return mod


SC = _load_module("dsv41_ascend_910b_sitecustomize", HERE / "sitecustomize.py")
BUILD = _load_module("dsv41_ascend_910b_build", HERE / "build.py")


class HardwareProfilePatchTest(unittest.TestCase):
    def _make_fake_hw_module(self):
        class AscendDeviceType(Enum):
            A2 = "A2"
            A3 = "A3"

        class HardwareCapability(Enum):
            CANN_MEGAMOE = "cann_megamoe"
            ENGRAM_ROTATED_GATE = "engram_rotated_gate"

        @dataclasses.dataclass(frozen=True)
        class HardwareProfile:
            _device_type: AscendDeviceType
            capabilities: frozenset

        return SimpleNamespace(
            AscendDeviceType=AscendDeviceType,
            HardwareCapability=HardwareCapability,
            HardwareProfile=HardwareProfile,
            _HARDWARE_PROFILES=MappingProxyType(
                {
                    AscendDeviceType.A2: HardwareProfile(
                        _device_type=AscendDeviceType.A2,
                        capabilities=frozenset({HardwareCapability.CANN_MEGAMOE}),
                    ),
                    AscendDeviceType.A3: HardwareProfile(
                        _device_type=AscendDeviceType.A3,
                        capabilities=frozenset(
                            {
                                HardwareCapability.CANN_MEGAMOE,
                                HardwareCapability.ENGRAM_ROTATED_GATE,
                            }
                        ),
                    ),
                }
            ),
        )

    def test_adds_engram_rotated_gate_to_a2_idempotently(self):
        mod = self._make_fake_hw_module()
        self.assertTrue(SC.patch_hardware_profile_module(mod))
        a2 = mod._HARDWARE_PROFILES[mod.AscendDeviceType.A2]
        self.assertIn(mod.HardwareCapability.ENGRAM_ROTATED_GATE, a2.capabilities)
        self.assertIn(mod.HardwareCapability.CANN_MEGAMOE, a2.capabilities)
        self.assertIsInstance(mod._HARDWARE_PROFILES, MappingProxyType)
        # Second call is a clean no-op.
        self.assertTrue(SC.patch_hardware_profile_module(mod))

    def test_respects_disable_env(self):
        mod = self._make_fake_hw_module()
        with patch.dict(os.environ, {"GPUWORKS_ASCEND_A2_ENGRAM_ROTATED_GATE": "0"}):
            self.assertFalse(SC.patch_hardware_profile_module(mod))
        a2 = mod._HARDWARE_PROFILES[mod.AscendDeviceType.A2]
        self.assertNotIn(mod.HardwareCapability.ENGRAM_ROTATED_GATE, a2.capabilities)


class ForwardContextPatchTest(unittest.TestCase):
    def _make_fake_fwd_module(self, base_result="ALLGATHER"):
        class MoECommType(Enum):
            ALLGATHER = "ALLGATHER"
            ALLTOALL = "ALLTOALL"
            MC2 = "MC2"
            FUSED_MC2 = "FUSED_MC2"

        class MoECommPolicy(Enum):
            CAPACITY_AND_EXPERT_DENSITY = "cap_density"
            FUSED_OR_CAPACITY = "fused_or_cap"

        def _orig(num_tokens, vllm_config, mc2_tokens_capacity, is_draft_model=False, draft_moe_quant_type=None):
            return getattr(MoECommType, base_result)

        return SimpleNamespace(
            MoECommType=MoECommType,
            MoECommPolicy=MoECommPolicy,
            _select_capacity_and_expert_density_moe_comm_method=_orig,
            _MOE_COMM_SELECTORS={
                MoECommPolicy.CAPACITY_AND_EXPERT_DENSITY: _orig,
            },
        )

    def _cfg(self, ep_world_size: int = 8, pp_size: int = 1):
        return SimpleNamespace(
            parallel_config=SimpleNamespace(
                world_size_across_dp=ep_world_size * pp_size,
                pipeline_parallel_size=pp_size,
            )
        )

    def test_routes_prefill_to_alltoall_and_keeps_decode_allgather(self):
        mod = self._make_fake_fwd_module("ALLGATHER")
        self.assertTrue(SC.patch_forward_context_module(mod))
        selector = mod._MOE_COMM_SELECTORS[mod.MoECommPolicy.CAPACITY_AND_EXPERT_DENSITY]
        self.assertIs(selector, mod._select_capacity_and_expert_density_moe_comm_method)

        # Decode batch <= 256 stays on ALLGATHER.
        self.assertEqual(selector(192, self._cfg(8), 512), mod.MoECommType.ALLGATHER)
        self.assertEqual(selector(256, self._cfg(8), 512), mod.MoECommType.ALLGATHER)
        self.assertEqual(selector(None, self._cfg(8), 512), mod.MoECommType.ALLGATHER)
        # Prefill batch > 256 with EP>1 switches to ALLTOALL.
        self.assertEqual(selector(257, self._cfg(8), 512), mod.MoECommType.ALLTOALL)
        self.assertEqual(selector(4096, self._cfg(8), 512), mod.MoECommType.ALLTOALL)
        # EP==1 stays on ALLGATHER even for large batches.
        self.assertEqual(selector(4096, self._cfg(1), 512), mod.MoECommType.ALLGATHER)

    def test_preserves_mc2_and_fused_mc2(self):
        for upstream in ("MC2", "FUSED_MC2"):
            mod = self._make_fake_fwd_module(upstream)
            self.assertTrue(SC.patch_forward_context_module(mod))
            selector = mod._MOE_COMM_SELECTORS[mod.MoECommPolicy.CAPACITY_AND_EXPERT_DENSITY]
            self.assertEqual(selector(4096, self._cfg(8), 512), getattr(mod.MoECommType, upstream))

    def test_respects_disable_env(self):
        mod = self._make_fake_fwd_module("ALLGATHER")
        with patch.dict(os.environ, {"GPUWORKS_ASCEND_A2_HYBRID_ALLTOALL_PREFILL": "0"}):
            self.assertFalse(SC.patch_forward_context_module(mod))
        selector = mod._MOE_COMM_SELECTORS[mod.MoECommPolicy.CAPACITY_AND_EXPERT_DENSITY]
        self.assertEqual(selector(4096, self._cfg(8), 512), mod.MoECommType.ALLGATHER)


class EngramSysVShmPatchTest(unittest.TestCase):
    def test_falls_back_to_sysv_when_dev_shm_is_small(self):
        created = []

        class FakeSysV:
            def __init__(self, *, name=None, create=False, size=0):
                self.create = create
                self.size = size if create else int(name.split(":")[2])
                self.name = f"sysv:42:{size}" if create else name
                self.madvise_calls = []
                created.append(self)

            def madvise_hugepage(self, size):
                self.madvise_calls.append(size)

        class FakePosix:
            def SharedMemory(self, name=None, create=False, size=0):
                raise AssertionError("POSIX /dev/shm should not be used when /dev/shm < 256 GiB")

        orig_madvise_calls = []

        def fake_orig_madvise(shm, size):
            orig_madvise_calls.append((shm, size))

        mod = SimpleNamespace(shared_memory=FakePosix(), _madvise_hugepage=fake_orig_madvise)
        small_shm = lambda _path="/dev/shm": (48 << 30, 47 << 30)
        self.assertTrue(SC.patch_engram_npu_module(mod, sysv_cls=FakeSysV, statvfs_fn=small_shm))

        leader = mod.shared_memory.SharedMemory(create=True, size=1024)
        self.assertEqual(leader.name, "sysv:42:1024")
        follower = mod.shared_memory.SharedMemory(name=leader.name)
        self.assertEqual(follower.size, 1024)
        mod._madvise_hugepage(leader, 1024)
        self.assertEqual(leader.madvise_calls, [1024])
        self.assertEqual(orig_madvise_calls, [])

    def test_uses_posix_shm_when_dev_shm_is_large_enough_and_thp_capable(self):
        posix_calls = []

        class FakePosixShm:
            def __init__(self, name, size):
                self.name = name
                self.size = size

        class FakePosix:
            def SharedMemory(self, name=None, create=False, size=0):
                posix_calls.append((name, create, size))
                return FakePosixShm(name or "psm_test", size)

        class FailSysV:
            def __init__(self, **kwargs):
                raise AssertionError("SysV fallback should not trigger when /dev/shm >= 256 GiB and supports THP")

        orig_madvise_calls = []
        mod = SimpleNamespace(
            shared_memory=FakePosix(),
            _madvise_hugepage=lambda shm, size: orig_madvise_calls.append((shm.name, size)),
        )
        big_shm = lambda _path="/dev/shm": (300 << 30, 290 << 30)
        self.assertTrue(
            SC.patch_engram_npu_module(
                mod,
                sysv_cls=FailSysV,
                statvfs_fn=big_shm,
                shmem_thp_fn=lambda: "advise",
                dev_shm_huge_fn=lambda: True,
                page_size_fn=lambda: 4096,
            )
        )

        shm = mod.shared_memory.SharedMemory(create=True, size=200 << 30)
        self.assertEqual(shm.name, "psm_test")
        mod._madvise_hugepage(shm, 200 << 30)
        self.assertEqual(orig_madvise_calls, [("psm_test", 200 << 30)])
        self.assertEqual(len(posix_calls), 1)

    def test_falls_back_to_sysv_on_4k_host_when_dev_shm_lacks_huge_mount_opt(self):
        created = []

        class FakeSysV:
            def __init__(self, *, name=None, create=False, size=0):
                self.name = f"sysv:77:{size}" if create else name
                self.size = size if create else int(name.split(":")[2])
                created.append(self)

        class FailPosix:
            def SharedMemory(self, **kwargs):
                raise AssertionError("POSIX /dev/shm without huge= should fall back to SysV SHM on 4 KiB hosts")

        mod = SimpleNamespace(shared_memory=FailPosix(), _madvise_hugepage=lambda shm, size: None)
        big_shm = lambda _path="/dev/shm": (512 << 30, 500 << 30)
        self.assertTrue(
            SC.patch_engram_npu_module(
                mod,
                sysv_cls=FakeSysV,
                statvfs_fn=big_shm,
                shmem_thp_fn=lambda: "advise",
                dev_shm_huge_fn=lambda: False,
                page_size_fn=lambda: 4096,
            )
        )

        shm = mod.shared_memory.SharedMemory(create=True, size=98 << 30)
        self.assertEqual(shm.name, f"sysv:77:{98 << 30}")
        self.assertEqual(len(created), 1)

    def test_uses_posix_shm_when_shmem_thp_is_force_or_64k_pages(self):
        for shmem_mode, page_size in (("force", 4096), ("advise", 65536)):
            with self.subTest(shmem_mode=shmem_mode, page_size=page_size):
                posix_calls = []

                class FakePosix:
                    def SharedMemory(self, name=None, create=False, size=0):
                        posix_calls.append((name, create, size))
                        return SimpleNamespace(name="psm_ok", size=size)

                class FailSysV:
                    def __init__(self, **kwargs):
                        raise AssertionError("SysV fallback should not trigger")

                mod = SimpleNamespace(shared_memory=FakePosix(), _madvise_hugepage=lambda shm, size: None)
                big_shm = lambda _path="/dev/shm": (512 << 30, 500 << 30)
                self.assertTrue(
                    SC.patch_engram_npu_module(
                        mod,
                        sysv_cls=FailSysV,
                        statvfs_fn=big_shm,
                        shmem_thp_fn=lambda m=shmem_mode: m,
                        dev_shm_huge_fn=lambda: False,
                        page_size_fn=lambda p=page_size: p,
                    )
                )
                shm = mod.shared_memory.SharedMemory(create=True, size=98 << 30)
                self.assertEqual(shm.name, "psm_ok")
                self.assertEqual(len(posix_calls), 1)

    def test_force_env_always_uses_sysv(self):
        class FakeSysV:
            def __init__(self, *, name=None, create=False, size=0):
                self.name = f"sysv:99:{size}"
                self.size = size

        class FailPosix:
            def SharedMemory(self, **kwargs):
                raise AssertionError("POSIX should not be called when GPUWORKS_ASCEND_A2_SYSV_SHM=force")

        mod = SimpleNamespace(shared_memory=FailPosix(), _madvise_hugepage=lambda shm, size: None)
        big_shm = lambda _path="/dev/shm": (512 << 30, 500 << 30)
        with patch.dict(os.environ, {"GPUWORKS_ASCEND_A2_SYSV_SHM": "force"}):
            self.assertTrue(
                SC.patch_engram_npu_module(
                    mod,
                    sysv_cls=FakeSysV,
                    statvfs_fn=big_shm,
                    shmem_thp_fn=lambda: "force",
                    dev_shm_huge_fn=lambda: True,
                    page_size_fn=lambda: 65536,
                )
            )
            shm = mod.shared_memory.SharedMemory(create=True, size=4096)
            self.assertEqual(shm.name, "sysv:99:4096")

    def test_sysv_shm_attaches_with_2mib_alignment(self):
        shm = SC._SysVSharedMemory(create=True, size=4 << 20)
        try:
            self.assertIsNotNone(shm._addr)
            self.assertEqual(shm._addr % (2 << 20), 0)
            shm.madvise_hugepage(4 << 20)
        finally:
            shm.unlink()
            shm.close()

    def test_parse_thp_and_mounts_helpers(self):
        with tempfile.TemporaryDirectory() as tmp:
            thp_file = Path(tmp) / "shmem_enabled"
            thp_file.write_text("always within_size [advise] never deny force\n", encoding="utf-8")
            self.assertEqual(SC._read_shmem_thp_mode(str(thp_file)), "advise")

            mounts_plain = Path(tmp) / "mounts_plain"
            mounts_plain.write_text("tmpfs /dev/shm tmpfs rw,nosuid,nodev,size=536870912k 0 0\n", encoding="utf-8")
            self.assertFalse(SC._dev_shm_mount_has_huge("/dev/shm", str(mounts_plain)))

            mounts_huge = Path(tmp) / "mounts_huge"
            mounts_huge.write_text("tmpfs /dev/shm tmpfs rw,nosuid,nodev,huge=advise 0 0\n", encoding="utf-8")
            self.assertTrue(SC._dev_shm_mount_has_huge("/dev/shm", str(mounts_huge)))


class BuildDeterminismTest(unittest.TestCase):
    def test_build_is_byte_deterministic_and_contains_sitecustomize(self):
        a = BUILD.build_bytes()
        b = BUILD.build_bytes()
        self.assertEqual(a, b)
        with tempfile.TemporaryDirectory() as tmp:
            out = Path(tmp) / "dsv41-ascend-910b.tar.gz"
            self.assertEqual(BUILD.main(["--output", str(out)]), 0)
            self.assertEqual(BUILD.main(["--check", "--output", str(out)]), 0)
            with tarfile.open(out, "r:gz") as tar:
                self.assertEqual(tar.getnames(), ["sitecustomize.py"])


if __name__ == "__main__":
    unittest.main()
