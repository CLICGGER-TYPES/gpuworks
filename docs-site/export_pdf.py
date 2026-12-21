#!/usr/bin/env python3
"""Print the built, release-specific user handbook using existing browser tools."""
from __future__ import annotations

import argparse
import functools
import hashlib
from html.parser import HTMLParser
from http.server import SimpleHTTPRequestHandler, ThreadingHTTPServer
import json
import os
from pathlib import Path
import re
import shutil
import subprocess
import tempfile
import threading
from urllib.parse import urlsplit

ROOT = Path(__file__).resolve().parent
TITLES = {"zh": "GPUWorks 用户手册", "en": "GPUWorks User Guide"}
LEAKED_MAP_RE = re.compile(r"\bmap\[(?:book|plain):")
LEAKED_MARKUP_RE = re.compile(
    r"<(?:p|div|h[1-6]|table|ul|ol|pre|img)\b[^>]*>|</(?:p|div|h[1-6]|table|ul|ol|pre)>",
    re.IGNORECASE,
)
LEAKED_PDF_PATTERNS = (
    ("template map output", LEAKED_MAP_RE),
    ("rendered theme HTML", re.compile(r'<(?:div|pre|figure)\s+class="td-|<img\s+class="td-image"')),
)


class Metadata(HTMLParser):
    def __init__(self, source):
        super().__init__()
        self.base_url = ""
        self.feed(source)

    def handle_starttag(self, tag, attrs):
        attrs = dict(attrs)
        if tag == "meta" and attrs.get("name") == "handbook-base-url":
            self.base_url = attrs.get("content", "")


class HandbookHTMLValidator(HTMLParser):
    def __init__(self, path):
        super().__init__()
        self.path = path
        self.articles = []
        self.images = 0
        self._current_article = None
        self._article_depth = 0
        self._code_depth = 0
        self._text_buf = []

    def _flush_text(self):
        if not self._text_buf:
            return
        text = "".join(self._text_buf)
        self._text_buf.clear()
        if self._current_article is None:
            return
        label = self._current_article["label"]
        match = LEAKED_MAP_RE.search(text)
        if match:
            raise ValueError(f"{self.path}: unrendered template map in article {label}: {match.group(0)}")
        if self._code_depth == 0:
            match = LEAKED_MARKUP_RE.search(text)
            if match:
                raise ValueError(f"{self.path}: escaped HTML markup in article {label}: {match.group(0)}")

    def handle_starttag(self, tag, attrs):
        self._flush_text()
        attrs = dict(attrs)
        if tag == "article":
            self._article_depth += 1
            if self._article_depth == 1:
                self._current_article = {
                    "label": attrs.get("data-source-path") or attrs.get("id") or f"#{len(self.articles) + 1}",
                    "body_elements": 0,
                }
        elif self._current_article is not None and tag != "h1":
            self._current_article["body_elements"] += 1
        if tag in ("code", "pre"):
            self._code_depth += 1
        if tag == "img":
            self.images += 1

    def handle_startendtag(self, tag, attrs):
        self._flush_text()
        if self._current_article is not None and tag != "h1":
            self._current_article["body_elements"] += 1
        if tag == "img":
            self.images += 1

    def handle_endtag(self, tag):
        self._flush_text()
        if tag in ("code", "pre") and self._code_depth > 0:
            self._code_depth -= 1
        if tag == "article" and self._article_depth > 0:
            if self._article_depth == 1 and self._current_article is not None:
                self.articles.append(self._current_article)
                self._current_article = None
            self._article_depth -= 1

    def handle_data(self, data):
        if self._current_article is not None:
            self._text_buf.append(data)

    def close(self):
        self._flush_text()
        super().close()


def validate_handbook_html(path, *, require_images=False):
    path = Path(path)
    if not path.is_file() or path.stat().st_size == 0:
        raise ValueError(f"{path}: handbook HTML is missing or empty")
    source = path.read_text(encoding="utf-8")
    validator = HandbookHTMLValidator(path)
    validator.feed(source)
    validator.close()
    if not validator.articles:
        raise ValueError(f"{path}: handbook HTML contains no <article> elements")
    for article in validator.articles:
        if article["body_elements"] == 0:
            raise ValueError(f"{path}: article has no rendered body elements: {article['label']}")
    if require_images and validator.images == 0:
        raise ValueError(f"{path}: handbook HTML contains no rendered <img> elements")
    return {"articles": len(validator.articles), "images": validator.images}


