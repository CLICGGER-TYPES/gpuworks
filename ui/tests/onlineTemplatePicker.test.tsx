import assert from "node:assert/strict";
import { afterEach, test } from "node:test";
import React from "react";
import { I18nextProvider } from "react-i18next";
import { MemoryRouter } from "react-router-dom";
import { createI18n } from "./helpers/dom.ts";
import type { OnlineTemplates } from "../src/api.ts";

const { i18n } = await createI18n(["inferenceTemplates", "common"]);
const { cleanup, render, screen, fireEvent, waitFor } = await import("@testing-library/react");
const userEvent = (await import("@testing-library/user-event")).default;
const { api } = await import("../src/api.ts");
const { APIError } = await import("../src/apiError.ts");
const { default: OnlineTemplatePicker } = await import("../src/pages/inferenceTemplates/OnlineTemplatePicker.tsx");
const { default: TemplateExportButton } = await import("../src/pages/inferenceTemplates/TemplateExportButton.tsx");
const original = { ...api };
afterEach(() => { cleanup(); Object.assign(api, original); });

// Same model and hardware-specific specs as the official catalog's Qwen3 entry.
const modelID = "qwen/qwen3-0.6b";
const name = "bf16-vllm-nvidia-turing";
const spec = { id: 1, source: "upstream", name, engine: "vllm", image: "runner:vllm", quantization: "bf16",
  weight_sources: [], gpus: { vendor: "nvidia" } };
const model = { id: 7, source: "upstream", model_id: modelID, specs: [spec], can_export: true };

function publication(channel: string): OnlineTemplates {
  return { channel, can_import: true, version: channel + "-publication", package_digest: (channel === "release" ? "a" : "b").repeat(64),
    total: 2, items: [
      { model_id: modelID, spec_name: name, engine: "vllm" },
      { model_id: modelID, spec_name: "bf16-sglang-nvidia-general", engine: "sglang" },
    ] };
}
function show(onImported = () => {}, language = i18n) {
  api.templateChannels = async () => ({ channels: ["release", "nightly", "preview"], default_channel: "release" });
  render(<I18nextProvider i18n={language}><MemoryRouter>
    <OnlineTemplatePicker onClose={() => assert.fail("unexpected close")} onImported={onImported} />
  </MemoryRouter></I18nextProvider>);
}

test("switch channels, preview and import the pinned selection without leaving the list", async () => {
  const calls: unknown[][] = [];
  let imported = 0;
  api.onlineTemplates = async channel => publication(channel);
  api.onlineTemplateDetail = async (channel, selection) => { calls.push([channel, selection]); return model; };
  api.importOnlineTemplate = async (channel, selection, overwrite) => {
    calls.push([channel, selection, overwrite]);
    return { template_id: 7, spec_name: name, channel, version: channel + "-publication" };
  };
  show(() => { imported++; });
  const user = userEvent.setup();
  const search = await screen.findByRole("textbox", { name: "Search models, specs or engines" });
  fireEvent.change(search, { target: { value: "Qwen3 Turing" } });
  assert.equal(screen.getAllByRole("listitem").length, 1);
  await user.click(screen.getByRole("tab", { name: "Preview" }));
  await screen.findByText(/preview-publication/);
  await user.click(screen.getByRole("tab", { name: "Nightly" }));
  await screen.findByText(/nightly-publication/);
  await user.click(screen.getByRole("button", { name: "Details" }));
  await screen.findByText("runner:vllm");
  assert.equal(screen.queryAllByRole("button", { name: /Playground|Deploy$/ }).length, 0);
  await user.click(screen.getByRole("button", { name: "Import" }));
  await waitFor(() => { assert.equal(imported, 1); });
  await user.click(screen.getByRole("button", { name: "Back to List" }));
  assert.equal(screen.getAllByRole("listitem").length, 1);
  assert.equal((screen.getByRole("button", { name: "Imported" }) as HTMLButtonElement).disabled, true);
  const selection = { model_id: modelID, spec_name: name, package_digest: "b".repeat(64) };
  assert.deepEqual(calls, [["nightly", selection], ["nightly", selection, false]]);
});

