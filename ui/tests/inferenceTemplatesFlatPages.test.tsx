import assert from "node:assert/strict";
import fs from "node:fs";
import { afterEach, beforeEach, test } from "node:test";
import { JSDOM } from "jsdom";
import React from "react";
import { createInstance } from "i18next";
import { I18nextProvider, initReactI18next } from "react-i18next";
import { list } from "./helpers/listPage.ts";

const dom = new JSDOM("<!doctype html><html><body></body></html>", { url: "http://localhost/" });
for (const name of ["window", "document", "navigator", "HTMLElement", "SVGElement", "Element", "Node", "HTMLBodyElement", "HTMLHtmlElement", "HTMLInputElement", "HTMLTextAreaElement", "MutationObserver", "ShadowRoot", "File", "Blob"] as const) {
  Object.defineProperty(globalThis, name, { value: dom.window[name], configurable: true });
}
Object.defineProperty(globalThis, "localStorage", { value: dom.window.localStorage, configurable: true });
Object.defineProperty(globalThis, "getComputedStyle", { value: (element: Element) => dom.window.getComputedStyle(element), configurable: true });
Object.defineProperty(dom.window, "matchMedia", { configurable: true, value: () => ({ matches: false, addListener() {}, removeListener() {}, addEventListener() {}, removeEventListener() {}, dispatchEvent: () => false }) });
class ResizeObserverStub { observe() {} unobserve() {} disconnect() {} }
Object.defineProperty(globalThis, "ResizeObserver", { value: ResizeObserverStub, configurable: true });
Object.defineProperties(dom.window.HTMLElement.prototype, {
  attachEvent: { configurable: true, value() {} },
  detachEvent: { configurable: true, value() {} },
});

const i18n = createInstance();
await i18n.use(initReactI18next).init({
  lng: "en",
  fallbackLng: "en",
  resources: { en: {
    inferenceTemplates: JSON.parse(fs.readFileSync(new URL("../src/i18n/locales/en/inferenceTemplates.json", import.meta.url), "utf8")),
    common: JSON.parse(fs.readFileSync(new URL("../src/i18n/locales/en/common.json", import.meta.url), "utf8")),
  } },
  defaultNS: "inferenceTemplates",
  interpolation: { escapeValue: false },
});

const { MemoryRouter, Route, Routes, useLocation } = await import("react-router-dom");
const { act, cleanup, render, screen, waitFor, within, fireEvent } = await import("@testing-library/react");
const userEvent = (await import("@testing-library/user-event")).default;
const { api } = await import("../src/api.ts");
const { SessionUserContext } = await import("../src/components/sessionUser.ts");
const { APIError } = await import("../src/apiError.ts");
const { default: InferenceTemplatesPage, loadAllInferenceTemplates } = await import("../src/pages/InferenceTemplatesPage.tsx");
const { listQueryString } = await import("../src/api.ts");
const { default: InferenceTemplateDetailPage } = await import("../src/pages/InferenceTemplateDetailPage.tsx");
const { default: TemplateWarnings } = await import("../src/components/TemplateWarnings.tsx");

const original = {
  inferenceTemplates: api.inferenceTemplates,
  inferenceTemplate: api.inferenceTemplate,
  inferenceTemplateYAML: api.inferenceTemplateYAML,
  inferenceTemplateChips: api.inferenceTemplateChips,
  detectedInferenceTemplateChips: api.detectedInferenceTemplateChips,
  importInferenceTemplates: api.importInferenceTemplates,
  templateChannels: api.templateChannels,
  onlineTemplates: api.onlineTemplates,
  cloneInferenceTemplate: api.cloneInferenceTemplate,
  deleteInferenceTemplate: api.deleteInferenceTemplate,
  deleteInferenceTemplateSpec: api.deleteInferenceTemplateSpec,
  nodes: api.nodes,
  nodesPage: api.nodesPage,
  nodeFacets: api.nodeFacets,
  evaluate: api.evaluate,
};

const h100Spec = {
  id: 1, source: "upstream", name: "h100-fp8", display_name_zh_cn: "H100 · FP8", display_name_en: "H100 · FP8 spec", scenario: "balanced", engine: "vllm", image: "vllm/image:latest", quantization: "fp8",
  weight_sources: [{ provider: "huggingface", repo_id: "deepseek-ai/model" }], gpus: { vendor: "nvidia", cc: "9.0", name: "H100" }, args: ["--kv-cache-dtype", "fp8"],
  api: { operations: [{ type: "openai.chat", endpoint: "/v1/chat/completions", mode: "sync", request_encodings: ["json"], renderer: "chat", response: "json" }] },
};
const ascendSpec = {
  id: 2, source: "upstream", name: "ascend-w8a8", display_name_zh_cn: "910B (A2) · INT8 W8A8", display_name_en: "910B (A2) · INT8 W8A8 spec", scenario: "throughput", engine: "sglang", image: "ascend/image@sha256:abc", quantization: "w8a8",
  weight_sources: [{ provider: "modelscope", repo_id: "deepseek-ai/model" }], gpus: { vendor: "ascend", name: "910B4" }, pre_start_argv: ["apply-patches"],
};
const upstreamModel = { id: 7, model_id: "deepseek-ai/model", display_title: "DeepSeek Model", source: "upstream", specs: [h100Spec, ascendSpec] };

// What the server's editor-YAML endpoint answers: the flat catalog document
// written from the Go catalog types, including facts the UI has no field for
// (runtime_weight_bytes, pd_mode, kv_bytes_per_token) that a browser-side
// serializer once dropped on save.
function serverYAML(modelID: string) {
  return `models:
  - model_id: ${modelID}
    source: user
    display_title: Served Title
    kv_bytes_per_token:
      vllm: 49152
    specs:
      - name: h100-fp8
        engine: vllm
        image: vllm/image:latest
        weights:
          quantization: fp8
          sources:
            - huggingface: deepseek-ai/model
        runtime_weight_bytes: 12884901888
        gpus:
          vendor: nvidia
        pd_mode: vllm-nixl-ucx
`;
}

function renderList(view = "builtin", online = false, role = "admin") {
  return render(<I18nextProvider i18n={i18n}>
    <SessionUserContext.Provider value={{ id: 1, username: "test", role, template_market_online: online }}>
      <MemoryRouter initialEntries={["/inference-templates" + (view ? "?view=" + view : "")]}>
        <InferenceTemplatesPage />
      </MemoryRouter>
    </SessionUserContext.Provider>
  </I18nextProvider>);
}

function renderDetail(path = "/inference-templates/deepseek-ai/model") {
  return render(<I18nextProvider i18n={i18n}><MemoryRouter initialEntries={[path]}><Routes><Route path="/inference-templates" element={<RouteLocation />} /><Route path="/inference-templates/*" element={<InferenceTemplateDetailPage />} /><Route path="/deploy" element={<div>deploy page</div>} /><Route path="/playground/*" element={<RouteLocation />} /></Routes></MemoryRouter></I18nextProvider>);
}

function RouteLocation() {
  const location = useLocation();
  return <div>{location.pathname}{location.search}</div>;
}

function renderCatalogFlow(initialEntry = "/inference-templates?view=builtin") {
  return render(<I18nextProvider i18n={i18n}><MemoryRouter initialEntries={[initialEntry]}><Routes><Route path="/inference-templates" element={<InferenceTemplatesPage />} /><Route path="/inference-templates/*" element={<InferenceTemplateDetailPage />} /></Routes></MemoryRouter></I18nextProvider>);
}

// Tests that open the editor get the server-written document of the model they show.
const { FeedbackHost } = await import("../src/ui-kit/feedback/index.tsx");

beforeEach(t => {
  t.mock.method(api, "relatedInferenceTemplates", async (id: string) => ({ model_key: id, items: [] }));
  t.mock.method(api.community, "copies", async () => list([]));
  t.mock.method(api, "deployments", async () => list([]));
  render(<I18nextProvider i18n={i18n}><FeedbackHost /></I18nextProvider>);
  api.inferenceTemplateYAML = (async (modelID: string) => serverYAML(modelID)) as never;
});

afterEach(() => {
  cleanup();
  localStorage.clear();
  Object.assign(api, original);
});

test("flat catalog exposes loading, success, keyboard navigation, and chip filtering", async () => {
  let resolvePage!: (value: never) => void;
  api.inferenceTemplates = (() => new Promise((resolve) => { resolvePage = resolve as never; })) as never;
  api.detectedInferenceTemplateChips = (async () => list([{ vendor: "nvidia", name: "NVIDIA H100", display_name: "H100", cc: "9.0" }])) as never;
  api.inferenceTemplateChips = (async () => list([{ vendor: "nvidia", name: "NVIDIA H100", display_name: "H100", cc: 9, category: "Data Center", architecture: "Hopper" }])) as never;
  const { container } = renderList();
  assert.ok(screen.getByRole("status"));
  const importButton = screen.getByRole("button", { name: "Import Templates" });
  assert.equal(screen.queryAllByRole("button", { name: "View template package download links" }).length, 0);
  assert.ok(importButton.classList.contains("text-fg-on-primary-action"));
  assert.equal(Boolean(importButton.querySelector('[data-slot="button-leading-icon"]')), true);
  assert.ok(screen.getByRole("button", { name: "Manage watched chips" }).classList.contains("text-fg-default"));
  resolvePage({ items: [upstreamModel], page: 1, page_size: 200, total: 1 } as never);
  assert.equal((await screen.findByText("DeepSeek Model")).textContent, "DeepSeek Model");
  const open = screen.getByRole("link", { name: "DeepSeek Model" });
  open.focus();
  await userEvent.setup().keyboard("{Enter}");
  assert.equal(dom.window.location.pathname, "/", "MemoryRouter navigation remains isolated from the browser URL");
});

test("catalog starts unfiltered, keeps organization logos and cross-organization weight artifacts, then filters on an explicit chip click", async () => {
  const qwen = {
    id: 8, model_id: "qwen/qwen-model", display_title: "Qwen Model", source: "upstream",
    specs: [{ ...ascendSpec, id: 3, weight_sources: [{ provider: "huggingface", repo_id: "quant-factory/Qwen-GPTQ" }], quantization: "gptq" }],
  };
  localStorage.setItem("gpuworks.inferenceTemplates.selectedChip", "nvidia\u0000NVIDIA H100\u00009.0");
  api.inferenceTemplates = (async (query) => query.extra?.gpu
    ? { items: [{ ...upstreamModel, specs: [h100Spec] }], page: 1, page_size: 200, total: 1 }
    : { items: [upstreamModel, qwen], page: 1, page_size: 200, total: 2 }) as never;
  api.detectedInferenceTemplateChips = (async () => list([{ vendor: "nvidia", name: "NVIDIA H100", display_name: "H100", cc: "9.0" }])) as never;
  api.inferenceTemplateChips = (async () => list([])) as never;
  const { container } = renderList();

  assert.equal((await screen.findByText("DeepSeek Model")).textContent, "DeepSeek Model");
  assert.equal(screen.queryByText(/Selected chip:/) === null, true, "a previous-session chip must not filter the initial catalog");
  const qwenOrganization = screen.getByRole("button", { name: /Qwen/ });
  await userEvent.setup().click(qwenOrganization);
  assert.equal((await screen.findByText("Qwen Model")).textContent, "Qwen Model");
  assert.equal(screen.getByText("GPTQ · quant-factory/Qwen-GPTQ").textContent, "GPTQ · quant-factory/Qwen-GPTQ");
  assert.ok(container.querySelector('img[src="/model-org-icons/qwen.webp"]'), "the reviewed organization logo is rendered");
  const organizationLogos = container.querySelectorAll<HTMLElement>("img.template-organization-logo");
  assert.ok(organizationLogos.length > 0);
  for (const logo of organizationLogos) {
    assert.equal(logo.style.background, "", "a published logo draws without a tinted disc behind it");
    assert.ok(logo.classList.contains("template-organization-logo"));
  }

  await userEvent.setup().click(screen.getByRole("button", { name: "H100" }));
  await waitFor(() => assert.equal(screen.queryByRole("button", { name: /Qwen/ }) === null, true));
  assert.equal((await screen.findByText("DeepSeek Model")).textContent, "DeepSeek Model");
});

test("catalog filters are labelled, start expanded, and retain chip and task choices when collapsed", async () => {
  api.inferenceTemplates = (async () => list([upstreamModel])) as never;
  api.detectedInferenceTemplateChips = (async () => list([{ vendor: "nvidia", name: "NVIDIA H100", display_name: "H100", cc: "9.0" }])) as never;
  api.inferenceTemplateChips = (async () => list([])) as never;
  renderList();
  await screen.findByText("DeepSeek Model");
  const user = userEvent.setup();
  assert.ok(screen.getByText("Chip models"));
  assert.ok(screen.getByText("Model type"));
  assert.equal(screen.getByRole("button", { name: "Filters", exact: true }).getAttribute("aria-expanded"), "true");
  await user.click(screen.getByRole("button", { name: "H100", exact: true }));
  await user.click(within(screen.getByRole("group", { name: "Filter by task type" })).getByRole("button", { name: /^Chat/ }));
  assert.equal(screen.getByRole("button", { name: /Filters.*H100.*Chat/ }).getAttribute("aria-expanded"), "true");
  await user.click(screen.getByRole("button", { name: /Filters.*H100.*Chat/ }));
  const collapsed = screen.getByRole("button", { name: /Filters.*H100.*Chat/ });
  assert.equal(collapsed.getAttribute("aria-expanded"), "false");
  await user.click(collapsed);
  assert.equal(screen.getByRole("button", { name: "H100", exact: true }).getAttribute("aria-pressed"), "true");
  assert.equal(within(screen.getByRole("group", { name: "Filter by task type" })).getByRole("button", { name: /^Chat/ }).getAttribute("aria-pressed"), "true");
  assert.ok(screen.getByRole("link", { name: "DeepSeek Model" }));
});

test("the filter header summarizes choices when open or closed and clears only the panel without toggling it", async () => {
  api.inferenceTemplates = (async () => list([upstreamModel])) as never;
  api.detectedInferenceTemplateChips = (async () => list([{ vendor: "nvidia", name: "NVIDIA H100", display_name: "H100", cc: "9.0" }])) as never;
  api.inferenceTemplateChips = (async () => list([])) as never;
  renderList();
  await screen.findByText("DeepSeek Model");
  const user = userEvent.setup();
  const clear = screen.getByRole("button", { name: "Clear filters", exact: true });
  assert.equal(clear.hasAttribute("disabled"), true);
  await user.type(screen.getByPlaceholderText("Search models or weight repositories"), "DeepSeek");
  await user.click(screen.getByRole("button", { name: "H100", exact: true }));
  await user.click(within(screen.getByRole("group", { name: "Filter by task type" })).getByRole("button", { name: /^Chat/ }));
  await user.click(within(screen.getByRole("group", { name: "Engine" })).getByRole("button", { name: "vLLM", exact: true }));
  const toggle = screen.getByRole("button", { name: /Filters.*H100.*Chat.*vLLM/ });
  assert.equal(toggle.getAttribute("aria-expanded"), "true");
  assert.ok(screen.queryByText(/Selected chip:/) === null);
  await user.click(toggle);
  assert.equal(toggle.getAttribute("aria-expanded"), "false");
  await user.click(clear);
  const reset = screen.getByRole("button", { name: "Filters", exact: true });
  assert.equal(reset.getAttribute("aria-expanded"), "false");
  assert.equal((screen.getByPlaceholderText("Search models or weight repositories") as HTMLInputElement).value, "DeepSeek");
  await user.click(reset);
  assert.equal(screen.getByRole("button", { name: "H100", exact: true }).getAttribute("aria-pressed"), "false");
  const engines = within(screen.getByRole("group", { name: "Engine" }));
  assert.equal(engines.getByRole("button", { name: "All", exact: true }).getAttribute("aria-pressed"), "true");
  await user.click(engines.getByRole("button", { name: "vLLM", exact: true }));
  await user.click(clear);
  assert.equal(screen.getByRole("button", { name: "Filters", exact: true }).getAttribute("aria-expanded"), "true");
  assert.equal(engines.getByRole("button", { name: "All", exact: true }).getAttribute("aria-pressed"), "true");
});

