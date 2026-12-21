"""Exercise the release advisory without a registry or image downloads."""
import contextlib
import io
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest
from unittest.mock import patch

import check_layers
import publish

HERE = Path(__file__).resolve().parent
# SWR gpuworks/pico-dgx-ds4:mia1214-2f87081-r3, linux/arm64, layer 3.
PICO = {"digest": "sha256:f2a72a655d246abc89482bddca7be6586fd97ecb212df6a4ed31d0bdacc5d985",
        "size": 4819294720, "mediaType": "application/vnd.oci.image.layer.v1.tar"}


class LayerCheckTest(unittest.TestCase):
    def test_publish_dry_run_warns_even_if_the_destination_has_the_layer(self):
        # Only retain the layer of interest from the single-platform Pico release.
        manifest = json.dumps({"layers": [PICO]}).encode()
        output = io.StringIO()
        with tempfile.TemporaryDirectory() as tmp, contextlib.redirect_stdout(output), \
                patch.object(publish.Registry, "get_manifest", return_value=("unused", manifest, "")), \
                patch.object(publish.Registry, "blob_size", return_value=PICO["size"]), \
                patch.object(publish, "do_mounts") as mount, patch.object(publish, "run_skopeo") as copy:
            result = publish.main(["zz-pilot-size", "quay", "--dry-run", "--env-file", tmp + "/none"])
        self.assertEqual(result, 0)
        self.assertIn("WARN zz-pilot-size [single] layer 1 " + PICO["digest"], output.getvalue())
        mount.assert_not_called()
        copy.assert_not_called()

    def test_only_large_layers_outside_the_platform_base(self):
        # Change the size to exercise both sides of the decimal GB boundary.
        limit = dict(PICO, size=1000000000, digest="sha256:" + "a" * 64)
        above = dict(PICO, size=1000000001, digest="sha256:" + "b" * 64)
        platforms = {"linux/amd64": ("", {"config": PICO, "layers": [limit, above]}),
                     "linux/arm64": ("", {"layers": [PICO, above]})}
        output = io.StringIO()
        with contextlib.redirect_stdout(output):
            publish.warn_large_layers("sample-r1", platforms, {"linux/arm64": {above["digest"]}})
        messages = output.getvalue().splitlines()
        self.assertEqual(len(messages), 2, messages)
        for msg, platform, layer in zip(messages, ("linux/amd64", "linux/arm64"), (above, PICO)):
            self.assertIn("WARN", msg)
            self.assertIn("sample-r1", msg)
            self.assertIn(platform, msg)
            self.assertIn(layer["digest"], msg)
            self.assertIn(str(layer["size"]), msg)

    def test_base_layers_follow_platform_and_digest(self):
        # Same manifest and index shape as the SWR samples below. Vary
        # only the platform descriptors and the base argument.
        def manifest(platform):
            if platform == "single":
                return {"layers": [PICO]}
            os_name, arch, *variant = platform.split("/")
            return {"manifests": [{"digest": "sha256:" + "e" * 64, "platform": {
                "os": os_name, "architecture": arch, "variant": variant[0] if variant else ""}}]}

        for src, base, warn in [
                ("single", "linux/arm64/v8", False), ("linux/arm64", "single", False),
                ("linux/arm64/v8", "linux/arm64", False), ("linux/arm64", "linux/arm64/v8", False),
                ("linux/arm", "linux/arm64", True), ("linux/arm/v6", "linux/arm/v7", True)]:
            with self.subTest(src=src, base=base), tempfile.TemporaryDirectory() as tmp:
                def inspect(cmd, **kw):
                    image = cmd[-1]
                    if "@" in image:
                        return json.dumps({"layers": [PICO]}).encode()
                    platform = src if image.startswith("docker://source.example/") else base
                    return json.dumps(manifest(platform)).encode()

                matrix = Path(tmp) / "matrix.yaml"
                matrix.write_text("images:\n  - id: sample\n    base: docker.io/library/base:v1\n")
                for options in (["--matrix", str(matrix)], ["--base", "docker.io/library/base:v1"]):
                    log = io.StringIO()
                    with patch.object(sys, "argv", ["check_layers.py", "source.example/image:sample"] + options), \
                            patch.object(subprocess, "check_output", side_effect=inspect) as calls, \
                            contextlib.redirect_stdout(log):
                        check_layers.main()
                    self.assertIn("docker://docker.io/library/base:v1", [c[0][0][-1] for c in calls.call_args_list])
                    self.assertEqual("WARN" in log.getvalue(), warn, log.getvalue())

    def test_missing_matrix_still_checks_large_layers(self):
        with tempfile.TemporaryDirectory() as tmp, \
                patch.object(sys, "argv", ["check_layers.py", "a:b", "--matrix", tmp + "/missing"]), \
                patch.object(subprocess, "check_output", return_value=json.dumps({"layers": [PICO]}).encode()), \
                contextlib.redirect_stdout(io.StringIO()) as output:
            check_layers.main()
            self.assertIn(PICO["digest"], output.getvalue())

    def test_inspection_failure_keeps_the_diagnostic(self):
        with tempfile.TemporaryDirectory() as tmp:
            tool = Path(tmp) / "skopeo"
            tool.write_text("#!/bin/sh\necho 'manifest unknown' >&2\nexit 1\n")
            tool.chmod(0o755)
            with patch.dict(os.environ, SKOPEO=str(tool)), self.assertRaisesRegex(publish.PublishError, "manifest unknown"):
                check_layers.SkopeoRegistry("source.example").get_manifest("runner", "missing")

    def test_push_checks_platforms_before_copy_without_blocking_it(self):
        # Index shape from SWR gpuworks-runner:cuda13.2-flare0.7.5-r1.
        # skopeo inspect --raw returns the manifest, not the image config.
        digest = "sha256:" + "c" * 64
        index = {"manifests": [{"digest": digest, "platform": {
            "os": "linux", "architecture": "arm64", "variant": "v8"}},
            {"digest": "sha256:" + "d" * 64, "platform": {"os": "unknown", "architecture": "unknown"}}]}
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            (root / "index").write_text(json.dumps(index))
            (root / "manifest").write_text(json.dumps({"layers": [PICO]}))
            tool = root / "skopeo"
            tool.write_text("""#!/bin/sh
echo "$*" >> calls
case "$1" in
  inspect) case "$*" in
    *@sha256:*) cat manifest ;;
    *) cat index ;;
  esac ;;
  copy) exit 0 ;;
  *) exit 1 ;;
esac
""")
            tool.chmod(0o755)
            tag = "zz-pilot-layer-size"
            source = "source.example:5000/runner"
            proc = subprocess.run(["bash", str(HERE / "push.sh"), "--dest", "dest.example/runner",
                                   "--src-insecure", "--only", tag], cwd=tmp, timeout=10,
                                  env=dict(os.environ, SRC=source, PATH=tmp + ":" + os.environ["PATH"]),
                                  stdout=subprocess.PIPE, stderr=subprocess.STDOUT, universal_newlines=True)
            self.assertEqual(proc.returncode, 0, proc.stdout)
            self.assertIn("linux/arm64/v8", proc.stdout)
            self.assertIn(PICO["digest"], proc.stdout)
            self.assertEqual((root / "calls").read_text().splitlines(), [
                "inspect --raw --tls-verify=false docker://%s:%s" % (source, tag),
                "inspect --raw --tls-verify=false docker://%s@%s" % (source, digest),
                "copy --all --preserve-digests --src-tls-verify=false docker://%s:%s docker://dest.example/runner:%s"
                % (source, tag, tag)])


if __name__ == "__main__":
    unittest.main()
