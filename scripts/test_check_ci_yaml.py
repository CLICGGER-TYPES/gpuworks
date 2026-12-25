"""Exercise CI scheduling, bounded test output and Make's failure boundary offline."""

import os
import pathlib
import re
import shlex
import subprocess
import sys
import tempfile
import textwrap
import unittest


ROOT = pathlib.Path(__file__).resolve().parents[1]
CHECK = ROOT / "scripts/check_ci_yaml.sh"


def change_job_needs(text, name, needs):
    pattern = r"(?ms)^" + re.escape(name) + r":\n.*?(?=^[A-Za-z0-9_.-]+:|\Z)"
    match = re.search(pattern, text)
    if match is None:
        raise AssertionError("missing fixture job " + name)
    block = re.sub(r"(?m)^  needs:.*\n(?:^    .*\n)*", "", match.group())
    block = block.replace(name + ":\n", name + ":\n  needs: " + needs + "\n", 1)
    return text[:match.start()] + block + text[match.end():]


def ci_block(text, key):
    """Read a mapping block in the two-space layout used by check_ci_yaml.sh."""
    lines = iter(text.splitlines())
    for line in lines:
        if line.partition("#")[0].rstrip() == key + ":":
            break
    else:
        raise AssertionError(f"missing CI block {key}")
    body = []
    for line in lines:
        if not line.strip() or line.lstrip().startswith("#"):
            continue
        if not line.startswith("  "):
            break
        body.append(line[2:])
    return "\n".join(body)


