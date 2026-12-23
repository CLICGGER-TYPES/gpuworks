import { createI18n } from "./helpers/dom.ts";
import assert from "node:assert/strict";
import { afterEach, test } from "node:test";
import React from "react";
import { MemoryRouter, Route, Routes, useLocation } from "react-router-dom";
import { I18nextProvider } from "react-i18next";
import type { CommunityImport, CommunityReview, CommunityCopy, InferenceTemplateDetail } from "../src/api";

const { i18n } = await createI18n(["inferenceTemplates", "deploy"], "zh");
const { act, cleanup, fireEvent, render, screen, waitFor } = await import("@testing-library/react");
const userEvent = (await import("@testing-library/user-event")).default;
const { api } = await import("../src/api.ts");
const { APIError } = await import("../src/apiError.ts");
const { SessionUserContext } = await import("../src/components/sessionUser.ts");
const { default: ImportPage } = await import("../src/pages/inferenceTemplates/CommunityImportPage.tsx");
const { default: Configuration } = await import("../src/pages/inferenceTemplates/CommunityConfiguration.tsx");
const { DeploymentStep } = await import("../src/pages/inferenceTemplates/DeploymentDialog.tsx");
const { FeedbackHost } = await import("../src/ui-kit/feedback/index.tsx");
const { LocalRelease } = await import("../src/pages/inferenceTemplates/LocalRelease.tsx");
const { default: Detail } = await import("../src/pages/InferenceTemplateDetailPage.tsx");
const { CommunityCopies: Copies } = await import("../src/pages/inferenceTemplates/CommunityCopies.tsx");
const { catalogView, templateView } = await import("../src/pages/inferenceTemplates/communityLinks.ts");

test("legacy bookmarks select their original collection even with online browsing disabled", () => {
  for (const [search, expected] of [
    ["", "mine"], ["view=community", "mine"], ["copy_id=abc", "mine"],
    ["organization=my-templates&query=model", "mine"], ["engine=vllm", "builtin"],
    ["chip=H100&query=qwen", "builtin"], ["view=market", "mine"],
  ]) assert.equal(templateView(new URLSearchParams(search), false), expected);
});
afterEach(cleanup);

const plan = {
  hub: "flitai", plan_id: "P2", release_id: "R20", publisher_id: "tensor-notes", source: "community" as const,
  model_key: "qwen/8b", spec_name: "h20-bf16", version: "v1.0", file_sha: "file", manifest_sha: "manifest",
};
const copy: CommunityCopy = { ...plan, template_id: 42, copy_id: "B", local_spec_name: "gwc-b", revision: 1, can_deploy: true };
const review: CommunityReview = {
  ...plan, format: "yaml", files: [{ path: "model.yaml", size: 64, sha256: "digest" }],
  image: "image:latest", weights: "org/model", preview_token: "token", expected_local_release_id: null,
  diff: [], last_verified_at: null, revocations_stale: true, expires_at: new Date(Date.now() + 300000).toISOString(),
  can_import: true, can_deploy: true, blockers: [], risks: [],
};
const raw = new File(["original bytes"], "plan.yaml");
const result = { copy_id: "B", release_id: plan.release_id, reused: false, next: "copies" as const };
const blocked = { ...review, can_deploy: false, blockers: ["IMAGE_MISSING", "WEIGHTS_MISSING"] };
function Location() {
  const location = useLocation();
  return <output>{location.pathname + location.search}</output>;
}
function page(path = "/community/import", role = "admin", child = <ImportPage />) {
  const user = userEvent.setup();
  render(<I18nextProvider i18n={i18n}>
    <SessionUserContext.Provider value={{ id: 1, role, username: "actor" }}>
      <MemoryRouter initialEntries={[path]}>
        <Routes>
          <Route path="/community/import" element={child} />
          <Route path="*" element={<Location />} />
        </Routes>
      </MemoryRouter>
    </SessionUserContext.Provider>
  </I18nextProvider>);
  return user;
}
const choose = (file = raw) => fireEvent.change(screen.getByLabelText("签名文件"), { target: { files: [file] } });
const button = (name: string) => screen.getByRole("button", { name }) as HTMLButtonElement;
const saved = () => screen.findByText("/inference-templates?view=mine&origin=imported&copy_id=B");

test("a verified repack opens the installed copy without replacing its bytes", async t => {
  const original = { ...copy, file_sha: "first-archive" };
  const repack: CommunityReview = {
    ...review, format: "tar.gz", file_sha: "second-archive", expected_local_release_id: original.release_id, etag: '"1"',
  };
  t.mock.method(api.community, "preview", async () => repack);
  t.mock.method(api.community, "copies", async () => ({ items: [original], total: 1 }));
  const read = t.mock.method(api.community, "original", async () => ({ items: [original], total: 1 }));
  const confirm = t.mock.method(api.community, "confirm", async () => result);
  page();
  choose(new File(["repacked bytes"], "plan.gpuworks-catalog.tar.gz"));
  await waitFor(() => assert.ok(screen.queryByText("只读副本") || screen.queryByRole("alert")));
  assert.ok(screen.queryByText("只读副本"), screen.queryByRole("alert")?.textContent ?? "missing installed original");
  assert.equal(read.mock.calls[0]?.arguments[0], original.copy_id);
  assert.equal(confirm.mock.callCount(), 0);
});