test("a column filter set in one organization does not carry into the next", async () => {
  const qwen = { ...upstreamModel, id: 8, model_id: "qwen/qwen-model", display_title: "Qwen Model", specs: [h100Spec] };
  api.inferenceTemplates = (async () => list([upstreamModel, qwen])) as never;
  api.detectedInferenceTemplateChips = (async () => list([])) as never;
  api.inferenceTemplateChips = (async () => list([])) as never;
  renderList();
  const user = userEvent.setup();
  await screen.findByText("DeepSeek Model");
  await user.click(screen.getByRole("button", { name: /DeepSeek/ }));
  await user.click(screen.getByRole("button", { name: "Filter by GPU vendor" }));
  await user.click(await screen.findByRole("checkbox", { name: /Ascend/ }));
  await waitFor(() => assert.ok(screen.getByRole("button", { name: /^Clear filter: GPU vendor/ })));
  await user.keyboard("{Escape}");
  await waitFor(() => assert.equal(screen.queryByRole("checkbox", { name: /Ascend/ }), null));
  await user.click(screen.getByRole("button", { name: /Qwen/ }));
  const table = () => document.querySelector<HTMLElement>(".template-organization-main tbody");
  await waitFor(() => assert.ok(table() && within(table()!).queryByRole("link", { name: "Qwen Model" }), "the NVIDIA-only organization is not emptied by the Ascend filter"));
  assert.equal(document.querySelector('[aria-label^="Clear filter"]'), null, "no filter chip is carried over");
});

test("members browse the cluster index without a preview or manage actions and use manual keyboard activation", async t => {
  const row = { hub: "flitai", plan_id: "P2", release_id: "R20", model_key: "qwen/8b", spec_name: "H20",
    source: "community" as const, publisher_id: "publisher-a", version: "v1", manifest_sha: "abc", file_sha: "def" };
  const plans = t.mock.method(api.community, "plans", async () => ({
    ...list([row, { ...row, plan_id: "P3", publisher_id: "publisher-b" }]), last_verified_at: null,
  }));
  const copies = t.mock.method(api.community, "copies", async () => list([]));
  for (const key of ["inferenceTemplates", "detectedInferenceTemplateChips", "inferenceTemplateChips"] as const) {
    t.mock.method(api, key, async () => list([]));
  }
  const preview = t.mock.method(api.community, "preview", async () => { throw new Error("unexpected preview"); });
  renderList("market", true, "user");
  await screen.findByText("publisher-a");
  assert.ok(screen.getByText("publisher-b"));
  assert.equal(screen.queryByRole("button", { name: "Import offline package" }), null);
  assert.equal(screen.queryByRole("button", { name: "Import Templates" }), null);
  const user = userEvent.setup();
  const market = screen.getByRole("tab", { name: "Marketplace" });
  market.focus();
  await user.keyboard("{ArrowLeft}");
  assert.equal(market.getAttribute("aria-selected"), "true");
  assert.equal(copies.mock.callCount(), 0);
  await user.keyboard("{Enter}");
  await screen.findByText("No models match the filters");
  assert.equal(screen.getByRole("tab", { name: "My Templates" }).getAttribute("aria-selected"), "true");
  assert.equal(plans.mock.callCount(), 1);
  assert.equal(copies.mock.callCount(), 1);
  assert.equal(preview.mock.callCount(), 0);
});

test("switching tenants reloads the market and discards the previous chip inventory", async t => {
  const plans = t.mock.method(api.community, "plans", async () => ({ ...list([]), last_verified_at: null }));
  t.mock.method(api, "inferenceTemplateChips", async () => list([]));
  const detected = t.mock.method(api, "detectedInferenceTemplateChips", async () => list([]));
  detected.mock.mockImplementationOnce(async () => list([{ vendor: "nvidia", name: "NVIDIA H20", display_name: "H20" }]));
  const page = (id: number) => <I18nextProvider i18n={i18n}>
    <SessionUserContext.Provider value={{ id: 1, username: "test", role: "user", template_market_online: true,
      tenant: { id, slug: `team-${id}`, name: `Team ${id}`, sign_in_path: `/team-${id}` } }}>
      <MemoryRouter initialEntries={["/inference-templates?view=market"]}><InferenceTemplatesPage /></MemoryRouter>
    </SessionUserContext.Provider>
  </I18nextProvider>;
  const { rerender } = render(page(1));
  await screen.findByRole("button", { name: "H20" });
  rerender(page(2));
  await waitFor(() => assert.equal(detected.mock.callCount(), 2));
  assert.equal(screen.queryByRole("button", { name: "H20" }), null);
  assert.equal(plans.mock.callCount(), 2);
});

test("market loading and errors do not look like a verified empty index, and retry stays local", async t => {
  let reject!: (error: Error) => void;
  const pending = new Promise<never>((_, fail) => { reject = fail; });
  const plans = t.mock.method(api.community, "plans", async () => ({ ...list([]), last_verified_at: null }));
  plans.mock.mockImplementationOnce(() => pending);
  renderList("market", true);
  await waitFor(() => assert.equal(plans.mock.callCount(), 1));
  assert.equal(screen.queryByText("No verified plans yet"), null);
  reject(new Error("Index unavailable"));
  await screen.findByText("Index unavailable");
  assert.equal(screen.queryByText("No verified plans yet"), null);
  await userEvent.setup().click(screen.getByRole("button", { name: "Retry" }));
  await screen.findByText("No verified plans yet");
  assert.equal(plans.mock.callCount(), 2);
});

test("a disabled market link opens local copies and offline import without loading the index", async t => {
  const plans = t.mock.method(api.community, "plans", async () => { throw new Error("unexpected catalog"); });
  t.mock.method(api.community, "copies", async () => list([]));
  for (const key of ["inferenceTemplates", "detectedInferenceTemplateChips", "inferenceTemplateChips"] as const) {
    t.mock.method(api, key, async () => list([]));
  }
  renderList("market");
  await screen.findByText("No models match the filters");
  assert.ok(screen.getByText(/marketplace is offline/));
  await userEvent.setup().click(screen.getByRole("button", { name: "Import Templates" }));
  assert.ok(await screen.findByRole("menuitem", { name: "Import offline package" }));
  await userEvent.setup().keyboard("{Escape}");
  assert.equal(screen.queryByRole("tab", { name: "Marketplace" }), null);
  assert.equal(screen.getByRole("tab", { name: "My Templates" }).getAttribute("aria-selected"), "true");
  assert.equal(plans.mock.callCount(), 0);
});

test("personal templates show the model organization beside the title and recover from a missing logo", async () => {
  const personal = { ...upstreamModel, source: "user", display_title: "My copy", specs: [{ ...h100Spec, source: "user" }] };
  api.inferenceTemplates = (async () => list([personal])) as never;
  api.detectedInferenceTemplateChips = (async () => list([])) as never;
  api.inferenceTemplateChips = (async () => list([])) as never;
  renderList("mine");
  const link = await screen.findByRole("link", { name: "My copy" });
  const cell = link.closest("td")!;
  assert.ok(cell.closest('[data-slot="data-table"]'));
  assert.ok(screen.getByText("Page 1 of 1").closest('[data-slot="data-table-pagination"]'));
  const logo = cell.querySelector("img")!;
  assert.equal(logo.getAttribute("src"), "/model-org-icons/deepseek-ai.webp");
  assert.equal(logo.alt, "");
  fireEvent.error(logo);
  assert.equal(cell.querySelector("img"), null);
  assert.equal(cell.querySelector(".template-organization-fallback")?.textContent, "DE");
  assert.equal(within(cell).getByRole("link", { name: "My copy" }), link);
});

test("My Templates keeps actions in details and opens only multiple related services in a popover", async t => {
  const models = [1, 2, 3].map(id => ({
    ...upstreamModel, id, model_id: "qwen/model-" + id, display_title: "Model " + id,
    source: "user", can_export: true, specs: [{ ...h100Spec, source: "user" }],
  }));
  const service = { template_spec_name: h100Spec.name, template_spec_source: "user", replicas: 2, ready_replicas: 1 };
  t.mock.method(api, "inferenceTemplates", async () => list(models));
  t.mock.method(api, "detectedInferenceTemplateChips", async () => list([]));
  t.mock.method(api, "inferenceTemplateChips", async () => list([]));
  t.mock.method(api, "deployments", async () => list([
    { ...service, template_id: 1, id: 10, name: "Different spec", template_spec_source: "community" },
    { ...service, template_id: 2, id: 20, name: "Single service" },
    { ...service, template_id: 3, id: 30, name: "Service A" },
    { ...service, template_id: 3, id: 31, name: "Service B", ready_replicas: 2 },
  ]));
  renderList("mine");
  const user = userEvent.setup();
  const trigger = await screen.findByRole("button", { name: "View 2 related services" });
  const table = screen.getByRole("table");
  assert.equal(table.querySelector("details"), null);
  assert.equal(table.querySelectorAll("th").length, 6);
  assert.equal(within(table).queryByRole("button", { name: "Export" }), null);
  const empty = screen.getByRole("link", { name: "Model 1" }).closest("tr")!;
  assert.equal(empty.lastElementChild?.textContent, "0");
  assert.equal(screen.getByRole("link", { name: "Single service" }).getAttribute("href"), "/deployments?deployment=20");
  assert.equal(screen.queryByText("Service A"), null);
  await user.click(trigger);
  const popup = within(await screen.findByRole("dialog", { name: "Services" }));
  assert.equal(popup.getByRole("link", { name: "Service A" }).getAttribute("href"), "/deployments?deployment=30");
  assert.equal(popup.getByRole("link", { name: "Service B" }).getAttribute("href"), "/deployments?deployment=31");
  assert.ok(popup.getByText("2/2 ready"));
  await user.keyboard("{Escape}");
  await waitFor(() => assert.equal(screen.queryByText("Service A"), null));
});

test("My Templates opens filters and keeps source and search together in the table toolbar", async () => {
  const personal = { ...upstreamModel, source: "user", specs: [{ ...h100Spec, source: "user" }] };
  api.inferenceTemplates = (async () => list([personal])) as never;
  api.detectedInferenceTemplateChips = (async () => list([])) as never;
  api.inferenceTemplateChips = (async () => list([])) as never;
  renderList("mine", true);
  const user = userEvent.setup();
  await screen.findByRole("link", { name: "DeepSeek Model" });
  const toggle = () => screen.getByRole("button", { name: "Filters", exact: true });
  assert.equal(toggle().getAttribute("aria-expanded"), "true");
  const source = screen.getByRole("group", { name: "Plan source" });
  const search = screen.getByRole("textbox", { name: "Search models or weight repositories" });
  assert.ok(source.closest(".resource-table-toolbar-left")?.contains(search));
  assert.equal(screen.queryByText("Templates (1)"), null);
  await user.click(within(source).getByRole("button", { name: "Imported" }));
  assert.equal(screen.queryByRole("link", { name: "DeepSeek Model" }), null);
  await user.click(within(source).getByRole("button", { name: "Created by me" }));
  await user.type(search, "Deep");
  await user.click(toggle());
  await user.click(screen.getByRole("tab", { name: "Built-in Catalog" }));
  assert.equal(toggle().getAttribute("aria-expanded"), "true");
  await user.click(screen.getByRole("tab", { name: "My Templates" }));
  await screen.findByRole("link", { name: "DeepSeek Model" });
  assert.equal(toggle().getAttribute("aria-expanded"), "false");
  assert.equal(screen.getByRole("button", { name: "Created by me" }).getAttribute("aria-pressed"), "true");
  assert.ok(screen.getByDisplayValue("Deep"));
});

test("personal and built-in tabs isolate specs of a shared model and retain their own filters", async () => {
  const personal = { ...h100Spec, source: "user", engine: "private-engine", name: "saved" };
  const managed = { ...h100Spec, source: "community", engine: "managed-only" };
  const shared = { ...upstreamModel, specs: [...upstreamModel.specs, personal, managed] };
  api.inferenceTemplates = (async () => list([shared, { ...upstreamModel, id: 8, model_id: "org/managed", display_title: "Managed", specs: [managed] }])) as never;
  api.detectedInferenceTemplateChips = (async () => list([])) as never;
  api.inferenceTemplateChips = (async () => list([])) as never;
  renderList("");
  const user = userEvent.setup();
  const mine = screen.getByRole("tab", { name: "My Templates", selected: true });
  assert.equal(screen.queryByRole("tab", { name: "Marketplace" }), null);
  await screen.findByRole("link", { name: "DeepSeek Model" });
  assert.match(screen.getByRole("table").textContent ?? "", /private-engine/i);
  assert.doesNotMatch(screen.getByRole("table").textContent ?? "", /managed-only|sglang/i);
  assert.equal(screen.queryByText("Managed"), null);
  await user.type(screen.getByRole("textbox"), "Deep");
  await user.click(screen.getByRole("tab", { name: "Built-in Catalog" }));
  await screen.findByRole("button", { name: /DeepSeek/ });
  assert.equal((screen.getByRole("textbox") as HTMLInputElement).value, "");
  assert.doesNotMatch(screen.getByRole("table").textContent ?? "", /private-engine|managed-only/i);
  await user.type(screen.getByRole("textbox"), "Model");
  mine.focus();
  await user.keyboard("{Enter}");
  await screen.findByRole("link", { name: "DeepSeek Model" });
  assert.equal((screen.getByRole("textbox") as HTMLInputElement).value, "Deep");
  await user.click(screen.getByRole("tab", { name: "Built-in Catalog" }));
  await screen.findByRole("link", { name: "DeepSeek Model" });
  assert.equal((screen.getByRole("textbox") as HTMLInputElement).value, "Model");
});

test("the built-in organization shows its count once and falls back to initials on a logo failure", async () => {
  api.inferenceTemplates = (async () => list([upstreamModel])) as never;
  api.detectedInferenceTemplateChips = (async () => list([])) as never;
  api.inferenceTemplateChips = (async () => list([])) as never;
  const { container } = renderList();
  await screen.findByRole("heading", { name: "DeepSeek", exact: true });
  const main = container.querySelector<HTMLElement>(".template-organization-main")!;
  assert.equal(within(main).getAllByText("1 models").length, 1);
  const deepseek = screen.getByRole("button", { name: /DeepSeek/ });
  const logo = deepseek.querySelector("img");
  assert.ok(logo);
  fireEvent.error(logo);
  await waitFor(() => assert.equal(deepseek.querySelector("img"), null));
  const fallback = deepseek.querySelector<HTMLElement>("[data-color]");
  assert.match(fallback?.textContent ?? "", /^[A-Z0-9]{1,2}$/);
  assert.match(fallback?.getAttribute("data-color") ?? "", /^var\(--organization-avatar-[1-5]\)$/);
});