class CIGateTests(unittest.TestCase):
    def check_go_builders(self, gitlab, github, dockerfile, shipped=None):
        version = re.search(r"(?m)^go[ \t]+(\S+)", (ROOT / "go.mod").read_text()).group(1)
        # Docker runs the digest even if every tag says something different.
        if shipped is not None:
            self.assertEqual(shipped, "go" + version, "Go shipped by the change-record image")

        args = re.findall(r"(?m)^[ \t]*(?i:ARG)[ \t]+GO_IMAGE=(.*)$", dockerfile)
        self.assertEqual(len(args), 1, "core-test Dockerfile GO_IMAGE")
        values = shlex.split(args[0])
        self.assertEqual(len(values), 1, "missing or ambiguous core-test GO_IMAGE")
        image = values[0]
        self.assertRegex(image, rf"^golang:{re.escape(version)}@sha256:[0-9a-f]{{64}}$")
        self.assertRegex(dockerfile, r"(?m)^[ \t]*(?i:FROM)[ \t]+\$(?:\{GO_IMAGE\}|GO_IMAGE)[ \t]*$")

        def check_field(job, body, section, key):
            values = re.findall(r"(?m)^" + key + r":[ \t]*(.*)$", ci_block(body, section))
            self.assertEqual(len(values), 1, f"{job}.{section}.{key}")
            words = shlex.split(re.sub(r"[ \t]+#.*", "", values[0]))
            if words and words[0].startswith("&"):
                words.pop(0)
            self.assertEqual(words, [image], f"{job}.{section}.{key}")

        for job in (".go-core", "docs-build", ".l4-cloud"):
            check_field(job, ci_block(gitlab, job), "image", "name")

        # The image argument immediately precedes the command in each docker run.
        # GitLab folds the lines, GitHub continues them with a backslash.
        for job, jobs, section, command in (
            (".docker-core", gitlab, "variables", "sh -c "),
            ("release-agent-image", gitlab, "variables", "make agent-image-publish "),
            ("l4-ascend-pool-partition-inference", gitlab, None, "sh -c "),
            ("docker-suite", ci_block(github, "jobs"), "env", "make test-"),
        ):
            body = ci_block(jobs, job)
            if section:
                check_field(job, body, section, "DOCKER_GO_IMAGE")
            lines = ci_block(body, "steps" if section == "env" else "script").splitlines()
            refs = [shlex.split(line.rstrip(" \\")) for line, following in zip(lines, lines[1:])
                    if following.lstrip().startswith(command)]
            expected = "$DOCKER_GO_IMAGE" if section else image
            self.assertEqual(refs, [[expected]], job)

    def test_go_builders_use_the_module_version_and_same_image_digest(self):
        self.check_go_builders((ROOT / ".gitlab-ci.yml").read_text(), CI_WORKFLOW.read_text(),
                               (ROOT / "build/core-test-image/Dockerfile").read_text(),
                               os.environ.get("GPUWORKS_BUILDER_GOVERSION"))

    def test_go_builder_check_ignores_comments_but_requires_each_job(self):
        gitlab = (ROOT / ".gitlab-ci.yml").read_text()
        github = CI_WORKFLOW.read_text()
        dockerfile = (ROOT / "build/core-test-image/Dockerfile").read_text()
        comment = "\n# previous builder golang:old\n"
        self.check_go_builders(gitlab + comment, github + comment, dockerfile + comment)

        # Drop just one builder's tag. The same file still has other valid builders.
        changed = re.sub(r"""(?m)^(    DOCKER_GO_IMAGE:[ \t]*["']?golang):[0-9.]+@""",
                         r"\1@", gitlab, count=1)
        self.assertNotEqual(changed, gitlab, "missing DOCKER_GO_IMAGE fixture")
        with self.assertRaisesRegex(AssertionError, "DOCKER_GO_IMAGE"):
            self.check_go_builders(changed, github, dockerfile)

    def test_go_builder_check_rejects_a_mislabeled_image(self):
        # The previous digest reports go1.26.11 even with the 1.26.12 tag (GWKS-1197).
        with self.assertRaisesRegex(AssertionError, "Go shipped"):
            self.check_go_builders((ROOT / ".gitlab-ci.yml").read_text(), CI_WORKFLOW.read_text(),
                                   (ROOT / "build/core-test-image/Dockerfile").read_text(), "go1.26.11")

    def core_test_command(self):
        text = (ROOT / ".gitlab-ci.yml").read_text()
        job = re.search(r"(?ms)^core-test:\n(.*?)(?=^[A-Za-z0-9_.-]+:|\Z)", text).group(1)
        script = re.search(r"(?ms)^  script:\n(.*?)(?=^  [a-z_]+:|\Z)", job).group(1)
        for item in re.findall(r"(?ms)^    - (.*?)(?=^    - |\Z)", script):
            if "-coverprofile=coverage-core.out ./..." in item:
                return textwrap.dedent(item[2:] if item.startswith("|\n") else item)
        self.fail("core-test Go command not found")

    def run_noisy_core_test(self, status):
        with tempfile.TemporaryDirectory(prefix="gpuworks-ci-test-log-") as directory:
            root = pathlib.Path(directory)
            binary = root / "go"
            binary.write_text("#!" + sys.executable + "\n" + textwrap.dedent("""\
                import os, sys
                status = int(os.environ['GPUWORKS_FIXTURE_GO_EXIT'])
                if status:
                    print('--- FAIL: TestEarlyFailure (0.00s)')
                for _ in range(70000):
                    print('verbose successful test output ' + 'x' * 50)
                if status:
                    print('--- FAIL: TestLateFailure (0.00s)')
                    print('FAIL gpuworks.fixture/late')
                else:
                    print('PASS')
                sys.exit(status)
                """))
            binary.chmod(0o755)
            env = {**os.environ, "PATH": str(root) + os.pathsep + os.environ["PATH"],
                   "GPUWORKS_FIXTURE_GO_EXIT": str(status)}
            command = self.core_test_command() + "\nprintf ready > next-step\n"
            result = subprocess.run(["sh", "-e", "-c", command], cwd=root,
                                    env=env, capture_output=True, text=True, check=False)
            self.assertEqual(result.returncode, status, result.stderr)
            self.assertEqual((root / "next-step").exists(), status == 0,
                             "a successful test must continue to the build-tag checks; a failure must stop")
            self.assertLess(len(result.stdout.encode()), 65536, "console output must fit below the runner's 4 MB cap")
            log = (root / ".testlogs/core-test.log").read_text()
            self.assertGreater(len(log.encode()), 4 * 1024 * 1024)
            return result.stdout, log

    def test_noisy_core_failure_keeps_early_and_late_failures_and_exit_status(self):
        output, log = self.run_noisy_core_test(23)
        for name in ("TestEarlyFailure", "TestLateFailure"):
            self.assertIn(name, output)
            self.assertIn(name, log)

    def test_noisy_core_success_keeps_the_full_log_without_flooding_the_console(self):
        output, _ = self.run_noisy_core_test(0)
        self.assertIn("PASS", output)

    def check(self, text):
        with tempfile.TemporaryDirectory(prefix="gpuworks-ci-dag-") as directory:
            pathlib.Path(directory, ".gitlab-ci.yml").write_text(text)
            return subprocess.run([str(CHECK)], cwd=directory, text=True,
                                  capture_output=True, check=False)

    def test_current_pipeline_is_gated(self):
        result = self.check((ROOT / ".gitlab-ci.yml").read_text())
        self.assertEqual(result.returncode, 0, result.stderr)

    def test_ui_shards_cannot_bypass_gate_with_empty_needs(self):
        text = change_job_needs((ROOT / ".gitlab-ci.yml").read_text(), "core-ui-test", "[]")
        result = self.check(text)
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("core-ui-test can start without", result.stderr)

    def test_inherited_go_and_docker_jobs_cannot_bypass_gate(self):
        text = change_job_needs((ROOT / ".gitlab-ci.yml").read_text(), "core-ui", "[]")
        result = self.check(text)
        self.assertNotEqual(result.returncode, 0)
        for job in ("core-ui", "core-test", "core-l2", "core-l3"):
            self.assertIn(job + " can start without", result.stderr)

    def test_gate_cannot_depend_on_ui(self):
        text = change_job_needs((ROOT / ".gitlab-ci.yml").read_text(), "change-record", "[core-ui]")
        result = self.check(text)
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("earlier stage", result.stderr)

    def test_gate_failure_cannot_be_ignored(self):
        text = (ROOT / ".gitlab-ci.yml").read_text().replace(
            "change-record:\n", "change-record:\n  allow_failure: true\n", 1)
        result = self.check(text)
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("mandatory on_success job", result.stderr)

    def test_legacy_pipeline_without_gate_is_rejected(self):
        result = self.check("stages:\n  - core-prepare\n  - core\n"
                            "core-ui:\n  stage: core-prepare\n"
                            "core-test:\n  stage: core\n  needs: [core-ui]\n"
                            "core-ui-test:\n  stage: core\n  needs: []\n")
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("missing change-record job", result.stderr)

    def test_make_parallel_failure_stops_ui_and_tests(self):
        text = (ROOT / "Makefile").read_text()
        targets = ("test", "test-unit", "test-unit-checked")
        rules = []
        prerequisites = set()
        for target in targets:
            match = re.search(r"(?m)^" + target + r":([^\n]*)\n((?:\t[^\n]*\n)*)", text)
            self.assertIsNotNone(match, target)
            rules.append(match.group())
            prerequisites.update(match.group(1).split())
        for goal in ("test", "test-unit"):
            with self.subTest(goal=goal), tempfile.TemporaryDirectory(prefix="gpuworks-make-gate-") as directory:
                fixture = pathlib.Path(directory, "Makefile")
                bodies = [".PHONY: " + " ".join(prerequisites | set(targets)) + "\n"] + rules
                for target in sorted(prerequisites - set(targets)):
                    recipe = "sleep 0.1; exit 9" if target == "check-change-record" else "touch work-started"
                    bodies.append(target + ":\n\t@" + recipe + "\n")
                fixture.write_text("\n".join(bodies))
                result = subprocess.run(["make", "--no-print-directory", "-j8", goal],
                                        cwd=directory, text=True, capture_output=True, check=False)
                self.assertNotEqual(result.returncode, 0)
                self.assertIn("check-change-record", result.stderr)
                self.assertFalse(pathlib.Path(directory, "work-started").exists(), result.stdout)


