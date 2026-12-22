import assert from "node:assert/strict";
import { afterEach, test } from "node:test";
import { createI18n } from "./helpers/dom.ts";
import React from "react";
import { I18nextProvider } from "react-i18next";
import { installFleet } from "./helpers/fakeFleet.ts";
import { list } from "./helpers/listPage.ts";
const { cleanup, render, screen, fireEvent } = await import("@testing-library/react");
const { message } = await import("antd");
const { APIError } = await import("../src/apiError.ts");
const { directoryRejected, forceableRefusal, localRegistrationErrorText, storageImportErrorText } = await import("../src/pages/models/localRegistrationError.ts");
const { RegisterModal } = await import("../src/pages/models/RegisterModelModal.tsx");
const { api } = await import("../src/api.ts");
const original = { nodes: api.nodes, nodesPage: api.nodesPage, storages: api.storages, imageVersions: api.imageVersions, previewLocalModel: api.previewLocalModel, registerLocalModel: api.registerLocalModel };
afterEach(() => { cleanup(); Object.assign(api, original); });

// The server's refusal of a node directory: the code, and every finding by
// check id (internal/server/api/model_dir_admission.go).
const findings = [
  { check: "unverified_component", status: "fail", path: "模型/text_encoder", detail: "no local validation contract is available for component class transformers.Qwen3VLForConditionalGeneration" },
  { check: "declared_file_missing", status: "fail", path: "模型/model-00002-of-00002.safetensors" },
  { check: "new_agent_check", status: "fail", path: "模型/config.json", detail: "detail from the newer agent" },
];
const refusal = () => new APIError("MODEL_DIRECTORY_REJECTED", { findings, forceable: true }, "the directory cannot be registered as a model:\n...", 400);

test("both refusal shapes offer force only for an explicitly forceable directory rejection", () => {
  for (const [code, forceable, rejected, canForce] of [
    ["MODEL_DIRECTORY_REJECTED", true, true, true],
    ["MODEL_DIRECTORY_REJECTED", false, true, false],
    ["MODEL_DIRECTORY_REJECTED", undefined, true, false],
    ["AGENT_UPGRADE_REQUIRED", true, false, false],
  ] as const) {
    const params = forceable === undefined ? {} : { forceable };
    for (const failure of [new APIError(code, params, "failure", 400), { code, params, message: "failure" }]) {
      assert.equal(directoryRejected(failure), rejected);
      assert.equal(forceableRefusal(failure), canForce);
    }
  }
});

for (const lng of ["zh", "en"] as const) {
  test(`${lng} uses node detail only for an unknown check and keeps the finding paths`, async () => {
    const { i18n, locale } = await createI18n(["models", "storage"], lng);
    const t = i18n.getFixedT(lng, "models");
    const rendered = localRegistrationErrorText(t, refusal());
    const lines = rendered.split("\n");
    assert.equal(lines[0], locale.common.apiError.MODEL_DIRECTORY_REJECTED);
    assert.equal(lines[1], `- 模型/text_encoder: ${locale.storage.scan.metadataIssue.unverified_component} [${locale.models.register.findingBlocking}]`);
    assert.equal(lines[2], `- 模型/model-00002-of-00002.safetensors: ${locale.models.register.finding.declared_file_missing} [${locale.models.register.findingBlocking}]`);
    assert.equal(lines[3], `- 模型/config.json: new_agent_check (${findings[2].detail}) [${locale.models.register.findingBlocking}]`);
    const detail = { code: "MODEL_DIRECTORY_REJECTED", params: { findings }, message: "fallback" };
    assert.equal(storageImportErrorText(t, detail, "fallback"), rendered, "a storage import's refusal reads the same");
  });

  test(`${lng} shows refused previews and registrations in the dialog without an error toast`, async (testContext) => {
    const { i18n, locale } = await createI18n(["models", "storage"], lng);
    const text = locale.models;
    installFleet(api as never, [{ uuid: "n1", hostname: "diagnostic-node", gpu_count: 0, state: "online" }] as never);
    api.storages = (async () => list([])) as never;
    api.imageVersions = (async () => list([])) as never;
    api.previewLocalModel = (async (_node: string, path: string) => {
      if (path === "/models/broken") throw refusal();
      return { node_uuid: "n1", path, source_id: "local/fixed", name: "fixed", weight_bytes: 1024 };
    }) as never;
    api.registerLocalModel = (async () => { throw refusal(); }) as never;
    const errorToast = testContext.mock.method(message, "error", () => {});
    render(<I18nextProvider i18n={i18n}><RegisterModal open onClose={() => {}} onDone={() => {}} /></I18nextProvider>);
    fireEvent.mouseDown(screen.getByRole("combobox", { name: text.column.source }));
    fireEvent.click(await screen.findByText(text.register.localPath));
    fireEvent.mouseDown(await screen.findByRole("combobox", { name: text.detail.node }));
    fireEvent.click(await screen.findByText("diagnostic-node"));
    const path = screen.getByPlaceholderText("/models/Qwen/Qwen3-8B");
    fireEvent.change(path, { target: { value: "/models/broken" } });
    fireEvent.click(screen.getByRole("button", { name: text.register.parsePreview }));
    await screen.findByText(text.register.inspectionWarning);
    assert.equal(errorToast.mock.callCount(), 0);
    assert.ok(screen.queryByRole("button", { name: text.register.confirm }) === null, "a refused preview offers no confirmation");
    fireEvent.change(path, { target: { value: "/models/fixed" } });
    assert.ok(screen.queryByText(text.register.inspectionWarning) === null, "new path clears the refusal");
    fireEvent.click(screen.getByRole("button", { name: text.register.parsePreview }));
    fireEvent.click(await screen.findByRole("button", { name: text.register.confirm }));
    await screen.findByText(text.register.inspectionWarning);
    assert.equal(errorToast.mock.callCount(), 0);
  });
}

test("errors that are not the directory check's keep their own text", async () => {
  const { i18n } = await createI18n(["models"], "zh");
  const t = i18n.getFixedT("zh", "models");
  assert.equal(localRegistrationErrorText(t, new Error("node offline")), "node offline");
  assert.equal(localRegistrationErrorText(t, new APIError("SOME_OTHER_ERROR", {}, "other failure", 400)), "other failure");
  assert.equal(storageImportErrorText(t, undefined, "invalid relative path"), "invalid relative path");
});

test("local preview gives the shared-storage guidance in Chinese", async () => {
  const { i18n } = await createI18n(["models", "common"], "zh");
  const error = new APIError("MODEL_FILE_SHARED_MOUNT", undefined, "use the shared storage to manage this directory", 400);
  assert.equal(localRegistrationErrorText(i18n.getFixedT("zh", "models"), error), "该目录涉及共享存储，请从共享存储管理。");
});
