import { createI18n } from "./helpers/dom.ts";
import assert from "node:assert/strict";
import { afterEach, beforeEach, test } from "node:test";
import React from "react";
import { MemoryRouter, Route, Routes, Link, useLocation } from "react-router-dom";
import { I18nextProvider } from "react-i18next";
import type { CommunityRelease } from "../src/api";

const { i18n } = await createI18n(["inferenceTemplates"], "zh");
const { act, cleanup, render, screen, waitFor } = await import("@testing-library/react");
const userEvent = (await import("@testing-library/user-event")).default;
const { api } = await import("../src/api.ts");
const { APIError } = await import("../src/apiError.ts");
const { SessionUserContext } = await import("../src/components/sessionUser.ts");
const { default: ImportPage } = await import("../src/pages/inferenceTemplates/CommunityImportPage.tsx");
const { default: Templates } = await import("../src/pages/InferenceTemplatesPage.tsx");
afterEach(cleanup);
beforeEach(t => {
  const empty = async () => ({ items: [], total: 0 });
  t.mock.method(api.community, "copies", empty);
  for (const name of ["inferenceTemplates", "detectedInferenceTemplateChips", "inferenceTemplateChips", "deployments"] as const) {
    t.mock.method(api, name, empty);
  }
});

const ref = { hub: "flitai", plan_id: "P2", release_id: "R20" };
const address = "/community/import?hub=flitai&plan_id=P2&release_id=R20";
const pending = { state: "unknown", code: "REQUIREMENT_UNKNOWN" };
const plan = {
  ...ref, publisher_id: "tester", source: "community", model_key: "qwen/8b", spec_name: "test-spec",
  version: "v1", manifest_sha: "manifest", file_sha: "file", format: "yaml", engine: "vllm",
  quantization: "BF16", gpu_match: pending, install_state: "not_imported", local: null,
  gpus: { vendor: "NVIDIA" }, config_sha: "config", args: ["--max-model-len", "32768"],
};
const details = {
  index_revision: 7, title_zh: "测试", title_en: "Test", recommended: false,
  ...plan, display: { guide_zh: "<b>原样显示</b>", publisher_name: "test author" },
  image: "image:version", weights: "org/weights", files: [{ path: "example.yaml", size: 4, sha256: "digest" }],
  risks: [{ id: "risk1", field_path: "spec.args", code: "trust_remote_code", value: "--trust-remote-code", level: "high" }],
  checks: { card_count: pending, vram: pending, image: pending, weights: pending, placement: pending, deployment_permission: pending },
  diff: [],
};
const preview = {
  ...details, blockers: ["WEIGHTS_MISSING"], expected_local_release_id: null, revocations_stale: false,
  preview_token: "private", can_import: true, can_deploy: false, expires_at: new Date(Date.now() + 200000).toISOString(),
};
const market = "/inference-templates?view=market";
const imported = "/inference-templates?view=mine&origin=imported";

function Destination() {
  const { pathname, search } = useLocation();
  return <output data-testid="destination">{pathname + search}</output>;
}

function mount(path = address, role = "admin", online = true) {
  render(<I18nextProvider i18n={i18n}>
    <SessionUserContext.Provider value={{ id: 7, role, username: "user", template_market_online: online }}>
      <MemoryRouter initialEntries={[path]}>
        <Destination />
        <Link to={address.replace("R20", "R21")}>next-release</Link>
        <Routes>
          <Route path="/community/import" element={<ImportPage />} />
          <Route path="/inference-templates" element={<Templates />} />
          <Route path="/deploy" element={<p>configure</p>} />
        </Routes>
      </MemoryRouter>
    </SessionUserContext.Provider>
  </I18nextProvider>);
  return userEvent.setup();
}

function releaseDetail() {
  const { index_revision, title_zh, title_en, recommended, gpus, engine, quantization, ...signed } = details;
  return { ...signed, resolution_source: "release", last_verified_at: new Date().toISOString() };
}

const releaseReview = { ...preview, resolution: "release", blockers: ["REQUIREMENT_UNKNOWN"], last_verified_at: new Date().toISOString() };

async function openLink(user: ReturnType<typeof userEvent.setup>) {
  await user.click(await screen.findByRole("button", { name: "导入模板" }));
  await user.click(await screen.findByRole("menuitem", { name: "从市场链接导入" }));
  return screen.findByRole("textbox", { name: "导入链接" });
}