def validate_identity(version, commit):
    if not re.fullmatch(r"[A-Za-z0-9][A-Za-z0-9._-]{0,79}", version):
        raise ValueError("version must be a filename-safe release identifier")
    if not re.fullmatch(r"[0-9a-f]{7,40}", commit):
        raise ValueError("commit must be the source Git commit (7 to 40 hex digits)")


def validate_pdf_text(text, path, language, version, commit, last_title):
    normalized = " ".join(text.split())
    for expected in (TITLES[language], version, commit, last_title):
        if " ".join(expected.split()) not in normalized:
            raise ValueError(f"{path}: missing searchable text: {expected}")
    for label, pattern in LEAKED_PDF_PATTERNS:
        match = pattern.search(normalized)
        if match:
            raise ValueError(f"{path}: leaked {label} in PDF text: {match.group(0)}")


def validate_pdf(path, language, version, commit, last_title):
    data = path.read_bytes()
    if not data.startswith(b"%PDF-") or not data.rstrip().endswith(b"%%EOF"):
        raise ValueError(f"{path}: incomplete PDF")
    text = subprocess.run(["pdftotext", str(path), "-"], check=True, capture_output=True, text=True).stdout
    validate_pdf_text(text, path, language, version, commit, last_title)
    info = subprocess.run(["pdfinfo", str(path)], check=True, capture_output=True, text=True).stdout
    pages = re.search(r"(?m)^Pages:\s+(\d+)$", info)
    if not pages or int(pages[1]) < 3:
        raise ValueError(f"{path}: handbook has too few pages")
    fonts = subprocess.run(["pdffonts", str(path)], check=True, capture_output=True, text=True).stdout
    if language == "zh" and not re.search(r"NotoSansCJK.*\s+yes\s+", fonts):
        raise ValueError(f"{path}: Chinese font is not embedded")
    destinations = subprocess.run(["pdfinfo", "-dests", str(path)], check=True, capture_output=True, text=True)
    if destinations.stderr:
        raise ValueError(f"{path}: invalid PDF destinations: {destinations.stderr.strip()}")
    return int(pages[1])


class SiteHandler(SimpleHTTPRequestHandler):
    def __init__(self, *args, prefix, **kwargs):
        self.prefix = prefix
        super().__init__(*args, **kwargs)

    def do_GET(self):
        if not urlsplit(self.path).path.startswith(self.prefix):
            self.send_error(404)
            return
        self.path = "/" + self.path[len(self.prefix):]
        super().do_GET()

    def log_message(self, *_args):
        pass


