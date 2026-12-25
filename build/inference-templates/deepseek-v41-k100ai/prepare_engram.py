"""Use HSA IPC with the host memory policy when Docker restricts libnuma."""

import ctypes
import errno
import hashlib
from importlib.util import find_spec
from pathlib import Path

ALLOCATOR = Path("srt/utils/host_shared_memory.py")
SOURCE_SHA256 = "e9dab99176a4ff05e1bd689b66e11231c650f32b6937674bbb2ec4b519403904"


def numa_restricted():
    lib = ctypes.CDLL("libnuma.so.1", use_errno=True)
    mode = ctypes.c_int()
    if lib.get_mempolicy(ctypes.byref(mode), None, 0, None, 0) == 0:
        return False
    error = ctypes.get_errno()
    if error not in (errno.EPERM, errno.EACCES):
        raise OSError(error, "get_mempolicy")
    return True


def prepare(package, overlay):
    source = (package / ALLOCATOR).read_bytes()
    if hashlib.sha256(source).hexdigest() != SOURCE_SHA256:
        raise RuntimeError("unexpected SGLang HSA IPC allocator version")
    text = source.decode()
    for before, after in (
        ("self.policy = _NumaPolicy()", "self.policy = None"),
        ("return self.policy.nodes", "return []"),
        ("with self.policy.interleave(self.nodes):",
         "from contextlib import nullcontext\n        with nullcontext():"),
        ("self.span, _HIP_HOST_MALLOC_NUMA_USER", "self.span, 0"),
    ):
        if before not in text:
            raise RuntimeError(f"missing allocator patch location: {before}")
        text = text.replace(before, after)
    compile(text, str(ALLOCATOR), "exec")

    # Mirror only the allocator's import path. Keep all other modules in the image.
    target = overlay / "sglang"
    for name in ALLOCATOR.parts:
        target.mkdir(parents=True, exist_ok=True)
        for sibling in package.iterdir():
            if sibling.name in (name, "__pycache__"):
                continue
            link = target / sibling.name
            if not link.is_symlink():
                link.symlink_to(sibling)
        package, target = package / name, target / name
    target.write_text(text, encoding="utf-8")


if __name__ == "__main__" and numa_restricted():
    destination = Path("/opt/gpuworks/k100-engram-compat")
    prepare(Path(find_spec("sglang").origin).resolve().parent, destination)
    print(destination)
