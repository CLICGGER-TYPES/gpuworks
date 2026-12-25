import assert from "node:assert/strict";
import test from "node:test";

import { APIError, apiErrorText, apiResponseError, ProxyErrorPage } from "../src/apiError.ts";

test("structured API errors translate by code with params", async () => {
  const response = new Response(JSON.stringify({
    error: "English fallback",
    code: "EXAMPLE_ERROR",
    params: { resource: "gpu-1" },
  }), { status: 409 });
  const error = await apiResponseError(response, "request failed");
  assert.ok(error instanceof APIError);
  assert.equal(error.status, 409);
  assert.equal(apiErrorText((key, options) => `${key}:${options.resource}`, error), "apiError.EXAMPLE_ERROR:gpu-1");
});

test("admission errors retain all diagnostic checks and their request correlation", async () => {
  const diagnostics = { checks: [
    { id: "mount:7:3", status: "fail", message: { code: "STORAGE_UNAVAILABLE_ON_NODE", params: { node: "gpu-a", storage: "nfs", reason: "not_mounted" }, message: "storage is not mounted" } },
    { id: "read:7:3", status: "skip", blocked_by: ["mount:7:3"], message: { code: "MODEL_SOURCE_UNAVAILABLE", params: { reason: "storage_access_required" }, message: "model path was not checked" } },
  ] };
  const error = await apiResponseError(new Response(JSON.stringify({
    error: "model source is unavailable", code: "MODEL_SOURCE_UNAVAILABLE", diagnostics,
  }), { status: 400, headers: { "X-Request-ID": "r215" } }), "request failed");
  assert.ok(error instanceof APIError);
  assert.deepEqual(error.diagnostics, diagnostics, "wrapping an API error must not discard the actual failed and blocked checks");
  assert.equal(error.requestId, "r215");
});

test("malformed optional diagnostics never hide an otherwise useful API error", async () => {
  const error = await apiResponseError(new Response(JSON.stringify({
    code: "MODEL_SOURCE_UNAVAILABLE", error: "useful fallback", diagnostics: { checks: [null, { status: "fail" }] },
  }), { status: 400 }), "request failed");
  assert.ok(error instanceof APIError);
  assert.equal(error.fallback, "useful fallback");
  assert.deepEqual(error.diagnostics, { checks: [], truncated: true });
});

test("API error parsing preserves old JSON and raw response bodies", async () => {
  const legacy = await apiResponseError(new Response('{"error":"legacy error"}', { status: 400 }), "request failed");
  assert.equal(legacy.message, "legacy error");
  assert.equal(apiErrorText(() => "unexpected", legacy), "legacy error");

  const raw = await apiResponseError(new Response("upstream failed", { status: 502 }), "request failed");
  assert.equal(raw.message, "upstream failed");
});

test("missing API error translations use the English fallback", () => {
  const error = new APIError("FUTURE_CODE", undefined, "English fallback", 500);
  assert.equal(apiErrorText((_key, options) => String(options.defaultValue), error), "English fallback");
});

test("an HTML error page from a proxy or tunnel never becomes the error text", async () => {
  // What Cloudflare serves in place of an origin 502, shortened.
  const page = '<!DOCTYPE html>\n<html class="no-js" lang="en-US"><head><title>trycloudflare.com | 502: Bad gateway</title></head><body>...</body></html>';
  const error = await apiResponseError(new Response(page, { status: 502, statusText: "Bad Gateway", headers: { "Content-Type": "text/html; charset=UTF-8" } }), "request failed");
  assert.ok(error instanceof ProxyErrorPage);
  assert.equal(error.status, 502);
  assert.ok(!error.message.includes("<"), error.message);
  assert.match(error.message, /^HTTP 502 Bad Gateway: a reverse proxy or tunnel/);

  // Without a Content-Type, the markup itself still gives the page away.
  const untyped = await apiResponseError(new Response(page, { status: 502 }), "request failed");
  assert.ok(untyped instanceof ProxyErrorPage);

  // gpuworks JSON errors and plain-text bodies are unaffected.
  const json = await apiResponseError(new Response('{"error":"the target has not authorized the platform key"}', { status: 422, headers: { "Content-Type": "application/json" } }), "request failed");
  assert.equal(json.message, "the target has not authorized the platform key");
});

test("a full server disk names the data directory and its room when the server gives them", () => {
  const t = (key: string, options: Record<string, unknown>) => `${key}|${options.path ?? ""}|${options.available ?? ""}|${options.total ?? ""}`;
  const located = new APIError("SERVER_STORAGE_FULL", { path: "/opt/gpuworks/data", available_bytes: 0, total_bytes: 107374182400 }, "disk full", 507);
  assert.equal(apiErrorText(t, located), "serverStorageFull.at|/opt/gpuworks/data|0 B|100.0 GiB");
  // Without the directory (an older server, or no statfs) the plain message stays.
  const bare = new APIError("SERVER_STORAGE_FULL", undefined, "disk full", 507);
  assert.equal(apiErrorText(t, bare), "apiError.SERVER_STORAGE_FULL|||");
});