test("my chips use short GPU names and reserve compute capability for an unknown vGPU model", async () => {
  api.inferenceTemplates = (async () => ({ items: [upstreamModel], page: 1, page_size: 200, total: 1 })) as never;
  api.detectedInferenceTemplateChips = (async () => list([
    { vendor: "nvidia", name: "NVIDIA GeForce RTX 2080 Ti", display_name: "RTX 2080 Ti", cc: "7.5" },
    { vendor: "nvidia", name: "Quadro RTX 8000", display_name: "RTX 8000", cc: "7.5" },
    { vendor: "nvidia", name: "NVIDIA A40", display_name: "A40", cc: "8.6" },
    { vendor: "nvidia", name: "NVIDIA vGPU-32GB", display_name: "vGPU 32GB · CC 8.9", cc: "8.9" },
  ])) as never;
  api.inferenceTemplateChips = (async () => list([])) as never;
  renderList();

  await screen.findByText("DeepSeek Model");
  assert.ok(screen.getByRole("button", { name: "RTX 2080 Ti" }));
  assert.ok(screen.getByRole("button", { name: "RTX 8000" }));
  assert.ok(screen.getByRole("button", { name: "A40" }));
  assert.ok(screen.getByRole("button", { name: "vGPU 32GB · CC 8.9" }));
  assert.equal(screen.queryByRole("button", { name: /RTX 2080 Ti.*CC/ }) === null, true);
});

test("shared ?chip= URL for an unwatched catalog card renders a transient filter pill without polluting localStorage", async () => {
  const h20Catalog = {
    key: "v1~nvidia~aDIw~9~",
    vendor: "nvidia",
    name: "NVIDIA H20",
    display_name: "H20",
    cc: 9,
    category: "data-center",
    architecture: "Hopper",
  };
  api.inferenceTemplates = (async () => ({ items: [upstreamModel], page: 1, page_size: 200, total: 1 })) as never;
  api.detectedInferenceTemplateChips = (async () => list([])) as never;
  api.inferenceTemplateChips = (async () => list([h20Catalog])) as never;
  renderCatalogFlow("/inference-templates?chip=" + encodeURIComponent(h20Catalog.key));

  await screen.findByText("DeepSeek Model");
  assert.ok(await screen.findByRole("button", { name: "H20" }), "unwatched shared catalog chip should be visible in filter bar");
  assert.equal(screen.queryByText("No chip models"), null);
  assert.equal(screen.queryByText(/no longer in your environment/i), null);
  assert.equal(localStorage.getItem("gpuworks.inferenceTemplates.hypotheticalChips"), null);
  assert.equal(localStorage.getItem("gpuworks.inferenceTemplates.customChips"), null);
});

test("operation counts intersect with the selected chip and engine", async () => {
  const multimodal = { ...upstreamModel, specs: [{ ...h100Spec, api: { operations: [{ type: "openai.image.generate", endpoint: "/v1/images", mode: "sync", request_encodings: ["json"], renderer: "image", response: "image" }] } }] };
  const text = { ...upstreamModel, id: 8, model_id: "qwen/text", display_title: "Text Model", specs: [ascendSpec] };
  const vector = { ...upstreamModel, id: 9, model_id: "jinaai/embed", display_title: "Embed Model", specs: [{ ...h100Spec, api: { operations: [{ type: "openai.embeddings", endpoint: "/v1/embeddings", mode: "sync", request_encodings: ["json"], renderer: "vector", response: "json" }] } }] };
  api.inferenceTemplates = (async (query) => query.extra?.gpu
    ? { items: [multimodal, vector], page: 1, page_size: 200, total: 2 }
    : { items: [multimodal, text, vector], page: 1, page_size: 200, total: 3 }) as never;
  api.detectedInferenceTemplateChips = (async () => list([
    { vendor: "nvidia", name: "NVIDIA H100", display_name: "H100", cc: "9.0" },
    { vendor: "ascend", name: "Ascend 910B4", display_name: "910B4" },
  ])) as never;
  api.inferenceTemplateChips = (async () => list([])) as never;
  renderList();

  await screen.findByText("DeepSeek Model");
  const operationButton = (label: string) => screen.getByText(label).closest("button") as HTMLButtonElement;
  assert.equal(operationButton("Chat").textContent, "Chat0");
  assert.equal(operationButton("Image generation").textContent, "Image generation1");
  assert.equal(operationButton("Embeddings").textContent, "Embeddings1");
  await userEvent.setup().click(screen.getByRole("button", { name: "H100" }));
  await waitFor(() => assert.equal(operationButton("Chat").textContent, "Chat0"));
  assert.equal(operationButton("Image generation").textContent, "Image generation1");
  assert.equal(operationButton("Embeddings").textContent, "Embeddings1");
  await userEvent.setup().click(within(screen.getByRole("group", { name: "Engine" })).getByRole("button", { name: "SGLang" }));
  await waitFor(() => assert.equal(operationButton("Chat").textContent, "Chat0"));
  assert.equal(operationButton("Embeddings").textContent, "Embeddings0", "chip and engine must match the same spec");
  await userEvent.setup().click(within(screen.getByRole("group", { name: "Engine" })).getByRole("button", { name: "vLLM" }));
  await userEvent.setup().click(screen.getByRole("button", { name: "H100" }));
  await userEvent.setup().click(operationButton("Image generation"));
  await waitFor(() => assert.ok(screen.getByText("1 original models")));
});

test("catalog loader fetches every API page beyond the 200-model page limit", async () => {
  const calls: string[] = [];
  const models = await loadAllInferenceTemplates(async (query) => {
    calls.push(listQueryString(query));
    const page = query.page;
    return { items: [{ ...upstreamModel, id: page, model_id: `org/model-${page}` }], page, page_size: 200, total: 401 };
  });
  assert.deepEqual(calls, ["page=1&page_size=200", "page=2&page_size=200", "page=3&page_size=200"]);
  assert.deepEqual(models.map((model) => model.model_id), ["org/model-1", "org/model-2", "org/model-3"]);
});

test("returning from any model detail restores the catalog organization and filters", async () => {
  const paddle = {
    ...upstreamModel,
    id: 12,
    model_id: "paddlepaddle/paddleocr-vl-1.6",
    display_title: "PaddleOCR VL 1.6",
    input_modalities: ["image"],
    specs: [h100Spec],
  };
  api.inferenceTemplates = (async () => ({ items: [upstreamModel, paddle], page: 1, page_size: 200, total: 2 })) as never;
  api.inferenceTemplate = (async (id) => {
    assert.equal(id, paddle.model_id);
    return paddle;
  }) as never;
  api.detectedInferenceTemplateChips = (async () => list([{ vendor: "nvidia", name: "NVIDIA H100", display_name: "H100", cc: "9.0" }])) as never;
  api.inferenceTemplateChips = (async () => list([])) as never;
  const { container } = renderCatalogFlow();

  await screen.findByText("DeepSeek Model");
  await userEvent.setup().click(screen.getByRole("button", { name: /PaddlePaddle/ }));
  await userEvent.setup().click(screen.getByRole("button", { name: "H100" }));
  await userEvent.setup().click(within(screen.getByRole("group", { name: "Engine" })).getByRole("button", { name: "vLLM" }));
  await userEvent.setup().click(screen.getByText("Chat"));
  const search = screen.getByPlaceholderText("Search models or weight repositories");
  await userEvent.setup().type(search, "Paddle");
  await userEvent.setup().click(screen.getByRole("link", { name: "PaddleOCR VL 1.6" }));

  assert.ok((await screen.findAllByText("paddlepaddle/paddleocr-vl-1.6")).length >= 1);
  await userEvent.setup().click(screen.getByRole("button", { name: /Back to List/ }));
  await screen.findByText("PaddleOCR VL 1.6");
  await waitFor(() => assert.equal(document.activeElement, screen.getByRole("link", { name: "PaddleOCR VL 1.6" })));
  assert.match(container.querySelector(".template-organization-sidebar button.is-active")?.textContent || "", /PaddlePaddle/);
  assert.equal((screen.getByPlaceholderText("Search models or weight repositories") as HTMLInputElement).value, "Paddle");
  assert.equal(screen.getByRole("button", { name: "H100" }).getAttribute("aria-pressed"), "true");
  assert.ok(within(screen.getByRole("group", { name: "Engine" })).getByRole("button", { name: "vLLM" }).getAttribute("aria-pressed") === "true");
  assert.equal(screen.getByText("Chat").closest("button")?.getAttribute("aria-pressed"), "true");
});

test("returning without a search term keeps the requested organization while the catalog loads", async () => {
  const arcee = { ...upstreamModel, id: 13, model_id: "arcee-ai/first", display_title: "Arcee First", specs: [h100Spec] };
  const baai = { ...upstreamModel, id: 14, model_id: "baai/bge-reranker-v2-m3", display_title: "BGE Reranker", specs: [h100Spec] };
  let resolveCatalog!: (value: never) => void;
  api.inferenceTemplates = (() => new Promise((resolve) => { resolveCatalog = resolve as never; })) as never;
  api.inferenceTemplate = (async () => baai) as never;
  api.detectedInferenceTemplateChips = (async () => list([])) as never;
  api.inferenceTemplateChips = (async () => list([])) as never;
  const { container } = renderCatalogFlow("/inference-templates/baai/bge-reranker-v2-m3?from=organization%3Dbaai%26engine%3Dvllm");

  await screen.findByRole("heading", { name: "BGE Reranker" });
  assert.ok(screen.getByRole("group", { name: "Record navigation" }));
  assert.equal(screen.queryByRole("button", { name: "Next record" }), null);
  await userEvent.setup().click(screen.getByRole("button", { name: /Back to List/ }));
  resolveCatalog({ items: [arcee, baai], page: 1, page_size: 200, total: 2 } as never);

  await screen.findByText("BGE Reranker");
  assert.match(container.querySelector(".template-organization-sidebar button.is-active")?.textContent || "", /BAAI/);
  assert.ok(within(screen.getByRole("group", { name: "Engine" })).getByRole("button", { name: "vLLM" }).getAttribute("aria-pressed") === "true");
  assert.equal(screen.queryByPlaceholderText("Search models or weight repositories")?.getAttribute("value") || "", "");
});

test("models inside one organization are ordered by creation date descending", async () => {
  const older = { ...upstreamModel, id: 8, model_id: "deepseek-ai/older", display_title: "Older Model", release_date: "2024-01-02" };
  const newest = { ...upstreamModel, id: 9, model_id: "deepseek-ai/newest", display_title: "Newest Model", release_date: "2026-06-03" };
  const sameDay = { ...upstreamModel, id: 10, model_id: "deepseek-ai/a-same-day", display_title: "Same Day Model", release_date: "2026-06-03" };
  api.inferenceTemplates = (async () => ({ items: [older, newest, sameDay], page: 1, page_size: 200, total: 3 })) as never;
  api.detectedInferenceTemplateChips = (async () => list([])) as never;
  api.inferenceTemplateChips = (async () => list([])) as never;
  const { container } = renderList();

  await screen.findByText("Newest Model");
  assert.deepEqual(
    [...container.querySelectorAll(".resource-table-name a")].map((item) => item.textContent),
    ["Same Day Model", "Newest Model", "Older Model"],
  );
});

test("flat catalog renders empty and error states, and retry is keyboard operable", async () => {
  let calls = 0;
  api.inferenceTemplates = (async () => { calls++; if (calls === 1) throw new Error("catalog offline"); return { items: [], page: 1, page_size: 200, total: 0 }; }) as never;
  api.detectedInferenceTemplateChips = (async () => list([])) as never;
  api.inferenceTemplateChips = (async () => list([])) as never;
  renderList();
  assert.ok((await screen.findByText(/catalog offline/)).textContent);
  const retry = screen.getByRole("button", { name: "Retry" });
  retry.focus();
  await userEvent.setup().keyboard("{Enter}");
  assert.equal((await screen.findByText("No models match the filters")).textContent, "No models match the filters");
  assert.equal(calls, 2);
});

test("YAML import prompts overwrite only for same-named spec conflicts and otherwise surfaces the error", async () => {
  let overwrite: boolean | undefined;
  let calls = 0;
  api.inferenceTemplates = (async () => ({ items: [], page: 1, page_size: 200, total: 0 })) as never;
  api.detectedInferenceTemplateChips = (async () => list([])) as never;
  api.inferenceTemplateChips = (async () => list([])) as never;
  api.importInferenceTemplates = (async (_file, value) => {
    calls++; overwrite = value;
    if (!value) throw new Error("inference catalog user spec already exists: org/model general");
    return { models: 1 };
  }) as never;
  const { container } = renderList();
  await screen.findByText("No models match the filters");
  const input = container.querySelector('input[type="file"]') as HTMLInputElement;
  await userEvent.setup().upload(input, new File(["models: []"], "catalog.yaml", { type: "application/yaml" }));
  const overwriteButton = await screen.findByRole("button", { name: "Overwrite" });
  assert.ok(screen.getByText(/org\/model general/), "the confirm dialog keeps the conflict detail");
  await userEvent.setup().click(overwriteButton);
  await waitFor(() => assert.equal(overwrite, true));

  // A parse error must surface as an error message, never as an overwrite prompt.
  calls = 0; overwrite = undefined;
  api.importInferenceTemplates = (async () => { calls++; throw new Error("parse inference catalog YAML: yaml: line 3: bad"); }) as never;
  await userEvent.setup().upload(input, new File(["models: []"], "catalog.yaml", { type: "application/yaml" }));
  await waitFor(() => assert.equal(calls, 1));
  assert.equal(overwrite, undefined, "no second overwrite attempt for a parse failure");
  assert.ok(await screen.findByText(/yaml: line 3: bad/));
});

// A template with adapter assets or documentation only imports as a
// .gpuworks-catalog.tar.gz package (the server refuses its bare YAML), so the
// same button that takes YAML must offer and send a package.
test("template import accepts a catalog package next to YAML and sends it as gzip", async () => {
  api.inferenceTemplates = (async () => ({ items: [], page: 1, page_size: 200, total: 0 })) as never;
  api.detectedInferenceTemplateChips = (async () => list([])) as never;
  api.inferenceTemplateChips = (async () => list([])) as never;
  const uploaded: string[] = [];
  api.importInferenceTemplates = (async (file: File) => { uploaded.push(file.name); return { models: 2 }; }) as never;
  const { container } = renderList();
  await screen.findByText("No models match the filters");
  const button = within(container).getByText("Import Templates").closest("button") as HTMLButtonElement;
  const input = container.querySelector('input[type="file"]') as HTMLInputElement;
  // userEvent applies the input's accept list, as the browser's file chooser does.
  const user = userEvent.setup();
  await user.upload(input, new File([new Uint8Array([0x1f, 0x8b, 0x08])], "glm.gpuworks-catalog.tar.gz", { type: "application/gzip" }));
  await waitFor(() => assert.deepEqual(uploaded, ["glm.gpuworks-catalog.tar.gz"]));
  await user.upload(input, new File(["models: []"], "catalog.yaml", { type: "" }));
  await waitFor(() => assert.deepEqual(uploaded, ["glm.gpuworks-catalog.tar.gz", "catalog.yaml"]));
  await user.upload(input, new File(["x"], "notes.txt", { type: "text/plain" }));
  assert.equal(uploaded.length, 2, "a file outside the catalog formats is not offered");
  assert.ok((await screen.findAllByText("Templates imported")).length > 0);
  await user.click(button);
  assert.ok(await screen.findByRole("menuitem", { name: "Import local template" }));
  assert.equal(screen.getAllByRole("menuitem", { name: "Import offline package" }).length, 1);
  api.templateChannels = (async () => ({ default_channel: "release", channels: ["release", "nightly"] })) as never;
  api.onlineTemplates = (async () => new Promise(() => {})) as never;
  await user.click(screen.getByRole("menuitem", { name: "Online templates" }));
  const picker = await screen.findByRole("dialog", { name: "Online templates" });
  await user.click(within(picker).getByRole("button", { name: "Close" }));
  await waitFor(() => assert.equal(screen.queryByRole("dialog", { name: "Online templates" }), null));

  const requests: Array<{ url: string; type: string | null }> = [];
  const originalFetch = globalThis.fetch;
  globalThis.fetch = (async (url: string, init?: RequestInit) => {
    requests.push({ url, type: new Headers(init?.headers).get("Content-Type") });
    return new Response(JSON.stringify({ models: 1 }), { status: 200, headers: { "Content-Type": "application/json" } });
  }) as typeof fetch;
  try {
    await original.importInferenceTemplates(new File([new Uint8Array([0x1f, 0x8b])], "pkg.tgz"), true);
    await original.importInferenceTemplates(new File(["models: []"], "catalog.yml"));
  } finally {
    globalThis.fetch = originalFetch;
  }
  assert.deepEqual(requests, [
    { url: "/api/v1/inference-templates/import?overwrite=true", type: "application/gzip" },
    { url: "/api/v1/inference-templates/import", type: "application/yaml" },
  ]);
});

