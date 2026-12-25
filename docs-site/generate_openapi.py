#!/usr/bin/env python3
"""Derive an OpenAPI 3.0.3 document from docs/reference/api.md (or docs-en/).

Keeping the OpenAPI spec derived from api.md ensures the interactive ReDoc
explorer stays 100% synchronized with the authoritative route inventory without
duplicating 450+ endpoints in version control.
"""

from __future__ import annotations

import json
import re
from pathlib import Path

HTTP_METHODS = {"GET", "POST", "PUT", "PATCH", "DELETE", "HEAD", "OPTIONS"}
PATH_PARAM_RE = re.compile(r"\{([A-Za-z0-9_.-]+)\}")
MD_LINK_RE = re.compile(r"\[([^\]]+)\]\(([^)]+)\)")
SPLIT_ROW_RE = re.compile(r"(?<!\\)\|")


def _split_row(line: str) -> list[str]:
    inner = line.strip()
    if inner.startswith("|"):
        inner = inner[1:]
    if inner.endswith("|"):
        inner = inner[:-1]
    return [cell.strip().replace("\\|", "|") for cell in SPLIT_ROW_RE.split(inner)]


def _find_top_level(text: str, targets: tuple[str, ...]) -> int:
    depth_paren = 0
    depth_brace = 0
    depth_bracket = 0
    for i, ch in enumerate(text):
        if ch in "（(":
            depth_paren += 1
        elif ch in "）)":
            depth_paren = max(0, depth_paren - 1)
        elif ch == "{":
            depth_brace += 1
        elif ch == "}":
            depth_brace = max(0, depth_brace - 1)
        elif ch == "[":
            depth_bracket += 1
        elif ch == "]":
            depth_bracket = max(0, depth_bracket - 1)
        if depth_paren == 0 and depth_brace == 0 and depth_bracket == 0:
            for target in targets:
                if text.startswith(target, i):
                    return i
    return -1


def _split_top_level(text: str, separators: tuple[str, ...]) -> list[str]:
    parts: list[str] = []
    start = 0
    depth_paren = 0
    depth_brace = 0
    depth_bracket = 0
    i = 0
    n = len(text)
    while i < n:
        ch = text[i]
        if ch in "（(":
            depth_paren += 1
        elif ch in "）)":
            depth_paren = max(0, depth_paren - 1)
        elif ch == "{":
            depth_brace += 1
        elif ch == "}":
            depth_brace = max(0, depth_brace - 1)
        elif ch == "[":
            depth_bracket += 1
        elif ch == "]":
            depth_bracket = max(0, depth_bracket - 1)
        if depth_paren == 0 and depth_brace == 0 and depth_bracket == 0:
            matched = next((sep for sep in separators if text.startswith(sep, i)), None)
            if matched is not None:
                chunk = text[start:i].strip()
                if chunk:
                    parts.append(chunk)
                i += len(matched)
                start = i
                continue
        i += 1
    tail = text[start:].strip()
    if tail:
        parts.append(tail)
    return parts


def _strip_balanced_spans(text: str, open_ch: str, close_ch: str, language: str = "zh") -> str:
    """Remove balanced bracket/brace/paren spans like `{a, b}` or `[{...}]` cleanly."""
    out: list[str] = []
    i = 0
    n = len(text)
    while i < n:
        ch = text[i]
        if ch == open_ch:
            j = i + 1
            depth = 1
            while j < n and depth > 0:
                if text[j] == open_ch:
                    depth += 1
                elif text[j] == close_ch:
                    depth -= 1
                j += 1
            if open_ch == "{":
                after = text[j:].lstrip()
                before = "".join(out).rstrip()
                if before and after and language == "en" and re.search(
                    r"\b(exchanges?|sends?|posts?|submits?|passes?)$", before, re.IGNORECASE
                ):
                    out.append(" payload ")
                elif before and after and language == "zh" and before.endswith("用"):
                    trimmed = before[:-1].rstrip()
                    out = [trimmed + " "] if trimmed else []
                else:
                    out.append(" ")
            else:
                out.append(" ")
            i = j
            continue
        out.append(ch)
        i += 1
    result = re.sub(r"\s{2,}", " ", "".join(out)).strip()
    if language == "zh":
        result = re.sub(r"(?<=[\u4e00-\u9fff])\s+(?=[\u4e00-\u9fff])", "", result)
    return result