test("an installed release must match the reviewed manifest and copy revision", async t => {
  t.mock.method(api.community, "preview", async () => ({
    ...review, expected_local_release_id: copy.release_id, etag: '"1"',
  }));
  const read = t.mock.method(api.community, "original", async () => ({ items: [copy], total: 1 }));
  for (const change of [{ revision: 2 }, { manifest_sha: "other" }, { publisher_id: "other" }, { source: "official" }]) {
    const copies = t.mock.method(api.community, "copies", async () => ({ items: [{ ...copy, ...change }], total: 1 }));
    page();
    choose();
    assert.match((await screen.findByRole("alert")).textContent!, /副本或当前版本已变/);
    assert.equal(read.mock.callCount(), 0);
    copies.mock.restore();
    cleanup();
  }
});

test("offline client preserves both file bytes, ETag and explicit null on the wire", async t => {
  const calls: { url: string; body: FormData; headers: Headers }[] = [];
  t.mock.method(globalThis, "fetch", async (url: string, init: RequestInit) => {
    assert.equal(init.method, "POST");
    assert.equal(init.credentials, "include");
    assert.ok(init.body instanceof FormData);
    const headers = new Headers(init.headers);
    assert.equal(headers.has("Content-Type"), false);
    calls.push({ url, body: init.body, headers });
    return Response.json(calls.length === 1 ? { ...review, expected_local_release_id: "R19" } : result, { headers: { ETag: '"7"' } });
  });
  const incoming = await api.community.preview(raw);
  assert.equal(incoming.etag, '"7"');
  const metadata: CommunityImport = { preview_token: "token", accepted_risk_ids: [], expected_local_release_id: "R19", intent: "import_only" };
  await api.community.confirm(metadata, "same-key", raw, incoming.etag);
  await api.community.confirm({ ...metadata, expected_local_release_id: null }, "new-key", raw);
  assert.deepEqual(calls.map(call => call.url), ["/api/v1/community/imports/preview", "/api/v1/community/imports", "/api/v1/community/imports"]);
  for (const call of calls) assert.equal(await (call.body.get("file") as File).text(), await raw.text());
  assert.deepEqual([...calls[0].body.keys()], ["file"]);
  assert.equal(calls[1].headers.get("Idempotency-Key"), "same-key");
  assert.equal(calls[1].headers.get("If-Match"), '"7"');
  assert.deepEqual(JSON.parse(String(calls[1].body.get("metadata"))), metadata);
  assert.equal(calls[2].headers.has("If-Match"), false);
  assert.equal(JSON.parse(String(calls[2].body.get("metadata"))).expected_local_release_id, null);
});

test("copy mutations send strong revisions and distinct retry keys", async t => {
  const calls: Array<{ path: string; method?: string; headers: Headers }> = [];
  t.mock.method(globalThis, "fetch", async (url: string, init: RequestInit) => {
    calls.push({ path: url, method: init.method, headers: new Headers(init.headers) });
    return init.method === "DELETE" ? new Response(null, { status: 204 }) : Response.json({ template_id: 9, spec_name: "mine" }, { status: 201 });
  });
  assert.equal((await api.community.clone("a/b", 4, "create")).template_id, 9);
  await api.community.remove("a/b", 4, "remove");
  assert.deepEqual(calls.map(c => [c.path, c.method, c.headers.get("If-Match"), c.headers.get("Idempotency-Key")]), [
    ["/api/v1/community/copies/a%2Fb/clone", "POST", '"4"', "create"],
    ["/api/v1/community/copies/a%2Fb", "DELETE", '"4"', "remove"],
  ]);
});

test("copy drawer exports the selected original and retries a lost clone before editing", async t => {
  t.mock.method(api.community, "copies", async () => ({ total: 1, items: [copy] }));
  const download = t.mock.method(api, "exportInferenceTemplate", async () => "signed.yaml");
  const keys: string[] = [];
  t.mock.method(api.community, "clone", async (id: string, revision: number, key: string) => {
    assert.equal(id, "B");
    assert.equal(revision, 1);
    keys.push(key);
    if (keys.length === 1) throw new Error("retry this");
    return { template_id: 91, spec_name: "mine" };
  });
  t.mock.method(api, "inferenceTemplateIndex", async () => ({ items: [{ id: 91, model_id: "qwen/mine" }] }));
  const user = page("/community/import?copy_id=B", "admin", <Copies />);
  await user.click(await screen.findByRole("button", { name: "导出签名原件" }));
  assert.deepEqual(download.mock.calls[0].arguments, [copy.model_key, { source: "community", name: copy.local_spec_name }]);
  await user.click(button("复制为可编辑模板"));
  await screen.findByText("retry this");
  await user.click(button("复制为可编辑模板"));
  await screen.findByText("/inference-templates/qwen/mine?edit=1");
  assert.equal(keys.length, 2);
  assert.equal(keys[0], keys[1]);
  assert.ok(keys[0]);
});

