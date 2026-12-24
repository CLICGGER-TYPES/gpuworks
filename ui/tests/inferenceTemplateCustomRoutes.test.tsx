import assert from "node:assert/strict";
import fs from "node:fs";
import { after, afterEach, test } from "node:test";
import { JSDOM } from "jsdom";
import React from "react";
import { createInstance } from "i18next";
import { I18nextProvider, initReactI18next } from "react-i18next";

const dom = new JSDOM("<!doctype html><html><body></body></html>", { url: "http://localhost/" });
for (const name of ["window", "document", "navigator", "HTMLElement", "SVGElement", "Element", "Node", "HTMLBodyElement", "HTMLHtmlElement", "HTMLInputElement", "HTMLTextAreaElement", "MutationObserver", "ShadowRoot", "localStorage"] as const) {
  Object.defineProperty(globalThis, name, { value: dom.window[name], configurable: true });
}
Object.defineProperty(globalThis, "getComputedStyle", { value: (element: Element) => dom.window.getComputedStyle(element), configurable: true });
Object.defineProperty(dom.window, "matchMedia", { configurable: true, value: () => ({ matches: false, addListener() {}, removeListener() {}, addEventListener() {}, removeEventListener() {} }) });
Object.defineProperty(globalThis, "ResizeObserver", { configurable: true, value: class { observe() {} unobserve() {} disconnect() {} } });

const { cleanup, render, screen, within, fireEvent } = await import("@testing-library/react");
const { MemoryRouter, Route, Routes } = await import("react-router-dom");
const { api } = await import("../src/api.ts");
const { default: InferenceTemplatesPage } = await import("../src/pages/InferenceTemplatesPage.tsx");
const { default: Detail } = await import("../src/pages/InferenceTemplateDetailPage.tsx");
const { default: DeployNoOperationsNotice } = await import("../src/pages/deploy/DeployNoOperationsNotice.tsx");

const original = {
  inferenceTemplates: api.inferenceTemplates,
  inferenceTemplate: api.inferenceTemplate,
  detectedInferenceTemplateChips: api.detectedInferenceTemplateChips,
  inferenceTemplateChips: api.inferenceTemplateChips,
  nodeFacets: api.nodeFacets,
  evaluate: api.evaluate,
};

afterEach(() => {
  cleanup();
  Object.assign(api, original);
  dom.window.localStorage.clear();
});
after(() => dom.window.close());

async function makeI18n(locale: "zh" | "en") {
  const i18n = createInstance();
  const inferenceTemplates = JSON.parse(fs.readFileSync(new URL(`../src/i18n/locales/${locale}/inferenceTemplates.json`, import.meta.url), "utf8"));
  const common = JSON.parse(fs.readFileSync(new URL(`../src/i18n/locales/${locale}/common.json`, import.meta.url), "utf8"));
  const deploy = JSON.parse(fs.readFileSync(new URL(`../src/i18n/locales/${locale}/deploy.json`, import.meta.url), "utf8"));
  await i18n.use(initReactI18next).init({
    lng: locale,
    resources: { [locale]: { inferenceTemplates, common, deploy } },
    interpolation: { escapeValue: false },
  });
  return { i18n, inferenceTemplates, common, deploy };
}