def _rewrite_description_links(text: str, language: str) -> str:
    """Rewrite relative api.md links so they resolve from OINK's redoc-frame.html.

    OINK serves the ReDoc iframe at `<site-root>/js/chunks/redoc-frame.<hash>.html`,
    so `../../` reaches the site root across localhost, `/docs/`, RTD PR previews
    (`/920/`), and RTD production (`/en/latest/`).
    """
    lang_prefix = "../../en/" if language == "en" else "../../"

    def repl(match: re.Match) -> str:
        label, target = match.group(1), match.group(2).strip()
        if target.startswith(("http://", "https://", "mailto:", "/")):
            return match.group(0)
        if target.startswith("#"):
            return f"[{label}]({lang_prefix}reference/api/{target})"
        path_part, hash_sep, anchor = target.partition("#")
        frag = f"#{anchor}" if hash_sep else ""
        if path_part.startswith("../"):
            rel = path_part[3:]
        elif path_part.startswith("./"):
            rel = f"reference/{path_part[2:]}"
        else:
            rel = f"reference/{path_part}"
        if rel.endswith("/README.md"):
            rel = rel[: -len("README.md")]
        elif rel == "README.md":
            rel = ""
        elif rel.endswith(".md"):
            rel = rel[:-3] + "/"
        return f"[{label}]({lang_prefix}{rel}{frag})"

    return MD_LINK_RE.sub(repl, text)


def _strip_leading_query(text: str) -> str:
    return re.sub(
        r"^(?:Use\s+)?\?[A-Za-z0-9_.-]+(?:=[^\s，,：:;；]*)?(?:&[A-Za-z0-9_.-]+(?:=[^\s，,：:;；]*)?)*\s*(?:to\s+)?",
        "",
        text,
        flags=re.IGNORECASE,
    ).strip()


def _fallback_resource_name(path_key: str, language: str) -> str:
    segments = [s for s in path_key.strip("/").split("/") if s and not s.startswith("{") and s not in ("api", "v1")]
    if not segments:
        return ""
    if segments[-1] == "order" and len(segments) >= 2:
        seg = segments[-2]
    else:
        seg = segments[-1]
    zh_names = {
        "source-rules": "拉取源规则",
        "proxies": "拉取代理",
        "priority-classes": "优先级类",
        "outbound-policy": "出站策略",
    }
    if language == "zh" and seg in zh_names:
        return zh_names[seg]
    return seg.replace("-", " ")