for (const [action, failure] of [
  ["clone", new APIError("REVISION_MISMATCH", undefined, "copy revision changed", 412)],
  ["remove", new APIError("COMMUNITY_RELEASE_CONFLICT", undefined, "copy changed", 409)],
] as const) {
  test(`a copy another administrator changed is reloaded before ${action} can be tried again`, async t => {
    let revision = 1;
    const list = t.mock.method(api.community, "copies", async () => ({ total: 1, items: [{ ...copy, revision }] }));
    const sent: [number, string][] = [];
    const change = async (_id: string, wanted: number, key: string) => {
      sent.push([wanted, key]);
      if (wanted === 1) { revision = 2; throw failure; }
    };
    t.mock.method(api.community, "remove", change);
    t.mock.method(api.community, "clone", async (id: string, wanted: number, key: string) => {
      await change(id, wanted, key);
      return { template_id: 91, spec_name: "mine" };
    });
    t.mock.method(api, "inferenceTemplateIndex", async () => ({ items: [{ id: 91, model_id: "qwen/mine" }] }));
    const user = page("/community/import?copy_id=B", "admin", <><FeedbackHost /><Copies /></>);
    const run = async () => {
      await user.click(await screen.findByRole("button", { name: action === "clone" ? "复制为可编辑模板" : "删除副本" }));
      if (action === "remove") await user.click(await screen.findByRole("button", { name: "确认删除" }));
    };
    await run();
    await screen.findByText(/副本已变更并重新加载/);
    await waitFor(() => assert.equal(list.mock.callCount(), 2));
    await act(async () => { await new Promise(resolve => setTimeout(resolve, 0)); });
    await run();
    await waitFor(() => assert.equal(sent.length, 2));
    assert.deepEqual(sent.map(([wanted]) => wanted), [1, 2]);
    assert.notEqual(sent[0][1], sent[1][1]);
  });
}

test("retrying an outdated copy asks its owner to reload it", async t => {
  t.mock.method(api.community, "original", async () => ({ items: [{ ...copy, revision: 2 }] }));
  const onStale = t.mock.fn();
  const user = page("/community/import", "admin", <LocalRelease copy={copy} onRemove={() => {}} onStale={onStale} />);
  await user.click(await screen.findByRole("button", { name: "重试" }));
  assert.equal(onStale.mock.callCount(), 1);
});

test("delete needs confirmation and members have no mutation or download controls", async t => {
  t.mock.method(api.community, "copies", async () => ({ total: 1, items: [copy] }));
  const remove = t.mock.method(api.community, "remove", async () => {});
  page("/community/import?copy_id=B", "user", <Copies />);
  await screen.findByText("只读副本");
  for (const name of ["删除副本", "复制为可编辑模板", "导出签名原件"]) assert.equal(screen.queryByRole("button", { name }), null);
  cleanup();
  const user = page("/community/import?copy_id=B", "admin", <Copies />);
  await user.click(await screen.findByRole("button", { name: "删除副本" }));
  assert.equal(remove.mock.callCount(), 0);
  await user.click(await screen.findByRole("button", { name: "确认删除" }));
  await waitFor(() => assert.equal(remove.mock.callCount(), 1));
  assert.deepEqual(remove.mock.calls[0].arguments.slice(0, 2), ["B", 1]);
});

test("a linked release stays offline, rejects a mismatched file and cancels without writes", async t => {
  const preview = t.mock.method(api.community, "preview", async () => blocked);
  const confirm = t.mock.method(api.community, "confirm", async () => result);
  const user = page("/community/import?hub=flitai&plan_id=P2&release_id=R21");
  assert.equal(preview.mock.callCount(), 0);
  choose();
  await screen.findByText(/文件与链接指定的版本不符/);
  assert.equal(screen.queryByText("仅导入模板"), null);
  await user.click(button("取消"));
  await screen.findByText("/inference-templates?view=mine&origin=imported");
  assert.equal(confirm.mock.callCount(), 0);
});

test("incomplete or ambiguous handoffs cannot authorize a different release", async t => {
  const preview = t.mock.method(api.community, "preview", async () => review);
  for (const suffix of ["?hub=flitai&plan_id=P2", "?hub=flitai&hub=second&plan_id=P2&release_id=R20"]) {
    page("/community/import" + suffix);
    assert.ok(screen.getByText("链接缺少唯一的方案版本"));
    assert.equal(screen.queryByLabelText("签名文件"), null);
    cleanup();
  }
  assert.equal(preview.mock.callCount(), 0);
});