test("pasting a link sends it only to the local parser, then opens the exact version and automatically previews it", async t => {
  const link = "https://MARKET.example:443/import/P2+CUDA/R20.rc-1";
  const exact = { ...ref, plan_id: "P2+CUDA", release_id: "R20.rc-1" };
  const calls: string[] = [];
  t.mock.method(globalThis, "fetch", async (url: string, init: RequestInit) => {
    calls.push(url);
    if (calls.length === 1) {
      assert.equal(init.method, "POST");
      assert.equal(init.credentials, "include");
      assert.equal(new Headers(init.headers).get("Content-Type"), "application/json");
      assert.deepEqual(JSON.parse(String(init.body)), { link });
      return Response.json({ ...exact, link });
    }
    if (url.endsWith("/preview")) return Response.json({ ...releaseReview, ...exact }, { headers: { "X-Community-Resolution": "release" } });
    return Response.json({ ...releaseDetail(), ...exact });
  });
  const user = mount(imported);
  const box = await openLink(user);
  const review = screen.getByRole("button", { name: "查看指定版本" }) as HTMLButtonElement;
  assert.ok(review.disabled);
  await user.click(box);
  await user.paste(link);
  assert.deepEqual(calls, []);
  await user.keyboard("{Enter}");
  await screen.findByRole("button", { name: "仅导入模板" });
  assert.equal(screen.getByTestId("destination").textContent, "/community/import?hub=flitai&plan_id=P2%2BCUDA&release_id=R20.rc-1");
  assert.deepEqual(calls, ["/api/v1/community/imports/resolve-link", "/api/v1/community/plans/P2%2BCUDA?hub=flitai&release_id=R20.rc-1", "/api/v1/community/imports/preview"]);
  for (const storage of [window.localStorage, window.sessionStorage]) assert.ok(!JSON.stringify(storage).includes(link));
});

test("marketplace accepts a pasted release even when the local catalog is unavailable", async t => {
  t.mock.method(api.community, "plans", async () => { throw new Error("Index unavailable"); });
  const resolve = t.mock.method(api.community, "resolveLink", async () => ref);
  const detail = t.mock.method(api.community, "detail", async () => releaseDetail());
  const preview = t.mock.method(api.community, "preview", async () => releaseReview);
  const user = mount(market);
  await screen.findByText("Index unavailable");
  const box = await openLink(user);
  const link = "https://market.example/import/P2/R20";
  await user.click(box);
  await user.paste(link);
  await user.keyboard("{Enter}");
  await screen.findByRole("button", { name: "仅导入模板" });
  assert.equal(screen.getByTestId("destination").textContent, address);
  assert.deepEqual(resolve.mock.calls.map(call => call.arguments[0]), [{ link }]);
  assert.deepEqual(detail.mock.calls.map(call => call.arguments[0]), [ref]);
  assert.equal(preview.mock.callCount(), 1);
});

test("invalid or untrusted links leave the dialog open and allow a manual offline import", async t => {
  const detail = t.mock.method(api.community, "detail", async () => assert.fail("unexpected Hub read"));
  const resolve = t.mock.method(api.community, "resolveLink", async () => { throw new APIError("COMMUNITY_UNTRUSTED", undefined, "", 422); });
  resolve.mock.mockImplementationOnce(async () => { throw new APIError("COMMUNITY_LINK_INVALID", undefined, "", 400); });
  const user = mount(imported);
  const box = await openLink(user);
  await user.click(box);
  const spaced = " https://market.example/import/P2/R20\n";
  await user.paste(spaced);
  await user.click(screen.getByRole("button", { name: "查看指定版本" }));
  assert.match((await screen.findByRole("alert")).textContent!, /首尾空格或换行.*复制导入链接/);
  assert.deepEqual(resolve.mock.calls[0].arguments[0], { link: spaced });
  await user.clear(box);
  assert.equal(screen.queryByRole("alert"), null);
  await user.paste("https://other.example/import/P2/R20");
  await user.keyboard("{Enter}");
  assert.match((await screen.findByRole("alert")).textContent!, /未信任/);
  await user.click(screen.getByRole("button", { name: "导入离线包" }));
  await screen.findByLabelText("签名文件");
  assert.equal(screen.getByTestId("destination").textContent, "/community/import");
  assert.equal(detail.mock.callCount(), 0);
});

test("a policy change during paste does not navigate, expose errors or fetch details", async t => {
  const detail = t.mock.method(api.community, "detail", async () => assert.fail("unexpected detail"));
  const resolve = t.mock.method(api.community, "resolveLink", async () => { throw new Error("raw network error"); });
  for (const [index, code] of ["ACTION_NOT_ALLOWED", "COMMUNITY_OFFLINE"].entries()) {
    resolve.mock.mockImplementationOnce(async () => { throw new APIError(code, undefined, "raw server error", 403); }, index);
  }
  const user = mount(imported);
  const box = await openLink(user);
  await user.click(box);
  await user.paste("https://market.example/import/P2/R20");
  for (const message of [/无权查看模板/, /联动未开启/, /暂时无法核对链接/]) {
    await user.keyboard("{Enter}");
    assert.match((await screen.findByRole("alert")).textContent!, message);
    assert.equal(screen.getByTestId("destination").textContent, imported);
  }
  assert.equal(detail.mock.callCount(), 0);
});

