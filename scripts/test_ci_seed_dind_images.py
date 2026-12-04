"""Run scripts/ci_seed_dind_images.sh against a fake docker CLI on PATH.

The fake keeps two image stores, the runner's daemon and the DinD daemon, and
answers the commands the script uses the way the real CLI does: `image
inspect` of a missing image prints "Error: No such image" and exits 1, `save`
writes a stream that `load` reads back, and a failing `pull` prints the
daemon's error on stderr (the 429 and TLS handshake errors are the ones seen
on the GitHub runners). `sleep` is faked too, so the backoff is recorded
instead of waited for.
"""

import json
import os
import pathlib
import stat
import subprocess
import tempfile
import textwrap
import unittest


ROOT = pathlib.Path(__file__).resolve().parents[1]
SCRIPT = ROOT / "scripts/ci_seed_dind_images.sh"
DIND = "gpuworks-docker-core-dind"

ERR_429 = (
    'Error response from daemon: unknown: failed to resolve reference "docker.io/library/{image}": '
    "unexpected status from HEAD request to https://registry-1.docker.io/v2/library/{name}/manifests/{tag}: "
    "429 Too Many Requests"
)
ERR_TLS = (
    'Error response from daemon: failed to resolve reference "docker.io/library/{image}": '
    "failed to authorize: failed to fetch anonymous token: Get \"https://auth.docker.io/token\": "
    "net/http: TLS handshake timeout"
)

FAKE_DOCKER = textwrap.dedent(
    """\
    #!/usr/bin/env python3
    import fcntl, json, os, sys

    # `docker save | docker exec -i ... load` runs two of these at once, so
    # every invocation holds an exclusive lock on the state for its whole
    # run, and `load` takes it only after it has read its whole input (the
    # writer has exited by then). Without the lock, `load` could read the
    # state while `save` rewrote it, fail, and send the script to a pull.
    stdin_data = sys.stdin.read() if sys.argv[-2:] == ["load", "-q"] else ""
    state_path = os.environ["FAKE_DOCKER_STATE"]
    lock = open(state_path + ".lock", "w")
    fcntl.flock(lock, fcntl.LOCK_EX)
    with open(state_path) as f:
        state = json.load(f)

    def save_state():
        tmp = state_path + ".tmp"
        with open(tmp, "w") as f:
            json.dump(state, f)
        os.replace(tmp, state_path)

    args = sys.argv[1:]
    state["calls"].append(args)
    store = "runner"
    if args[:1] == ["exec"]:
        args = args[1:]
        if args[:1] == ["-i"]:
            args = args[1:]
        if args[0] != state["container"]:
            print("Error response from daemon: No such container: " + args[0], file=sys.stderr)
            save_state(); sys.exit(1)
        if args[1] != "docker":
            save_state(); sys.exit(127)
        args = args[2:]
        store = "dind_store"

    def no_such(image):
        print("Error: No such image: " + image, file=sys.stderr)
        save_state(); sys.exit(1)

    if args[:2] == ["image", "inspect"]:
        image = args[2]
        if image not in state[store]:
            no_such(image)
        print(json.dumps([{"RepoTags": [image]}]))
    elif args[:1] == ["save"]:
        image = args[1]
        if image not in state[store]:
            no_such(image)
        if image in state.get("save_fails", []):
            print("Error response from daemon: write failed", file=sys.stderr)
            save_state(); sys.exit(1)
        sys.stdout.write("fake-image-tar:" + image + "\\n")
    elif args[:1] == ["load"]:
        data = stdin_data.strip()
        if not data.startswith("fake-image-tar:"):
            print("Error response from daemon: unexpected EOF", file=sys.stderr)
            save_state(); sys.exit(1)
        image = data[len("fake-image-tar:"):]
        state[store].append(image)
        print("Loaded image: " + image)
    elif args[:1] == ["pull"]:
        image = args[-1]
        plan = state["pull_errors"].get(image, [])
        if plan:
            print(plan.pop(0), file=sys.stderr)
            save_state(); sys.exit(1)
        state[store].append(image)
        print("docker.io/library/" + image)
    else:
        print("fake docker: unexpected command " + " ".join(sys.argv[1:]), file=sys.stderr)
        save_state(); sys.exit(2)
    save_state()
    """
)

FAKE_SLEEP = textwrap.dedent(
    """\
    #!/bin/sh
    echo "$1" >> "$FAKE_SLEEP_LOG"
    """
)


def error_for(template, image):
    name, tag = image.split(":")
    return template.format(image=image, name=name, tag=tag)