test("a dataset too large for a benchmark states its size and the limit in MiB", () => {
  const t = (key: string, options: Record<string, unknown>) => `${key}|${options.bytes ?? ""}|${options.limit ?? ""}|${options.samples ?? ""}`;
  const error = new APIError("BENCHMARK_DATASET_TOO_LARGE", { bytes: 22352237, limit: 15466496, samples: 400000 }, "too large", 400);
  assert.equal(apiErrorText(t, error), "apiError.BENCHMARK_DATASET_TOO_LARGE|21.3 MiB|14.8 MiB|400000");
});

test("member storage headroom codes format byte counts", () => {
  const t = (key: string, options: Record<string, unknown>) => `${key}|${options.member ?? ""}|${options.available_bytes ?? ""}|${options.total_bytes ?? ""}|${options.required_bytes ?? ""}`;
  const low = new APIError("MEMBER_STORAGE_LOW", { member: 2, available_bytes: 100 << 20, total_bytes: 500 << 20, required_bytes: 144 << 20 }, "low", 200);
  assert.equal(apiErrorText(t, low), "apiError.MEMBER_STORAGE_LOW|2|100.0 MiB|500.0 MiB|144.0 MiB");
  const crit = new APIError("MEMBER_STORAGE_CRITICAL", { member: 1, available_bytes: 50 << 20, total_bytes: 500 << 20, required_bytes: 144 << 20 }, "critical", 200);
  assert.equal(apiErrorText(t, crit), "apiError.MEMBER_STORAGE_CRITICAL|1|50.0 MiB|500.0 MiB|144.0 MiB");
});

// Argument text the parser refused says why in the reader's language: the
// server sends a typed reason with the English detail as the fallback
// (GWKS-635).
test("argument text refusals word their reason in the reader's language", async () => {
  const { createInstance } = await import("i18next");
  const fs = await import("node:fs");
  const bundle = (lang: string, ns: string) => JSON.parse(fs.readFileSync(new URL(`../src/i18n/locales/${lang}/${ns}.json`, import.meta.url), "utf8"));
  const detail = "argument text has an unterminated quote";
  const want: Record<string, [string, string, string]> = {
    zh: ["额外参数无法解析：有引号没有闭合", "无效的值：有引号没有闭合", "额外参数无法解析：argument text has an unterminated quote"],
    en: ["The extra arguments cannot be parsed: a quote is never closed", "Invalid value: a quote is never closed", "The extra arguments cannot be parsed: argument text has an unterminated quote"],
  };
  for (const lang of ["zh", "en"]) {
    const i18n = createInstance();
    await i18n.init({ lng: lang, resources: { [lang]: { common: bundle(lang, "common"), deploy: bundle(lang, "deploy") } }, defaultNS: "common", interpolation: { escapeValue: false } });
    const t = (key: string, options: Record<string, unknown>) => i18n.t(key, options);
    assert.equal(apiErrorText(t, new APIError("EXTRA_ARGS_INVALID", { reason: "unterminated_quote", detail }, "extra_args cannot be parsed", 400)), want[lang][0]);
    assert.equal(apiErrorText(t, new APIError("FIELD_INVALID", { field: "container_overrides.cmd_display", reason: "unterminated_quote", detail }, "", 400)), want[lang][1]);
    assert.equal(apiErrorText(t, new APIError("FIELD_INVALID", { field: "container_overrides.entrypoint_display", reason: "unterminated_quote", detail }, "", 400)), want[lang][1]);
    // A reason this console does not know yet shows the server's detail.
    assert.equal(apiErrorText(t, new APIError("EXTRA_ARGS_INVALID", { reason: "something_new", detail }, "", 400)), want[lang][2]);
    // FIELD_INVALID is generic: a reason on another field is not argument
    // text's, even when the word is the same.
    const other = apiErrorText(t, new APIError("FIELD_INVALID", { field: "placement.mode", reason: "empty", detail: "placement mode is required" }, "", 400));
    assert.ok(other.includes("placement mode is required"), `another field's reason was read as argument text: ${other}`);
  }
});

test("a deployment profile that requires an explicit name is localized", async () => {
  const { createInstance } = await import("i18next");
  const fs = await import("node:fs");
  const error = await apiResponseError(new Response(JSON.stringify({
    code: "TEMPLATE_SPEC_NAME_REQUIRED",
    error: "English fallback",
    params: { gpu: "P800 PCIe", field: "template_spec_name" },
  }), { status: 400 }), "request failed");
  for (const [lang, expected] of [
    ["en", "Select a deployment profile for GPU “P800 PCIe” and set template_spec_name."],
    ["zh", "请为 GPU“P800 PCIe”选择部署档位并设置 template_spec_name。"],
  ]) {
    const read = (ns: string) => JSON.parse(fs.readFileSync(new URL(`../src/i18n/locales/${lang}/${ns}.json`, import.meta.url), "utf8"));
    const i18n = createInstance();
    await i18n.init({ lng: lang, resources: { [lang]: { common: read("common"), deploy: read("deploy") } }, defaultNS: "common", interpolation: { escapeValue: false } });
    assert.equal(apiErrorText((key, options) => i18n.t(key, options), error), expected);
  }
});