test("editing or closing cancels a pending resolution and reopening clears the pasted value", async t => {
  const completions: Array<() => void> = [];
  const requests = t.mock.method(api.community, "resolveLink", async () =>
    new Promise<CommunityRelease>(resolve => completions.push(() => resolve(ref))));
  const user = mount(imported);
  const box = await openLink(user);
  await user.click(box);
  await user.paste("https://market.example/import/P2/R20");
  await user.keyboard("{Enter}{Enter}");
  assert.equal(requests.mock.callCount(), 1);
  assert.ok((screen.getByRole("button", { name: "查看指定版本" }) as HTMLButtonElement).disabled);
  await user.keyboard("1{Enter}");
  assert.equal(requests.mock.calls[0].arguments[1]?.aborted, true);
  await user.keyboard("{Escape}");
  await waitFor(() => assert.equal(screen.queryByRole("dialog"), null));
  assert.equal(requests.mock.calls[1].arguments[1]?.aborted, true);
  await act(async () => completions.forEach(finish => finish()));
  assert.equal(screen.getByTestId("destination").textContent, imported);
  assert.equal((await openLink(user) as HTMLTextAreaElement).value, "");
});

test("only online administrators get the link option and the offline choice does not resolve a link", async t => {
  const resolve = t.mock.method(api.community, "resolveLink", async () => assert.fail("unexpected link"));
  mount(imported, "user");
  assert.equal(screen.queryByRole("button", { name: "导入模板" }), null);
  cleanup();
  mount(imported, "admin", false);
  await userEvent.setup().click(await screen.findByRole("button", { name: "导入模板" }));
  assert.ok(await screen.findByRole("menuitem", { name: "导入离线包" }));
  assert.ok(screen.getByRole("menuitem", { name: "导入本地模板" }));
  assert.equal(screen.queryByRole("menuitem", { name: "从市场链接导入" }), null);
  assert.ok(screen.getByRole("menuitem", { name: "在线模板" }), "the release channels do not depend on the marketplace");
  cleanup();
  const user = mount(imported);
  await user.click(screen.getByRole("button", { name: "导入模板" }));
  assert.ok(await screen.findByRole("menuitem", { name: "从市场链接导入" }));
  assert.ok(screen.getByRole("menuitem", { name: "导入本地模板" }));
  assert.ok(screen.getByRole("menuitem", { name: "在线模板" }));
  await user.click(await screen.findByRole("menuitem", { name: "导入离线包" }));
  await screen.findByLabelText("签名文件");
  assert.equal(resolve.mock.callCount(), 0);
});

test("a direct handoff shows verified fields only and checks the same version again after sync", async t => {
  const direct = releaseDetail();
  const load = t.mock.method(api.community, "detail", async () => direct);
  const ticket = t.mock.method(api.community, "preview", async () => releaseReview);
  const user = mount();
  await screen.findByRole("button", { name: "仅导入模板" });
  assert.ok(screen.getByText(/已核验链接指定的版本/));
  assert.equal(screen.queryByText("vllm"), null);
  assert.equal(screen.queryByText("NVIDIA"), null);
  await user.click(screen.getByText("风险 (1)"));
  assert.ok(screen.getByText("--trust-remote-code"));
  await user.click(screen.getByText("配置摘要"));
  assert.ok(screen.getByText("digest"));
  load.mock.mockImplementation(async () => ({ ...details, resolution_source: "catalog" }));
  ticket.mock.mockImplementation(async () => preview);
  await user.click(screen.getByRole("button", { name: "重新预览" }));
  await screen.findByRole("button", { name: "仅导入模板" });
  assert.ok(screen.getByText("NVIDIA"));
  assert.deepEqual(load.mock.calls.map(call => call.arguments[0]), [ref, ref]);
  assert.equal(ticket.mock.callCount(), 2);
});

function assertReleaseCode(expected: string[]) {
  const blocks = [...document.querySelectorAll('[data-slot="code-viewer"]')];
  assert.deepEqual(blocks.map(block => block.querySelector("pre")?.textContent), expected);
  for (const block of blocks) {
    assert.equal(block.querySelector('[data-slot="code-viewer-toolbar"]'), null);
    assert.equal(block.querySelector("pre")?.tabIndex, 0, "keyboard users can scroll the code");
    assert.ok(block.querySelector("pre")?.getAttribute("aria-label"));
    assert.ok(block.classList.contains("max-h-[min(45dvh,360px)]"));
  }
}