class SeedDindImagesTests(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.dir = pathlib.Path(self.tmp.name)
        bin_dir = self.dir / "bin"
        bin_dir.mkdir()
        for name, body in (("docker", FAKE_DOCKER), ("sleep", FAKE_SLEEP)):
            path = bin_dir / name
            path.write_text(body)
            path.chmod(path.stat().st_mode | stat.S_IXUSR)
        self.bin_dir = bin_dir
        self.state_path = self.dir / "state.json"
        self.sleep_log = self.dir / "sleeps"

    def tearDown(self):
        self.tmp.cleanup()

    def run_seed(self, images, runner=(), pull_errors=None, save_fails=(), attempts=None):
        self.state_path.write_text(json.dumps({
            "container": DIND,
            "runner": list(runner),
            "dind_store": [],
            "calls": [],
            "pull_errors": pull_errors or {},
            "save_fails": list(save_fails),
        }))
        # Only the fake answers: drop whatever the runner's Docker client
        # setup would point a real CLI at.
        env = {k: v for k, v in os.environ.items() if not k.startswith("DOCKER_")}
        env.update({
            "PATH": str(self.bin_dir) + os.pathsep + env.get("PATH", ""),
            "FAKE_DOCKER_STATE": str(self.state_path),
            "FAKE_SLEEP_LOG": str(self.sleep_log),
            "GPUWORKS_SEED_PULL_BACKOFF_SECONDS": "10",
        })
        if attempts is not None:
            env["GPUWORKS_SEED_PULL_ATTEMPTS"] = str(attempts)
        else:
            env.pop("GPUWORKS_SEED_PULL_ATTEMPTS", None)
        result = subprocess.run(["bash", str(SCRIPT), DIND, *images], env=env, capture_output=True, text=True)
        self.state = json.loads(self.state_path.read_text())
        return result

    def sleeps(self):
        if not self.sleep_log.exists():
            return []
        return self.sleep_log.read_text().split()

    def pulls(self):
        return [c for c in self.state["calls"] if c[:1] == ["exec"] and "pull" in c]

    def test_image_on_the_runner_is_imported_without_a_pull(self):
        result = self.run_seed(["busybox:1.36"], runner=["busybox:1.36"])
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn("seed busybox:1.36: importing from the runner's Docker daemon", result.stdout)
        self.assertEqual(self.pulls(), [], result.stderr)
        self.assertIn("busybox:1.36", self.state["dind_store"])
        self.assertIn(["exec", "-i", DIND, "docker", "load", "-q"], self.state["calls"])

    def test_failed_pulls_are_retried_with_a_doubling_backoff_then_succeed(self):
        result = self.run_seed(
            ["busybox:1.36", "alpine:3.20"],
            pull_errors={
                "busybox:1.36": [error_for(ERR_429, "busybox:1.36")],
                "alpine:3.20": [error_for(ERR_TLS, "alpine:3.20"), error_for(ERR_TLS, "alpine:3.20")],
            },
        )
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn("seed busybox:1.36: pull attempt 1/4 failed: " + error_for(ERR_429, "busybox:1.36"), result.stderr)
        self.assertIn("seed busybox:1.36: pulled on attempt 2/4", result.stdout)
        self.assertIn("seed alpine:3.20: pulled on attempt 3/4", result.stdout)
        self.assertEqual(self.sleeps(), ["10", "10", "20"])
        self.assertEqual(len(self.pulls()), 5)
        self.assertEqual(sorted(self.state["dind_store"]), ["alpine:3.20", "busybox:1.36"])

    def test_exhausted_retries_fail_naming_the_image_and_the_last_error(self):
        errors = [error_for(ERR_429, "python:3.12")] * 3 + [error_for(ERR_TLS, "python:3.12")]
        result = self.run_seed(
            ["busybox:1.36", "python:3.12", "alpine:3.20"],
            pull_errors={"python:3.12": errors},
        )
        self.assertEqual(result.returncode, 1)
        self.assertIn(
            "seed python:3.12: giving up after 4 attempts; last error: " + error_for(ERR_TLS, "python:3.12"),
            result.stderr,
        )
        self.assertEqual(self.sleeps(), ["10", "20", "40"])
        # Nothing after the failed image is attempted: the job stops there.
        self.assertNotIn("alpine:3.20", " ".join(" ".join(c) for c in self.state["calls"]))
        self.assertNotIn("python:3.12", self.state["dind_store"])

    def test_attempts_can_be_lowered_to_one(self):
        result = self.run_seed(
            ["busybox:1.36"],
            pull_errors={"busybox:1.36": [error_for(ERR_429, "busybox:1.36")]},
            attempts=1,
        )
        self.assertEqual(result.returncode, 1)
        self.assertIn("giving up after 1 attempts", result.stderr)
        self.assertEqual(self.sleeps(), [])

    def test_a_failed_import_falls_back_to_pulling(self):
        result = self.run_seed(["busybox:1.36"], runner=["busybox:1.36"], save_fails=["busybox:1.36"])
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn("import from the runner's Docker daemon failed, pulling instead", result.stderr)
        self.assertEqual(len(self.pulls()), 1)
        self.assertIn("busybox:1.36", self.state["dind_store"])

    def test_missing_arguments_are_a_usage_error(self):
        result = subprocess.run(["bash", str(SCRIPT), DIND], capture_output=True, text=True)
        self.assertEqual(result.returncode, 2)
        self.assertIn("usage:", result.stderr)


if __name__ == "__main__":
    unittest.main()