test("the editor text is requested by model_id and spec source query, and read as text", async () => {
  const requests: string[] = [];
  const originalFetch = globalThis.fetch;
  globalThis.fetch = (async (url: string) => {
    requests.push(url);
    if (url.includes("missing")) return new Response(JSON.stringify({ error: "not found" }), { status: 404, headers: { "Content-Type": "application/json" } });
    return new Response("models:\n  - model_id: acme/m\n", { status: 200, headers: { "Content-Type": "application/yaml; charset=utf-8" } });
  }) as typeof fetch;
  try {
    assert.equal(await original.inferenceTemplateYAML("acme/m"), "models:\n  - model_id: acme/m\n");
    await original.inferenceTemplateYAML("acme/m x", "user");
    await assert.rejects(original.inferenceTemplateYAML("acme/missing"), /not found/);
  } finally {
    globalThis.fetch = originalFetch;
  }
  assert.deepEqual(requests, [
    "/api/v1/inference-templates/yaml?model_id=acme%2Fm",
    "/api/v1/inference-templates/yaml?model_id=acme%2Fm+x&spec_source=user",
    "/api/v1/inference-templates/yaml?model_id=acme%2Fmissing",
  ]);
});

// stubFleet answers the detail's node lookups as the server does: online
// nodes' card models from GET /nodes/facets, and the nodes holding one model
// from GET /nodes?label=gpuworks.ai/gpu-model=…. Listing every node fails.
type FleetGPU = { vendor: string; name: string; cc: string; model: string; arch_id?: string };
type FleetNode = { uuid: string; state: string; gpu_vendor?: string; gpus: FleetGPU[] };
function stubFleet(fleet: FleetNode[]) {
  const requestedPages: number[] = [];
  api.nodes = (async () => { throw new Error("the detail fetched every node"); }) as never;
  api.nodeFacets = (async (filter: { state?: string[] }) => {
    const nodes = fleet.filter((node) => !filter.state?.length || filter.state.includes(node.state));
    const gpus = new Map<string, FleetGPU & { nodes: number; cards: number; memory_bytes: number }>();
    for (const node of nodes) {
      const seen = new Set<string>();
      for (const gpu of node.gpus) {
        const key = `${gpu.vendor}/${gpu.name}/${gpu.cc}/${gpu.arch_id || ""}`;
        const group = gpus.get(key) || { ...gpu, nodes: 0, cards: 0, memory_bytes: 0 };
        if (!seen.has(key)) group.nodes++;
        group.cards++;
        seen.add(key);
        gpus.set(key, group);
      }
    }
    return { total: nodes.length, labels: [], system_labels: [], gpus: [...gpus.values()] };
  }) as never;
  api.nodesPage = (async (query: { page?: number; page_size?: number; state?: string[]; label?: string[] }) => {
    const model = query.label?.find((pair) => pair.startsWith("gpuworks.ai/gpu-model="))?.split("=")[1];
    const vendor = query.label?.find((pair) => pair.startsWith("gpuworks.ai/vendor="))?.split("=")[1];
    const matched = fleet.filter((node) =>
      (!query.state?.length || query.state.includes(node.state)) &&
      (!model || node.gpus.some((gpu) => gpu.model === model)) &&
      (!vendor || (node.gpu_vendor || node.gpus[0]?.vendor) === vendor));
    const page = query.page || 1;
    const pageSize = query.page_size || 50;
    requestedPages.push(page);
    const items = matched.slice((page - 1) * pageSize, page * pageSize).map((node) => ({
      ...node,
      gpu_vendor: node.gpu_vendor || node.gpus[0]?.vendor || "",
      // Facets expose cc; the node inventory's wire field is compute_capability.
      gpus: node.gpus.map((gpu, index) => ({
        index, vendor: gpu.vendor, name: gpu.name, compute_capability: gpu.cc, arch_id: gpu.arch_id,
      })),
    }));
    return { items, page, page_size: pageSize, total: matched.length, all: fleet.length, labels: [] };
  }) as never;
  return requestedPages;
}

test("detail prioritizes vLLM, shows vendor and engine and keyboard-opens runtime", async () => {
  api.inferenceTemplate = (async () => upstreamModel) as never;
  api.detectedInferenceTemplateChips = (async () => list([{ vendor: "ascend", name: "Ascend 910B4" }])) as never;
  stubFleet([{ uuid: "ascend", state: "online", gpus: [{ vendor: "ascend", name: "Ascend 910B4", cc: "", model: "910B4" }] }]);
  api.evaluate = (async () => ({ ok: true, command: ["vllm", "serve", "/model"], argv: [], image: "vllm/image" })) as never;
  renderDetail();
  assert.equal((await screen.findByText("H100 · FP8 spec")).textContent, "H100 · FP8 spec");
  assert.equal(screen.queryByRole("combobox"), null);
  assert.match(screen.getByRole("tab", { name: /More Plans/ }).textContent!, /1/);
  assert.equal(screen.queryByText("910B (A2) · INT8 W8A8 spec") === null, true);
  const details = screen.getByRole("tab", { name: "Launch Configuration" });
  details.focus();
  await userEvent.setup().keyboard("{Enter}");
  await waitFor(() => assert.match(document.querySelector(".template-command-preview")?.textContent || "", /vllm/));
  const user = userEvent.setup();
  await user.click(screen.getByRole("tab", { name: /More Plans/ }));
  assert.equal(screen.queryByRole("link", { name: /H100/ }), null);
  const other = await screen.findByRole("link", { name: /910B.*SGLang/ });
  assert.match(other.getAttribute("href")!, /spec_source=upstream&spec=ascend-w8a8/);
  other.focus();
  await user.keyboard("{Enter}");
  assert.equal(screen.getByRole("tab", { name: "Overview" }).getAttribute("aria-selected"), "true");
  assert.equal((await screen.findByText("910B (A2) · INT8 W8A8 spec")).textContent, "910B (A2) · INT8 W8A8 spec");
  await user.click(screen.getByRole("button", { name: "Back to List" }));
  assert.equal((await screen.findByRole("tab", { name: /More Plans/ })).getAttribute("aria-selected"), "true");
  assert.equal(document.activeElement, await screen.findByRole("link", { name: /910B.*SGLang/ }));
});

test("only opening More Plans reads the market, with retry and reuse scoped to the current tenant", async t => {
  const single = { ...upstreamModel, specs: [h100Spec] };
  api.inferenceTemplate = (async () => single) as never;
  const reads = t.mock.method(api.community, "plans", async () => ({ index_revision: 12, items: [] }));
  reads.mock.mockImplementationOnce(async () => { throw new Error("unavailable"); });
  const page = (id: number) => <I18nextProvider i18n={i18n}>
    <SessionUserContext.Provider value={{ id: 1, username: "test", role: "user", template_market_online: true,
      tenant: { id, slug: "team-" + id, name: "Team " + id, sign_in_path: "/team-" + id } }}>
      <MemoryRouter initialEntries={["/inference-templates/" + single.model_id]}>
        <Routes><Route path="/inference-templates/*" element={<InferenceTemplateDetailPage />} /></Routes>
      </MemoryRouter>
    </SessionUserContext.Provider>
  </I18nextProvider>;
  const user = userEvent.setup();
  const { rerender } = render(page(1));
  const open = () => user.click(screen.getByRole("tab", { name: "More Plans" }));
  await screen.findByRole("tab", { name: "Overview", selected: true });
  assert.equal(reads.mock.callCount(), 0);
  await open();
  await user.click(await screen.findByRole("button", { name: "Retry" }));
  await screen.findByText("No other plans are available for this model.");
  assert.equal(reads.mock.callCount(), 2);
  await user.click(screen.getByRole("tab", { name: "Overview" }));
  await open();
  await screen.findByText("No other plans are available for this model.");
  assert.equal(reads.mock.callCount(), 2);
  rerender(page(2));
  await waitFor(() => assert.equal(reads.mock.callCount(), 3));
});

test("a renamed clone finds the original and the second market page by the resolved model key", async t => {
  const clone = { ...upstreamModel, id: 9, source: "user", model_id: "private/custom", display_title: "My test",
    specs: [{ ...h100Spec, source: "user" }] };
  api.inferenceTemplate = (async (id: string) => id === clone.model_id ? clone : upstreamModel) as never;
  t.mock.method(api, "relatedInferenceTemplates", async () => ({
    model_key: upstreamModel.model_id,
    items: [clone, upstreamModel].map(model => ({ ...model, profiles: model.specs })),
  }));
  const market = { hub: "flitai", plan_id: "published", release_id: "R2", source: "community", publisher_id: "beta",
    model_key: upstreamModel.model_id, spec_name: "another", title_en: "Market plan", engine: "vllm",
    gpus: { vendor: "nvidia" }, gpu_match: { state: "match" }, version: "v2", quantization: "fp8" };
  const reads = t.mock.method(api.community, "plans", async query => ({
    index_revision: 12, next_cursor: query.cursor ? null : "next",
    items: query.cursor ? [market] : [{ ...market, model_key: "deepseek-ai/model-xl", title_en: "Wrong model" }],
  }));
  const user = userEvent.setup();
  render(<I18nextProvider i18n={i18n}>
    <SessionUserContext.Provider value={{ id: 1, username: "test", role: "admin", template_market_online: true }}>
      <MemoryRouter initialEntries={["/inference-templates/private/custom?from=view%3Dmine#related-plans"]}>
        <Routes><Route path="/inference-templates/*" element={<InferenceTemplateDetailPage />} /></Routes>
      </MemoryRouter>
    </SessionUserContext.Provider>
  </I18nextProvider>);
  const panel = await screen.findByRole("tabpanel", { name: /More Plans.*3/ });
  assert.equal(within(panel).getAllByRole("link").length, 3);
  assert.ok(within(panel).getByText("Same weights and precision"));
  assert.equal(within(panel).queryByText("Wrong model"), null);
  assert.deepEqual(reads.mock.calls.map(({ arguments: [query] }) => [query.model_key, query.cursor, query.index_revision]),
    [[upstreamModel.model_id, undefined, undefined], [upstreamModel.model_id, "next", 12]]);
  const href = within(panel).getByRole("link", { name: /Market plan/ }).getAttribute("href")!;
  const query = new URL(href, "http://localhost").searchParams;
  assert.equal(query.get("model_key"), upstreamModel.model_id);
  assert.equal(query.get("cursor"), "next");
  assert.equal(query.get("index_revision"), "12");
  assert.equal(query.get("market_release"), "hub=flitai&plan_id=published&release_id=R2");
  await user.click(within(panel).getByRole("link", { name: /910B/ }));
  await screen.findByText("910B (A2) · INT8 W8A8 spec");
  await user.click(screen.getByRole("button", { name: "Back to List" }));
  await screen.findByRole("heading", { name: "My test" });
  assert.ok(await screen.findByRole("tabpanel", { name: /More Plans.*3/ }));
});

test("a missing related plan never silently selects a different deployment", async () => {
  api.inferenceTemplate = (async () => upstreamModel) as never;
  renderDetail("/inference-templates/deepseek-ai/model?spec_source=user&spec=h100-fp8");
  assert.ok(await screen.findByText(/selected plan is unavailable/));
  assert.equal(screen.queryByRole("button", { name: "Deploy" }), null);
});

test("a template the server does not know says so and leads back to the list it was opened from", async () => {
  api.inferenceTemplate = (async () => { throw new APIError("NOT_FOUND", undefined, "not found", 404); }) as never;
  renderDetail("/inference-templates/no-such/model?from=org%3Dqwen");
  assert.ok(await screen.findByText("Inference template not found"));
  assert.equal(screen.queryByText(/Failed to load/), null, "a missing template is not a load failure");
  assert.equal(screen.queryByText(/not found:/i), null, "the server's English detail stays out of the page");
  assert.equal(screen.queryByRole("button", { name: "Retry" }), null, "retrying cannot bring back a template that does not exist");
  const back = screen.getByRole("button", { name: "Back to List" });
  back.focus();
  await userEvent.setup().keyboard("{Enter}");
  assert.ok(await screen.findByText("/inference-templates?org=qwen"));
});

test("a template that fails to load for another reason keeps the failure and its retry", async () => {
  let calls = 0;
  api.inferenceTemplate = (async () => {
    calls += 1;
    if (calls === 1) throw new APIError("INTERNAL_ERROR", undefined, "database is locked", 500);
    return upstreamModel;
  }) as never;
  api.detectedInferenceTemplateChips = (async () => list([])) as never;
  stubFleet([]);
  renderDetail();
  assert.ok(await screen.findByText(/Failed to load inference template details/));
  assert.equal(screen.queryByText("Inference template not found"), null);
  await userEvent.setup().click(screen.getByRole("button", { name: "Retry" }));
  assert.ok(await screen.findByRole("heading", { name: "DeepSeek Model" }));
});

test("runtime lists the template's image sources in declared order, and only when it declares some", async () => {
  const sources = ["swr.example.com/org/image@sha256:abc", "ghcr.nju.edu.cn/org/image:v1"];
  const withSources = { ...upstreamModel, specs: [{ ...h100Spec, image_sources: sources }, ascendSpec] };
  api.inferenceTemplate = (async () => withSources) as never;
  api.detectedInferenceTemplateChips = (async () => list([])) as never;
  stubFleet([]);
  api.evaluate = (async () => ({ ok: true, command: ["vllm", "serve", "/model"], argv: [], image: "vllm/image:latest" })) as never;
  renderDetail();
  await screen.findAllByText("H100 · FP8 spec");
  await userEvent.setup().click(screen.getByRole("tab", { name: "Launch Configuration" }));
  assert.ok(await screen.findByText("Image sources"));
  const shown = sources.map((source) => screen.getByText(source));
  assert.equal(shown[0].compareDocumentPosition(shown[1]) & dom.window.Node.DOCUMENT_POSITION_FOLLOWING, dom.window.Node.DOCUMENT_POSITION_FOLLOWING, "declared order is kept");

  cleanup();
  api.inferenceTemplate = (async () => upstreamModel) as never;
  renderDetail();
  await screen.findAllByText("H100 · FP8 spec");
  await userEvent.setup().click(screen.getByRole("tab", { name: "Launch Configuration" }));
  await screen.findByText("Model weights");
  assert.equal(screen.queryByText("Image sources") === null, true, "a spec without sources has no such row");
  assert.ok(screen.getByText("NVIDIA · CC 9.0 · H100"), "the GPU row shows the predicate the spec really matches, not its name");
});

