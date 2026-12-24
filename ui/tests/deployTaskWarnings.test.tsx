import assert from "node:assert/strict";
import { after, afterEach, test } from "node:test";
import React from "react";
import { I18nextProvider } from "react-i18next";
import type { EvaluateResponse, ProductWarning } from "../src/api.ts";
import { createI18n, dom } from "./helpers/dom.ts";

const { i18n, locale } = await createI18n(["deploy"], "en");
const { cleanup, render, screen } = await import("@testing-library/react");
const userEvent = (await import("@testing-library/user-event")).default;
const { Form } = await import("antd");
const DeploySubmitBar = (await import("../src/pages/deploy/DeploySubmitBar.tsx")).default;
const Summary = (await import("../src/pages/deploy/DeployStepSummary.tsx")).default;
afterEach(cleanup); after(() => dom.window.close());
const deployLabel = locale.deploy.page.deploy as string, reviewLabel = locale.deploy.edit.review as string;
const poolingRisks: ProductWarning[] = [
  { code: "POOLING_TASK_INCOMPATIBLE", severity: "error", params: { engine: "sglang", flag: "--runner" } },
  { code: "POOLING_TASK_INCOMPATIBLE", severity: "error", params: { engine: "sglang", flag: "--task" } },
];
const evaluated = (image: string, warnings: ProductWarning[]) => ({ ok: true, image, warnings }) as EvaluateResponse;
const oldResult = evaluated("sglang:old", poolingRisks);
type BarProps = { result: EvaluateResponse; submit: () => void; disabled?: boolean; edit?: { changes: number } };
function bar({ disabled = false, ...props }: BarProps): React.ReactElement {
  return <I18nextProvider i18n={i18n}><DeploySubmitBar submitting={false} disabled={disabled} {...props} /></I18nextProvider>;
}
const isDisabled = (el: HTMLElement) => (el as HTMLButtonElement).disabled || el.getAttribute("aria-disabled") === "true";
const checkbox = (flag: string) => screen.getByRole("checkbox", { name: new RegExp(flag) });
const button = (name: string) => screen.getByRole("button", { name });
const checked = () => screen.getAllByRole("checkbox").map(el => el.getAttribute("aria-checked") === "true");
const deploy = () => button(deployLabel);
const review = () => button(reviewLabel);
function setup(result: EvaluateResponse, extra: Omit<BarProps, "result" | "submit"> = {}) {
  const spy = { calls: 0, submit: () => { spy.calls += 1; } };
  const view = render(bar({ result, submit: spy.submit, ...extra }));
  return { spy, view, user: userEvent.setup() };
}
async function confirmBoth(user: ReturnType<typeof userEvent.setup>, ready: () => boolean) {
  assert.equal(ready(), false);
  checkbox("--runner").focus();
  await user.keyboard(" ");
  assert.deepEqual(checked(), [true, false]);
  assert.equal(ready(), false, "one confirmed flag is not enough");
  await user.click(checkbox("--task"));
  assert.deepEqual(checked(), [true, true]);
  assert.equal(ready(), true);
}

test("every incompatible pooling flag needs its own confirmation before deploy", async () => {
  const { spy, view, user } = setup(oldResult);
  assert.deepEqual(checked(), [false, false]);
  await confirmBoth(user, () => !isDisabled(deploy()));
  view.rerender(bar({ result: oldResult, disabled: true, submit: spy.submit }));
  assert.equal(isDisabled(deploy()), true, "disabled still blocks after confirmation");
  await user.click(deploy());
  assert.equal(spy.calls, 0);
  view.rerender(bar({ result: oldResult, submit: spy.submit }));
  await user.click(deploy());
  assert.equal(spy.calls, 1);
});

test("a new evaluation with the same warnings but a different image revokes confirmations", async () => {
  const { spy, view, user } = setup(oldResult);
  const ready = () => !isDisabled(deploy());
  await confirmBoth(user, ready);
  view.rerender(bar({ result: evaluated("sglang:new", oldResult.warnings), submit: spy.submit }));
  assert.deepEqual(checked(), [false, false]);
  assert.equal(ready(), false);
  await user.click(deploy());
  assert.equal(spy.calls, 0);
  await confirmBoth(user, ready);
  await user.click(deploy());
  assert.equal(spy.calls, 1);
});

test("unverified and changed pooling task warnings do not require confirmation", async () => {
  const result = evaluated("sglang:old", [
    { code: "POOLING_TASK_UNVERIFIED", severity: "warning", params: { engine: "sglang", flag: "--runner" } },
    { code: "POOLING_TASK_CHANGED", severity: "warning", params: { engine: "sglang", flag: "--task" } },
  ]);
  const { spy, user } = setup(result);
  assert.equal(screen.queryAllByRole("checkbox").length, 0);
  assert.equal(isDisabled(deploy()), false);
  await user.click(deploy());
  assert.equal(spy.calls, 1);
});

test("an unknown image with no task flag shows a warning without blocking deployment", () => {
  const result = evaluated("vllm:prod", [
    { code: "POOLING_TASK_UNSELECTED", severity: "warning", params: { engine: "vllm" } },
  ]);
  setup(result);
  render(<I18nextProvider i18n={i18n}><Form><Summary result={result} error={null} loading={false} /></Form></I18nextProvider>);
  const text = i18n.t("warning.POOLING_TASK_UNSELECTED", { ns: "deploy", engine: "vllm" });
  assert.equal(screen.queryAllByText(text).length, 1, "localized task warning");
  assert.equal(screen.queryAllByText(locale.deploy.summary.risk).length, 1, "risk summary");
  assert.equal(screen.queryAllByRole("checkbox").length, 0, "nothing to confirm");
  assert.equal(isDisabled(deploy()), false);
});

test("edit review requires every flag and an unchanged edit still blocks", async () => {
  const { spy, view, user } = setup(oldResult, { edit: { changes: 1 } });
  const ready = () => !isDisabled(review());
  await confirmBoth(user, ready);
  await user.click(review());
  assert.equal(spy.calls, 1);
  view.rerender(bar({ result: oldResult, edit: { changes: 0 }, submit: spy.submit }));
  assert.equal(ready(), false, "an unchanged edit still blocks");
  await user.click(review());
  assert.equal(spy.calls, 1);
});

test("automatic pooling conversion is localized in Summary without a risk warning", () => {
  const from = "--runner pooling", to = "--task embed";
  const result = evaluated("sglang:old", [{ code: "POOLING_TASK_CHANGED", severity: "warning", params: { from, to } }]);
  render(<I18nextProvider i18n={i18n}><Form initialValues={{ replicas: 1 }}><Summary result={result} error={null} loading={false} /></Form></I18nextProvider>);
  const message = i18n.t("warning.POOLING_TASK_CHANGED", { ns: "deploy", from, to });
  const notice = screen.getByRole("status");
  const messageNode = screen.getByText(message);
  const status = notice.getAttribute("data-status");
  const text = notice.textContent ?? "";
  const containsMessage = notice.contains(messageNode);
  const riskCount = screen.queryAllByText(locale.deploy.summary.risk).length;
  const passedCount = screen.queryAllByText(locale.deploy.summary.passed).length;
  assert.equal(status, "info");
  assert.equal(containsMessage, true);
  assert.equal(text.includes(from) && text.includes(to), true);
  assert.equal(riskCount, 0);
  assert.equal(passedCount, 1);
});
