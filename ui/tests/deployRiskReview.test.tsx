import assert from "node:assert/strict";
import { after, afterEach, test } from "node:test";
import React from "react";
import { I18nextProvider } from "react-i18next";
import { createI18n, dom } from "./helpers/dom.ts";

// Deploying a private copy of a market template from the deploy page: the
// server checks the exact request, the risks its environment brings are shown,
// and the create carries the ones that were accepted.

const { i18n, locale } = await createI18n(["deploy", "inferenceTemplates", "common"], "en");
const { act, cleanup, render, screen, waitFor } = await import("@testing-library/react");
const userEvent = (await import("@testing-library/user-event")).default;
const { Form, Input, message } = await import("antd");
const { default: useDeploySubmit } = await import("../src/pages/deploy/useDeploySubmit.ts");
const { default: DeployRiskReview } = await import("../src/pages/deploy/DeployRiskReview.tsx");
const { default: DeploySubmitBar } = await import("../src/pages/deploy/DeploySubmitBar.tsx");
const { api } = await import("../src/api.ts");
const { APIError } = await import("../src/apiError.ts");
type CommunityEvaluation = import("../src/api.ts").CommunityEvaluation;
const original = { ...api };
afterEach(() => { cleanup(); message.destroy(); Object.assign(api, original); });
after(() => dom.window.close());

const market = (locale.inferenceTemplates as Record<string, any>).market;
const risk = { id: "risk-1", level: "high", code: "code_loading_env", field_path: "spec.env", value: "LD_PRELOAD=/x.so" };
const check = { hub: "flitai", plan_id: "P2", release_id: "R20", source: "community", effective_config_sha: "sha256:1" };
const evaluated = (token: string, risks: unknown[]) => ({ ok: true, image: "fixture:test", community_check: { ...check, token, risks } }) as unknown as CommunityEvaluation;

function mount(create: (...args: any[]) => Promise<unknown>) {
  const evaluations: Array<Record<string, any>> = [];
  const creates: any[][] = [];
  let created = 0;
  api.evaluate = (async (body: Record<string, any>) => { evaluations.push(body); return evaluated("of-the-request", [risk]); }) as never;
  api.createDeployment = (async () => { assert.fail("a managed template needs its risks accepted"); }) as never;
  api.createCommunityDeployment = (async (...args: any[]) => { creates.push(args); return create(...args); }) as never;
  function Harness() {
    const [form] = Form.useForm();
    const { submit, submitting, riskReview, closeRiskReview } = useDeploySubmit({
      form, nodes: [], evalErr: null, evaluating: false, evalResult: evaluated("of-the-preview", []), onCreated: () => {},
    });
    return <>
      <Form form={form} initialValues={{ model_id: 3, name: "mine", served_name: "mine", target_vendor: "nvidia", engine: "vllm", node_selection_mode: "manual", node_uuid: "n1", nnodes: 1 }}>
        <Form.Item name="name"><Input /></Form.Item>
        <DeploySubmitBar submitting={submitting} disabled={false} submit={() => void submit()} />
      </Form>
      {riskReview && <DeployRiskReview key={riskReview.key} review={riskReview} onClose={closeRiskReview} onCreated={() => { created++; }} />}
    </>;
  }
  render(<I18nextProvider i18n={i18n}><Harness /></I18nextProvider>);
  const open = async () => {
    await act(async () => { screen.getByRole("button", { name: (locale.deploy as any).page.deploy }).click(); });
    return screen.findByRole("button", { name: market.launch });
  };
  return { evaluations, creates, open, created: () => created };
}

test("the risks of the request itself are shown and have to be accepted", async () => {
  const run = mount(async () => ({ id: 9 }));
  const user = userEvent.setup();
  const launch = await run.open();
  assert.ok(screen.getByText(risk.value));
  assert.equal((launch as HTMLButtonElement).disabled, true);
  await user.click(screen.getByRole("checkbox"));
  await user.click(screen.getByRole("button", { name: market.launch }));
  await waitFor(() => assert.equal(run.created(), 1));
  const [body, token, accepted, key] = run.creates[0];
  assert.deepEqual(body, run.evaluations[0], "the checked request is the one sent");
  assert.equal(token, "of-the-request");
  assert.deepEqual(accepted, [risk.id]);
  assert.match(key, /^[0-9a-f]{32}$/);
});

test("an unanswered create is retried with the same key, a refused one is not", async () => {
  let answer: Error = new APIError("INTERNAL_ERROR", {}, "down", 502);
  const run = mount(async () => { throw answer; });
  const user = userEvent.setup();
  await run.open();
  await user.click(screen.getByRole("checkbox"));
  await user.click(screen.getByRole("button", { name: market.launch }));
  await screen.findByText(market.launchUnknown);
  answer = new APIError("PREVIEW_INVALID", {}, "expired", 400);
  await user.click(screen.getByRole("button", { name: market.retryLaunch }));
  await waitFor(() => assert.equal(run.creates.length, 2));
  assert.deepEqual(run.creates[0], run.creates[1]);
  await waitFor(() => assert.equal((screen.getByRole("button", { name: market.retryLaunch }) as HTMLButtonElement).disabled, true));
  assert.equal(run.created(), 0);
});