test("release details render publisher Markdown and headerless argument and script blocks", async t => {
  const script = "echo 'test'\n".repeat(100);
  const guide = [
    "# Model guide", "", "Use `--tp` with **two** GPUs.", "",
    "| GPU | Memory |", "| --- | ---: |", "| M6 | 32 GB |", "",
    "[Docs](https://example.org/guide) ![diagram](https://example.org/diagram.png)",
    "[bad](javascript:alert) <b>literal</b>",
  ].join("\n");
  t.mock.method(api.community, "detail", async () => ({
    ...details, pre_start_script: script, display: { guide_en: guide },
  }));
  mount(address, "reader");
  const heading = await screen.findByRole("heading", { name: "Model guide", level: 1 });
  const markdown = heading.closest('[data-slot="markdown"]')!;
  assert.equal(markdown.querySelector("code")?.textContent, "--tp");
  assert.equal(markdown.querySelector("strong")?.textContent, "two");
  assert.equal(markdown.querySelector("tbody tr td")?.textContent, "M6");
  assert.ok(markdown.classList.contains("[&_th]:whitespace-nowrap"));
  assert.ok(markdown.classList.contains("[&_td]:whitespace-nowrap"));
  assert.ok(markdown.querySelector('[data-slot="table-container"]')?.classList.contains("overflow-x-auto"));
  assert.equal(markdown.querySelector("a")?.getAttribute("href"), "https://example.org/guide");
  assert.equal(markdown.querySelectorAll("a").length, 1);
  assert.equal(markdown.querySelector("img, b"), null);
  assert.ok(markdown.textContent?.includes("<b>literal</b>"));
  assertReleaseCode([JSON.stringify(details.args), script]);
});

test("an explicit release preview reads the pinned version, cancels and rechecks without an import", async t => {
  const requests: string[] = [];
  const confirm = t.mock.method(api.community, "confirm", async () => assert.fail("unexpected import"));
  t.mock.method(globalThis, "fetch", async (url: string, init: RequestInit) => {
    requests.push(url);
    if (url.includes("/plans/")) return Response.json(releaseDetail());
    assert.equal(url, "/api/v1/community/imports/preview");
    assert.equal(init.method, "POST");
    assert.deepEqual(JSON.parse(String(init.body)), ref);
    return Response.json({ ...releaseReview, preview_token: "review-" + requests.length },
      { headers: { "X-Community-Resolution": "release" } });
  });
  const user = mount();
  const start = await screen.findByRole("button", { name: "仅导入模板" });
  assert.equal(requests.length, 2);
  assert.ok(await screen.findByText("<b>原样显示</b>"));
  assert.ok((screen.getByRole("button", { name: "导入并部署" }) as HTMLButtonElement).disabled);
  await user.click(start);
  assert.ok((screen.getByRole("button", { name: "确认导入" }) as HTMLButtonElement).disabled);
  await user.click(screen.getByRole("checkbox"));
  await user.keyboard("{Escape}");
  await user.click(screen.getByRole("button", { name: "重新预览" }));
  await user.click(await screen.findByRole("button", { name: "仅导入模板" }));
  assert.equal(screen.getByRole("checkbox").getAttribute("aria-checked"), "false");
  assert.deepEqual(requests, Array(2).fill(["/api/v1/community/plans/P2?hub=flitai&release_id=R20", "/api/v1/community/imports/preview"]).flat());
  assert.equal(confirm.mock.callCount(), 0);
});

const serverNow = Date.parse("2026-01-02T03:04:05Z");
function serverPreview(t: import("node:test").TestContext, secondsLeft: number, dated = true) {
  t.mock.method(api.community, "detail", async () => releaseDetail());
  t.mock.method(globalThis, "fetch", async (url: string) => {
    if (url !== "/api/v1/community/imports/preview") return Response.json({ items: [], index_revision: 0, total: 0 });
    return Response.json({ ...releaseReview, expires_at: new Date(serverNow + secondsLeft * 1000).toISOString() }, {
      headers: { "X-Community-Resolution": "release", ...(dated ? { Date: new Date(serverNow).toUTCString() } : {}) },
    });
  });
}

for (const [clock, now, dated] of [
  ["a day ahead", serverNow + 86_400_000, true],
  ["a day behind", serverNow - 86_400_000, true],
  ["a day ahead of an undated answer", serverNow + 86_400_000, false],
] as const) {
  test(`a fresh preview can be imported on a computer whose clock is ${clock}`, async t => {
    t.mock.timers.enable({ apis: ["Date"], now });
    serverPreview(t, 300, dated);
    const confirm = t.mock.method(api.community, "confirm", async () => ({ copy_id: "new", release_id: ref.release_id, reused: false, next: "copies" as const }));
    const user = mount();
    await user.click(await screen.findByRole("button", { name: "仅导入模板" }));
    await user.click(screen.getByRole("checkbox"));
    assert.equal(screen.queryByText("请重新预览方案"), null);
    await user.click(screen.getByRole("button", { name: "确认导入" }));
    await waitFor(() => assert.equal(confirm.mock.callCount(), 1));
  });
}