test("a conflict requires explicit overwrite and is cleared when the channel changes", async () => {
  const calls: boolean[] = [];
  api.onlineTemplates = async channel => publication(channel);
  api.importOnlineTemplate = async (channel, _selection, overwrite) => {
    calls.push(overwrite);
    if (!overwrite) throw new APIError("ONLINE_TEMPLATE_CONFLICT", {}, "duplicate", 409);
    return { template_id: 7, spec_name: name, channel, version: "release-publication" };
  };
  show();
  const user = userEvent.setup();
  const importFirst = async () => {
    const [first] = await screen.findAllByRole("button", { name: "Import" });
    if (!first) throw new Error("Missing import button");
    await user.click(first);
  };
  await importFirst();
  await screen.findByRole("button", { name: "Replace and import" });
  await user.click(screen.getByRole("tab", { name: "Nightly" }));
  await screen.findByText(/nightly-publication/);
  assert.equal(screen.queryAllByRole("button", { name: "Replace and import" }).length, 0);
  await importFirst();
  await user.click(await screen.findByRole("button", { name: "Replace and import" }));
  await waitFor(() => { assert.deepEqual(calls, [false, false, true]); });
});

test("read-only callers can see details without an import action", async () => {
  api.onlineTemplates = async channel => ({ ...publication(channel), can_import: false });
  show();
  assert.equal((await screen.findAllByRole("button", { name: "Details" })).length, 2);
  assert.equal(screen.queryAllByRole("button", { name: "Import" }).length, 0);
});

test("export supports the entire model and an exact user spec with the same name as a built-in spec", async () => {
  const calls: unknown[][] = [];
  api.exportInferenceTemplate = async (id, selected) => { calls.push([id, selected?.source, selected?.name]); return "template.gpuworks-catalog.tar.gz"; };
  const userSpec = { ...spec, source: "user", id: 2 };
  render(<I18nextProvider i18n={i18n}>
    <TemplateExportButton model={model} />
    <TemplateExportButton model={model} spec={userSpec} />
  </I18nextProvider>);
  const user = userEvent.setup();
  await user.click(screen.getByRole("button", { name: "Export template" }));
  await user.click(await screen.findByRole("button", { name: "Download package" }));
  await user.click(await screen.findByRole("button", { name: "Export" }));
  assert.deepEqual(calls, [[modelID, undefined, undefined], [modelID, "user", name]]);
});

for (const copy of [
  {
    language: "en", summary: "Online templates are unavailable.",
    connection: "Check that the management node can reach the release source and try again.",
    offline: "To update the official catalog offline, ask an administrator to select Upload package under Settings → Version and updates.",
    diagnostics: "Show error details", reload: "Reload catalog", removed: "View template package download links",
  },
  {
    language: "zh", summary: "暂时无法获取在线模板。",
    connection: "请确认管理节点能访问发布源后重试。",
    offline: "如需离线更新官方目录，请管理员在「设置 → 版本与更新」选择「上传目录包」。",
    diagnostics: "查看错误详情", reload: "重新加载目录", removed: "查看模板包下载链接",
  },
] as const) {
  for (const code of ["UPDATE_SOURCES_UNAVAILABLE", "UPDATE_DOWNLOAD_FAILED"]) {
    test(`picker separates the fix and diagnostics from ${code} and retries in ${copy.language}`, async () => {
      const { i18n: language } = await createI18n(["inferenceTemplates", "common"], copy.language);
      const detail = "upstream request timed out";
      const requests: string[] = [];
      // Both source errors return 502 in TestOnlineTemplatesRejectInvalidPublicationsBeforeImport.
      api.onlineTemplates = async channel => {
        requests.push(channel);
        throw new APIError(code, { detail }, detail, 502);
      };
      show(undefined, language);
      const alert = await screen.findByRole("alert");
      assert.equal(alert.querySelector('[data-slot="alert-title"]')?.textContent, copy.summary);
      const fixes = Array.from(alert.querySelectorAll('[data-slot="alert-description"] li'), item => item.textContent);
      assert.deepEqual(fixes, [copy.connection, copy.offline]);
      assert.equal(screen.queryAllByRole("button", { name: copy.removed }).length, 0);
      const user = userEvent.setup();
      const summary = screen.getByText(copy.diagnostics);
      const diagnostics = summary.closest("details");
      assert.equal(diagnostics?.open, false);
      await user.click(summary);
      assert.equal(diagnostics?.open, true);
      assert.equal(diagnostics?.textContent?.includes(detail), true);
      await user.click(screen.getByRole("button", { name: copy.reload }));
      assert.deepEqual(requests, ["release", "release"]);
    });
  }
}

