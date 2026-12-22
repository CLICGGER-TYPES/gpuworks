import assert from "node:assert/strict";
import { afterEach, test } from "node:test";
import React from "react";
import { I18nextProvider } from "react-i18next";
import { MemoryRouter } from "react-router-dom";
import { createI18n } from "./helpers/dom.ts";
import type { Deployment } from "../src/api";

const { i18n } = await createI18n(["deployments"]);
const { cleanup, render, screen } = await import("@testing-library/react");
const { api } = await import("../src/api");
const { default: Selection } = await import("../src/pages/DeploymentGPUSelection");
const original = api.deploymentDraft;

afterEach(() => { cleanup(); api.deploymentDraft = original; });

const single = { id: 7, nnodes: 1 } as Deployment;
const multi = { ...single, nnodes: 2, placement_mode: "manual" } as Deployment;

function view(dep: Deployment) {
  return <I18nextProvider i18n={i18n}><MemoryRouter><Selection dep={dep} /></MemoryRouter></I18nextProvider>;
}

test("the drawer uses the detail response across tab changes and refreshes", () => {
  let reads = 0;
  api.deploymentDraft = async () => { reads++; throw new Error("unexpected draft read"); };
  const selection = { indexes: [0, 3], editable: true, cloneable: false };
  const { rerender } = render(view({ ...single, gpu_selection: selection }));
  screen.getByText("Pinned to GPU 0, 3");
  assert.equal(screen.getByRole("link", { name: "Edit GPU selection" }).getAttribute("href"), "/deploy?edit=7&focus=gpu_indexes");
  rerender(view({ ...single, gpu_selection: { editable: false, cloneable: false } }));
  screen.getByText("Automatically selected");
  assert.equal(screen.queryAllByRole("link").length, 0);
  rerender(view({ ...multi, gpu_selection: { ...selection, indexes: [0], editable: false } }));
  screen.getByText("GPU 0 on each node");
  assert.equal(screen.queryAllByRole("link").length, 0);
  rerender(view({ ...multi, gpu_selection: { ...selection, indexes: [] } }));
  screen.getByText("Automatically selected on each node");
  rerender(view(single));
  assert.equal(screen.queryAllByText(/Automatically selected/).length, 0);
  assert.equal(reads, 0);
});
