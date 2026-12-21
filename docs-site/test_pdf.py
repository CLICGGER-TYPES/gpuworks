import os
from pathlib import Path
import shutil
import subprocess
import tempfile
import unittest
from html.parser import HTMLParser
from unittest import mock

import export_pdf


ROOT = Path(__file__).resolve().parent


class IdentityTest(unittest.TestCase):
    def test_release_and_preview_identities_are_accepted(self):
        for version in ("v26.11.3", "preview-abcdef0"):
            export_pdf.validate_identity(version, "abcdef0123456789")

    def test_unsafe_names_and_unknown_sources_are_rejected(self):
        for version in ("", "../v26.11.3", "v1/a", "/tmp/report", "v1\nforged", "a" * 81):
            with self.subTest(version=version), self.assertRaises(ValueError):
                export_pdf.validate_identity(version, "abcdef0")
        for commit in ("", "unknown", "ABCDEF0", "abc", "abc1234\n"):
            with self.subTest(commit=commit), self.assertRaises(ValueError):
                export_pdf.validate_identity("v26.11.3", commit)

    def test_metadata_reads_the_canonical_url_and_decodes_entities(self):
        source = '<meta name="unrelated" content="ignored"><meta content="https://docs.invalid/docs/?a=1&amp;b=2" name="handbook-base-url">'
        self.assertEqual(export_pdf.Metadata(source).base_url, "https://docs.invalid/docs/?a=1&b=2")

    def test_incomplete_pdf_is_rejected_before_external_validation(self):
        with tempfile.TemporaryDirectory() as folder:
            path = Path(folder) / "broken.pdf"
            for data in (b"", b"%PDF-1.7\ntruncated", b"not-pdf\n%%EOF"):
                path.write_bytes(data)
                with self.subTest(data=data), self.assertRaisesRegex(ValueError, "incomplete PDF"):
                    export_pdf.validate_pdf(path, "zh", "v26.11.3", "abcdef0", "end")

    def test_validate_pdf_rejects_leaked_template_map_and_theme_markup(self):
        base = f"{export_pdf.TITLES['zh']} v26.11.3 abcdef0 end"
        export_pdf.validate_pdf_text(base + " <p>example in prose</p>", Path("ok.pdf"), "zh", "v26.11.3", "abcdef0", "end")
        leaks = (
            ("template map output", base + " map[book:<p>hello</p> plain:<p>hello</p>]"),
            ("template map output", base + " map[plain:<p>hello</p>]"),
            ("rendered theme HTML", base + ' <div class="td-code" id="c1">'),
            ("rendered theme HTML", base + ' <pre class="td-mermaid-source">'),
            ("rendered theme HTML", base + ' <figure class="td-diagram">'),
            ("rendered theme HTML", base + ' <img class="td-image" src="/a.png">'),
        )
        with tempfile.TemporaryDirectory() as folder:
            path = Path(folder) / "leaked.pdf"
            path.write_bytes(b"%PDF-1.7\nbody\n%%EOF\n")
            for expected_error, extracted in leaks:
                with self.subTest(extracted=extracted):
                    completed = subprocess.CompletedProcess(["pdftotext"], 0, stdout=extracted, stderr="")
                    with mock.patch.object(export_pdf.subprocess, "run", return_value=completed):
                        with self.assertRaisesRegex(ValueError, expected_error):
                            export_pdf.validate_pdf(path, "zh", "v26.11.3", "abcdef0", "end")

    def test_validate_handbook_html_guards_against_unrendered_articles(self):
        with tempfile.TemporaryDirectory() as folder:
            path = Path(folder) / "index.html"
            path.write_text(
                '<article id="a1" data-source-path="tutorials/a.md"><h1>A</h1>'
                '<p>Rendered body</p><pre><code>&lt;div class="example"&gt;&lt;p&gt;ok&lt;/p&gt;&lt;/div&gt;</code></pre>'
                '<img src="/docs/img/a.png" alt="a"></article>',
                encoding="utf-8",
            )
            self.assertEqual(export_pdf.validate_handbook_html(path, require_images=True), {"articles": 1, "images": 1})

            cases = (
                ("unrendered template map", '<article id="a1"><h1>A</h1>map[book:&lt;p&gt;hi&lt;/p&gt; plain:&lt;p&gt;hi&lt;/p&gt;]</article>', False),
                ("unrendered template map", '<article id="a1"><h1>A</h1><p>map[plain:hello]</p></article>', False),
                ("escaped HTML markup", '<article id="a1"><h1>A</h1><p>Raw &lt;p&gt;tag&lt;/p&gt;</p></article>', False),
                ("no rendered body elements", '<article id="a1"><h1>A</h1>Plain text only</article>', False),
                ("no <article> elements", '<html><body><p>Empty</p></body></html>', False),
                ("no rendered <img> elements", '<article id="a1"><h1>A</h1><p>No images</p></article>', True),
            )
            for pattern, html, require_images in cases:
                with self.subTest(pattern=pattern, html=html):
                    path.write_text(html, encoding="utf-8")
                    with self.assertRaisesRegex(ValueError, pattern):
                        export_pdf.validate_handbook_html(path, require_images=require_images)