def _clean_summary(text: str, method: str = "", path_key: str = "", language: str = "zh") -> str:
    plain = MD_LINK_RE.sub(r"\1", text).replace("`", "").strip()
    if not plain:
        return f"{method} {path_key}".strip()

    # If the cell begins with a query-value explanation like `?source= 取 huggingface 或 modelscope：...`,
    # jump to the real description after the first top-level colon.
    if re.match(r"^\?[A-Za-z0-9_.-]+=", plain):
        colon = _find_top_level(plain, ("：", ": "))
        before_colon = plain[:colon] if colon > 0 else ""
        if colon > 0 and re.search(r"(\s取\s|\stakes?\s|\s为\s|\sis\s)", before_colon, re.IGNORECASE):
            after = plain[colon + (1 if plain[colon] == "：" else 2) :].strip()
            if after:
                plain = after
        else:
            plain = _strip_leading_query(plain)

    # If the cell starts with `Body { ... }:` or a raw JSON payload `{...}` / `[{...}]`,
    # unwrap the payload or jump past the colon to the action clause.
    if re.match(r"^(?:Body|Request body|请求体)\s*[\[{]", plain, re.IGNORECASE):
        colon = _find_top_level(plain, ("：", ": "))
        if colon > 0:
            after = plain[colon + (1 if plain[colon] == "：" else 2) :].strip()
            if after:
                plain = after
    elif plain.startswith(("{", "[")):
        stripped = _strip_balanced_spans(plain, "{", "}", language)
        stripped = re.sub(r"^\[\s*\]\s*", "", stripped).strip()
        if stripped and not stripped.startswith(("：", ":", "（", "(", "，", ",")):
            plain = stripped
        else:
            colon = _find_top_level(plain, ("：", ": "))
            if colon > 0:
                after = plain[colon + (1 if plain[colon] == "：" else 2) :].strip()
                if after:
                    plain = after

    # Cut at the first top-level detail delimiter (: / ; / . / ->).
    for targets in (
        ("：", ": "),
        ("；", "; "),
        ("。", ". "),
        ("→", "->"),
    ):
        idx = _find_top_level(plain, targets)
        if idx >= 2:
            candidate = plain[:idx].strip()
            if candidate and not candidate.endswith(("e.g", "i.e", "vs")):
                plain = candidate

    # Strip inline JSON payloads `[ {...} ]` and `{...}` while keeping surrounding verbs intact.
    if "{" in plain:
        plain = _strip_balanced_spans(plain, "{", "}", language)
    plain = re.sub(r"\[\s*\]", "", plain)
    plain = re.sub(r"\s{2,}", " ", plain).strip()

    # Strip inline query hints like `Use ?repo= to ...` or `with ?node_uuid=&path=`.
    plain = _strip_leading_query(plain)
    plain = re.sub(r"\s*(?:with|via|using)?\s*\?[A-Za-z0-9_=&.-]+", "", plain, flags=re.IGNORECASE).strip()

    # Remove inline parentheticals cleanly instead of leaving unclosed `（` / `(`.
    if "（" in plain:
        plain = _strip_balanced_spans(plain, "（", "）", language)
    if "(" in plain:
        plain = _strip_balanced_spans(plain, "(", ")", language)
    # Remove any still-unclosed trailing parenthesis just in case.
    plain = re.sub(r"[（(][^）)]*$", "", plain).strip()

    # Trim long comma-extended or multi-clause summaries cleanly.
    soft_limit = 26 if language == "zh" else 56
    if len(plain) > soft_limit:
        comma = _find_top_level(plain, ("，", ", "))
        if comma >= (3 if language == "zh" else 10):
            plain = plain[:comma].strip()

    if language == "en" and len(plain) > 62:
        for conj in (
            " and ",
            " that ",
            " which ",
            " where ",
            " when ",
            " without ",
            " with ",
            " using ",
            " before ",
            " from ",
            " into ",
            " to ",
            " for ",
            " by ",
            " in ",
            " on ",
        ):
            idx = plain.find(conj)
            if 16 <= idx <= 62:
                plain = plain[:idx].strip()
                break

    if language == "zh" and len(plain) > 36:
        for sep in ("，", "、", "并", "与"):
            idx = plain.find(sep)
            if 6 <= idx <= 36:
                plain = plain[:idx].strip()
                break

    # Clean dangling punctuation / connectors.
    plain = re.sub(r"[\s,:：，;；。.、\-—]+$", "", plain)
    if language == "en":
        plain = re.sub(
            r"\s+(with|using|via|for|by|of|in|on|from|to|and|or|the|a|an)$",
            "",
            plain,
            flags=re.IGNORECASE,
        )
        plain = re.sub(r"[\s,:;.\-]+$", "", plain)
        if plain and plain[0].islower():
            plain = plain[0].upper() + plain[1:]

    # Expand ultra-short bare verbs like `重排` / `Reorder` with resource context.
    if (language == "zh" and len(plain) <= 2) or (language == "en" and len(plain.split()) == 1 and len(plain) <= 10):
        res = _fallback_resource_name(path_key, language)
        if res:
            plain = f"{plain}{res}" if language == "zh" else f"{plain} {res}"

    hard_cap = 44 if language == "zh" else 74
    if len(plain) > hard_cap:
        if language == "en":
            cut = plain[:hard_cap].rsplit(" ", 1)[0].rstrip(",;:-—")
            plain = (cut if len(cut) >= 12 else plain[: hard_cap - 1].rstrip()) + "…"
        else:
            plain = plain[: hard_cap - 1].rstrip("，、：； ") + "…"

    return plain or f"{method} {path_key}".strip()