test("runtime configuration uses DetailList and preserves argument boundaries", async () => {
  const env = { MODEL_PATH: "/a b", EMPTY: "" };
  const preStart = ["prepare", "/a b"];
  api.inferenceTemplate = (async () => ({ ...upstreamModel, specs: [{
    ...h100Spec, env, pre_start_argv: preStart, image_sources: ["registry/image"],
    api: { ...h100Spec.api, health_endpoint: "/health" },
  }] })) as never;
  api.evaluate = (async () => ({ ok: true, entrypoint: ["serve"], argv: ["--model", "/a b"] })) as never;
  renderDetail();
  await userEvent.setup().click(await screen.findByRole("tab", { name: "Launch Configuration" }));
  const runtime = within(screen.getByRole("tabpanel", { name: "Launch Configuration" }));
  const list = runtime.getByRole("list", { name: "Launch Configuration" });
  assert.equal((await runtime.findByLabelText("Server command preview")).textContent, JSON.stringify(["serve", "--model", "/a b"], null, 2));
  assert.deepEqual(Array.from(list.querySelectorAll('[data-slot="detail-list-label"]'), header => header.textContent),
    ["Engine", "Plan ID", "Applicable GPU", "Health endpoint", "Image sources", "Container image", "Model weights"]);
  assert.ok(list.closest('[data-slot="page-aside"]'));
  const args = runtime.getByLabelText("Launch arguments");
  const group = args.closest("details")!;
  assert.ok(group.closest('[data-slot="page-primary"]'));
  assert.equal(group.open, true);
  assert.equal(args.textContent, "--kv-cache-dtype\nfp8");
  assert.equal(runtime.getByLabelText("Environment variables").textContent, "MODEL_PATH=/a b\nEMPTY=");
  assert.equal(runtime.getByLabelText("Pre-start command").textContent, preStart.join("\n"));
  await userEvent.setup().click(group.querySelector("summary")!);
  assert.equal(group.open, false);
});

test("detail previews an explicit spec without an online matching node", async () => {
  let evaluatedNode: string | undefined;
  api.inferenceTemplate = (async () => upstreamModel) as never;
  api.detectedInferenceTemplateChips = (async () => list([])) as never;
  stubFleet([]);
  api.evaluate = (async (request) => {
    evaluatedNode = request.node_uuid;
    return { ok: true, command: ["vllm", "serve", "/model", "--tensor-parallel-size", "$TP_SIZE"], argv: [], image: "vllm/image:latest" };
  }) as never;
  renderDetail();
  await screen.findAllByText("H100 · FP8 spec");
  await userEvent.setup().click(screen.getByRole("tab", { name: "Launch Configuration" }));
  assert.ok((await screen.findByText(/\$TP_SIZE/)).textContent);
  assert.equal(evaluatedNode, undefined);
  assert.equal(screen.queryByText(/matching online GPU node/i) === null, true);
});

test("detail delegates preview node selection to the server instead of inspecting fleet cards", async () => {
  let request: Record<string, unknown> | undefined;
  const amdSpec = { ...h100Spec, name: "amd-gfx1151", quantization: "bf16", gpus: { vendor: "amd", name: "(?i)Radeon 8060S", arch_id: "gfx1151" } };
  api.inferenceTemplate = (async () => ({ ...upstreamModel, specs: [amdSpec] })) as never;
  api.nodeFacets = (async () => { throw new Error("client must not choose a card"); }) as never;
  api.nodesPage = (async () => { throw new Error("client must not choose a node"); }) as never;
  api.evaluate = (async (value) => {
    request = value as Record<string, unknown>;
    return { ok: true, selected_node: { uuid: "mixed-gfx1151" }, command: ["vllm", "server-selected"], argv: [], image: "vllm/image" };
  }) as never;
  renderDetail();
  await userEvent.setup().click(await screen.findByRole("tab", { name: "Launch Configuration" }));
  await screen.findByText(/server-selected/);
  assert.equal(request?.placement_mode, "auto");
  assert.equal(request?.template_spec_name, "amd-gfx1151");
  assert.equal(request?.node_uuid, undefined);
  assert.equal(request?.node_uuids, undefined);
});

test("detail usage opens the declared operation in Playground with template and spec identity", async () => {
  const videoSpec = {
    ...h100Spec,
    name: "video-diffusion",
    api: {
      health_endpoint: "/health",
      operations: [{
        type: "openai.video.generate", endpoint: "/v1/videos", mode: "async", request_encodings: ["json"], renderer: "video", response: "video",
        async: { id_field: "id", status_field: "status", success_statuses: ["completed"], failure_statuses: ["failed"], poll_method: "GET", poll_endpoint: "{endpoint}/{id}", content_method: "GET", content_endpoint: "{endpoint}/{id}/content", cancel_method: "DELETE", cancel_endpoint: "{endpoint}/{id}" },
        example: { request: { method: "POST", endpoint: "/v1/videos", content_type: "application/json", body: { model: "<served-model>", prompt: "hello" } }, curl: "curl video", python: "requests.post('video')" },
      }],
    },
  };
  api.inferenceTemplate = (async () => ({ ...upstreamModel, specs: [videoSpec] })) as never;
  api.detectedInferenceTemplateChips = (async () => list([])) as never;
  stubFleet([]);
  api.evaluate = (async () => ({ ok: true, command: ["python", "video.py"], argv: [], image: "video/image" })) as never;
  renderDetail();

  await screen.findByText("H100 · FP8 spec");
  await userEvent.setup().click(screen.getByRole("tab", { name: "Launch Configuration" }));
  const launch = screen.getByRole("tabpanel", { name: "Launch Configuration" });
  assert.match(within(launch).getByText("/health").closest('[role="listitem"]')!.textContent!, /Health endpoint/);
  await userEvent.setup().click(await screen.findByText("Usage and monitoring"));
  const usage = await screen.findByRole("region", { name: "Video generation" });
  assert.ok(within(usage).getByText("/v1/videos"));
  assert.ok(within(usage).getByText("Asynchronous", { exact: true }));
  assert.ok(within(usage).getByText("curl video"));
  assert.equal(within(screen.getByRole("tabpanel", { name: "Usage and monitoring" })).queryByText("/health"), null);
  await userEvent.setup().click(within(usage).getByRole("tab", { name: "Python" }));
  assert.ok(within(usage).getByText("requests.post('video')"));
  await userEvent.setup().click(screen.getByRole("tab", { name: "Usage and monitoring" }));
  const monitoring = screen.getByRole("tabpanel", { name: "Usage and monitoring" });
  assert.ok(within(monitoring).getByText("This plan has no monitoring overrides. At deployment, the platform collects metrics using the inference engine’s default rules."));
  assert.equal(within(monitoring).queryByText("/health"), null);
  assert.equal(screen.queryByText("/metrics"), null, "a health probe alone does not declare metric collection");
  assert.equal(screen.queryByRole("button", { name: "About engine metric mappings" }), null);
  await userEvent.setup().click(screen.getByRole("tab", { name: "Usage and monitoring" }));
  await userEvent.setup().click(screen.getByRole("button", { name: "Open in Playground" }));
  assert.equal((await screen.findByText("/playground/video?template_id=7&spec_source=upstream&spec=video-diffusion&operation=openai.video.generate")).textContent, "/playground/video?template_id=7&spec_source=upstream&spec=video-diffusion&operation=openai.video.generate");
});

test("mixed original model editor exposes only user-owned specs", async () => {
  const userSpec = { ...h100Spec, id: 3, source: "user", name: "my-tuned" };
  api.inferenceTemplate = (async () => ({ ...upstreamModel, specs: [h100Spec, userSpec] })) as never;
  api.detectedInferenceTemplateChips = (async () => list([])) as never;
  const requests: Array<[string, string | undefined]> = [];
  api.inferenceTemplateYAML = (async (modelID: string, specSource?: string) => {
    requests.push([modelID, specSource]);
    return serverYAML(modelID).replace("name: h100-fp8", "name: my-tuned");
  }) as never;
  renderDetail("/inference-templates/deepseek-ai/model?from=view%3Dmine");
  await screen.findAllByText("H100 · FP8 spec");
  assert.deepEqual(requests, [], "the detail page does not fetch the editor text until the editor opens");
  await userEvent.setup().click(screen.getByRole("button", { name: /Edit$/ }));
  const editor = await screen.findByRole("textbox", { name: "Edit flat YAML" });
  assert.match((editor as HTMLTextAreaElement).value, /name: my-tuned/);
  assert.doesNotMatch((editor as HTMLTextAreaElement).value, /name: h100-fp8/);
  assert.deepEqual(requests, [["deepseek-ai/model", "user"]], "an upstream template is edited through its user specs");
});

test("editor shows the server's YAML and saves it unchanged, so nothing the UI cannot model is lost", async () => {
  const custom = { ...upstreamModel, source: "user", model_id: "custom/model", specs: [{ ...h100Spec, source: "user" }] };
  api.inferenceTemplate = (async () => custom) as never;
  api.detectedInferenceTemplateChips = (async () => list([])) as never;
  const requests: Array<[string, string | undefined]> = [];
  const document = serverYAML("custom/model");
  api.inferenceTemplateYAML = (async (modelID: string, specSource?: string) => { requests.push([modelID, specSource]); return document; }) as never;
  const uploads: Array<{ name: string; type: string; text: string; overwrite?: boolean }> = [];
  api.importInferenceTemplates = (async (file: File, overwrite?: boolean) => { uploads.push({ name: file.name, type: file.type, text: await file.text(), overwrite }); return { models: 1 }; }) as never;
  renderDetail("/inference-templates/custom/model?edit=1");
  const editor = (await screen.findByRole("textbox", { name: "Edit flat YAML" })) as HTMLTextAreaElement;
  assert.equal(editor.value, document);
  assert.deepEqual(requests, [["custom/model", undefined]], "a user template is edited whole");
  await userEvent.setup().click(screen.getByRole("button", { name: /Save/ }));
  await waitFor(() => assert.equal(uploads.length, 1));
  assert.deepEqual(uploads[0], { name: "custom.yaml", type: "application/yaml", text: document, overwrite: true });
  assert.match(uploads[0].text, /runtime_weight_bytes: 12884901888/);
  assert.match(uploads[0].text, /pd_mode: vllm-nixl-ucx/);
  assert.match(uploads[0].text, /kv_bytes_per_token:/);
});

test("editor reports a failed YAML read and retries it", async () => {
  const custom = { ...upstreamModel, source: "user", model_id: "custom/model", specs: [{ ...h100Spec, source: "user" }] };
  api.inferenceTemplate = (async () => custom) as never;
  api.detectedInferenceTemplateChips = (async () => list([])) as never;
  let calls = 0;
  api.inferenceTemplateYAML = (async () => {
    calls++;
    if (calls === 1) throw new Error("catalog offline");
    return serverYAML("custom/model");
  }) as never;
  renderDetail("/inference-templates/custom/model?edit=1");
  assert.match((await screen.findByText(/Failed to load the template YAML: catalog offline/)).textContent || "", /catalog offline/);
  assert.equal(screen.queryByRole("textbox", { name: "Edit flat YAML" }) === null, true, "no editor to type into while the text is unknown");
  assert.equal((screen.getByRole("button", { name: /Save/ }) as HTMLButtonElement).disabled, true, "nothing can be saved over a template whose text was never read");
  await userEvent.setup().click(screen.getByRole("button", { name: "Retry" }));
  const editor = (await screen.findByRole("textbox", { name: "Edit flat YAML" })) as HTMLTextAreaElement;
  assert.equal(editor.value, serverYAML("custom/model"));
  assert.equal(calls, 2);
});

test("custom template editor saves flat YAML", async () => {
  const custom = { ...upstreamModel, source: "user", model_id: "custom/model", specs: [h100Spec] };
  api.inferenceTemplate = (async () => custom) as never;
  api.detectedInferenceTemplateChips = (async () => list([])) as never;
  api.inferenceTemplateYAML = (async () => serverYAML("custom/model")) as never;
  let saved = "";
  api.importInferenceTemplates = (async (file) => { saved = await file.text(); return { models: 1 }; }) as never;
  renderDetail("/inference-templates/custom/model?edit=1");
  const editor = await screen.findByRole("textbox", { name: "Edit flat YAML" });
  assert.match((editor as HTMLTextAreaElement).value, /model_id: custom\/model/);
  const user = userEvent.setup();
  await user.clear(editor);
  await user.type(editor, "models: empty");
  assert.ok((editor as HTMLTextAreaElement).value.endsWith("models: empty"));
  await userEvent.setup().click(screen.getByRole("button", { name: /Save/ }));
  await waitFor(() => assert.ok(saved.endsWith("models: empty")));
});

test("editor keeps save failures visible with a jumpable line number", async () => {
  const custom = { ...upstreamModel, source: "user", model_id: "custom/model", specs: [h100Spec] };
  api.inferenceTemplate = (async () => custom) as never;
  api.detectedInferenceTemplateChips = (async () => list([])) as never;
  api.importInferenceTemplates = (async () => {
    throw new Error("parse inference catalog YAML: yaml: unmarshal errors:\n  line 6: field enginex not found in type inferencecatalog.InferenceSpec");
  }) as never;
  renderDetail("/inference-templates/custom/model?edit=1");
  const editor = (await screen.findByRole("textbox", { name: "Edit flat YAML" })) as HTMLTextAreaElement;
  const user = userEvent.setup();
  await user.type(editor, "x");
  await userEvent.setup().click(screen.getByRole("button", { name: /Save/ }));

  const panel = await screen.findByRole("alert");
  assert.match(panel.textContent || "", /Save failed/);
  assert.match(panel.textContent || "", /field enginex not found/);
  assert.doesNotMatch(panel.textContent || "", /inferencecatalog\.InferenceSpec/, "Go type noise stays out of the user-facing panel");
  const jump = screen.getByRole("button", { name: "Line 6" });
  await userEvent.setup().click(jump);
  const line = editor.value.split("\n")[5] || "";
  assert.ok(line.includes(editor.value.slice(editor.selectionStart, editor.selectionEnd)), "the jump selects the reported line");
});