test("a preview ends when the server's time for it is over, whatever the computer's clock says", async t => {
  t.mock.timers.enable({ apis: ["Date"], now: serverNow - 86_400_000 });
  serverPreview(t, 1);
  mount();
  await screen.findByRole("button", { name: "仅导入模板" });
  await screen.findByText("请重新预览方案", {}, { timeout: 4000 });
  assert.equal(screen.queryByRole("button", { name: "仅导入模板" }), null);
  assert.ok(screen.getByRole("button", { name: "重新预览" }));
});

test("upgrade preview shows both versions of arguments and scripts without headers", async t => {
  const local = { copy_id: "old", release_id: "R19", revision: 3 };
  const diff = [
    { field: "args", from: '["--tp","1"]', to: '["--tp","2"]' },
    { field: "pre_start_script", from: "echo old\n", to: "echo new\n" },
  ];
  t.mock.method(api.community, "detail", async () => ({ ...releaseDetail(), local, diff, display: {} }));
  t.mock.method(api.community, "preview", async () => ({ ...releaseReview, diff, expected_local_release_id: "R19", etag: '"3"' }));
  mount();
  await screen.findByRole("button", { name: "仅更新模板" });
  assertReleaseCode([...diff.flatMap(row => [row.from, row.to]), JSON.stringify(details.args)]);
  assert.ok(screen.getByText("暂无使用说明"));
});

test("a direct upgrade saves the pinned release after risk and replacement consent, then opens the returned copy", async t => {
  const local = { copy_id: "old", release_id: "R19", revision: 3 };
  t.mock.method(api.community, "detail", async () => ({ ...releaseDetail(), local }));
  t.mock.method(api.community, "preview", async () => ({ ...releaseReview, expected_local_release_id: "R19", etag: '"3"' }));
  const sent: RequestInit[] = [];
  t.mock.method(globalThis, "fetch", async (url: string, init: RequestInit) => {
    if (url.includes("?limit=")) return Response.json({ items: [], index_revision: 0, total: 0 });
    assert.equal(url, "/api/v1/community/imports");
    sent.push(init);
    return Response.json({ copy_id: local.copy_id, release_id: ref.release_id, reused: false, next: "copies" });
  });
  const user = mount();
  await user.click(await screen.findByRole("button", { name: "仅更新模板" }));
  const save = await screen.findByRole("button", { name: "确认更新" }) as HTMLButtonElement;
  assert.equal(screen.queryByRole("button", { name: "确认保存并评估" }), null);
  const boxes = screen.getAllByRole("checkbox");
  assert.equal(boxes.length, 2);
  for (const box of boxes) {
    assert.ok(save.disabled);
    await user.click(box);
  }
  assert.equal(save.disabled, false);
  assert.equal(sent.length, 0);
  await user.click(save);
  await waitFor(() => assert.equal(screen.getByTestId("destination").textContent, "/inference-templates?view=mine&origin=imported&copy_id=old"));
  assert.equal(sent.length, 1);
  const headers = new Headers(sent[0].headers);
  assert.equal(headers.get("If-Match"), '"3"');
  assert.match(headers.get("Idempotency-Key")!, /^[a-f0-9]{32}$/);
  assert.deepEqual(JSON.parse(String(sent[0].body)), {
    preview_token: "private", intent: "import_only", accepted_risk_ids: ["risk1"], expected_local_release_id: "R19",
  });
});

test("a direct preview rejects changed evidence, deployment authority and a silent switch of source", async t => {
  t.mock.method(api.community, "detail", async () => releaseDetail());
  for (const patch of [{ resolution: undefined }, { resolution: "catalog" }, { can_deploy: true }, { last_verified_at: null },
    { blockers: [] }, { manifest_sha: "other" }, { risks: [] }, { expires_at: "invalid" }]) {
    const call = t.mock.method(api.community, "preview", async () => ({ ...releaseReview, ...patch }));
    mount();
    await screen.findByRole("alert");
    assert.equal(screen.queryByText(/可直接保存指定版本/), null);
    cleanup();
    call.mock.restore();
  }
});

test("a reader can inspect a release but cannot request a preview", async t => {
  t.mock.method(api.community, "detail", async () => releaseDetail());
  const call = t.mock.method(api.community, "preview", async () => releaseReview);
  mount(address, "member");
  await screen.findByText(/已核验链接指定的版本/);
  assert.equal(screen.queryByRole("button", { name: "仅导入模板" }), null);
  assert.equal(call.mock.callCount(), 0);
});

test("mixed and unknown resolution evidence fails closed", async t => {
  for (const patch of [{ resolution_source: "release" }, { resolution_source: "other" }, { index_revision: 0 }, { gpus: null }]) {
    const load = t.mock.method(api.community, "detail", async () => ({ ...details, ...patch, last_verified_at: new Date().toISOString() }));
    mount();
    await screen.findByRole("alert");
    assert.equal(screen.queryByRole("button", { name: "仅导入模板" }), null);
    cleanup();
    load.mock.restore();
  }
});

