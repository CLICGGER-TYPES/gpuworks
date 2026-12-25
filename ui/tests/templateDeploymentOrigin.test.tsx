import assert from "node:assert/strict";
import { afterEach, test } from "node:test";
import React from "react";
import { I18nextProvider } from "react-i18next";
import { MemoryRouter } from "react-router-dom";
import { createI18n } from "./helpers/dom.ts";
import type { Deployment } from "../src/api.ts";

const { i18n } = await createI18n(["inferenceTemplates", "deployments", "common", "deploy"]);
const { cleanup, render, screen, waitFor } = await import("@testing-library/react");
const userEvent = (await import("@testing-library/user-event")).default;
const { api } = await import("../src/api.ts");
const { default: DeploySubmitBar } = await import("../src/pages/deploy/DeploySubmitBar.tsx");
const { default: DeploymentDetailOverview } = await import("../src/pages/DeploymentDetailOverview.tsx");
const { default: SpecRuntime } = await import("../src/pages/inferenceTemplates/SpecRuntime.tsx");
afterEach(cleanup);

const spec = { id: 1, source: "user", name: "bf16", engine: "vllm", image: "vllm", weight_sources: [], gpus: { vendor: "nvidia" } };
const model = { id: 7, source: "user", model_id: "org/example", specs: [spec] };
const wrap = (content: React.ReactNode) => <I18nextProvider i18n={i18n}><MemoryRouter>{content}</MemoryRouter></I18nextProvider>;

test("deployment form offers a whole-template clone only for unambiguous names", async context => {
  const calls: unknown[][] = [];
  context.mock.method(api, "cloneInferenceTemplate", async (...args: unknown[]) => { calls.push(args); return model; });
  const { message } = await import("antd");
  context.mock.method(message, "success", () => {});
  const user = userEvent.setup();
  function bar(ambiguous: boolean) {
    return wrap(<DeploySubmitBar selectedTemplate={{ ...model, export_single_only: ambiguous }}
      submitting={false} submit={() => assert.fail("clone should not deploy")} disabled={false} />);
  }
  const view = render(bar(true));
  assert.equal(screen.queryAllByRole("button", { name: "Clone Template" }).length, 0);
  view.rerender(bar(false));
  await user.click(screen.getByRole("button", { name: "Clone Template" }));
  await waitFor(() => assert.deepEqual(calls, [[model.model_id]]));
});

test("a deployment keeps its imported channel and version or local origin", () => {
  const snapshot = { model_id: model.model_id, spec_name: "bf16", spec_source: "user" };
  for (const [origin, label] of [
    [{ ...snapshot, catalog_channel: "release", catalog_version: "v2" }, "org/example / bf16 · release · v2"],
    [{ ...snapshot, catalog_channel: "nightly", catalog_version: "v1" }, "org/example / bf16 · nightly · v1"],
    [{ ...snapshot, catalog_version: "v2" }, "org/example / bf16 · User template"],
    [snapshot, "org/example / bf16 · User template"],
    [undefined, "fallback · Built-in template"],
  ] as const) {
    const dep = { id: 1, name: "example", engine: "vllm", model_id: 1, served_name: "example", model_name: "example", replicas: 1,
      desired_state: "active", runtime_state: "running", node_name: "test", node_uuid: "uuid", instances: [], sleepable: false,
      health: { status: "off", threshold_sec: 60 }, template_id: 7, template_spec_name: "fallback", template_spec_source: "upstream",
      catalog_selection_snapshot: origin } as Deployment;
    const view = render(wrap(<DeploymentDetailOverview dep={dep} onChanged={async () => {}} routingOptions={[]} routingPolicies={[]} />));
    assert.equal(screen.queryAllByText(label).length, 1, label);
    view.unmount();
  }
});

test("template details distinguish multi-node replicas and the two PD roles", () => {
  const multi = { ...spec, catalog_channel: "nightly", catalog_version: "v1", multi_node: { replicas: 3, nodes: 2, tp: 4, pp: 2 } };
  const view = render(wrap(<SpecRuntime loading={false} spec={multi} />));
  assert.equal(screen.queryAllByText("nightly · v1").length, 1);
  assert.equal(screen.queryAllByText("3 replicas · 2 nodes per replica · TP 4 · PP 2").length, 1);
  const pd = { ...spec, pd_mode: "vllm-nixl", pd_roles: {
    prefill: { tp: 2, pp: 1, units: 2, nodes: 1 }, decode: { tp: 4, pp: 2, units: 3, nodes: 2 },
  } };
  view.rerender(wrap(<SpecRuntime loading={false} spec={pd} />));
  assert.equal(screen.queryAllByText("vllm-nixl").length, 1);
  assert.equal(screen.queryAllByText("prefill · 2 units · 1 nodes per unit · TP 2 · PP 1").length, 1);
  assert.equal(screen.queryAllByText("decode · 3 units · 2 nodes per unit · TP 4 · PP 2").length, 1);
  assert.equal(screen.queryAllByText(/nodes per replica/).length, 0);
});
