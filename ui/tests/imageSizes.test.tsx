import assert from "node:assert/strict";
import { afterEach, test } from "node:test";
import React from "react";
import "./helpers/dom.ts";
import {
  catalogRoutes,
  i18n,
  installFetch,
  json,
  systemVersion,
  type Handler,
} from "./helpers/imagesHarness.ts";
import { I18nextProvider } from "react-i18next";

const { MemoryRouter } = await import("react-router-dom");
const { cleanup, render, screen, waitFor, within } = await import("@testing-library/react");
const { VersionExtra } = await import("../src/pages/images/ImageVersionColumns.tsx");
const { default: ImagesPage } = await import("../src/pages/ImagesPage.tsx");

let restoreFetch = () => {};
afterEach(() => {
  cleanup();
  restoreFetch();
});

function renderPage(...handlers: Handler[]) {
  const stub = installFetch(async (call) => {
    for (const handler of handlers) {
      const res = await handler(call);
      if (res) return res;
    }
    return catalogRoutes(call);
  });
  restoreFetch = stub.restore;
  render(<I18nextProvider i18n={i18n}><MemoryRouter initialEntries={["/images"]}><ImagesPage /></MemoryRouter></I18nextProvider>);
  return { calls: stub.calls };
}

function summary(key: string) {
  return screen.getByTestId(`image-summary-${key}`);
}

for (const scenario of [
  {
    name: "sums node copies across versions and omits archive/local size cards",
    versions: [
      { ...systemVersion, size_bytes: undefined, present_nodes: 2 },
      { ...systemVersion, id: 99, size_bytes: 1024, present_nodes: 1 },
    ],
    series: "2",
    images: "2",
    distributed: "3",
  },
  {
    name: "empty source reports zero series, versions, and node copies",
    versions: [],
    series: "0",
    images: "0",
    distributed: "0",
  },
]) {
  test(scenario.name, async () => {
    renderPage((call) => {
      if (call.path === "/api/v1/images/versions") return json(200, { items: scenario.versions });
      if (scenario.versions.length === 0 && call.path === "/api/v1/images") return json(200, { items: [] });
    });
    await waitFor(() => assert.equal(within(summary("series")).getByTestId("image-summary-value").textContent, scenario.series));
    await waitFor(() => assert.equal(within(summary("images")).getByTestId("image-summary-value").textContent, scenario.images));
    await waitFor(() => assert.equal(within(summary("distributed")).getByTestId("image-summary-value").textContent, scenario.distributed));
    assert.equal(screen.queryByTestId("image-summary-catalogSize"), null);
    assert.equal(screen.queryByTestId("image-summary-localSize"), null);
  });
}

test("pending and failed version summaries do not claim zero node copies", async () => {
  let resolve!: (response: Response) => void;
  renderPage((call) => call.path === "/api/v1/images/versions"
    ? new Promise<Response>((done) => { resolve = done; }) : undefined);
  await waitFor(() => assert.ok(resolve));
  assert.equal(within(summary("distributed")).getByTestId("image-summary-value").textContent, "—");
  resolve(json(500, { error: "inventory unavailable" }));
  await waitFor(() => assert.ok(screen.getByRole("alert").textContent));
  assert.equal(within(summary("distributed")).getByTestId("image-summary-value").textContent, "—");
});

test("an unread or failed series list shows unknown counts, not zero", async () => {
  let resolve!: (response: Response) => void;
  renderPage((call) => call.method === "GET" && call.path === "/api/v1/images"
    ? new Promise<Response>((done) => { resolve = done; }) : undefined);
  await waitFor(() => assert.ok(resolve));
  // The version count reads its own list; the series count waits for the series.
  assert.equal(within(summary("series")).getByTestId("image-summary-value").textContent, "—");
  resolve(json(500, { error: "catalog unavailable" }));
  await waitFor(() => assert.ok(screen.getAllByRole("alert").some((node) => node.textContent?.includes("catalog unavailable"))));
  assert.equal(within(summary("series")).getByTestId("image-summary-value").textContent, "—");
});

test("version details show the registry measurement independently of archive size", () => {
  const t = i18n.getFixedT(null, "images");
  for (const [download, archive, expected] of [
    [4096, undefined, "4.0 KiB"], [4096, 8192, "4.0 KiB"],
    [undefined, 8192, "—"], [undefined, undefined, "—"],
  ] as const) {
    const { unmount } = render(<VersionExtra row={{ ...systemVersion, size_bytes: archive, download_size_bytes: download }} t={t} />);
    const label = screen.getByText(t("versionTable.column.downloadBytes"));
    assert.equal(label.nextElementSibling?.textContent, expected);
    unmount();
  }
});