test("public links and catalog selection use the same review and send only three identifiers", async t => {
  for (const path of [address, market]) {
    const calls: string[] = [];
    const relatedReads: string[] = [];
    const relatedIndex = "/api/v1/inference-templates/index?related_to=qwen%2F8b";
    const relatedMarket = "/api/v1/community/plans?hub=flitai&model_key=qwen%2F8b&limit=100";
    const mock = t.mock.method(globalThis, "fetch", async (url: string, init: RequestInit) => {
      if (url === relatedIndex || url === relatedMarket) {
        relatedReads.push(`${init?.method ?? "GET"} ${url}`);
        return Response.json(url === relatedIndex
          ? { items: [], model_key: plan.model_key }
          : { items: [], index_revision: 1, page: 1, total: 0 });
      }
      calls.push(url);
      if (url.includes("?limit=")) return Response.json({ items: [{ ...plan, title_zh: "Qwen 8B 方案" }], index_revision: 1, page: 1, total: 1 });
      if (url.includes("/plans/")) return Response.json(details);
      assert.equal(init.method, "POST");
      assert.equal(new Headers(init.headers).get("Content-Type"), "application/json");
      assert.deepEqual(JSON.parse(String(init.body)), ref);
      return Response.json(preview);
    });
    const user = mount(path);
    if (path === market) {
      const title = await screen.findByRole("button", { name: "Qwen 8B 方案" });
      assert.equal(screen.queryByText(plan.spec_name), null);
      await user.click(title);
    }
    await screen.findByRole("button", { name: "仅导入模板" });
    assert.ok(await screen.findByText("<b>原样显示</b>"));
    await user.click(screen.getByRole("button", { name: "仅导入模板" }));
    assert.ok((await screen.findAllByText("兼容节点缺少权重")).some(el => el.closest("[role='dialog']")));
    const risk = screen.getAllByRole("checkbox").at(-1)!;
    await user.click(risk);
    assert.equal(risk.getAttribute("aria-checked"), "true");
    await user.keyboard("{Escape}");
    assert.equal(screen.queryByRole("checkbox"), null);
    assert.deepEqual(calls.slice(path === market ? 1 : 0), [
      "/api/v1/community/plans/P2?hub=flitai&release_id=R20", "/api/v1/community/imports/preview",
    ]);
    assert.deepEqual(relatedReads, []);
    if (path === market) {
      await user.click(screen.getByRole("tab", { name: "更多方案" }));
      await screen.findByText("此模型暂无其他方案。");
      assert.deepEqual(relatedReads, [`GET ${relatedIndex}`, `GET ${relatedMarket}`]);
    }
    cleanup();
    mock.mock.restore();
  }
});

test("a newly discovered installed repack opens its stored original without another preview", async t => {
  const local = { copy_id: "B", release_id: plan.release_id, revision: 7, version: plan.version };
  t.mock.method(api.community, "detail", async () => ({
    ...details, format: "tar.gz", local, install_state: "imported",
  }));
  const original = { ...plan, ...local, file_sha: "stored-archive", template_id: 1, local_spec_name: "gwc-b", can_deploy: false };
  t.mock.method(api.community, "original", async () => ({ items: [original], total: 1 }));
  const ticket = t.mock.method(api.community, "preview", async () => preview);
  mount(address);
  await screen.findByText("只读副本");
  assert.equal(ticket.mock.callCount(), 0);
});

test("readers get exact details, file hashes and a read-only view without a ticket", async t => {
  const load = t.mock.method(api.community, "detail", async () => ({
    ...details, local: { copy_id: "B", release_id: "R20", revision: 7 }, install_state: "imported",
  }));
  const ticket = t.mock.method(api.community, "preview", async () => preview);
  const user = mount(address, "user");
  await user.click(await screen.findByRole("tab", { name: "配置摘要" }));
  assert.ok(screen.getByText("digest"));
  assert.equal(screen.queryByRole("checkbox"), null);
  assert.equal(screen.queryByRole("button", { name: "仅导入模板" }), null);
  assert.equal(load.mock.callCount(), 1);
  assert.equal(ticket.mock.callCount(), 0);
});

test("ambiguous, external and disabled handoffs never start a read", async t => {
  const load = t.mock.method(api.community, "detail", async () => details);
  for (const path of [address + "&release_id=R20", address + "&return_to=https://x", address + "#key",
    address.replace("flitai", "https%3A%2F%2Fx"), address.replace("P2", "")]) {
    mount(path);
    await screen.findByText("链接缺少唯一的方案版本");
    cleanup();
  }
  mount(address, "admin", false);
  assert.ok(screen.getByLabelText("签名文件"));
  assert.equal(load.mock.callCount(), 0);
});