HA_WORKFLOW = ROOT / ".github/workflows/ha-guards.yml"
CI_WORKFLOW = ROOT / ".github/workflows/ci.yml"


def check_workflows(ha_guards, ci):
    """Run the check on a tree holding these two workflows; None leaves one out."""
    with tempfile.TemporaryDirectory(prefix="gpuworks-ci-ha-") as directory:
        workflows = pathlib.Path(directory, ".github/workflows")
        workflows.mkdir(parents=True)
        for name, text in (("ha-guards.yml", ha_guards), ("ci.yml", ci)):
            if text is not None:
                (workflows / name).write_text(text)
        return subprocess.run([str(CHECK)], cwd=directory, text=True,
                              capture_output=True, check=False)


class HAGuardsWorkflowTests(unittest.TestCase):
    """The merge queue's HA guards job cannot be dropped or weakened."""

    WORKFLOW = HA_WORKFLOW

    def check(self, text):
        return check_workflows(text, CI_WORKFLOW.read_text())

    def test_current_workflow_passes(self):
        result = self.check(self.WORKFLOW.read_text())
        self.assertEqual(result.returncode, 0, result.stderr)

    def test_weakened_workflows_are_rejected(self):
        text = self.WORKFLOW.read_text()
        cases = {
            "removed": (None, "missing"),
            "no merge queue trigger": (text.replace("  merge_group:\n", "", 1), "must run on merge_group"),
            "hosted runner": (text.replace("[self-hosted, linux, x64, ha-helper]", "ubuntu-24.04"), "runs-on"),
            "one part": (text.replace("part: [matrix, rest]", "part: [rest]"), "parts matrix and rest"),
            "no fetch": (text.replace("python3 -B scripts/ha_guards.py fetch ", "true "), "must fetch the helper"),
            "another target": (text.replace("run: make test-ha-guards HA_GUARDS_PART=", "run: make test-dqlite-engine HA_GUARDS_PART="), "must run make test-ha-guards"),
            "conditional": (text.replace("    runs-on:", "    if: false\n    runs-on:", 1), "may not be conditional"),
            "allowed to fail": (text.replace("    timeout-minutes: 200", "    timeout-minutes: 200\n    continue-on-error: true", 1), "may not be conditional"),
        }
        for name, (mutated, message) in cases.items():
            with self.subTest(name):
                self.assertNotEqual(mutated, text)
                result = self.check(mutated)
                self.assertNotEqual(result.returncode, 0)
                self.assertIn(message, result.stderr)