test("a slow preview cannot displace a newer original", async t => {
  let finish!: (value: CommunityReview) => void;
  const slow = new Promise<CommunityReview>(resolve => { finish = resolve; });
  t.mock.method(api.community, "preview", (file: File) => file === raw ? slow : Promise.resolve(blocked));
  const confirm = t.mock.method(api.community, "confirm", async () => result);
  const user = page();
  choose();
  await screen.findByText("正在核对签名和集群资源");
  const second = new File(["second"], "second.yaml");
  choose(second);
  await screen.findByText("兼容节点缺少镜像");
  await act(async () => finish({ ...review, spec_name: "other" }));
  assert.equal(screen.queryByText("other"), null);
  assert.equal(button("导入并部署").disabled, true);
  await user.click(button("仅导入模板"));
  await user.click(button("确认导入"));
  await saved();
  assert.equal(confirm.mock.calls[0].arguments[2], second);
});

test("upgrades require all high risk IDs and explicit replacement, then retry the same request", async t => {
  const proposed = { ...review, etag: '"5"', expected_local_release_id: "R19",
    diff: [{ field: "context_length", from: "8192", to: "32768" }],
    risks: [
      { id: "b", level: "high", code: "pre_start_script", field_path: "spec.pre_start_script", value: "line1\nline2" },
      { id: "n", level: "notice", code: "missing_vram_hint", field_path: "spec.placement", value: "none" },
      { id: "a", level: "high", code: "trust_remote_code", field_path: "spec.args", value: "--trust-remote-code" },
    ] };
  t.mock.method(api.community, "preview", async () => proposed);
  let calls = 0;
  const confirm = t.mock.method(api.community, "confirm", async () => {
    if (++calls === 1) throw new TypeError("lost response");
    return result;
  });
  const user = page();
  choose();
  await screen.findByText("32768");
  await user.click(button("仅更新模板"));
  assert.equal(screen.getByText("line1 line2").textContent, "line1\nline2");
  const boxes = screen.getAllByRole("checkbox");
  assert.equal(boxes.length, 3);
  assert.equal(button("确认更新").disabled, true);
  boxes[0].focus();
  await user.keyboard(" ");
  await user.click(boxes[1]);
  assert.equal(button("确认更新").disabled, true);
  await user.click(boxes[2]);
  await user.click(button("确认更新"));
  await screen.findByText(/导入结果未知/);
  await user.click(button("重试"));
  await saved();
  assert.equal(confirm.mock.callCount(), 2);
  const args = confirm.mock.calls[0].arguments;
  assert.deepEqual(args, confirm.mock.calls[1].arguments);
  assert.deepEqual(args[0], { preview_token: "token", expected_local_release_id: "R19", accepted_risk_ids: ["a", "b"], intent: "import_only" });
  assert.ok(args[1]);
  assert.equal(args[2], raw);
  assert.equal(args[3], '"5"');
});

test("a stale revision clears risk acceptance and requests a new preview of the same file", async t => {
  let revision = 1;
  const preview = t.mock.method(api.community, "preview", async () => ({
    ...review, expected_local_release_id: "R19", etag: '"' + revision + '"', preview_token: "ticket" + revision++,
    risks: [{ id: "a", level: "high", code: "trust_remote_code", field_path: "spec.args", value: "--trust-remote-code" }],
  }));
  const confirm = t.mock.method(api.community, "confirm", async () => {
    throw new APIError("REVISION_MISMATCH", undefined, "stale", 412);
  });
  const user = page();
  choose();
  await user.click(await screen.findByRole("button", {name:"仅更新模板"}));
  const boxes = await screen.findAllByRole("checkbox");
  for (const box of boxes) await user.click(box);
  await user.click(button("确认更新"));
  await screen.findAllByText("请重新预览文件");
  assert.equal(screen.queryByRole("button", {name:"确认更新"}), null);
  await user.click(button("重新预览"));
  await user.click(await screen.findByRole("button", {name:"仅更新模板"}));
  assert.equal((await screen.findAllByRole("checkbox", { checked: false })).length, 2);
  assert.ok(button("确认更新").disabled);
  assert.equal(preview.mock.calls[1].arguments[0], raw);
  assert.equal(confirm.mock.callCount(), 1);
});

test("a server denial disables both actions even with no missing resources", async t => {
  t.mock.method(api.community, "preview", async () => ({ ...review, can_import: false }));
  page();
  choose();
  await screen.findByText("此方案暂时无法导入");
  assert.ok(button("仅导入模板").disabled && button("导入并部署").disabled);
});

test("a refused configuration never silently switches to import only", async t => {
  t.mock.method(api.community, "preview", async () => review);
  const confirm = t.mock.method(api.community, "confirm", async (metadata: CommunityImport) => {
    if (metadata.intent === "configure") throw new APIError("DEPLOYMENT_BLOCKED", { blockers: ["WEIGHTS_MISSING"] }, "blocked", 422);
    return result;
  });
  const user = page();
  choose();
  await screen.findByText("运行条件");
  await user.click(button("导入并部署"));
  await user.click(button("确认保存并评估"));
  await screen.findAllByText("兼容节点缺少权重");
  assert.equal(screen.queryByRole("button",{name:"确认保存并评估"}), null);
  assert.equal(confirm.mock.callCount(), 1);
  await user.click(button("仅导入模板"));
  await user.click(button("确认导入"));
  await saved();
  assert.notEqual(confirm.mock.calls[0].arguments[1], confirm.mock.calls[1].arguments[1]);
});

