"""Stdlib-only tests that build.sh fails when it has nothing to build; no docker is used."""
import json
import os
from pathlib import Path
import shutil
import subprocess
import tempfile
import unittest

HERE = Path(__file__).parent

MATRIX = {"items": [
    {"id": "rocm10.0-llama.cpp-b1", "revision": "r2", "backend": "rocm", "engine": "llama.cpp",
     "base": "docker.io/example/base:1", "args": {"ENGINE_VERSION": "b1"}},
    {"id": "rocm10.0-vllm0.33.0", "backend": "rocm", "builder": "prebuilt"},
    {"id": "rocm10.0-sglang0.5.0", "backend": "rocm", "engine": "sglang", "base": "docker.io/example/base:1"},
]}


class BuildSelectionTest(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.root = Path(tmp.name)
        shutil.copy(HERE / "build.sh", self.root)
        # The fixture is JSON (a YAML subset) read through a narrow yaml adapter,
        # as in test_prebuilt.py: the CI image has no PyYAML.
        (self.root / "yaml.py").write_text("from json import load as safe_load\n")
        (self.root / "matrix.yaml").write_text(json.dumps(MATRIX))
        (self.root / "rocm").mkdir()
        (self.root / "rocm/Dockerfile.llama.cpp").write_text("FROM scratch\n")

    def run_build(self, *args):
        return subprocess.run(["bash", str(self.root / "build.sh"), *args], capture_output=True, text=True, timeout=60,
                              env=dict(os.environ, PYTHONPATH=str(self.root)))

    def test_a_matching_item_is_planned_with_its_arguments(self):
        for select in (["--only", "rocm10.0-llama.cpp-b1"], ["--backend", "rocm"]):
            result = self.run_build(*select, "--dry-run")
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertIn("==> rocm10.0-llama.cpp-b1 rev=r2", result.stdout)
            self.assertIn("ENGINE_VERSION=b1", result.stdout)

    def test_an_unreadable_matrix_fails(self):
        (self.root / "matrix.yaml").write_text("items: [")
        for args in (["--list"], ["--dry-run"]):
            result = self.run_build(*args)
            self.assertNotEqual(result.returncode, 0, args)
            self.assertIn("cannot read", result.stderr)
            self.assertIn("JSONDecodeError", result.stderr)

    def test_a_selection_that_matches_nothing_fails(self):
        for select in (["--only", "no-such-id"], ["--only", "rocm10.0-vllm0.33.0"], ["--backend", "typo"],
                       ["--only", "rocm10.0-llama.cpp-b1", "--revision-only", "r9"]):
            result = self.run_build(*select, "--dry-run")
            self.assertNotEqual(result.returncode, 0, select)
            self.assertIn("no buildable matrix item matches", result.stderr)

    def test_the_only_item_without_a_dockerfile_fails(self):
        result = self.run_build("--only", "rocm10.0-sglang0.5.0", "--dry-run")
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("was skipped", result.stderr)


if __name__ == "__main__":
    unittest.main()