test("unavailable detail offers no import", async () => {
  api.onlineTemplates = async channel => publication(channel);
  api.onlineTemplateDetail = async () => ({ ...model, specs: [] });
  show();
  const [button] = await screen.findAllByRole("button", { name: "Details" });
  if (!button) throw new Error("Missing details");
  const user = userEvent.setup();
  await user.click(button);
  await screen.findByRole("alert");
  assert.equal(screen.queryAllByRole("button", { name: "Import" }).length, 0);
});

test("a failed import keeps the online list available for paging and a verified refresh", async () => {
  const versions: string[] = [];
  api.onlineTemplates = async channel => {
    versions.push(channel);
    const items = Array.from({ length: 7 }, (_, i) => ({ model_id: "org/model-" + i, spec_name: "spec-" + i, engine: "vllm" }));
    return { ...publication(channel), items, total: items.length };
  };
  api.importOnlineTemplate = async () => { throw new Error("Catalog was replaced"); };
  show();
  const user = userEvent.setup();
  await user.click(await screen.findByRole("button", { name: "Next page" }));
  assert.equal(screen.getAllByRole("listitem").length, 1);
  await user.click(screen.getByRole("button", { name: "Import" }));
  await screen.findByText("Catalog was replaced");
  assert.equal(screen.queryAllByText(/update the official catalog offline/i).length, 0);
  assert.equal(screen.queryAllByRole("button", { name: "View template package download links" }).length, 0);
  await user.click(screen.getByRole("button", { name: "Reload catalog" }));
  await waitFor(() => assert.equal(screen.queryAllByRole("listitem").length, 6));
  assert.equal(screen.queryAllByText("Catalog was replaced").length, 0);
  assert.deepEqual(versions, ["release", "release"]);
});

test("an earlier channel cannot replace a later catalog after the switch", async () => {
  let release: (value: OnlineTemplates) => void;
  let firstSignal: AbortSignal | undefined;
  const pending = new Promise<OnlineTemplates>(resolve => { release = resolve; });
  api.onlineTemplates = async (channel, signal) => {
    if (channel !== "release") return publication(channel);
    firstSignal = signal;
    return pending;
  };
  show();
  await userEvent.setup().click(await screen.findByRole("tab", { name: "Nightly" }));
  await screen.findByText(/nightly-publication/);
  assert.equal(firstSignal?.aborted, true);
  const { act } = await import("@testing-library/react");
  await act(async () => { release(publication("release")); });
  assert.equal(screen.queryAllByText(/release-publication/).length, 0);
  assert.equal(screen.queryAllByText(/nightly-publication/).length, 1);
});

test("a filtered export reads the full model and keeps the selection when download fails", async context => {
  const { message } = await import("../src/ui-kit/feedback");
  const errors: string[] = [];
  context.mock.method(message, "error", (text: string) => { errors.push(text); });
  let calls = 0;
  api.inferenceTemplate = async () => {
    if (++calls === 1) throw new Error("Model unavailable");
    return { ...model, specs: [spec, { ...spec, id: 2, name: "another" }] } as never;
  };
  api.exportInferenceTemplate = async () => { throw new Error("Download failed"); };
  render(<I18nextProvider i18n={i18n}><TemplateExportButton model={model} compact /></I18nextProvider>);
  const user = userEvent.setup();
  await user.click(screen.getByRole("button", { name: "Export" }));
  await waitFor(() => assert.deepEqual(errors, ["Model unavailable"]));
  await user.click(screen.getByRole("button", { name: "Export" }));
  await user.click(await screen.findByRole("button", { name: "Download package" }));
  await waitFor(() => assert.deepEqual(errors, ["Model unavailable", "Download failed"]));
  assert.equal(screen.queryAllByRole("dialog").length, 1);
  assert.equal(screen.getByRole("dialog").textContent?.includes("All specs (2)"), true);
});