class CIMergeQueueTests(unittest.TestCase):
    """ci.yml's gates run, unskipped, in the merge queue."""

    def check(self, ci):
        return check_workflows(HA_WORKFLOW.read_text(), ci)

    def test_current_ci_passes(self):
        result = self.check(CI_WORKFLOW.read_text())
        self.assertEqual(result.returncode, 0, result.stderr)

    def test_weakened_ci_is_rejected(self):
        ci = CI_WORKFLOW.read_text()
        skipped = "ci.yml: a job or step may not be skipped by event"
        queue_base = 'ci.yml: the change scope may get a base only under [ "$EVENT" = pull_request ]'
        scope_call = 'ci.yml: the change scope must be called once, as ci_change_scope.py "$base"'
        ui = "  ui:\n    runs-on:"

        def ui_if(condition):
            return ci.replace(ui, "  ui:\n    if: " + condition + "\n    runs-on:", 1)

        call = 'python3 -B scripts/ci_change_scope.py "$base"'
        cases = {
            "removed": (None, "ci.yml: missing"),
            "no merge queue trigger": (ci.replace("  merge_group:\n", "", 1), "ci.yml: must run on merge_group"),
            "job skipped in the queue": (ui_if("github.event_name != 'merge_group'"), "ci.yml: may not single out merge_group outside the trigger"),
            "job skipped by event": (ui_if("github.event_name == 'pull_request'"), skipped),
            "job skipped by the queue's ref": (ui_if("!startsWith(github.ref, 'refs/heads/gh-readonly-queue')"), skipped),
            "job skipped by head_ref": (ui_if("github.head_ref != ''"), skipped),
            "job skipped by base_ref": (ui_if("github.base_ref != ''"), skipped),
            "folded condition": (ci.replace(ui, "  ui:\n    if: >-\n      ${{ !cancelled() &&\n      github.head_ref != '' }}\n    runs-on:", 1), skipped),
            "step skipped by event": (ci.replace("        if: inputs.release_gates", "        if: inputs.release_gates || github.event.pull_request", 1), skipped),
            "queue base for the change scope": (ci.replace('if [ "$EVENT" = pull_request ]; then', 'if [ -n "$BASE_REF" ]; then', 1), queue_base),
            "second base": (ci.replace("          python3 -B scripts/ci_change_scope.py", "          base=HEAD~1\n          python3 -B scripts/ci_change_scope.py", 1), queue_base),
            "literal base": (ci.replace(call, "python3 -B scripts/ci_change_scope.py HEAD~1", 1), scope_call),
            "second call": (ci.replace(call, call + ' | tee -a "$GITHUB_OUTPUT"\n          python3 -B scripts/ci_change_scope.py HEAD~1', 1), scope_call),
        }
        for name, (mutated, message) in cases.items():
            with self.subTest(name):
                self.assertNotEqual(mutated, ci)
                result = self.check(mutated)
                self.assertNotEqual(result.returncode, 0)
                self.assertIn(message, result.stderr)


if __name__ == "__main__":
    unittest.main()
