import ctypes
import errno
import hashlib
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch

import prepare_engram as setup


class EngramSetupTest(unittest.TestCase):
    def test_only_permission_denials_select_the_compatibility_path(self):
        with patch.object(ctypes, "CDLL") as lib:
            policy = lib.return_value.get_mempolicy
            policy.return_value = 0
            self.assertFalse(setup.numa_restricted())
            policy.return_value = -1
            for code in (errno.EPERM, errno.EACCES):
                with patch.object(ctypes, "get_errno", return_value=code):
                    self.assertTrue(setup.numa_restricted())
            with patch.object(ctypes, "get_errno", return_value=errno.EINVAL):
                with self.assertRaises(OSError):
                    setup.numa_restricted()

    def test_overlay_preserves_package_and_can_be_prepared_twice(self):
        with tempfile.TemporaryDirectory() as tmp:
            package = Path(tmp) / "sglang"
            original = package / setup.ALLOCATOR
            original.parent.mkdir(parents=True)
            for folder in (package, package / "srt", original.parent):
                (folder / "__init__.py").touch()
            overlay = Path(tmp) / "overlay"
            data = b"""class Table:
    def __init__(self):
        self.policy = _NumaPolicy()
    def nodes(self):
        return self.policy.nodes
    def allocate(self):
        with self.policy.interleave(self.nodes):
            return self.span, _HIP_HOST_MALLOC_NUMA_USER
"""
            original.write_bytes(data)
            with self.assertRaisesRegex(RuntimeError, "allocator version"):
                setup.prepare(package, overlay)
            self.assertFalse(overlay.exists())

            with patch.object(setup, "SOURCE_SHA256", hashlib.sha256(data).hexdigest()):
                setup.prepare(package, overlay)
                setup.prepare(package, overlay)
            self.assertEqual(original.read_bytes(), data)
            self.assertTrue((overlay / "sglang/__init__.py").samefile(package / "__init__.py"))
            namespace = {}
            exec((overlay / "sglang" / setup.ALLOCATOR).read_text(), namespace)
            table = namespace["Table"]()
            table.span = 512
            self.assertEqual(table.nodes(), [])
            self.assertEqual(table.allocate(), (512, 0))