def _format_description(
    method: str, path_key: str, description: str, query_hint: str, auth: str, language: str
) -> str:
    text = _rewrite_description_links(description.strip(), language)
    if len(text) > 100:
        seps = ("；",) if language == "zh" else ("; ",)
        parts = _split_top_level(text, seps)
        if len(parts) >= 2:
            lead = parts[0]
            bullets = "\n".join(f"- {part}" for part in parts[1:])
            text = f"{lead}\n\n{bullets}"
    endpoint_path = f"{path_key}?{query_hint}" if query_hint else path_key
    header = f"`{method} {endpoint_path}`"
    sections = [header]
    if text:
        sections.append(text)
    if auth:
        auth_label = "鉴权要求" if language == "zh" else "Authentication"
        sections.append(f"**{auth_label}**: `{auth}`")
    return "\n\n".join(sections)


def _extract_query_params(query_hint: str, description: str = "") -> list[dict]:
    names: list[str] = []
    seen: set[str] = set()

    def add(raw_query: str) -> None:
        for pair in raw_query.split("&"):
            name = pair.split("=", 1)[0].strip()
            if not name or not re.fullmatch(r"[A-Za-z0-9_.-]+", name) or name in seen:
                continue
            seen.add(name)
            names.append(name)

    if query_hint:
        add(query_hint)
    for match in re.findall(r"`\?([A-Za-z0-9_=&.-]+)`", description):
        add(match)

    return [
        {
            "name": name,
            "in": "query",
            "required": False,
            "schema": {"type": "string"},
        }
        for name in names
    ]


def _extract_responses(description: str, has_auth: bool, language: str) -> dict:
    is_zh = language == "zh"
    responses: dict[str, dict] = {}
    plain = description.replace("`", "")

    success_codes: list[str] = []
    for code, desc_zh, desc_en in (
        ("201", "资源已创建", "Resource created."),
        ("202", "异步任务已受理", "Request accepted for asynchronous processing."),
        ("204", "操作成功（无响应体）", "Success (no content)."),
        ("302", "重定向", "Redirect."),
    ):
        if re.search(rf"(?:返回|回|returns?|status|HTTP)\s*{code}\b|\b{code}\s*(?:返回|响应|response|with|to|到)", plain, re.IGNORECASE):
            success_codes.append(code)
            responses[code] = {"description": desc_zh if is_zh else desc_en}

    if not success_codes or re.search(r"\b200\b", plain):
        responses["200"] = {
            "description": "请求成功" if is_zh else "Success."
        }

    for code, desc_zh, desc_en in (
        ("400", "请求参数无效", "Invalid request parameters."),
        ("404", "目标资源不存在", "Resource not found."),
        ("409", "资源冲突或状态不允许", "Resource conflict or invalid state."),
        ("410", "接口或设置已移除", "Endpoint or setting removed."),
        ("422", "业务校验未通过", "Unprocessable entity."),
        ("424", "上游依赖（如云厂商）调用失败", "Upstream dependency failure."),
        ("503", "服务暂不可用", "Service temporarily unavailable."),
    ):
        if re.search(rf"\b{code}\b", plain):
            responses[code] = {"description": desc_zh if is_zh else desc_en}

    if has_auth:
        responses["401"] = {
            "description": "未认证或会话/令牌无效（AUTHENTICATION_REQUIRED）"
            if is_zh
            else "Missing or invalid credentials (AUTHENTICATION_REQUIRED)."
        }
        responses["403"] = {
            "description": "权限不足或平台令牌影响等级受限"
            if is_zh
            else "Insufficient role or platform token scope."
        }

    return dict(sorted(responses.items()))