test("an unreachable Hub offers local import pinned to the same release", async t => {
  t.mock.method(api.community, "detail", async () => { throw new APIError("COMMUNITY_UNAVAILABLE", undefined, "error", 500); });
  const user = mount();
  await user.click(await screen.findByRole("link", { name: "直接导入本地文件" }));
  assert.ok(screen.getByText("flitai / P2 / R20"));
  assert.ok(screen.getByLabelText("签名文件"));
});

test("preview cannot replace previously displayed claims or reuse a changed local revision", async t => {
  t.mock.method(api.community, "detail", async () => ({ ...details, local: { copy_id: "X", revision: 3, release_id: "old" } }));
  for (const change of [{ file_sha: "different" }, { risks: [] }, { etag: '"4"' }, { expected_local_release_id: null }, { release_id: "R21" }]) {
    const load = t.mock.method(api.community, "preview", async () => ({
      ...preview, expected_local_release_id: "old", etag: '"3"', ...change,
    }));
    mount();
    await screen.findByText("方案或本地副本已变化，请重新核对详情");
    assert.equal(screen.queryByRole("checkbox"), null);
    cleanup();
    load.mock.restore();
  }
});

test("switching release forgets acknowledgments and aborts an outstanding review", async t => {
  t.mock.method(api.community, "detail", async (locator: CommunityRelease) => ({ ...details, ...locator }));
  let signal: AbortSignal | undefined;
  let finish!: () => void;
  let count = 0;
  t.mock.method(api.community, "preview", async (locator: CommunityRelease, request: AbortSignal) => {
    if (++count === 2) {
      signal = request;
      await new Promise<void>(resolve => { finish = resolve; });
    }
    return { ...preview, ...locator };
  });
  const user = mount();
  const start = async () => user.click(await screen.findByRole("button", { name: "仅导入模板" }));
  await start();
  await user.click(await screen.findByRole("checkbox"));
  await user.keyboard("{Escape}");
  await user.click(screen.getByRole("button", { name: "重新预览" }));
  await waitFor(() => assert.ok(signal));
  await user.click(screen.getByText("next-release"));
  await waitFor(() => assert.equal(signal?.aborted, true));
  await act(async () => finish());
  await screen.findByText("R21");
  assert.equal(screen.queryByRole("checkbox"), null);
  await start();
  assert.equal((await screen.findByRole("checkbox")).getAttribute("aria-checked"), "false");
});

test("online upgrade requires each risk, separate replacement consent and exact retry after a lost response", async t => {
  const risks = [...details.risks, { ...details.risks[0], id: "risk2", value: "second-risk" }];
  const local = { copy_id: "original", release_id: "R19", revision: 12 };
  t.mock.method(api.community, "detail", async () => ({ ...details, local, risks }));
  t.mock.method(api.community, "preview", async () => ({ ...preview, risks, expected_local_release_id: "R19", etag: '"12"' }));
  const submissions: RequestInit[] = [];
  t.mock.method(globalThis, "fetch", async (url: string, init: RequestInit) => {
    if (url.includes("?limit=")) return Response.json({ items: [], index_revision: 1, total: 0 });
    assert.equal(url, "/api/v1/community/imports");
    submissions.push(init);
    if (submissions.length === 1) throw new TypeError("connection lost");
    return Response.json({ copy_id: local.copy_id, release_id: ref.release_id, reused: false, next: "copies" });
  });
  const user = mount();
  await user.click(await screen.findByRole("button", { name: "仅更新模板" }));
  const save = await screen.findByRole("button", { name: "确认更新" }) as HTMLButtonElement;
  const boxes = screen.getAllByRole("checkbox");
  assert.equal(boxes.length, 3);
  for (const box of boxes) {
    assert.equal(save.disabled, true);
    await user.click(box);
  }
  assert.equal(save.disabled, false);
  assert.equal(screen.queryByRole("button", { name: "确认保存并评估" }), null);
  assert.equal(submissions.length, 0);
  await user.click(save);
  await screen.findByText(/导入结果未知/);
  assert.equal(screen.queryByRole("button", { name: "确认更新" }), null);
  await user.keyboard("{Escape}");
  await user.click(screen.getByRole("button", { name: i18n.t("inferenceTemplates:flat.retry") }));
  const retry = screen.getByRole("button", { name: i18n.t("inferenceTemplates:flat.retry") });
  await user.click(retry);
  await waitFor(() => assert.equal(screen.getByTestId("destination").textContent, "/inference-templates?view=mine&origin=imported&copy_id=original"));
  assert.equal(submissions.length, 2);
  assert.deepEqual(submissions[0], submissions[1]);
  const headers = new Headers(submissions[0].headers);
  assert.equal(headers.get("Content-Type"), "application/json");
  assert.equal(headers.get("If-Match"), '"12"');
  assert.match(headers.get("Idempotency-Key")!, /^[a-f0-9]{32}$/);
  assert.equal(submissions[0].method, "POST");
  assert.deepEqual(JSON.parse(String(submissions[0].body)), {
    preview_token: "private", expected_local_release_id: "R19",
    accepted_risk_ids: ["risk1", "risk2"], intent: "import_only",
  });
});

