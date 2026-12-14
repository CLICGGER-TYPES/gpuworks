import re
import shutil
import subprocess
import tempfile
import unittest
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]
VERSION = re.compile(r"v(\d+)\.(\d+)\.(\d+)")


def listed_versions(index: Path) -> list[str]:
    """Versions in the order the index links them, each once."""
    seen = []
    for name in re.findall(r"\]\((v\d+\.\d+\.\d+)\.md\)", index.read_text(encoding="utf-8")):
        if name not in seen:
            seen.append(name)
    return seen


def key(version: str) -> tuple[int, ...]:
    return tuple(int(part) for part in VERSION.fullmatch(version).groups())


class ReleaseNotesTest(unittest.TestCase):
    """The published release notes stay one consistent record of every version."""

    def setUp(self):
        self.source = ROOT / "docs" / "releases"
        self.versions = listed_versions(self.source / "README.md")

    def test_every_page_is_listed_and_every_listed_version_has_both_pages(self):
        pages = sorted(path.stem for path in self.source.glob("v*.md"))
        self.assertEqual(sorted(self.versions), pages)
        for version in self.versions:
            self.assertTrue((ROOT / "docs-en" / "releases" / f"{version}.md").is_file(), version)
        self.assertEqual(listed_versions(ROOT / "docs-en" / "releases" / "README.md"), self.versions)

    def test_versions_are_listed_newest_first(self):
        self.assertTrue(self.versions)
        self.assertEqual(self.versions, sorted(self.versions, key=key, reverse=True))

    def test_each_page_is_titled_by_its_version(self):
        for language in ("docs", "docs-en"):
            for version in self.versions:
                first = (ROOT / language / "releases" / f"{version}.md").read_text(encoding="utf-8").splitlines()[0]
                self.assertEqual(first, f"# {version}", f"{language}/releases/{version}.md")

    def test_full_changelog_compares_with_the_previous_version(self):
        for language in ("docs", "docs-en"):
            for newer, older in zip(self.versions, self.versions[1:]):
                body = (ROOT / language / "releases" / f"{newer}.md").read_text(encoding="utf-8")
                self.assertIn(f"/compare/{older}...{newer})", body, f"{language}/releases/{newer}.md")

    def test_the_release_job_titles_the_release_and_takes_its_body_from_the_script(self):
        workflow = (ROOT / ".github" / "workflows" / "release.yml").read_text(encoding="utf-8")
        notes = re.search(r'--notes-file "([^"]+)"', workflow)[1]
        self.assertNotIn("docs-en/", notes, "the release body must not be the raw English page")
        self.assertIn(f'sh scripts/github_release_body.sh "$TAG" "$GITHUB_SHA" > "{notes}"', workflow)
        self.assertIn('--title "GPUWorks $TAG"', workflow)

    def test_the_newest_notes_render_a_release_body(self):
        version = self.versions[0]
        page = (ROOT / "docs-en" / "releases" / f"{version}.md").read_text(encoding="utf-8")
        result = release_body(ROOT, version, COMMIT)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertTrue(result.stdout.startswith(f"GPUWorks {version[1:]}\n\n"))
        self.assertIn(intro(page).replace("the upgrade notes below", "the upgrade notes"), result.stdout)
        self.assertNotIn("translation-", result.stdout)
        self.assertIn(f"Release commit: `{COMMIT}`.", result.stdout)


COMMIT = "0123456789abcdef0123456789abcdef01234567"
SCRIPT = ROOT / "scripts" / "github_release_body.sh"
FIXTURE = """# v9.8.7

Released 2099-01-02 · Release line 9.8 · Commit `0123456`

The first release of the 9.8 line. It adds a thing,
and it changes another; read the upgrade notes below before upgrading.

## Upgrade Notes

- Not part of the summary.

<!-- translation-source-sha256: 00 ## Upgrade Notes -->
"""


def intro(page: str) -> str:
    """The first paragraph after the "Released" line, joined into one line."""
    return " ".join(page.split("\n\n")[2].splitlines())


def release_body(root: Path, *args: str) -> subprocess.CompletedProcess:
    return subprocess.run(["sh", str(SCRIPT), *args], cwd=root, capture_output=True, text=True)