test("the shared catalog excludes historical and current managed specs without changing the source", () => {
  const model = { specs: [{ source: "user", name: "mine" }, { source: "community", name: "old" },
    { source: "community", name: "current" }], can_export: true, can_delete: true } as InferenceTemplateDetail;
  const catalog = catalogView(model);
  assert.deepEqual(catalog.specs.map(spec => spec.name), ["mine"]);
  assert.equal(catalog.can_export, false);
  assert.equal(catalog.can_delete, false);
  assert.equal(catalog.export_single_only, true);
  assert.equal(model.specs.length, 3);
  assert.equal(catalogView(catalog), catalog);
});

test("a managed-only detail link cannot enter the ordinary YAML editor", async t => {
  t.mock.method(api.community, "copies", async () => ({ total: 1, items: [copy] }));
  t.mock.method(api, "inferenceTemplate", async () => ({ id: 42, source: "community", model_id: plan.model_key,
    specs: [{ name: copy.local_spec_name, source: "community", engine: "vllm" }], can_delete: true, can_export: true }));
  const read = t.mock.method(api, "inferenceTemplateYAML", async () => "unexpected");
  render(<I18nextProvider i18n={i18n}>
    <MemoryRouter initialEntries={["/inference-templates/qwen/8b?edit=1"]}>
      <Routes><Route path="/inference-templates/*" element={<Detail />} /></Routes>
    </MemoryRouter>
  </I18nextProvider>);
  await screen.findByText(copy.publisher_id);
  assert.equal(screen.queryByText("编辑扁平 YAML"), null);
  assert.equal(screen.queryByText(copy.local_spec_name), null);
  assert.equal(read.mock.callCount(), 0);
});

test("copy list retries a failed read and renders an empty cluster", async t => {
  let count = 0;
  t.mock.method(api.community, "copies", async () => {
    if (!count++) throw new Error("read failed");
    return { total: 0, items: [] };
  });
  const user = page("/community/import", "user", <Copies />);
  await screen.findByText("read failed");
  await user.click(button("重试"));
  await screen.findByText("尚未导入市场方案");
  assert.equal(count, 2);
});

test("members cannot select a signed file but can read two authors' same-name copies", async t => {
  page("/community/import", "user");
  assert.equal(screen.queryByLabelText("签名文件"), null);
  cleanup();
  t.mock.method(api.community, "copies", async () => ({ total: 2, items: [copy, { ...copy, copy_id: "A", plan_id: "P1", publisher_id: "lin" }] }));
  page("/community/import", "user", <Copies />);
  await screen.findByText("tensor-notes");
  assert.equal(screen.getAllByText("h20-bf16").length, 2);
  assert.ok(screen.getByText("lin"));
  assert.equal(screen.queryByText("导入市场方案"), null);
});

test("deploy only stages the signed file after consent and releases it when cancelled", async t => {
  const preview = t.mock.method(api.community, "preview", async () => ({ ...review, revocations_stale: false }));
  const confirm = t.mock.method(api.community, "confirm", async () => ({
    ...result, next: "deploy_only", stage_id: "lease", template_id: 42, local_spec_name: "gwc-b",
  }));
  const cancel = t.mock.method(api.community, "cancelStage", async () => {});
  const copies = t.mock.method(api.community, "copies", async () => ({ items: [], total: 0 }));
  t.mock.method(api, "inferenceTemplate", async () => ({ id: 42, model_id: plan.model_key, specs: [] }));
  const user = page();
  choose();
  await user.click(await screen.findByRole("button", { name: "仅部署" }));
  assert.equal(confirm.mock.callCount(), 0);
  const reads = copies.mock.callCount();
  await user.click(button("确认取件并评估"));
  await screen.findByRole("alert");
  assert.equal(confirm.mock.calls[0].arguments[0].intent, "deploy_only");
  assert.equal(confirm.mock.calls[0].arguments[2], raw);
  assert.equal(copies.mock.callCount(), reads);
  await user.keyboard("{Escape}");
  await waitFor(() => assert.equal(cancel.mock.callCount(), 1));
  assert.deepEqual(cancel.mock.calls[0].arguments, ["lease"]);
  await waitFor(() => assert.equal(preview.mock.callCount(), 2));
});