test("editor confirms before discarding unsaved changes and reset restores the saved YAML", async () => {
  const custom = { ...upstreamModel, source: "user", model_id: "custom/model", specs: [{ ...h100Spec, source: "user" }] };
  api.inferenceTemplate = (async () => custom) as never;
  api.detectedInferenceTemplateChips = (async () => list([])) as never;
  renderDetail("/inference-templates/custom/model?edit=1");
  const editor = (await screen.findByRole("textbox", { name: "Edit flat YAML" })) as HTMLTextAreaElement;
  const dialog = screen.getByRole("dialog", { name: "Edit flat YAML" });
  assert.equal(dialog.getAttribute("data-placement"), "center");
  assert.ok(dialog.contains(editor));
  const baseline = editor.value;
  const user = userEvent.setup();
  await user.type(editor, "# draft");
  assert.notEqual(editor.value, baseline);

  await user.click(screen.getByRole("button", { name: "Close" }));
  const confirmation = await screen.findByRole("dialog", { name: "Discard unsaved changes?" });
  await user.click(within(confirmation).getByRole("button", { name: "Keep editing" }));
  assert.notEqual(editor.value, baseline);
  await user.click(screen.getByRole("button", { name: "Close" }));
  await user.click(within(await screen.findByRole("dialog", { name: "Discard unsaved changes?" })).getByRole("button", { name: "Discard changes" }));

  await user.click(await screen.findByRole("button", { name: /Edit$/ }));
  const reopened = (await screen.findByRole("textbox", { name: "Edit flat YAML" })) as HTMLTextAreaElement;
  assert.notEqual(reopened.value, baseline, "reopen keeps the draft for a second look");
  await user.click(screen.getByRole("button", { name: /Reset/ }));
  await waitFor(() => assert.equal((screen.getByRole("textbox", { name: "Edit flat YAML" }) as HTMLTextAreaElement).value, baseline));

  await user.click(screen.getByRole("button", { name: "Close" }));
  await waitFor(() => assert.equal(screen.queryByRole("dialog"), null, "closing without edits returns directly to the model"));
});

test("editor saves an unchanged model_id without any overwrite confirmation", async () => {
  const custom = { ...upstreamModel, source: "user", model_id: "custom/model", specs: [{ ...h100Spec, source: "user" }] };
  api.inferenceTemplate = (async () => custom) as never;
  api.detectedInferenceTemplateChips = (async () => list([])) as never;
  const imports: string[] = [];
  api.importInferenceTemplates = (async (file) => { imports.push(await file.text()); return { models: 1 }; }) as never;
  renderDetail("/inference-templates/custom/model?edit=1");
  const editor = (await screen.findByRole("textbox", { name: "Edit flat YAML" })) as HTMLTextAreaElement;
  assert.ok(editor.value.includes('model_id: custom/model'));
  // jsdom cannot reselect text in this portal textarea, so the retargeted-id
  // confirm is covered by the yamlModelID unit tests plus the dirty-close
  // Modal plumbing; here the unchanged identity must save straight through.
  await userEvent.setup().type(editor, "# ");
  await userEvent.setup().click(screen.getByRole("button", { name: /Save/ }));
  await waitFor(() => assert.equal(imports.length, 1));
  assert.match(imports[0], /custom\/model/);
  assert.equal(screen.queryAllByText("model_id changed").length, 0, "no confirm for the loaded identity");
});

test("only the More menu exposes deletion of a user plan alongside built-ins", async () => {
  const userSpec = { ...h100Spec, id: 3, source: "user", name: "my-tuned", display_name_en: "My tuning" };
  api.inferenceTemplate = (async () => ({ ...upstreamModel, can_delete_spec: true, specs: [h100Spec, userSpec] })) as never;
  const deleted: string[][] = [];
  api.deleteInferenceTemplateSpec = async (model, name) => {
    deleted.push([model, name]);
    return { deleted: true, model_deleted: false };
  };
  const user = userEvent.setup();
  renderDetail("/inference-templates/deepseek-ai/model?from=view%3Dmine");
  await user.click(await screen.findByRole("tab", { name: "Launch Configuration" }));
  assert.equal(screen.queryByRole("button", { name: /Delete/ }), null);
  await user.click(screen.getByRole("button", { name: "More" }));
  assert.equal(screen.queryByRole("button", { name: "Delete template" }), null);
  await user.click(await screen.findByRole("button", { name: "Delete current plan" }));
  const dialog = await screen.findByRole("dialog", { name: "Delete current plan" });
  assert.match(dialog.textContent!, /My tuning/);
  assert.deepEqual(deleted, []);
  await user.click(within(dialog).getByRole("button", { name: "Delete current plan" }));
  await screen.findByText("/inference-templates?view=mine");
  assert.deepEqual(deleted, [["deepseek-ai/model", "my-tuned"]]);
});

test("whole custom template deletion requires confirmation", async () => {
  const model = { ...upstreamModel, can_delete: true, source: "user", model_id: "custom/model", specs: [{ ...h100Spec, source: "user" }] };
  api.inferenceTemplate = (async () => model) as never;
  const deleted: string[] = [];
  api.deleteInferenceTemplate = async id => {
    deleted.push(id);
    if (deleted.length === 1) throw new Error("Deployment serving pins this template");
    return { deleted: true, model_deleted: true };
  };
  renderDetail("/inference-templates/custom/model?from=org%3Dmine");
  const user = userEvent.setup();
  const remove = async () => {
    if (!screen.queryByRole("button", { name: "Delete template" })) {
      await user.click(await screen.findByRole("button", { name: "More" }));
    }
    await user.click(await screen.findByRole("button", { name: "Delete template" }));
  };
  await remove();
  let dialog = await screen.findByRole("dialog", { name: "Delete template" });
  assert.match(dialog.textContent || "", /DeepSeek Model.*cannot be undone/);
  assert.doesNotMatch(dialog.textContent || "", /specs|plans/);
  assert.equal(screen.queryByRole("button", { name: "Delete current plan" }), null);
  await user.click(within(dialog).getByRole("button", { name: "Cancel" }));
  await waitFor(() => assert.equal(screen.queryByRole("dialog", { name: "Delete template" }) === null, true));
  assert.deepEqual(deleted, []);
  await remove();
  dialog = await screen.findByRole("dialog", { name: "Delete template" });
  await user.click(within(dialog).getByRole("button", { name: "Delete template" }));
  assert.match((await within(dialog).findByRole("alert")).textContent || "", /Deployment serving/);
  await user.click(within(dialog).getByRole("button", { name: "Delete template" }));
  await screen.findByText("/inference-templates?org=mine");
  assert.deepEqual(deleted, ["custom/model", "custom/model"]);
});

test("whole-template deletion is hidden unless the detail response grants it", async () => {
  const userSpec = { ...h100Spec, source: "user", name: "tuned" };
  for (const permission of [{ can_delete: false }, {}]) {
    api.inferenceTemplate = (async () => ({ ...upstreamModel, source: "user", specs: [userSpec], ...permission })) as never;
    renderDetail();
    await userEvent.setup().click(await screen.findByRole("tab", { name: "Launch Configuration" }));
    assert.equal(screen.queryByRole("button", { name: /Delete/ }), null);
    assert.equal(screen.queryByRole("tab", { name: /More Plans/ }), null);
    await userEvent.setup().click(screen.getByRole("button", { name: "More" }));
    await screen.findByRole("button", { name: "Clone" });
    assert.equal(screen.queryByRole("button", { name: /Delete/ }), null);
    cleanup();
  }
});

test("clone requires the chosen source when two installed specs share a name", async () => {
  const local = { ...h100Spec, id: 3, source: "user", catalog_channel: "nightly", catalog_version: "v2" };
  const mixed = { ...upstreamModel, export_single_only: true, specs: [h100Spec, local] };
  const copy = { ...upstreamModel, source: "user", model_id: "deepseek-ai/model-copy", specs: [local] };
  api.inferenceTemplate = (async (id: string) => (id === copy.model_id ? copy : mixed)) as never;
  api.detectedInferenceTemplateChips = (async () => list([])) as never;
  const calls: unknown[][] = [];
  api.cloneInferenceTemplate = async (id, _name, _title, spec) => {
    calls.push([id, spec?.name, spec?.source]);
    return copy as never;
  };
  renderCatalogFlow("/inference-templates/deepseek-ai/model");
  const user = userEvent.setup();
  await user.click(await screen.findByRole("button", { name: "Clone" }));
  assert.equal(calls.length, 0);
  assert.equal((await screen.findAllByRole("menuitem", { name: /Built-in.*h100-fp8/ })).length, 1);
  await user.click(await screen.findByRole("menuitem", { name: /User.*h100-fp8.*nightly/ }));
  await screen.findByRole("textbox", { name: "Edit flat YAML" });
  assert.deepEqual(calls, [[upstreamModel.model_id, "h100-fp8", "user"]]);
});

test("clone opens the editor without a remount via edit=1", async () => {
  const copy = { ...upstreamModel, source: "user", model_id: "deepseek-ai/model-copy", specs: [{ ...h100Spec, source: "user" }] };
  api.inferenceTemplate = (async (id) => (id === copy.model_id ? copy : upstreamModel)) as never;
  api.detectedInferenceTemplateChips = (async () => list([])) as never;
  api.cloneInferenceTemplate = (async () => copy) as never;
  renderCatalogFlow("/inference-templates/deepseek-ai/model");
  await screen.findAllByText("H100 · FP8 spec");
  await userEvent.setup().click(screen.getByRole("button", { name: /Clone/ }));
  const editor = await screen.findByRole("textbox", { name: "Edit flat YAML" });
  assert.match((editor as HTMLTextAreaElement).value, /model_id: deepseek-ai\/model-copy/);
});

// The warnings an import returns for a template that was accepted (callable
// spec without api.metrics): shown as one non-blocking alert, text keyed by
// code with the params interpolated, English fallback for a code the console
// does not know.
const metricsWarning = {
  code: "CATALOG_CALLABLE_METRICS_UNDECLARED",
  error: "Callable spec serve of acme/adapter declares no api.metrics.",
  params: { model_id: "acme/adapter", spec: "serve" },
};
const futureWarning = { code: "CATALOG_SOMETHING_NEW", error: "A check this console has no text for yet.", params: { spec: "serve" } };

test("template warnings render localized text per code with params, and fall back to the server's English", async () => {
  const { container } = render(<I18nextProvider i18n={i18n}><TemplateWarnings warnings={[metricsWarning, futureWarning]} /></I18nextProvider>);
  const alert = screen.getByRole("alert");
  assert.match(alert.textContent || "", /Imported, with 2 things to check/);
  const items = within(alert).getAllByRole("listitem").map((item) => item.textContent);
  assert.match(items[0] || "", /Spec "serve" of acme\/adapter runs the callable engine but declares no api\.metrics/);
  assert.equal(items[1], "A check this console has no text for yet.", "an unknown code shows the server's English text");
  cleanup();
  const empty = render(<I18nextProvider i18n={i18n}><TemplateWarnings warnings={[]} /></I18nextProvider>);
  assert.equal(empty.container.innerHTML, "", "no warnings render nothing");
  assert.equal(container.innerHTML, "");
});

test("template warnings close from their own button when the page lets them", async () => {
  let closed = 0;
  render(<I18nextProvider i18n={i18n}><TemplateWarnings warnings={[metricsWarning]} onClose={() => { closed++; }} /></I18nextProvider>);
  const close = within(screen.getByRole("alert")).getByRole("button", { name: "Close" });
  close.focus();
  fireEvent.click(close);
  assert.equal(closed, 1);
  cleanup();
  render(<I18nextProvider i18n={i18n}><TemplateWarnings warnings={[metricsWarning]} /></I18nextProvider>);
  assert.equal(within(screen.getByRole("alert")).queryByRole("button"), null, "without onClose there is nothing to close");
  cleanup();
});

test("template warnings read in Chinese with the same params", async () => {
  const zh = createInstance();
  await zh.use(initReactI18next).init({
    lng: "zh", fallbackLng: "zh",
    resources: { zh: { inferenceTemplates: JSON.parse(fs.readFileSync(new URL("../src/i18n/locales/zh/inferenceTemplates.json", import.meta.url), "utf8")) } },
    defaultNS: "inferenceTemplates", interpolation: { escapeValue: false },
  });
  render(<I18nextProvider i18n={zh}><TemplateWarnings warnings={[metricsWarning, { code: "CATALOG_HEALTH_ENDPOINT_UNDECLARED", error: "x", params: { model_id: "acme/adapter", spec: "serve" } }]} /></I18nextProvider>);
  const alert = screen.getByRole("alert");
  assert.match(alert.textContent || "", /已导入，有 2 项需要确认/);
  const items = within(alert).getAllByRole("listitem").map((item) => item.textContent || "");
  assert.match(items[0], /acme\/adapter 的方案“serve”使用 callable 引擎但没有声明 api\.metrics/);
  assert.match(items[1], /没有声明 api\.health_endpoint/);
});

test("importing a template shows its warnings after the import settles and the alert can be dismissed by keyboard", async () => {
  api.inferenceTemplates = (async () => ({ items: [], page: 1, page_size: 200, total: 0 })) as never;
  api.detectedInferenceTemplateChips = (async () => list([])) as never;
  api.inferenceTemplateChips = (async () => list([])) as never;
  let finish!: (value: unknown) => void;
  api.importInferenceTemplates = (() => new Promise((resolve) => { finish = resolve; })) as never;
  const { container } = renderList();
  await screen.findByText("No models match the filters");
  const input = container.querySelector('input[type="file"]') as HTMLInputElement;
  await userEvent.setup().upload(input, new File(["models: []"], "catalog.yaml", { type: "application/yaml" }));
  await waitFor(() => assert.equal(typeof finish, "function"));
  assert.equal(screen.queryByText(/things? to check/) === null, true, "nothing to show while the import is in flight");
  finish({ models: 1, package_digest: "", warnings: [metricsWarning] });
  const alert = await screen.findByRole("alert");
  assert.match(alert.textContent || "", /Imported, with 1 thing to check/);
  assert.match(alert.textContent || "", /declares no api\.metrics/);
  const close = within(alert).getByRole("button", { name: /close/i });
  close.focus();
  await userEvent.setup().keyboard("{Enter}");
  await waitFor(() => assert.equal(screen.queryByText(/thing to check/) === null, true));
});

test("importing a clean template, or one the server rejects, shows no warnings alert", async () => {
  api.inferenceTemplates = (async () => ({ items: [], page: 1, page_size: 200, total: 0 })) as never;
  api.detectedInferenceTemplateChips = (async () => list([])) as never;
  api.inferenceTemplateChips = (async () => list([])) as never;
  api.importInferenceTemplates = (async () => ({ models: 1, package_digest: "" })) as never;
  const { container } = renderList();
  await screen.findByText("No models match the filters");
  const input = container.querySelector('input[type="file"]') as HTMLInputElement;
  await userEvent.setup().upload(input, new File(["models: []"], "catalog.yaml", { type: "application/yaml" }));
  assert.ok((await screen.findAllByText("Templates imported")).length > 0);
  assert.equal(screen.queryByText(/to check/) === null, true);
  api.importInferenceTemplates = (async () => { throw new Error("model acme/x spec s has invalid thing"); }) as never;
  await userEvent.setup().upload(input, new File(["models: []"], "catalog.yaml", { type: "application/yaml" }));
  assert.ok(await screen.findByText(/invalid thing/));
  assert.equal(screen.queryByText(/to check/) === null, true);
});

test("saving a template in the editor shows the warnings the import returned", async () => {
  const custom = { ...upstreamModel, source: "user", model_id: "custom/model", specs: [{ ...h100Spec, source: "user" }] };
  api.inferenceTemplate = (async () => custom) as never;
  api.detectedInferenceTemplateChips = (async () => list([])) as never;
  api.importInferenceTemplates = (async () => ({ models: 1, warnings: [metricsWarning] })) as never;
  renderDetail("/inference-templates/custom/model?edit=1");
  await screen.findByRole("textbox", { name: "Edit flat YAML" });
  await userEvent.setup().click(screen.getByRole("button", { name: /Save/ }));
  const alert = await screen.findByText(/Imported, with 1 thing to check/);
  assert.match(alert.closest("[role=alert]")?.textContent || "", /Spec "serve" of acme\/adapter/);
});