const yoloxModel = {
  id: 505,
  model_id: "megvii/yolox-s",
  source: "upstream",
  display_title: "YOLOX-S",
  input_modalities: ["image"],
  specs: [
    {
      id: 1001,
      source: "upstream",
      name: "fp32-callable-nvidia-ampere",
      display_name_zh_cn: "NVIDIA Ampere 及以上 · FP32",
      display_name_en: "NVIDIA Ampere+ · FP32",
      engine: "callable",
      image: "gpuworks/gpuworks-runner:cuda13.0-vllm0.34.0-r1",
      quantization: "fp32",
      weight_sources: [{ provider: "modelscope", repo_id: "iic/cv_cspnet_image-object-detection_yolox" }],
      gpus: { vendor: "nvidia", cc: ">=8.0" },
      api: {
        health_endpoint: "/health",
        operations: [],
        routes: [
          {
            name: "detect",
            path: "/detect",
            methods: ["POST"],
            example: {
              request: { method: "POST", endpoint: "/serve/%3Cserved-model%3E/detect" },
              curl: 'curl -X POST "$GPUWORKS_URL/serve/%3Cserved-model%3E/detect"',
              python: 'response = requests.request("POST", base_url + "/serve/%3Cserved-model%3E/detect")',
            },
          },
          {
            name: "detect_v1",
            path: "/v1/detect",
            upstream: "/detect",
            methods: ["POST"],
            example: {
              request: { method: "POST", endpoint: "/serve/%3Cserved-model%3E/v1/detect" },
              curl: 'curl -X POST "$GPUWORKS_URL/serve/%3Cserved-model%3E/v1/detect"',
              python: 'response = requests.request("POST", base_url + "/serve/%3Cserved-model%3E/v1/detect")',
            },
          },
          {
            name: "classes",
            path: "/classes",
            methods: ["GET"],
            example: {
              request: { method: "GET", endpoint: "/serve/%3Cserved-model%3E/classes" },
              curl: 'curl "$GPUWORKS_URL/serve/%3Cserved-model%3E/classes"',
              python: 'response = requests.request("GET", base_url + "/serve/%3Cserved-model%3E/classes")',
            },
          },
        ],
      },
    },
  ],
};

const chatModel = {
  id: 1,
  model_id: "qwen/qwen3-8b",
  source: "upstream",
  display_title: "Qwen3-8B",
  input_modalities: ["text"],
  specs: [
    {
      id: 2,
      source: "upstream",
      name: "bf16-vllm-nvidia",
      engine: "vllm",
      image: "gpuworks/gpuworks-runner:cuda13.0-vllm0.34.0-r1",
      quantization: "bf16",
      weight_sources: [{ provider: "huggingface", repo_id: "Qwen/Qwen3-8B" }],
      gpus: { vendor: "nvidia", cc: ">=8.0" },
      api: {
        health_endpoint: "/health",
        operations: [{ type: "openai.chat", endpoint: "/v1/chat/completions", mode: "stream", request_encodings: ["json"], renderer: "chat", response: "sse" }],
      },
    },
  ],
};

for (const locale of ["zh", "en"] as const) {
  test(`InferenceTemplatesPage filters route-only templates under Other (${locale})`, async () => {
    const { i18n, inferenceTemplates } = await makeI18n(locale);
    api.inferenceTemplates = (async () => ({ items: [chatModel, yoloxModel], total: 2, page: 1, page_size: 200 })) as never;
    api.detectedInferenceTemplateChips = (async () => ({ items: [], total: 0 })) as never;
    api.inferenceTemplateChips = (async () => ({ items: [], total: 0 })) as never;

    render(
      <I18nextProvider i18n={i18n}>
        <MemoryRouter initialEntries={["/inference-templates"]}>
          <Routes>
            <Route path="/inference-templates" element={<InferenceTemplatesPage />} />
          </Routes>
        </MemoryRouter>
      </I18nextProvider>,
    );

    const otherLabel = inferenceTemplates.filters.other;
    const otherButton = await screen.findByRole("button", { name: new RegExp(`^${otherLabel}\\s*1$`) });
    fireEvent.click(otherButton);

    assert.ok(await screen.findByText("YOLOX-S"));
    assert.equal(screen.queryByText("Qwen3-8B"), null);

    // Click again to clear filter and restore Qwen organization alongside Megvii.
    fireEvent.click(otherButton);
    const qwenOrg = await screen.findByRole("button", { name: /Qwen/ });
    fireEvent.click(qwenOrg);
    assert.ok(await screen.findByText("Qwen3-8B"));
  });

  test(`InferenceTemplateDetailPage shows Other badge and custom routes in Usage tab (${locale})`, async () => {
    const { i18n, inferenceTemplates } = await makeI18n(locale);
    api.inferenceTemplate = (async () => yoloxModel) as never;
    api.detectedInferenceTemplateChips = (async () => ({ items: [], total: 0 })) as never;
    api.nodeFacets = (async () => ({ total: 0, labels: [], system_labels: [], gpus: [] })) as never;
    api.evaluate = (async () => ({ ok: true, command: ["python3", "/opt/gpuworks/runtime/yolo_serve.py"], argv: [], image: yoloxModel.specs[0].image })) as never;

    render(
      <I18nextProvider i18n={i18n}>
        <MemoryRouter initialEntries={["/inference-templates/megvii/yolox-s"]}>
          <Routes>
            <Route path="/inference-templates/*" element={<Detail />} />
          </Routes>
        </MemoryRouter>
      </I18nextProvider>,
    );

    await screen.findByRole("heading", { name: "YOLOX-S" });
    const opsRow = screen.getByText(inferenceTemplates.detail.operations, { exact: true }).closest('[role="listitem"]')!;
    assert.ok(within(opsRow).getByText(inferenceTemplates.filters.other, { exact: true }));

    fireEvent.click(screen.getByRole("button", { name: locale === "zh" ? /详\s*情/ : inferenceTemplates.flat.details }));
    const usageTab = await screen.findByRole("tab", { name: inferenceTemplates.detail.usage });
    fireEvent.click(usageTab);

    assert.ok(await screen.findByText("/detect"));
    assert.ok(screen.getByText("/v1/detect"));
    assert.ok(screen.getByText("→ /detect"));
    assert.ok(screen.getByText("/classes"));
    assert.ok(screen.getByText(/\/serve\/%3Cserved-model%3E\/detect/));
    assert.equal(screen.getAllByText(inferenceTemplates.usageGuide.routeBodyNote).length, 2);
    assert.equal(screen.queryByText(inferenceTemplates.detail.noOperations), null);
  });
}