def _security_for(auth: str) -> list[dict[str, list]]:
    lower = auth.lower()
    if not lower or lower in ("无", "none", "-", "—"):
        return []
    if "节点" in auth or "node token" in lower:
        return [{"NodeToken": []}]
    if "管理会话" in auth or "admin session" in lower or "login session" in lower:
        if "平台" in auth or "platform" in lower:
            return [{"BearerJWT": []}, {"PlatformToken": []}, {"SessionCookie": []}]
        return [{"BearerJWT": []}, {"SessionCookie": []}]
    if "jwt" in lower or "admin" in lower:
        return [{"BearerJWT": []}, {"PlatformToken": []}, {"SessionCookie": []}]
    return [{"BearerJWT": []}, {"PlatformToken": []}]


def parse_api_markdown(text: str, language: str = "zh") -> dict:
    """Parse route tables in api.md into an OpenAPI 3.0.3 mapping."""
    lines = text.splitlines()
    current_tag = None
    in_table = False
    col_method = 0
    col_path = 1
    col_desc = 2
    col_auth = 3

    paths: dict[str, dict] = {}
    tags_seen: list[str] = []
    seen_op_ids: dict[str, int] = {}

    for line in lines:
        if line.startswith("## "):
            heading = line[3:].strip()
            heading = re.sub(r"\s+\{#[^}]+\}$", "", heading).strip()
            in_table = False
            if any(
                skip in heading
                for skip in (
                    "路由的动作",
                    "路由与契约维护",
                    "Actions for Routes",
                    "Route Actions",
                    "Route and Contract Maintenance",
                    "鉴权模型",
                    "Authentication Model",
                )
            ):
                current_tag = None
            else:
                current_tag = heading
            continue

        if current_tag is None:
            continue

        if line.startswith("|") and "Method" in line and "Path" in line:
            headers = [h.lower() for h in _split_row(line)]
            try:
                col_method = headers.index("method")
                col_path = headers.index("path")
            except ValueError:
                in_table = False
                continue
            col_auth = next(
                (i for i, h in enumerate(headers) if "鉴权" in h or "auth" in h),
                len(headers) - 1,
            )
            col_desc = next(
                (
                    i
                    for i, h in enumerate(headers)
                    if i not in (col_method, col_path, col_auth)
                ),
                2,
            )
            in_table = True
            continue

        if not in_table:
            continue

        if not line.startswith("|"):
            in_table = False
            continue
        if re.match(r"^\|\s*[-:]+", line):
            continue

        cols = _split_row(line)
        if len(cols) <= max(col_method, col_path):
            continue
        method = cols[col_method].strip("` ").upper()
        raw_path = cols[col_path].strip("` ").split(" ", 1)[0]
        if method not in HTTP_METHODS or not raw_path.startswith("/"):
            continue

        # Strip query hints from OpenAPI path key while keeping them in description.
        path_key, _, query_hint = raw_path.partition("?")
        description = cols[col_desc] if col_desc < len(cols) else ""
        auth = cols[col_auth] if col_auth < len(cols) else ""

        if current_tag not in tags_seen:
            tags_seen.append(current_tag)

        params = []
        for pname in PATH_PARAM_RE.findall(path_key):
            params.append(
                {
                    "name": pname,
                    "in": "path",
                    "required": True,
                    "schema": {"type": "string"},
                }
            )
        params.extend(_extract_query_params(query_hint, description))

        base_id = re.sub(r"[^a-zA-Z0-9]+", "_", f"{method.lower()}_{path_key}").strip("_")
        count = seen_op_ids.get(base_id, 0)
        seen_op_ids[base_id] = count + 1
        op_id = base_id if count == 0 else f"{base_id}_{count + 1}"

        security = _security_for(auth)
        responses = _extract_responses(description, bool(security), language)
        op: dict = {
            "operationId": op_id,
            "tags": [current_tag],
            "summary": _clean_summary(description, method, path_key, language),
            "description": _format_description(method, path_key, description, query_hint, auth, language),
            "responses": responses,
        }
        if "410" in responses:
            op["deprecated"] = True
        if params:
            op["parameters"] = params
        if security:
            op["security"] = security

        paths.setdefault(path_key, {})[method.lower()] = op

    # Disambiguate operations that share the exact same summary within one tag
    # (e.g. `/healthz` vs `/api/v1/healthz`, `/v1/batches` vs `/api/v1/batches`).
    by_tag_summary: dict[tuple[str, str], list[tuple[str, str, dict]]] = {}
    for p, methods in paths.items():
        for m, op in methods.items():
            by_tag_summary.setdefault((op["tags"][0], op["summary"]), []).append((p, m, op))
    for (_, summary), group in by_tag_summary.items():
        if len(group) <= 1:
            continue
        distinct_paths = {p for p, _, _ in group}
        for p, m, op in group:
            if len(distinct_paths) > 1:
                suffix = "/api/v1" if p.startswith("/api/v1/") else ("/v1" if p.startswith("/v1/") else p)
                if len({"/api/v1" if x.startswith("/api/v1/") else ("/v1" if x.startswith("/v1/") else x) for x in distinct_paths}) < len(distinct_paths):
                    suffix = p
            else:
                suffix = m.upper()
            op["summary"] = f"{summary} ({suffix})"

    is_zh = language == "zh"
    return {
        "openapi": "3.0.3",
        "info": {
            "title": "GPUWorks 管理 REST API" if is_zh else "GPUWorks Management REST API",
            "version": "v1",
            "description": (
                "本交互式文档自动从 `docs/reference/api.md` 的全量路由表生成，按资源分组展示所有控制面管理接口。"
                "OpenAI 兼容推理入口（`/v1/*`）详见《OpenAI 兼容网关》。"
                if is_zh
                else "Automatically derived from `docs-en/reference/api.md`, grouping every GPUWorks control-plane route by resource. "
                "For inference endpoints under `/v1/*`, see the OpenAI-Compatible Gateway reference."
            ),
        },
        "servers": [
            {
                "url": "http://127.0.0.1:8800",
                "description": "本地或集群控制面地址" if is_zh else "Control plane server",
            }
        ],
        "tags": [{"name": tag} for tag in tags_seen],
        "components": {
            "securitySchemes": {
                "BearerJWT": {
                    "type": "http",
                    "scheme": "bearer",
                    "bearerFormat": "JWT",
                    "description": "登录 `/api/v1/auth/login` 返回的管理会话 JWT。"
                    if is_zh
                    else "Management session JWT returned by `/api/v1/auth/login`.",
                },
                "PlatformToken": {
                    "type": "http",
                    "scheme": "bearer",
                    "bearerFormat": "gwp_...",
                    "description": "平台 API 令牌（按 `read` / `recoverable` / `write` 范围受限）。"
                    if is_zh
                    else "Platform API token (`gwp_...`), scoped by `read`, `recoverable`, or `write`.",
                },
                "SessionCookie": {
                    "type": "apiKey",
                    "in": "cookie",
                    "name": "gpuworks_session",
                    "description": "Web 控制台登录后写入的会话 Cookie。"
                    if is_zh
                    else "Browser session cookie set by `/api/v1/auth/login`.",
                },
                "NodeToken": {
                    "type": "apiKey",
                    "in": "header",
                    "name": "Authorization",
                    "description": "节点接入专用 token（用于 `/api/v1/agent/connect`）。"
                    if is_zh
                    else "Node onboarding token used for `/api/v1/agent/connect`.",
                },
            }
        },
        "paths": paths,
    }


def write_openapi(api_md: Path, output_json: Path, language: str = "zh") -> int:
    spec = parse_api_markdown(api_md.read_text(encoding="utf-8"), language=language)
    output_json.parent.mkdir(parents=True, exist_ok=True)
    output_json.write_text(json.dumps(spec, ensure_ascii=False, indent=2) + "\n", encoding="utf-8")
    return sum(len(ops) for ops in spec["paths"].values())


if __name__ == "__main__":
    root = Path(__file__).resolve().parents[1]
    out = Path(__file__).resolve().parent / "static" / "assets"
    zh_count = write_openapi(root / "docs" / "reference" / "api.md", out / "openapi.zh.json", "zh")
    en_count = write_openapi(root / "docs-en" / "reference" / "api.md", out / "openapi.en.json", "en")
    print(f"generated OpenAPI specs: zh={zh_count} operations, en={en_count} operations")