test("configure opens the bound release and exiting the local draft performs no deployment", async t => {
  t.mock.method(api.community, "preview", async () => review);
  t.mock.method(api.community, "confirm", async () => ({ ...result, next: "configure" }));
  t.mock.method(api.community, "copies", async () => ({ total: 1, items: [copy] }));
  const user = page();
  choose();
  await user.click(await screen.findByRole("button",{name:"导入并部署"}));
  await user.click(button("确认保存并评估"));
  await screen.findByText(/模板已保存/);
  cleanup();
  const spec = { source: "community", name: "gwc-b", args: ["--max-model-len", "32768"], weight_sources: [], image: "image", engine: "vllm" };
  const model = { id: 42, model_id: plan.model_key, specs: [{ ...spec, name: "gwc-a", args: ["8192"] }, spec] } as InferenceTemplateDetail;
  t.mock.method(api, "inferenceTemplate", async () => model);
  t.mock.method(api, "engines", async () => ({ items: [{ name: "vllm", param_specs: [{ flag: "--max-model-len", key: "max_model_len", type: "integer" }] }] }));
  t.mock.method(api, "templateWeightModels", async () => ({ models: [], sources: [] }));
  const fetches = t.mock.method(globalThis, "fetch", async () => { throw new Error("unexpected request"); });
  page("/community/import", "admin", <Configuration query={new URLSearchParams("copy_id=B&release_id=R20")} />);
  const field = await screen.findByDisplayValue("32768");
  assert.equal(screen.getByRole("textbox", { name: "--max-model-len" }), field);
  assert.equal(screen.queryByDisplayValue("8192"), null);
  fireEvent.change(field, { target: { value: "16384" } });
  assert.equal(spec.args[1], "32768");
  await user.click(button("恢复原始参数"));
  await screen.findByDisplayValue("32768");
  await user.click(button("退出配置"));
  await waitFor(() => assert.ok(screen.getByText("/inference-templates?view=mine&origin=imported&copy_id=B")));
  assert.equal(fetches.mock.callCount(), 0);
  cleanup();
  page("/community/import", "admin", <Configuration query={new URLSearchParams("copy_id=B&release_id=R19")} />);
  await screen.findByText(/副本或当前版本已变/);
  assert.equal(screen.queryByDisplayValue("32768"), null);
});

function configureLaunch(t: import("node:test").TestContext, staged = false) {
  const spec = { source: "community", name: copy.local_spec_name, args: ["--max-model-len", "32768", "--gpu-memory-utilization", "0.90", "--trust-remote-code"],
    weight_sources: [{ repo_id: "org/weights" }], image: "image", engine: "vllm" };
  t.mock.method(api.community, "copies", async () => ({ items: [copy] }));
  t.mock.method(api, "inferenceTemplate", async () => ({ id: copy.template_id, model_id: copy.model_key, specs: [spec] }));
  t.mock.method(api, "templateWeightModels", async (id: number, source: string, name: string) => {
    assert.deepEqual([id, source, name], [copy.template_id, "community", spec.name]);
    return { models: [{ id: 9, source_id: "org/weights", revision: "pinned" }] };
  });
  t.mock.method(api, "engines", async () => ({ items: [{ name: "vllm", param_specs: [
    { flag: "--max-model-len", key: "max_model_len", type: "integer" },
    { flag: "--gpu-memory-utilization", key: "gpu_memory_utilization", type: "number" },
  ] }] }));
  if (staged) return page();
  return page("/community/import", "admin", <Configuration query={new URLSearchParams("copy_id=B&release_id=R20")} />);
}

const launchPlan = {
  ok: true, image: "image", selected_node: { uuid: "gpu" }, argv: ["--max-model-len", "16384"],
  community_check: { ...plan, effective_config_sha: "config", token: "bound", risks: [
    { id: "b", level: "high", code: "pre_start_script", field_path: "script", value: "example" },
    { id: "a", level: "high", code: "trust_remote_code", field_path: "args", value: "true" },
  ] },
};

test("deployment-only review and create use exactly the stage returned by confirmation", async t => {
  const user = configureLaunch(t, true);
  t.mock.method(api.community, "preview", async () => ({ ...review, revocations_stale: false }));
  t.mock.method(api.community, "confirm", async () => ({
    ...result, next: "deploy_only", stage_id: "tab-b", template_id: 42, local_spec_name: copy.local_spec_name,
  }));
  const evaluate = t.mock.method(api, "evaluate", async () => launchPlan);
  const submit = t.mock.method(api, "createCommunityDeployment", async () => ({ id: 23 }));
  choose();
  await user.click(await screen.findByRole("button", { name: "仅部署" }));
  await user.click(button("确认取件并评估"));
  const boxes = await screen.findAllByRole("checkbox", { checked: false }, { timeout: 5000 });
  const body = evaluate.mock.calls[0].arguments[0];
  assert.equal(body.stage_id, "tab-b");
  for (const box of boxes) await user.click(box);
  await user.click(button("确认启动部署"));
  await screen.findByText("/deployments?deployment=23");
  assert.deepEqual(submit.mock.calls[0].arguments[0], body);
});

for (const allowed of [true, false, undefined]) {
  test(`local launch requires explicit permission, can_deploy=${allowed}`, async t => {
    const current = { ...copy, can_deploy: allowed, image: "verified-image:1" };
    t.mock.method(api.community, "original", async () => ({ items: [current] }));
    page("/community/import", "admin", <LocalRelease copy={copy} onRemove={() => {}} onStale={() => {}} />);
    await screen.findByText(/verified-image:1/);
    const name = i18n.t("inferenceTemplates:detail.deploy");
    assert.equal(Boolean(screen.queryByRole("button", { name })), allowed === true);
  });
}