class GitHubReleaseBodyTest(unittest.TestCase):
    """scripts/github_release_body.sh prints the download page of a version tag."""

    def setUp(self):
        self.root = Path(tempfile.mkdtemp())
        self.addCleanup(shutil.rmtree, self.root)
        (self.root / "docs-en" / "releases").mkdir(parents=True)

    def write(self, text: str, tag: str = "v9.8.7") -> None:
        (self.root / "docs-en" / "releases" / f"{tag}.md").write_text(text, encoding="utf-8")

    def test_renders_the_download_page(self):
        self.write(FIXTURE)
        result = release_body(self.root, "v9.8.7", COMMIT)
        self.assertEqual(result.returncode, 0, result.stderr)
        out = result.stdout
        dl = "https://github.com/flitai-io/gpuworks/releases/download/v9.8.7"
        blob = "https://github.com/flitai-io/gpuworks/blob/v9.8.7"
        self.assertEqual(out.splitlines()[0], "GPUWorks 9.8.7")
        self.assertIn(f"plus [SHA256SUMS]({dl}/SHA256SUMS).", out)
        self.assertIn(
            "The first release of the 9.8 line. It adds a thing, and it changes another; "
            "read the upgrade notes before upgrading. "
            f"See the [release notes]({blob}/docs-en/releases/v9.8.7.md) ([中文]({blob}/docs/releases/v9.8.7.md)).\n",
            out)
        self.assertIn("| Platform | GitHub | 阿里云 OSS（中国大陆） | 华为云 OBS（中国大陆） |", out)
        for name, arch in (("Linux x86_64", "linux-amd64"), ("Linux ARM64", "linux-arm64"),
                           ("macOS Intel", "darwin-amd64"), ("macOS Apple Silicon", "darwin-arm64")):
            f = f"gpuworks-v9.8.7-{arch}.tar.gz"
            self.assertIn(
                f"| {name} | [{f}]({dl}/{f}) "
                f"| [{f}](https://gpuworks-dl.oss-cn-shanghai.aliyuncs.com/releases/v9.8.7/{f}) "
                f"| [{f}](https://gpuworks-dl.obs.cn-east-3.myhuaweicloud.com/releases/v9.8.7/{f}) |\n", out)
        self.assertIn("tar -xzf gpuworks-v9.8.7-linux-amd64.tar.gz\ncd gpuworks-v9.8.7-linux-amd64\n", out)
        self.assertIn(f"[English PDF]({dl}/gpuworks-v9.8.7-en.pdf) · [中文 PDF]({dl}/gpuworks-v9.8.7-zh.pdf).", out)
        self.assertTrue(out.endswith(f"Release commit: `{COMMIT}`.\n"))
        self.assertNotIn("Not part of the summary", out)
        self.assertNotIn("translation-", out)

    def test_absolute_links_in_the_intro_pass_through(self):
        self.write(FIXTURE.replace("It adds a thing,", "It adds [a thing](https://example.com/x),"))
        result = release_body(self.root, "v9.8.7", COMMIT)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn("It adds [a thing](https://example.com/x), and", result.stdout)

    def test_refuses_relative_links_in_the_intro(self):
        self.write(FIXTURE.replace("It adds a thing,", "It adds [a thing](../how-to/x.md#y),"))
        result = release_body(self.root, "v9.8.7", COMMIT)
        self.assertEqual(result.returncode, 1)
        self.assertEqual(result.stdout, "")
        self.assertIn("relative links", result.stderr)
        self.assertIn("](../how-to/x.md#y)", result.stderr)

    def test_refuses_a_missing_page(self):
        result = release_body(self.root, "v9.8.7", COMMIT)
        self.assertEqual(result.returncode, 1)
        self.assertEqual(result.stdout, "")
        self.assertIn("missing docs-en/releases/v9.8.7.md", result.stderr)

    def test_refuses_missing_or_empty_arguments(self):
        self.write(FIXTURE)
        for args in ((), ("v9.8.7",), ("v9.8.7", ""), ("", COMMIT), ("v9.8.7", COMMIT, "extra")):
            with self.subTest(args=args):
                result = release_body(self.root, *args)
                self.assertEqual(result.returncode, 2)
                self.assertEqual(result.stdout, "")
                self.assertIn("usage:", result.stderr)

    def test_refuses_an_empty_intro(self):
        self.write("# v9.8.7\n\nReleased 2099-01-02\n\n## Upgrade Notes\n\n- x\n")
        result = release_body(self.root, "v9.8.7", COMMIT)
        self.assertEqual(result.returncode, 1)
        self.assertEqual(result.stdout, "")
        self.assertIn("no intro paragraph", result.stderr)

if __name__ == "__main__":
    unittest.main()