test("InferenceTemplatesPage restores ?operation=other from URL and intersects with engine filter", async () => {
  const { i18n, inferenceTemplates } = await makeI18n("en");
  api.inferenceTemplates = (async () => ({ items: [chatModel, yoloxModel], total: 2, page: 1, page_size: 200 })) as never;
  api.detectedInferenceTemplateChips = (async () => ({ items: [], total: 0 })) as never;
  api.inferenceTemplateChips = (async () => ({ items: [], total: 0 })) as never;

  render(
    <I18nextProvider i18n={i18n}>
      <MemoryRouter initialEntries={["/inference-templates?operation=other"]}>
        <Routes>
          <Route path="/inference-templates" element={<InferenceTemplatesPage />} />
        </Routes>
      </MemoryRouter>
    </I18nextProvider>,
  );

  assert.ok(await screen.findByText("YOLOX-S"));
  assert.equal(screen.queryByText("Qwen3-8B"), null);

  // Intersecting with vLLM leaves 0 route-only models; clearing filters restores Qwen.
  fireEvent.click(screen.getByRole("button", { name: "vLLM" }));
  assert.ok(await screen.findByRole("button", { name: /^Other\s*0$/ }));
  fireEvent.click(screen.getByRole("button", { name: inferenceTemplates.filters.clear }));
  assert.ok(await screen.findByRole("button", { name: /Qwen/ }));
});

test("DeployNoOperationsNotice stays hidden when template spec declares custom routes", async () => {
  const { i18n, deploy } = await makeI18n("en");
  const modelWithoutOps = { id: 983, name: "megvii/yolox-s", operations: [] } as never;

  const { rerender } = render(
    <I18nextProvider i18n={i18n}>
      <DeployNoOperationsNotice model={modelWithoutOps} templateOperations={[]} templateRoutes={[{ name: "detect", path: "/detect" }]} />
    </I18nextProvider>,
  );
  assert.equal(screen.queryByText(deploy.noOperations.title), null);

  rerender(
    <I18nextProvider i18n={i18n}>
      <DeployNoOperationsNotice model={modelWithoutOps} templateOperations={[]} templateRoutes={[]} />
    </I18nextProvider>,
  );
  assert.ok(screen.getByText(deploy.noOperations.title));
});