def export(public, output, version, commit, chrome):
    from playwright.sync_api import sync_playwright

    validate_identity(version, commit)
    manifest = json.loads((public / "docs-manifest.json").read_text(encoding="utf-8"))
    source_commit = manifest.get("commit", "")
    if not re.fullmatch(r"[0-9a-f]{7,40}", source_commit) or not (source_commit.startswith(commit) or commit.startswith(source_commit)):
        raise ValueError("built documentation does not match the requested source commit")
    for tool in ("pdftotext", "pdfinfo", "pdffonts", "fc-match"):
        if not shutil.which(tool):
            raise RuntimeError(f"{tool} is required to validate PDF output")
    font_languages = subprocess.run(["fc-match", "-f", "%{lang}", "Noto Sans CJK SC"], check=True, capture_output=True, text=True).stdout
    if "zh-cn" not in font_languages:
        raise RuntimeError("Install Noto Sans CJK SC before generating the Chinese handbook")
    inputs = {language: public / ("en/handbook/index.html" if language == "en" else "handbook/index.html") for language in TITLES}
    for path in inputs.values():
        validate_handbook_html(path)
    metadata = {language: Metadata(path.read_text(encoding="utf-8")) for language, path in inputs.items()}
    bases = {item.base_url for item in metadata.values()}
    if len(bases) != 1 or not urlsplit(next(iter(bases))).netloc:
        raise ValueError("both handbooks must have the same canonical site URL")
    prefix = urlsplit(next(iter(bases))).path.rstrip("/") + "/"
    names = {f"gpuworks-{version}-{language}.pdf" for language in TITLES} | {"SHA256SUMS"}
    if output.exists() and any(path.name not in names or not path.is_file() or path.is_symlink() for path in output.iterdir()):
        raise ValueError("output directory contains unrelated files; choose an empty directory")
    output.parent.mkdir(parents=True, exist_ok=True)
    handler = functools.partial(SiteHandler, directory=str(public), prefix=prefix)
    server = ThreadingHTTPServer(("127.0.0.1", 0), handler)
    thread = threading.Thread(target=server.serve_forever, daemon=True)
    thread.start()
    try:
        with tempfile.TemporaryDirectory(prefix="docs-pdf-", dir=output.parent) as temporary, sync_playwright() as play:
            stage = Path(temporary)
            browser = play.chromium.launch(executable_path=chrome, headless=True)
            try:
                for language in TITLES:
                    context = browser.new_context(locale="zh-CN" if language == "zh" else "en-US", color_scheme="light", viewport={"width": 688, "height": 1000})
                    errors = []
                    local = f"http://127.0.0.1:{server.server_port}"

                    def route(request):
                        if request.request.url.startswith((local + "/", "data:")):
                            request.continue_()
                        else:
                            errors.append(f"external resource: {request.request.url}")
                            request.abort()

                    context.route("**/*", route)
                    page = context.new_page()
                    page.on("pageerror", lambda error: errors.append(str(error)))
                    page.on("response", lambda response: errors.append(f"HTTP {response.status}: {response.url}") if response.status >= 400 else None)
                    page.on("requestfailed", lambda request: errors.append(f"{request.failure}: {request.url}"))
                    try:
                        page.emulate_media(media="print")
                        response = page.goto(local + prefix + ("en/" if language == "en" else "") + "handbook/", wait_until="load", timeout=120_000)
                        if response.status != 200:
                            raise RuntimeError(f"handbook returned HTTP {response.status}")
                        try:
                            details = page.evaluate((ROOT / "prepare_pdf.js").read_text(), {"version": version, "commit": commit, "language": language})
                        except Exception as error:
                            raise RuntimeError(f"{language} handbook: {error}; resource failures: {errors}") from error
                        if errors:
                            raise RuntimeError("; ".join(errors))
                        name = f"gpuworks-{version}-{language}.pdf"
                        page.pdf(path=str(stage / name), format="A4", print_background=True, prefer_css_page_size=True,
                                 display_header_footer=True, header_template="<span></span>",
                                 footer_template='<div style="width:100%;text-align:center;font-size:8px;color:#526078"><span class="pageNumber"></span> / <span class="totalPages"></span></div>',
                                 outline=True, tagged=True)
                        details["pages"] = validate_pdf(stage / name, language, version, commit, details.pop("lastTitle"))
                        print(json.dumps(details, ensure_ascii=False))
                    finally:
                        context.close()
            finally:
                browser.close()
            sums = "".join(f"{hashlib.sha256(path.read_bytes()).hexdigest()}  {path.name}\n" for path in sorted(stage.glob("*.pdf")))
            (stage / "SHA256SUMS").write_text(sums, encoding="utf-8")
            output.mkdir(exist_ok=True)
            for name in sorted(names):
                (stage / name).replace(output / name)
    finally:
        server.shutdown()
        server.server_close()
        thread.join()


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--public", type=Path, default=ROOT / "public")
    parser.add_argument("--output", type=Path, default=ROOT.parent / "dist/docs")
    parser.add_argument("--version", required=True)
    parser.add_argument("--commit", required=True)
    parser.add_argument("--chrome", default=os.environ.get("CHROME_PATH") or shutil.which("google-chrome") or shutil.which("chromium"))
    args = parser.parse_args()
    if not args.chrome:
        parser.error("install Chrome/Chromium or set CHROME_PATH")
    export(args.public.resolve(), args.output.resolve(), args.version, args.commit, args.chrome)


if __name__ == "__main__":
    main()