test("a managed launch uses only changed fields and requires a new review after edits", async t => {
  const user = configureLaunch(t);
  const evaluate = t.mock.method(api, "evaluate", async () => launchPlan);
  const submit = t.mock.method(api, "createCommunityDeployment", async () => ({ id: 23 }));
  const general = t.mock.method(api, "createDeployment", async () => { throw new Error("wrong route"); });
  const length = await screen.findByDisplayValue("32768");
  assert.ok(screen.getByDisplayValue("0.90"));
  fireEvent.change(length, { target: { value: "16384" } });
  await user.click(button("评估部署"));
  const expected = { template_id: 42, template_spec_source: "community", template_spec_name: "gwc-b", model_id: 9,
    placement_mode: "auto", quick_params: { max_model_len: 16384 } };
  assert.deepEqual(evaluate.mock.calls[0].arguments[0], expected);
  const checks = await screen.findAllByRole("checkbox");
  assert.equal(checks.length, 2);
  await user.click(checks[0]);
  assert.ok(button("确认启动部署").disabled);
  await user.click(checks[1]);
  assert.equal(submit.mock.callCount(), 0);
  await user.click(button("恢复原始参数"));
  assert.equal(screen.queryByRole("button", { name: "确认启动部署" }), null);
  await screen.findByDisplayValue("32768");
  fireEvent.change(length, { target: { value: "16384" } });
  await user.click(button("评估部署"));
  for (const box of await screen.findAllByRole("checkbox", { checked: false })) await user.click(box);
  const confirm = button("确认启动部署");
  assert.equal(confirm.disabled, false);
  confirm.focus();
  await user.keyboard("{Enter}");
  await screen.findByText("/deployments?deployment=23");
  assert.equal(submit.mock.callCount(), 1);
  assert.deepEqual(submit.mock.calls[0].arguments.slice(0, 2), [expected, "bound"]);
  assert.equal(general.mock.callCount(), 0);
});

test("typing goes on during an automatic evaluation, and only the latest input can launch", async t => {
  configureLaunch(t);
  cleanup();
  const user = page("/community/import", "admin", <DeploymentStep copy={copy} setSaving={() => {}} />);
  const check = { ...launchPlan.community_check, risks: [] };
  const calls: { name?: string; signal?: AbortSignal; answer: () => void }[] = [];
  t.mock.method(api, "evaluate", (body: { served_name?: string }, signal?: AbortSignal) => new Promise(resolve => {
    calls.push({ name: body.served_name, signal, answer: () => resolve({ ...launchPlan, image: "image-for-" + body.served_name, community_check: check }) });
  }));
  const submit = t.mock.method(api, "createCommunityDeployment", async () => ({ id: 23 }));
  const field = await screen.findByRole("textbox", { name: "服务名" }) as HTMLInputElement;
  await user.type(field, "qwen-");
  await waitFor(() => assert.equal(calls.at(-1)?.name, "qwen-"), { timeout: 3000 });
  const older = calls.at(-1)!;
  assert.equal(field.matches(":disabled"), false, "a field stays usable while its value is evaluated");
  await user.keyboard("prod");
  assert.equal(field.value, "qwen-prod");
  assert.equal(document.activeElement, field);
  assert.equal(older.signal?.aborted, true);

  await act(async () => older.answer());
  assert.equal(screen.queryByRole("button", { name: "确认启动部署" }), null);
  assert.equal(screen.queryByText("image-for-qwen-"), null);

  await waitFor(() => assert.equal(calls.at(-1)?.name, "qwen-prod"), { timeout: 3000 });
  await act(async () => calls.at(-1)!.answer());
  await user.click(await screen.findByRole("button", { name: "确认启动部署" }));
  await screen.findByText("/deployments?deployment=23");
  assert.equal((submit.mock.calls[0].arguments[0] as { served_name?: string }).served_name, "qwen-prod");
});

test("an invalid value cancels the evaluation it replaces", async t => {
  const user = configureLaunch(t);
  let answer = () => {};
  t.mock.method(api, "evaluate", () => new Promise(resolve => { answer = () => resolve(launchPlan); }));
  const length = await screen.findByDisplayValue("32768");
  await user.click(button("评估部署"));
  await user.clear(length);
  await act(async () => answer());
  assert.equal(screen.queryByRole("button", { name: "确认启动部署" }), null);
  await user.click(button("评估部署"));
  await screen.findByRole("alert");
  assert.equal(screen.queryByRole("button", { name: "确认启动部署" }), null);
});