test("online configure identifies the saved release in the dialog without a deployment request", async t => {
  t.mock.method(api.community, "detail", async () => details);
  t.mock.method(api.community, "preview", async () => ({ ...preview, can_deploy: true, blockers: [] }));
  const submit = t.mock.method(api.community, "confirm", async () => ({
    copy_id: "B", release_id: "R20", next: "configure", reused: false,
  }));
  t.mock.method(api.community, "copies", async () => ({ items: submit.mock.callCount() ? [{ ...details, copy_id: "B", template_id: 2, local_spec_name: "managed" }] : [] }));
  const user = mount();
  await user.click(await screen.findByRole("button", { name: "导入并部署" }));
  await user.click(await screen.findByRole("checkbox"));
  await user.click(screen.getByRole("button", { name: "确认保存并评估" }));
  await screen.findByText(/模板已保存/);
  assert.equal(submit.mock.callCount(), 1);
  const [metadata, , file] = submit.mock.calls[0].arguments;
  assert.equal(metadata.intent, "configure");
  assert.equal(file, undefined);
  assert.equal(screen.getByTestId("destination").textContent, address);
});

test("a late marketplace preview preserves the open detail tab", async t => {
  t.mock.method(api.community, "plans", async () => ({ items: [{ ...plan, title_zh: "Qwen 8B 方案" }], index_revision: 1, page: 1, total: 1 }));
  t.mock.method(api.community, "detail", async () => details);
  const pending = Promise.withResolvers<typeof preview>();
  t.mock.method(api.community, "preview", () => pending.promise);
  const user = mount(market);
  await user.click(await screen.findByRole("button", { name: "Qwen 8B 方案" }));
  await user.click(await screen.findByRole("tab", { name: /适配与风险/ }));
  assert.ok(await screen.findByRole("tabpanel", { name: /适配与风险/ }));
  await act(async () => pending.resolve(preview));
  await screen.findByRole("button", { name: "仅导入模板" });
  assert.equal(screen.getByRole("tab", { name: /适配与风险/ }).getAttribute("aria-selected"), "true");
  assert.ok(screen.getByText("--trust-remote-code"));
});

test("risks only the downloaded original reveals are shown and can be accepted with the same preview", async t => {
  t.mock.method(api.community, "detail", async () => releaseDetail());
  const ticket = t.mock.method(api.community, "preview", async () => releaseReview);
  const revealed = { id: "risk2", field_path: "spec.manual_command", code: "manual_command", value: "exec serve", level: "high" };
  const confirm = t.mock.method(api.community, "confirm", async () => { throw new APIError("RISK_ACK_REQUIRED", undefined, "", 422); });
  confirm.mock.mockImplementationOnce(async () => {
    throw new APIError("RISK_ACK_REQUIRED", { required_risk_ids: ["risk1", "risk2"], risks: [...details.risks, revealed] }, "", 422);
  });
  const user = mount();
  await user.click(await screen.findByRole("button", { name: "仅导入模板" }));
  await user.click(await screen.findByRole("checkbox", { name: /运行外部代码/ }));
  await user.click(screen.getByRole("button", { name: "确认导入" }));
  assert.match((await screen.findByRole("alert")).textContent!, /预览时未能列出的高危风险/);
  assert.ok(screen.getByText("exec serve"));
  const added = screen.getByRole("checkbox", { name: /手工启动命令/ });
  assert.equal(added.getAttribute("aria-checked"), "false");
  assert.equal(screen.getByRole("checkbox", { name: /运行外部代码/ }).getAttribute("aria-checked"), "true");
  assert.ok((screen.getByRole("button", { name: "确认导入" }) as HTMLButtonElement).disabled);
  await user.click(added);
  await user.click(screen.getByRole("button", { name: "确认导入" }));
  await waitFor(() => assert.equal(confirm.mock.callCount(), 2));
  const [first, second] = confirm.mock.calls.map(call => call.arguments);
  assert.deepEqual(first[0].accepted_risk_ids, ["risk1"]);
  assert.deepEqual(second[0].accepted_risk_ids, ["risk1", "risk2"]);
  assert.equal(second[0].preview_token, first[0].preview_token);
  assert.notEqual(second[1], first[1]);
  assert.equal(ticket.mock.callCount(), 1);
  // A refusal that reveals nothing new asks for a new preview, as before.
  assert.ok((await screen.findAllByRole("button", { name: "重新预览" })).length > 0);
});