test("a hypothetical AMD chip retains its architecture selector", async () => {
  api.inferenceTemplates = (async () => ({ items: [], page: 1, page_size: 200, total: 0 })) as never;
  api.detectedInferenceTemplateChips = (async () => list([])) as never;
  api.inferenceTemplateChips = (async () => list([{ vendor: "amd", name: "AMD Radeon 8060S", display_name: "Radeon 8060S · gfx1151", category: "workstation-consumer", architecture: "RDNA 3.5", arch_id: "gfx1151" }])) as never;
  render(<I18nextProvider i18n={i18n}><MemoryRouter><InferenceTemplatesPage /></MemoryRouter></I18nextProvider>);
  fireEvent.click(await screen.findByRole("button", { name: /Manage watched chips/ }));
  const dialog = await screen.findByRole("dialog", { name: "Manage watched chips" });
  await userEvent.setup().click(within(dialog).getByRole("checkbox", { name: /gfx1151/ }));
  fireEvent.click(within(dialog).getByRole("button", { name: "Save", exact: true }));
  const { loadHypotheticalChips } = await import("../src/pages/InferenceTemplatesPage.tsx");
  await waitFor(() => assert.equal(loadHypotheticalChips().some((chip) => chip.vendor === "amd" && chip.arch_id === "gfx1151"), true));
});


test("an online W7900 replaces the matching static chip without hiding other gfx1100 models", async (t) => {
  api.inferenceTemplates = (async () => ({ items: [], page: 1, page_size: 200, total: 0 })) as never;
  const w7900 = { vendor: "amd", key: "v1~amd~cmFkZW9uIHBybyB3NzkwMA~~gfx1100", display_name: "Radeon PRO W7900 · gfx1100", arch_id: "gfx1100" };
  api.detectedInferenceTemplateChips = (async () => list([{ ...w7900, name: "Radeon PRO W7900" }])) as never;
  const staticW7900 = { ...w7900, name: "AMD Radeon PRO W7900", category: "workstation-consumer", architecture: "RDNA 3", aliases: ["W7900"] };
  const saved = { vendor: staticW7900.vendor, name: staticW7900.name, arch_id: staticW7900.arch_id };
  const storageKey = "gpuworks.inferenceTemplates.hypotheticalChips";
  localStorage.setItem(storageKey, JSON.stringify([saved]));
  const resolveChip = t.mock.method(api, "resolveInferenceTemplateChip", async (params) => {
    if (!params) return { status: "profiles", vendor_profiles: [] } as const;
    return { status: "detected_duplicate", suggested_chip: staticW7900, suggested_detected: true } as const;
  });
  api.inferenceTemplateChips = (async () => list([
    staticW7900,
    { vendor: "amd", key: "v1~amd~cmFkZW9uIHJ4IDc5MDAgeHR4~~gfx1100", name: "AMD Radeon RX 7900 XTX", display_name: "Radeon RX 7900 XTX · gfx1100", category: "workstation-consumer", architecture: "RDNA 3", arch_id: "gfx1100" },
  ])) as never;
  renderList();
  const user = userEvent.setup();
  await user.click(await screen.findByRole("button", { name: "Manage watched chips" }));
  const picker = within(await screen.findByRole("dialog", { name: "Manage watched chips" }));
  const otherModel = await picker.findByRole("checkbox", { name: /RX 7900 XTX/ });
  assert.equal(picker.getAllByRole("checkbox", { name: /W7900/ }).length, 1);
  assert.equal(picker.getByRole("checkbox", { name: /W7900/ }).getAttribute("aria-disabled"), "true");
  assert.equal(otherModel.getAttribute("aria-disabled") === "true", false);
  assert.deepEqual(resolveChip.mock.calls[0]?.arguments, [{ ...saved, cc: undefined }]);
  const watched = JSON.parse(localStorage.getItem(storageKey) ?? "[]");
  assert.equal(watched.length, 1);
  assert.equal(watched[0].key, w7900.key);
});

test("chip filtering sends architecture to the server and accepts Go-only predicate syntax", async () => {
  let requested: Record<string, string[]> | undefined;
  const model = { ...upstreamModel, display_title: "Go regex model", specs: [{ ...h100Spec, gpus: { vendor: "amd", name: "(?i)radeon", arch_id: "gfx1151" } }] };
  api.inferenceTemplates = (async (query) => {
    requested = query.extra;
    return { items: [model], page: 1, page_size: 200, total: 1 };
  }) as never;
  api.detectedInferenceTemplateChips = (async () => list([{ vendor: "amd", name: "Radeon 8060S", display_name: "Radeon 8060S · gfx1151", arch_id: "gfx1151" }])) as never;
  api.inferenceTemplateChips = (async () => list([])) as never;
  renderList();
  await screen.findByText("Go regex model");
  await userEvent.setup().click(screen.getByRole("button", { name: "Radeon 8060S · gfx1151" }));
  await waitFor(() => assert.deepEqual(requested, { gpu: ["Radeon 8060S"], vendor: ["amd"], arch_id: ["gfx1151"] }));
  assert.equal((await screen.findByText("Go regex model")).textContent, "Go regex model");
});

test("chip query failure does not show unfiltered models as compatible", async () => {
  api.inferenceTemplates = (async (query) => {
    if (query.extra?.gpu) throw new Error("hardware query failed");
    return { items: [upstreamModel], page: 1, page_size: 200, total: 1 };
  }) as never;
  api.detectedInferenceTemplateChips = (async () => list([{ vendor: "nvidia", name: "H100", cc: "9.0" }])) as never;
  api.inferenceTemplateChips = (async () => list([])) as never;
  renderList();
  await screen.findByText("DeepSeek Model");
  await userEvent.setup().click(screen.getByRole("button", { name: "H100" }));
  await screen.findByText(/hardware query failed/);
  assert.equal(screen.queryByText("DeepSeek Model") === null, true);
});

test("detail displays server support warnings and preferred engine without re-evaluating predicates", async () => {
  api.inferenceTemplate = (async () => ({ ...upstreamModel,
    detected_support: { preferred_engine: "sglang", warnings: [{ reason: "server unsupported rule", quantization: "fp8", alternative_available: true }] },
  })) as never;
  api.detectedInferenceTemplateChips = (async () => { throw new Error("detail must use server support projection"); }) as never;
  renderDetail();
  assert.equal((await screen.findByText("910B (A2) · INT8 W8A8 spec")).textContent, "910B (A2) · INT8 W8A8 spec");
  assert.ok(screen.getByText("server unsupported rule"));
  assert.ok(screen.getByText(i18n.t("flat.alternativeAvailable")));
});

test("removing the selected hypothetical chip clears its filter, persists removal, and preserves detected chips", async () => {
  const hypothetical = { vendor: "amd", name: "AMD Radeon 8060S", display_name: "Radeon 8060S · gfx1151", arch_id: "gfx1151" };
  localStorage.setItem("gpuworks.inferenceTemplates.hypotheticalChips", JSON.stringify([hypothetical]));
  api.inferenceTemplates = (async () => list([upstreamModel])) as never;
  api.detectedInferenceTemplateChips = (async () => list([{ vendor: "nvidia", name: "NVIDIA H100", display_name: "H100", cc: "9.0" }])) as never;
  api.inferenceTemplateChips = (async () => list([])) as never;
  renderList();
  await screen.findByText("DeepSeek Model");
  const user = userEvent.setup();
  await user.click(screen.getByRole("button", { name: /Radeon 8060S/ }));
  assert.ok(screen.getByRole("button", { name: /Filters.*8060S/ }));
  await user.click(screen.getByRole("button", { name: "Manage watched chips", exact: true }));
  const picker = within(screen.getByRole("dialog", { name: "Manage watched chips" }));
  assert.equal(picker.getByRole("checkbox", { name: /H100/ }).getAttribute("aria-disabled"), "true");
  await user.click(picker.getByRole("button", { name: "AMD", exact: true }));
  await user.click(picker.getByRole("checkbox", { name: /gfx1151/ }));
  await user.click(picker.getByRole("button", { name: "Save" }));
  await waitFor(() => assert.ok(screen.queryByRole("dialog", { name: "Manage watched chips" }) === null));
  assert.deepEqual(JSON.parse(localStorage.getItem("gpuworks.inferenceTemplates.hypotheticalChips")!), []);
  assert.ok(screen.queryByRole("button", { name: /8060S/ }) === null);
  assert.ok(screen.getByRole("button", { name: "Filters", exact: true }));
  assert.ok(screen.getByRole("button", { name: "H100", exact: true }));
  cleanup();
  renderList();
  await screen.findByText("DeepSeek Model");
  assert.ok(screen.queryByRole("button", { name: /8060S/ }) === null);
  assert.ok(screen.getByRole("button", { name: "H100", exact: true }));
});

test("unwatching a custom chip removes it from the filter bar while keeping it in the picker until explicitly deleted", async () => {
  const customChip = {
    key: "v1~ascend~OTEwYzM~~",
    vendor: "ascend",
    name: "910C3",
    display_name: "910C3",
    source: "custom" as const,
  };
  localStorage.setItem("gpuworks.inferenceTemplates.hypotheticalChips", JSON.stringify([customChip]));
  api.inferenceTemplates = (async () => list([upstreamModel])) as never;
  api.detectedInferenceTemplateChips = (async () => list([])) as never;
  api.inferenceTemplateChips = (async () => list([
    { key: "v1~ascend~OTEwYg~~", vendor: "ascend", name: "Ascend 910B", display_name: "910B", category: "domestic", architecture: "Ascend" },
  ])) as never;
  renderList();
  await screen.findByText("DeepSeek Model");
  assert.ok(screen.getByRole("button", { name: "910C3" }));

  const user = userEvent.setup();
  // Unwatch 910C3 and save -> disappears from filter bar, stays in customChips storage.
  await user.click(screen.getByRole("button", { name: "Manage watched chips", exact: true }));
  const picker1 = within(screen.getByRole("dialog", { name: "Manage watched chips" }));
  await user.click(picker1.getByRole("checkbox", { name: /910C3/ }));
  await user.click(picker1.getByRole("button", { name: "Save", exact: true }));
  await waitFor(() => assert.equal(screen.queryByRole("dialog", { name: "Manage watched chips" }), null));
  assert.equal(screen.queryByRole("button", { name: "910C3" }), null);
  assert.deepEqual(JSON.parse(localStorage.getItem("gpuworks.inferenceTemplates.hypotheticalChips")!), []);
  assert.equal(JSON.parse(localStorage.getItem("gpuworks.inferenceTemplates.customChips")!).length, 1);

  // Reopen picker -> 910C3 is still present (unchecked) and can be explicitly deleted.
  await user.click(screen.getByRole("button", { name: "Manage watched chips", exact: true }));
  const picker2 = within(screen.getByRole("dialog", { name: "Manage watched chips" }));
  assert.equal(picker2.getByRole("checkbox", { name: /910C3/ }).getAttribute("aria-checked"), "false");
  await user.click(picker2.getByRole("button", { name: "Delete 910C3" }));
  await user.click(picker2.getByRole("button", { name: "Save", exact: true }));
  await waitFor(() => assert.equal(screen.queryByRole("dialog", { name: "Manage watched chips" }), null));
  assert.deepEqual(JSON.parse(localStorage.getItem("gpuworks.inferenceTemplates.customChips")!), []);

  // Reopen picker again -> 910C3 is completely gone.
  await user.click(screen.getByRole("button", { name: "Manage watched chips", exact: true }));
  const picker3 = within(screen.getByRole("dialog", { name: "Manage watched chips" }));
  assert.equal(picker3.queryByRole("checkbox", { name: /910C3/ }), null);
});

test("saved custom chips promoted into the official catalog are pruned on load, and shared ?chip= resolves unwatched custom chips", async () => {
  const promotedH20 = {
    key: "v1~nvidia~aDIw~9~",
    vendor: "nvidia",
    name: "NVIDIA H20",
    display_name: "H20",
    cc: "9",
    source: "custom" as const,
  };
  const unwatchedCustom = {
    key: "v1~ascend~OTEwYzM~~",
    vendor: "ascend",
    name: "910C3",
    display_name: "910C3",
    source: "custom" as const,
  };
  localStorage.setItem("gpuworks.inferenceTemplates.customChips", JSON.stringify([promotedH20, unwatchedCustom]));
  api.inferenceTemplates = (async () => list([upstreamModel])) as never;
  api.detectedInferenceTemplateChips = (async () => list([])) as never;
  api.inferenceTemplateChips = (async () => list([
    { key: "v1~nvidia~aDIw~9~", vendor: "nvidia", name: "NVIDIA H20", display_name: "H20", cc: 9, category: "data-center", architecture: "Hopper" },
  ])) as never;

  renderCatalogFlow("/inference-templates?chip=" + encodeURIComponent(unwatchedCustom.key));
  await screen.findByText("DeepSeek Model");
  assert.ok(await screen.findByRole("button", { name: "910C3" }), "shared ?chip= should show unwatched saved custom chip pill");
  assert.equal(localStorage.getItem("gpuworks.inferenceTemplates.hypotheticalChips"), null);
  const prunedCustom = JSON.parse(localStorage.getItem("gpuworks.inferenceTemplates.customChips")!);
  assert.deepEqual(prunedCustom.map((c: { key: string }) => c.key), [unwatchedCustom.key]);
});

test("empty detail tabs keep the same compact illustration and explain what each tab lacks", async () => {
  api.inferenceTemplate = (async () => ({ ...upstreamModel, specs: [ascendSpec] })) as never;
  api.evaluate = (async () => ({ ok: true, argv: [] })) as never;
  renderDetail();
  const user = userEvent.setup();
  await user.click(await screen.findByRole("tab", { name: "Launch Configuration" }));
  for (const [tab, message] of [
    ["Usage and monitoring", "This spec has no Playground operation"],
    ["Usage and monitoring", "This plan has no monitoring overrides. At deployment, the platform collects metrics using the inference engine’s default rules."],
    ["Overview", "This model does not include a localized guide"],
  ]) {
    await user.click(screen.getByRole("tab", { name: tab, exact: true }));
    const description = within(screen.getByRole("tabpanel")).getByText(message);
    const empty = description.closest('[data-slot="empty"][data-density="compact"][data-scope="inline"]');
    assert.equal(description.getAttribute("data-slot"), "empty-description", tab);
    assert.ok(empty?.querySelector('[data-slot="empty-illustration"][data-variant="general"]'), tab);
  }
});

test("mapping-only and empty contracts never imply an engine endpoint, format or port", async () => {
  for (const [apiFields, table] of [
    [{ metrics: { map: { queued: "requests_waiting" } } }, "Engine metric mappings"],
    [{ request_stats: { prefill: "prefill_seconds" } }, "Per-request statistic mappings"],
    [{ metrics: { map: {} }, request_stats: {} }, null],
  ] as const) {
    api.inferenceTemplate = (async () => ({ ...upstreamModel, specs: [{ ...h100Spec, api: { ...h100Spec.api, ...apiFields } }] })) as never;
    api.evaluate = (async () => ({ ok: true, argv: [] })) as never;
    renderDetail();
    const user = userEvent.setup();
    await user.click(await screen.findByRole("tab", { name: "Launch Configuration" }));
    await user.click(screen.getByRole("tab", { name: "Usage and monitoring" }));
    const panel = within(screen.getByRole("tabpanel", { name: "Usage and monitoring" }));
    if (table) assert.ok(panel.getByRole("table", { name: table }));
    else assert.ok(panel.getByText(/inference engine’s default rules/));
    assert.equal(panel.queryAllByRole("region", { name: /Metric collection|Metrics endpoint/ }).length, 0);
    assert.equal(panel.queryByText("/metrics"), null);
    cleanup();
  }
});