test("imported copies distinguish occupied memory from the idle limit and never suggest another import", async t => {
  const user = configureLaunch(t);
  const current = { code: "no_fit", params: { required_gib: "14.4", available_gib: "3.2" } };
  const candidate = { ok: false, node_name: "mac-mini", node_uuid: "mini", reason: current };
  const blocked = { field: "", code: "DEPLOYMENT_BLOCKED" };
  const never = { field: "", code: "DEPLOYMENT_NEVER_FITS", params: {
    node: "mac-mini", reason: "no_fit", reason_params: { required_gib: "17.8", available_gib: "16.0" },
  } };
  const cases = [
    { errors: [blocked], candidates: [candidate], text: /mac-mini 每卡需 14\.4 GiB，当前可用 3\.2 GiB.*等待资源释放/ },
    { errors: [blocked], candidates: [{ ...candidate, reason: { code: "insufficient_empty_gpus",
      params: { gpus: 1, available: 0, required_gib: "20.1", tp: 1, pp: 1 } } }], text: /需要 1 张空闲 GPU.*当前只有 0 张.*20\.1 GiB/ },
    { errors: [never], candidates: [{ ...candidate, reason: { ...current, params: { ...current.params, required_gib: "17.8" } } }],
      text: /需 17\.8 GiB，空载上限为 16\.0 GiB.*当前每卡可用 3\.2 GiB.*换用需求更低的方案/ },
    { errors: [never], candidates: [{ ...candidate, node_name: "other" }], text: /空载上限为 16\.0 GiB/, absent: /3\.2/ },
    { errors: [blocked], candidates: [{ ...candidate, reason: { code: "no_fit", params: { available_gib: "bad" } } }],
      text: /暂时无法部署/, absent: /GiB/ },
    { errors: [{ ...never, params: { reason: "chip_mismatch" } }], candidates: [], text: /即使空载也无法部署/, absent: /GiB/ },
  ];
  let index = 0;
  t.mock.method(api, "evaluate", async () => ({ ok: false, errors: cases[index].errors, candidates: cases[index].candidates }));
  await screen.findByDisplayValue("32768");
  for (; index < cases.length; index++) {
    await user.click(button("评估部署"));
    const message = (await screen.findByRole("alert")).textContent ?? "";
    assert.match(message, cases[index].text);
    assert.doesNotMatch(message, /仅导入|no_fit|undefined|{{/);
    if (cases[index].absent) assert.doesNotMatch(message, cases[index].absent!);
    assert.equal(screen.queryByRole("button", { name: "确认启动部署" }), null);
  }
});

test("evaluation mismatches and failures cannot launch, a lost response retries the same request", async t => {
  const user = configureLaunch(t);
  const check = { ...launchPlan.community_check, risks: [] };
  let attempt = 0;
  t.mock.method(api, "evaluate", async () => {
    if (++attempt === 1) return { ...launchPlan, community_check: { ...check, release_id: "R19" } };
    if (attempt === 2) return { ok: false };
    return { ...launchPlan, community_check: check };
  });
  let submits = 0;
  const submit = t.mock.method(api, "createCommunityDeployment", async () => {
    if (++submits === 1) throw new Error("response lost");
    if (submits === 2) throw new APIError("PREVIEW_INVALID", undefined, "expired", 400);
    return { id: 104 };
  });
  await screen.findByDisplayValue("32768");
  await user.click(button("评估部署"));
  await screen.findByText(/副本或当前版本已变/);
  assert.equal(screen.queryByRole("button", { name: "确认启动部署" }), null);
  await user.click(button("评估部署"));
  await screen.findByText(/暂时无法部署/);
  await user.click(button("评估部署"));
  await user.click(button("确认启动部署"));
  await screen.findByText(/尚未收到创建结果/);
  await user.click(button("重试原请求"));
  assert.deepEqual(submit.mock.calls[0].arguments, submit.mock.calls[1].arguments);
  await screen.findByText("expired");
  assert.equal(screen.queryByRole("button", { name: "确认启动部署" }), null);
  await user.click(button("评估部署"));
  await user.click(button("确认启动部署"));
  await screen.findByText("/deployments?deployment=104");
  assert.notEqual(submit.mock.calls[0].arguments[3], submit.mock.calls[2].arguments[3]);
});

test("managed create keeps credentials in headers including an explicit empty acknowledgement", async t => {
  const headers: Headers[] = [];
  t.mock.method(globalThis, "fetch", async (path: string, init: RequestInit) => {
    assert.equal(path, "/api/v1/deployments");
    assert.equal(init.method, "POST");
    assert.equal(init.credentials, "include");
    assert.equal(init.body, JSON.stringify({ model_id: 7 }));
    headers.push(new Headers(init.headers));
    return Response.json({ id: 1 }, { status: 201 });
  });
  for (const risks of [[], ["z", "a"]]) await api.createCommunityDeployment({ model_id: 7 }, "ticket", risks, "same");
  for (const h of headers) {
    assert.equal(h.get("Idempotency-Key"), "same");
    assert.equal(h.get("X-Community-Check"), "ticket");
  }
  assert.deepEqual(headers.map(h => h.get("X-Accepted-Risks")), ["", "a,z"]);
});