class HandbookHTML(HTMLParser):
    def __init__(self, text):
        super().__init__()
        self.articles = []
        self.placeholders = set()
        self.links = []
        self._current_article = None
        self.feed(text)

    def handle_starttag(self, tag, attrs):
        attrs = dict(attrs)
        if tag == "article":
            entry = dict(attrs)
            entry["paragraphs"] = 0
            self.articles.append(entry)
            self._current_article = entry
        elif self._current_article is not None and tag == "p":
            self._current_article["paragraphs"] += 1
        if tag == "a":
            self.links.append(attrs.get("href", ""))
        self.placeholders.update(key for key in attrs if key.startswith("data-handbook-"))

    def handle_endtag(self, tag):
        if tag == "article":
            self._current_article = None


class HandbookTemplateTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        hugo = os.environ.get("HUGO_BIN") or shutil.which("hugo")
        if not hugo:
            raise RuntimeError("Hugo is required: set HUGO_BIN or install hugo on PATH")
        cls.temp = tempfile.TemporaryDirectory()
        cls.addClassCleanup(cls.temp.cleanup)
        cls.root = Path(cls.temp.name)

        def write(name, content):
            path = cls.root / name
            path.parent.mkdir(parents=True, exist_ok=True)
            path.write_text(content, encoding="utf-8")

        write("hugo.toml", '''baseURL = "https://docs.invalid/docs/"
defaultContentLanguage = "zh"
disableKinds = ["taxonomy", "term", "rss", "sitemap"]
[languages.zh]
weight = 1
[languages.en]
weight = 2
[outputs]
home = ["HTML", "handbook"]
[outputFormats.handbook]
mediaType = "text/html"
baseName = "index"
path = "handbook"
isHTML = true
permalinkable = false
''')
        write("layouts/index.handbook.html", (ROOT / "layouts/index.handbook.html").read_text())
        write(
            "layouts/_partials/print/page-content.html",
            '{{- $html := .page.Content -}}{{- return (dict "plain" $html "book" $html "plainHeadings" (slice) "bookHeadings" (slice)) -}}',
        )
        write("layouts/_default/single.html", "{{ .Content }}")
        write("layouts/_default/list.html", "{{ .Content }}")
        write("assets/css/handbook.css", (ROOT / "assets/css/handbook.css").read_text())
        write("assets/third_party/mermaid/mermaid.min.js", "// Template fixture: no diagrams are authored.\n")
        for language, suffix in (("zh", ""), ("en", ".en")):
            write(f"content/_index{suffix}.md", f"---\ntitle: Home {language}\n---\n")
            for section in ("tutorials", "how-to", "reference", "explanation", "dev", "adr", "releases"):
                write(f"content/{section}/_index{suffix}.md", f"---\ntitle: {section} {language}\n---\n")
                # Reverse filename/weight order to prove that the navigation
                # weight, rather than filesystem order, controls the manual.
                for filename, weight in (("a", 2), ("z", 1)):
                    write(f"content/{section}/{filename}{suffix}.md", f"---\ntitle: {section}-{filename}-{language}\nweight: {weight}\nsource_path: {section}/{filename}.md\n---\nUnique {section}-{filename}-{language} body.\n")
        subprocess.run([hugo, "--source", str(cls.root), "--quiet"], check=True, capture_output=True, text=True)

    def test_only_user_sections_are_included_in_navigation_order_for_each_language(self):
        for language, prefix in (("zh", ""), ("en", "en/")):
            with self.subTest(language=language):
                path = self.root / "public" / prefix / "handbook/index.html"
                text = path.read_text()
                document = HandbookHTML(text)
                expected = [f"{section}/{name}.md" for section in ("tutorials", "how-to", "reference", "explanation") for name in ("z", "a")]
                self.assertEqual([article["data-source-path"] for article in document.articles], expected)
                self.assertEqual(len({article["id"] for article in document.articles}), len(expected))
                for article in document.articles:
                    self.assertTrue(article["data-page-path"].startswith(f"/docs/{prefix}"))
                    self.assertIn("#" + article["id"], document.links)
                    self.assertGreaterEqual(article["paragraphs"], 1, article)
                for section in ("tutorials", "how-to", "reference", "explanation"):
                    for name in ("z", "a"):
                        self.assertIn(f"<p>Unique {section}-{name}-{language} body.</p>", text)
                for forbidden in ("map[book:", "map[plain:", "&lt;p&gt;", "&lt;p>"):
                    self.assertNotIn(forbidden, text)
                export_pdf.validate_handbook_html(path)
                for omitted in ("dev", "adr", "releases"):
                    self.assertNotIn(f"Unique {omitted}-", text)
                self.assertIn(export_pdf.TITLES[language], text)
                self.assertEqual(document.placeholders, {"data-handbook-version", "data-handbook-commit"})


if __name__ == "__main__":
    unittest.main()
