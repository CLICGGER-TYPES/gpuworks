import { createI18n } from "./helpers/dom.ts";
import assert from "node:assert/strict";
import { afterEach, test } from "node:test";
import React from "react";
import { I18nextProvider } from "react-i18next";

const { MemoryRouter } = await import("react-router-dom");
const { cleanup, render, screen, waitFor, within } = await import("@testing-library/react");
const userEvent = (await import("@testing-library/user-event")).default;
const { api } = await import("../src/api.ts");
const { APIError } = await import("../src/apiError.ts");
const { default: TemplateMarket } = await import("../src/pages/inferenceTemplates/TemplateMarket.tsx");
const { i18n } = await createI18n(["inferenceTemplates"]);
afterEach(cleanup);

const pending = { state: "unknown", code: "REQUIREMENT_UNKNOWN" };
const plan = {
  hub: "flitai", plan_id: "P1", release_id: "R12", model_key: "qwen/8b", spec_name: "H20",
  source: "community", publisher_id: "author-a", version: "v1", manifest_sha: "abc", file_sha: "def",
  engine: "vllm", quantization: "BF16", gpu_match: pending, install_state: "not_imported",
};
const other = { ...plan, publisher_id: "author-b", plan_id: "P2", release_id: "R20", install_state: "imported" };
const first = { total: 2, items: [plan], index_revision: 9, next_cursor: "next", last_verified_at: null, expired: false };
const details = { ...other, index_revision: 9, title_zh: "方案", title_en: "Plan", recommended: false, args: [], files: [], risks: [], diff: [], gpus: { vendor: "NVIDIA" }, local: null, display: { gpu_count: 2, min_vram_gb: 96 }, checks: {
  card_count: pending, vram: pending, image: { state: "mismatch", code: "IMAGE_MISSING" },
  weights: pending, placement: { state: "mismatch", code: "COMMUNITY_RESOURCES_SPLIT" },
  deployment_permission: { state: "mismatch", code: "DEPLOYMENT_FORBIDDEN" },
} };

function mount(query = "", compact = false) {
  render(<I18nextProvider i18n={i18n}>
    <MemoryRouter initialEntries={["/inference-templates?view=market" + query]}>
      <TemplateMarket compact={compact} />
    </MemoryRouter>
  </I18nextProvider>);
  return userEvent.setup();
}

test("market composes filters and binds each cursor to the local search without reading details", async t => {
  const paths: string[] = [];
  t.mock.method(globalThis, "fetch", async (url: string) => {
    paths.push(String(url));
    return Response.json(url.includes("cursor=next") ? { ...first, items: [other], next_cursor: null } : first);
  });
  const user = mount();
  await screen.findByText("author-a");
  assert.deepEqual(paths, ["/api/v1/community/plans?limit=20"]);
  const search = screen.getByRole("textbox", { name: "Search models, plans or GPUs" });
  assert.match(search.getAttribute("placeholder")!, /qwen 5090/);
  await user.type(search, "qwen 5090");
  await user.type(screen.getByRole("textbox", { name: "GPU model" }), "H20");
  await user.type(screen.getByRole("textbox", { name: "Engine" }), "vllm");
  await user.click(screen.getByRole("checkbox"));
  await screen.findByText("author-a");
  const path = "/api/v1/community/plans?q=qwen+5090&engine=vllm&gpu=H20&compatible_only=true&limit=20";
  assert.equal(paths.at(-1), path);
  await user.click(screen.getByRole("button", { name: "Next" }));
  await screen.findByText("author-b");
  assert.equal(paths.at(-1), path + "&cursor=next&index_revision=9");
  await user.click(screen.getByRole("button", { name: "Previous" }));
  await screen.findByText("author-a");
  assert.equal(paths.at(-1), path);
  await user.click(screen.getByRole("checkbox"));
  await screen.findByText("author-a");
  assert.equal(paths.at(-1), path.replace("&compatible_only=true", ""));
  assert.equal(paths.length, 5);
});

test("changed catalog restarts the same filtered search and expired pages disable release reads", async t => {
  const plans = t.mock.method(api.community, "plans", async (query: { cursor?: string }) => {
    if (query.cursor) throw new APIError("COMMUNITY_CATALOG_CHANGED", undefined, "changed", 409);
    return { ...first, expired: true, next_cursor: null };
  });
  const user = mount("&source=official&q=abc&cursor=a&index_revision=9");
  await screen.findByText(/The catalog changed/);
  assert.ok(await screen.findByText(/Verification has expired/));
  assert.equal(plans.mock.callCount(), 2);
  const retried = plans.mock.calls[1].arguments[0];
  assert.equal(retried.cursor, undefined);
  assert.equal(retried.index_revision, undefined);
  assert.equal(retried.q, "abc");
  assert.equal(retried.source, "official");
  const button = screen.getByRole("button", { name: "H20" });
  assert.ok(button.hasAttribute("disabled") || button.getAttribute("aria-disabled") === "true");
  await user.click(screen.getByRole("button", { name: "Refresh catalog" }));
  await waitFor(() => assert.equal(plans.mock.callCount(), 3));
});

test("selecting one of two same-name releases checks only that version and never creates an import", async t => {
  const paths: string[] = [];
  t.mock.method(api.community, "copies", async () => ({items:[], total:0}));
  t.mock.method(globalThis, "fetch", async (url: string) => {
    paths.push(String(url));
    return Response.json(paths.length === 1 ? { ...first, items: [plan, other], next_cursor: null, sync_failed: true } : details);
  });
  const user = mount("", true);
  await screen.findByText(/marketplace is unreachable/);
  await user.click(screen.getAllByRole("button", { name: "H20" })[1]);
  const panel = within(await screen.findByRole("dialog"));
  assert.ok(await panel.findByText("No access"));
  assert.ok(panel.getByText("Missing"));
  assert.ok(panel.getByText("Resources split"));
  assert.ok(panel.getByText(/96 GB/));
  assert.ok(panel.getByText(/Administrators can still save/));
  assert.deepEqual(paths, ["/api/v1/community/plans?limit=20", "/api/v1/community/plans/P2?hub=flitai&release_id=R20"]);
});

test("the drawer aborts a closed request and rejects cross-version display on retry", async t => {
  t.mock.method(api.community, "plans", async () => ({ ...first, items: [plan, other] }));
  let signal: AbortSignal | undefined;
  let wrongRelease = true;
  const reads = t.mock.method(api.community, "detail", async (row: typeof plan, request: AbortSignal) => {
    if (row.plan_id === "P1") {
      signal = request;
      return new Promise(resolve => request.addEventListener("abort", () => resolve({ ...details, ...plan })));
    }
    return wrongRelease ? { ...details, release_id: "other" } : details;
  });
  const user = mount();
  await screen.findByText("author-b");
  await user.click(screen.getAllByRole("button", { name: "H20" })[0]);
  await screen.findByRole("dialog");
  await user.keyboard("{Escape}");
  await waitFor(() => assert.ok(signal?.aborted));
  await user.click(screen.getAllByRole("button", { name: "H20" })[1]);
  await screen.findByText("Could not check this release");
  assert.equal(screen.queryByText(/96 GB/), null);
  wrongRelease = false;
  await user.click(screen.getByRole("button", { name: "Retry" }));
  await screen.findByText(/96 GB/);
  assert.equal(reads.mock.callCount(), 3);
});
