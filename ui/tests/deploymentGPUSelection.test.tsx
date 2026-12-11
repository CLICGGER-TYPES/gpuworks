import assert from "node:assert/strict";
import { afterEach, test } from "node:test";
import React from "react";
import { I18nextProvider } from "react-i18next";
import { MemoryRouter } from "react-router-dom";
import { createI18n, dom } from "./helpers/dom.ts";
import type { Deployment, DeploymentDraft } from "../src/api";

const { i18n } = await createI18n(["deployments"]);
const { act, cleanup, fireEvent, render, screen } = await import("@testing-library/react");
const { api } = await import("../src/api");
const { default: Selection } = await import("../src/pages/DeploymentGPUSelection");
const original = api.deploymentDraft;

class Events extends dom.window.EventTarget {
  static active: Events;
  constructor() { super(); Events.active = this; }
  close() {}
}

Object.defineProperty(globalThis, "EventSource", { configurable: true, value: Events });
afterEach(() => { cleanup(); api.deploymentDraft = original; });

const single = { id: 7, nnodes: 1 } as Deployment;
const multi = { ...single, nnodes: 2, placement_mode: "manual" } as Deployment;

function view(dep: Deployment) {
  return <I18nextProvider i18n={i18n}><MemoryRouter><Selection dep={dep} /></MemoryRouter></I18nextProvider>;
}

function draft(placement?: Record<string, unknown>, locked: string[] = []): DeploymentDraft {
  return { deployment: { placement_mode: "manual", placement }, revision: "current", locked };
}

for (const [name, dep, placement, expected] of [
  ["fixed card zero", single, { gpus: [0] }, "Pinned to GPU 0"],
  ["card pool", single, { gpus: [0, 3] }, "Pinned to GPU 0, 3"],
  ["legacy pin", single, { gpu_indexes: [1] }, "Pinned to GPU 1"],
  ["explicit pin takes precedence", single, { gpus: [2], gpu_indexes: [1] }, "Pinned to GPU 2"],
  ["manual node without pinned cards", single, undefined, "Automatically selected"],
  ["shared multi-node pins", multi, { gpus: [1] }, "GPU 1 on each node"],
  ["multi-node automatic cards", multi, { tp: 2 }, "Automatically selected on each node"],
] as const) {
  test(name, async () => {
    api.deploymentDraft = async id => { assert.equal(id, dep.id); return draft(placement); };
    render(view(dep));
    await screen.findByText(expected);
    assert.equal(screen.getByRole("link", { name: "Edit GPU selection" }).getAttribute("href"), "/deploy?edit=7&focus=gpu_indexes");
  });
}

test("an automatic single-node draft wins even when the detail names a node", async () => {
  let reads = 0;
  api.deploymentDraft = async () => {
    reads++;
    return { deployment: { placement_mode: "auto", placement: { gpu_indexes: [0] } }, revision: "current", locked: [] };
  };
  render(view({ ...single, node_requirements: { "gpuworks.ai/node": ["a"] } }));
  await screen.findByText("Automatically selected");
  assert.equal(screen.queryAllByRole("link").length, 0);
  assert.equal(reads, 1);
});

test("an automatic multi-node service needs no draft request", () => {
  let reads = 0;
  api.deploymentDraft = async () => { reads++; return draft({ gpus: [0] }); };
  render(view({ ...multi, placement_mode: "auto" }));
  assert.equal(screen.getByText("Automatically selected on each node").textContent, "Automatically selected on each node");
  assert.equal(screen.queryAllByRole("link").length, 0);
  assert.equal(reads, 0);
});

test("locked and deleting services show their configured cards without an edit link", async () => {
  api.deploymentDraft = async id => draft({ gpus: [id] }, id === 7 ? ["placement"] : []);
  const { rerender } = render(view(single));
  await screen.findByText("Pinned to GPU 7");
  assert.equal(screen.queryAllByRole("link").length, 0);
  rerender(view({ ...single, id: 8, desired_state: "deleting" }));
  await screen.findByText("Pinned to GPU 8");
  assert.equal(screen.queryAllByRole("link").length, 0);
});

test("a failed read is distinct from automatic selection and can be retried", async () => {
  api.deploymentDraft = async () => { throw new Error("Draft unavailable"); };
  render(view(single));
  await screen.findByRole("alert");
  assert.equal(screen.queryByText("Automatically selected") !== null, false);
  api.deploymentDraft = async () => draft({ gpus: [2] });
  fireEvent.click(screen.getByRole("button", { name: "Retry" }));
  await screen.findByText("Pinned to GPU 2");
});

test("switching to another service never shows the previous service's late draft", async () => {
  let finish!: (draft: DeploymentDraft) => void;
  api.deploymentDraft = id => id === 7 ? new Promise(resolve => { finish = resolve; }) : Promise.resolve(draft({ gpus: [2] }));
  const { rerender } = render(view(single));
  assert.equal(screen.getByRole("status").textContent, "Loading…");
  rerender(view({ ...single, id: 8 }));
  await screen.findByText("Pinned to GPU 2");
  await act(async () => finish(draft({ gpus: [0] })));
  assert.equal(screen.queryByText("Pinned to GPU 0") !== null, false);
  assert.equal(screen.getByRole("link").getAttribute("href"), "/deploy?edit=8&focus=gpu_indexes");
});

test("an edit notification refreshes only the open service's draft", async () => {
  let reads = 0;
  api.deploymentDraft = async () => draft({ gpus: [reads++] });
  render(view(single));
  await screen.findByText("Pinned to GPU 0");
  const edited = (key: string) => Events.active.dispatchEvent(new dom.window.MessageEvent("deployment", { data: JSON.stringify({ key, reason: "edit" }) }));
  act(() => { edited("8"); });
  assert.equal(reads, 1);
  act(() => { edited("7"); });
  await screen.findByText("Pinned to GPU 1");
});

test("replacing node requirements refreshes the mode and edit link in the open single-node detail", async () => {
  let mode = "auto";
  api.deploymentDraft = async () => ({
    deployment: { placement_mode: mode, placement: { gpu_indexes: [0] } }, revision: "current", locked: [],
  });
  render(view(single));
  await screen.findByText("Automatically selected");
  const changed = () => Events.active.dispatchEvent(new dom.window.MessageEvent("deployment", {
    data: JSON.stringify({ key: String(single.id), reason: "requirements" }),
  }));
  mode = "manual";
  act(() => { changed(); });
  await screen.findByText("Pinned to GPU 0");
  assert.equal(screen.getByRole("link", { name: "Edit GPU selection" }).getAttribute("href"), "/deploy?edit=7&focus=gpu_indexes");
  mode = "auto";
  act(() => { changed(); });
  await screen.findByText("Automatically selected");
  assert.equal(screen.queryAllByRole("link").length, 0);
});