test("spec details keep declared monitoring, packaged files and component weights with their own spec", async () => {
  const primary = { name: "main", role: "primary", mount_path: "/model", weight_bytes: 4096, weights: { quantization: "fp8", sources: h100Spec.weight_sources } };
  const rich = {
    ...h100Spec,
    api: {
      ...h100Spec.api,
      health_endpoint: "/ready",
      metrics: { endpoint: "/internal/metrics", port: "separate", inherit: "vllm", map: { "engine:queue": "queue_depth" } },
      request_stats: { "timings.prefill_ms": { to: "prefill_seconds", scale: 0.001 } },
    },
    assets: [
      { file: "assets/config.yaml", sha256: "ab".repeat(32), unpack_to: "/weights/config.yaml" },
      { file: "patches/config.yaml", sha256: "cd".repeat(32), size_bytes: 2048 },
    ],
    components: [
      primary,
      { name: "draft", role: "speculative_draft", model_id: "org/draft", mount_path: "/draft", weight_bytes: 2048, weights: { sources: [{ provider: "local", repo_id: "draft-copy" }] } },
      ...["encoder", "vocoder"].map(name => ({ name, role: "auxiliary", mount_path: "/" + name, weight_bytes: 1024, weights: { sources: [] } })),
    ],
  };
  const primaryOnly = { ...h100Spec, id: 10, name: "primary-only", display_name_en: "Primary only", components: [primary], api: { ...h100Spec.api, metrics: { format: "json" } } };
  api.inferenceTemplate = (async () => ({
    ...upstreamModel, architecture: "FullArchitectureForCausalLM", parameter_count: "32B (3B active)",
    release_date: "2026-08-10", specs: [rich, primaryOnly, { ...h100Spec, id: 9, name: "other", display_name_en: "Other spec" }],
  })) as never;
  api.evaluate = (async () => ({ ok: true, argv: [] })) as never;
  renderDetail();
  await screen.findByText("FullArchitectureForCausalLM");
  assert.ok(screen.getByText("32B (3B active)"));
  assert.ok(screen.getByText("2026-08-10"));
  const user = userEvent.setup();
  const open = async (name: string) => {
    await user.click(screen.getByRole("tab", { name: /More Plans/ }));
    await user.click(await screen.findByRole("link", { name: new RegExp(name) }));
    await user.click(screen.getByRole("tab", { name: "Launch Configuration" }));
  };
  await user.click(screen.getByRole("tab", { name: "Launch Configuration" }));
  assert.ok(within(screen.getByRole("tabpanel", { name: "Launch Configuration" })).getByText("/ready"));
  await user.click(screen.getByRole("tab", { name: "Usage and monitoring" }));
  assert.ok(await screen.findByRole("heading", { name: "Chat", exact: true }));
  assert.equal(within(screen.getByRole("tabpanel", { name: "Usage and monitoring" })).queryByText("/ready"), null);
  const chat = within(screen.getByRole("region", { name: "Chat" }));
  assert.ok(chat.getByText("Synchronous", { exact: true }));
  assert.ok(chat.getByText("/v1/chat/completions", { exact: true }));
  assert.equal(chat.queryByText("JSON", { exact: true }), null, "the usage summary only labels the mode and endpoint");
  await user.click(screen.getByRole("tab", { name: "Usage and monitoring" }));
  const endpoints = await screen.findByRole("region", { name: "Metrics endpoint" });
  assert.ok(within(endpoints).getByText("/internal/metrics"));
  assert.equal(within(screen.getByRole("tabpanel", { name: "Usage and monitoring" })).queryByText("/ready"), null);
  assert.ok(within(endpoints).getByText("Separate metrics port"));
  assert.ok(within(endpoints).getByText("Inherits vllm mappings"));
  assert.ok(screen.getByText("queue_depth"));
  const readHint = async (button: HTMLElement) => {
    await user.hover(button);
    const text = (await screen.findByRole("tooltip")).textContent!;
    await user.unhover(button);
    await waitFor(() => assert.equal(screen.queryByRole("tooltip"), null));
    return text;
  };
  assert.equal(within(endpoints).queryByText("Metrics format"), null);
  assert.equal(within(endpoints).queryByRole("button", { name: "About the metrics format" }), null);
  for (const [tableName, titleHelpLabel, sourceExample, targetExample, scaleExample] of [
    ["Engine metric mappings", "About engine metric mappings", "tensorfold:requests_waiting", "requests_waiting", "0.01"],
    ["Per-request statistic mappings", "About per-request statistic mappings", "tensorfold.prefill_s", "prefill_seconds", "0.001"],
  ]) {
    const overview = await readHint(screen.getByRole("button", { name: titleHelpLabel }));
    assert.doesNotMatch(overview, /Scale|Prometheus|JSON|0\.0/);
    const table = within(screen.getByRole("table", { name: tableName }));
    for (const [column, example] of [["Source field", sourceExample], ["Platform metric", targetExample], ["Scale", scaleExample]]) {
      const header = table.getByRole("columnheader", { name: column, exact: true });
      const hint = await readHint(within(header).getByRole("button", { name: `About ${column} in ${tableName}` }));
      assert.ok(hint.includes(example), `${tableName} / ${column}`);
    }
  }
  assert.match(screen.getByText("timings.prefill_ms").closest("tr")!.textContent!, /prefill_seconds.*0\.001/);
  await user.click(screen.getByRole("tab", { name: "Launch Configuration" }));
  const detailItem = (label: string) => screen.getByText(label, { selector: '[data-slot="detail-list-label"]' }).closest<HTMLElement>('[role="listitem"]')!;
  const dependencyToggle = (label: string) => within(detailItem(label)).getByRole("button");
  const runtime = within(screen.getByRole("tabpanel", { name: "Launch Configuration" }));
  const section = runtime.getByRole("region", { name: "Packaged files" });
  const command = runtime.getByLabelText(i18n.t("flat.commandPreview", { ns: "inferenceTemplates" }), { selector: "pre" });
  assert.ok(command.compareDocumentPosition(section) & command.DOCUMENT_POSITION_FOLLOWING, "packaged files follow the evaluated command");
  const file = within(section).getByRole("table", { name: "Packaged files" });
  const list = within(file);
  assert.deepEqual(list.getAllByRole("columnheader").map(header => header.textContent), ["File path", "File size", "SHA-256", "Extraction path"]);
  const rows = list.getAllByRole("row").slice(1);
  assert.deepEqual(rows.map(row => within(row).getAllByRole("cell").map(cell => cell.textContent)), [
    ["assets/config.yaml", "—", "ab".repeat(32), "/weights/config.yaml"],
    ["patches/config.yaml", "2.0 KiB", "cd".repeat(32), "—"],
  ]);
  assert.equal(runtime.queryByText("Primary model", { selector: '[data-slot="detail-list-label"]' }), null);
  const sources = detailItem("Model weights");
  const source = within(sources).getByRole("link", { name: "huggingface:deepseek-ai" });
  assert.equal(source.getAttribute("href"), "https://huggingface.co/deepseek-ai/model");
  assert.ok(within(sources).getByRole("button", { name: /deepseek-ai\/model/ }));
  assert.equal(dependencyToggle("Draft model").getAttribute("aria-expanded"), "false");
  assert.equal(screen.queryByRole("list", { name: "Draft model · draft" }), null);
  await user.click(dependencyToggle("Draft model"));
  assert.equal(runtime.getAllByText("draft", { exact: true }).length, 1);
  assert.equal(runtime.queryByRole("heading", { name: /draft/i }), null);
  const component = screen.getByRole("list", { name: "Draft model · draft" });
  assert.equal(within(component).getByText("Model ID").nextElementSibling?.textContent, "org/draft");
  assert.ok(within(component).getByText("draft-copy"));
  assert.ok(within(component).getByText("2.0 KiB"));
  const auxiliary = dependencyToggle("Auxiliary model");
  assert.equal(auxiliary.getAttribute("aria-expanded"), "false");
  assert.ok(within(detailItem("Auxiliary model")).getByText("2 models"));
  await user.click(auxiliary);
  for (const name of ["encoder", "vocoder"]) {
    assert.ok(runtime.getByRole("heading", { name, exact: true }));
    const detail = screen.getByRole("list", { name: `Auxiliary model · ${name}` });
    assert.ok(within(detail).getByText("/" + name));
  }
  await open("Primary only");
  const only = within(screen.getByRole("tabpanel", { name: "Launch Configuration" }));
  assert.ok(only.getByText("Model weights"));
  assert.equal(only.queryByRole("button", { name: "Show details" }), null);
  await user.click(screen.getByRole("tab", { name: "Usage and monitoring" }));
  const jsonCollection = within(screen.getByRole("region", { name: "Metric collection" }));
  assert.ok(jsonCollection.getByText("JSON"));
  assert.equal(jsonCollection.queryByText("/metrics"), null);
  assert.equal(jsonCollection.queryByText("Shares inference API port"), null);
  assert.equal(jsonCollection.queryByText(/^Inherits /), null);
  assert.match(await readHint(jsonCollection.getByRole("button", { name: "About the metrics format" })), /JSON/);
  await open("Other spec");
  await user.click(screen.getByRole("tab", { name: "Launch Configuration" }));
  assert.equal(within(screen.getByRole("tabpanel", { name: "Launch Configuration" })).queryByText("Health endpoint"), null);
  await user.click(screen.getByRole("tab", { name: "Usage and monitoring" }));
  assert.ok(await screen.findByText("This plan has no monitoring overrides. At deployment, the platform collects metrics using the inference engine’s default rules."));
  assert.equal(within(screen.getByRole("tabpanel")).queryByText("/ready"), null);
  assert.equal(within(screen.getByRole("tabpanel")).queryByText("/internal/metrics"), null);
  await user.click(screen.getByRole("tab", { name: "Launch Configuration" }));
  assert.equal(screen.queryByRole("region", { name: "Packaged files" }), null);
  assert.equal(screen.queryByText("Draft model", { selector: '[data-slot="detail-list-label"]' }), null);
});

test("an imported original isolates actions and related services from other specs", async t => {
  const copy = { copy_id: "B", plan_id: "P", hub: "flitai", release_id: "R", version: "v1", publisher_id: "publisher",
    file_sha: "f", manifest_sha: "m", source: "official", model_key: upstreamModel.model_id, template_id: upstreamModel.id,
    revision: 4, spec_name: "Original", local_spec_name: "opaque", can_deploy: true };
  const managed = { ...h100Spec, name: "opaque", source: "community" };
  api.inferenceTemplates = (async () => list([{ ...upstreamModel, specs: [managed, { ...h100Spec, source: "user" }] }])) as never;
  api.detectedInferenceTemplateChips = (async () => list([])) as never;
  api.inferenceTemplateChips = (async () => list([])) as never;
  t.mock.method(api.community, "copies", async () => list([copy]));
  t.mock.method(api.community, "original", async () => list([{ ...copy, revoked: true }]));
  t.mock.method(api, "deployments", async () => list(["user", "community"].map((source, id) => ({
    id, name: source + "-service", template_id: copy.template_id, template_spec_source: source,
    template_spec_name: "opaque", ready_replicas: 1, replicas: 1,
  }))));
  const user = userEvent.setup();
  renderList("mine", false, "user");
  await user.click(await screen.findByRole("button", { name: "Original" }));
  await screen.findByRole("heading", { name: "Original" });
  assert.equal(screen.queryAllByRole("dialog").length, 0);
  assert.equal(screen.queryAllByRole("button", { name: /Deploy|Edit|More|Copy to private templates/ }).length, 0);
  assert.ok(screen.getByRole("tab", { name: "Summary" }));
  await user.click(screen.getByRole("tab", { name: /Services/ }));
  assert.ok(await screen.findByRole("link", { name: "community-service" }));
  assert.equal(screen.queryByText("user-service"), null);
  await user.click(screen.getByRole("button", { name: /Back to List/ }));
  assert.ok(await screen.findByRole("button", { name: "Original" }));
});

test("YAML previews follow the exact source and spec while the editor keeps the complete user source", async () => {
  const custom = { ...h100Spec, id: 3, source: "user", name: "my-tuned", display_name_en: "Tuned" };
  api.inferenceTemplate = (async () => ({ ...upstreamModel, specs: [h100Spec, custom] })) as never;
  const requests: string[][] = [];
  api.inferenceTemplateYAML = async (...args) => {
    requests.push(args as string[]);
    return serverYAML(upstreamModel.model_id);
  };
  renderDetail("/inference-templates/deepseek-ai/model?from=view%3Dmine");
  const user = userEvent.setup();
  await user.click(await screen.findByRole("tab", { name: "Files and YAML" }));
  const expectDefaultYaml = async () => {
    const toolbar = (await screen.findByText("model.yaml")).closest<HTMLElement>('[data-slot="code-viewer-toolbar"]');
    assert.ok(toolbar);
    assert.ok(within(toolbar).getByRole("button", { name: "Wrap lines", pressed: false }));
    assert.ok(within(toolbar).getByRole("button", { name: "Copy code" }));
    assert.equal(screen.getByLabelText("model.yaml").textContent, serverYAML(upstreamModel.model_id));
    assert.equal(document.querySelectorAll('[data-slot="code-viewer-toolbar"]').length, 1);
  };
  await expectDefaultYaml();
  await user.click(screen.getByRole("tab", { name: /More Plans/ }));
  await user.click(await screen.findByRole("link", { name: /h100-fp8/ }));
  await user.click(screen.getByRole("tab", { name: "Files and YAML" }));
  await expectDefaultYaml();
  assert.equal(screen.queryByRole("button", { name: "Edit" }), null);
  await user.click(screen.getByRole("tab", { name: /More Plans/ }));
  await user.click(await screen.findByRole("link", { name: /my-tuned/ }));
  await user.click(screen.getByRole("button", { name: /Edit$/ }));
  await screen.findByRole("textbox", { name: "Edit flat YAML" });
  assert.deepEqual(requests, [
    ["deepseek-ai/model", "user", "my-tuned"],
    ["deepseek-ai/model", "upstream", "h100-fp8"],
    ["deepseek-ai/model", "user"],
  ]);
});

test("a late related services response keeps the current My Templates page", async t => {
  const models = Array.from({ length: 21 }, (_, i) => ({
    ...upstreamModel, id: i + 1, model_id: "qwen/model-" + i, display_title: "Model " + i,
    source: "user", specs: [{ ...h100Spec, source: "user" }],
  }));
  t.mock.method(api, "inferenceTemplates", async () => list(models));
  t.mock.method(api, "detectedInferenceTemplateChips", async () => list([]));
  t.mock.method(api, "inferenceTemplateChips", async () => list([]));
  const services = Promise.withResolvers<Awaited<ReturnType<typeof api.deployments>>>();
  t.mock.method(api, "deployments", () => services.promise);
  const user = userEvent.setup();
  renderList("mine");
  await screen.findByText("Page 1 of 2");
  await user.click(screen.getByRole("button", { name: "Next page" }));
  await screen.findByText("Page 2 of 2");
  const link = screen.getByRole("link", { name: "Model 20" });
  link.focus();
  await act(async () => services.resolve(list([])));
  assert.equal(screen.queryAllByText("Page 2 of 2").length, 1);
  assert.ok(document.activeElement === link, "loading services keeps keyboard focus on the template");
});
