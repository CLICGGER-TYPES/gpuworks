import assert from "node:assert/strict";
import fs from "node:fs";
import { after, afterEach, test } from "node:test";
import { JSDOM } from "jsdom";
import React from "react";
import { createInstance } from "i18next";
import { I18nextProvider, initReactI18next } from "react-i18next";
import { trackMessageChannels } from "./helpers/trackedMessageChannels.ts";

const dom = new JSDOM("<!doctype html><html><body></body></html>", { url: "http://localhost/" });
for (const name of ["window", "document", "navigator", "HTMLElement", "SVGElement", "Element", "Node", "MutationObserver", "CustomEvent", "ShadowRoot", "File", "HTMLBodyElement", "HTMLInputElement", "getComputedStyle"] as const) {
  Object.defineProperty(globalThis, name, { value: dom.window[name], configurable: true });
}
Object.defineProperty(globalThis, "getComputedStyle", { value: (element: Element) => dom.window.getComputedStyle(element), configurable: true });
Object.defineProperty(dom.window, "matchMedia", { configurable: true, value: () => ({ matches: false, addListener() {}, removeListener() {}, addEventListener() {}, removeEventListener() {}, dispatchEvent: () => false }) });
Object.defineProperty(dom.window.HTMLElement.prototype, "setPointerCapture", { value() {}, configurable: true });
Object.defineProperty(dom.window.HTMLElement.prototype, "releasePointerCapture", { value() {}, configurable: true });
class ResizeObserverStub { observe() {} unobserve() {} disconnect() {} }
Object.defineProperty(globalThis, "ResizeObserver", { value: ResizeObserverStub, configurable: true });
// A cluster member's card listens to the change stream; the browser has one to open.
class SilentEventSource { readyState = 0; addEventListener() {} removeEventListener() {} close() {} }
Object.defineProperty(globalThis, "EventSource", { value: SilentEventSource, configurable: true });
const closeChannels = trackMessageChannels();

const settingsLocale = JSON.parse(fs.readFileSync(new URL("../src/i18n/locales/en/settings.json", import.meta.url), "utf8"));
const commonLocale = JSON.parse(fs.readFileSync(new URL("../src/i18n/locales/en/common.json", import.meta.url), "utf8"));
const i18n = createInstance();
await i18n.use(initReactI18next).init({
  lng: "en",
  fallbackLng: "en",
  resources: { en: { nodes: JSON.parse(fs.readFileSync(new URL("../src/i18n/locales/en/nodes.json", import.meta.url), "utf8")), settings: settingsLocale, common: commonLocale } },
  defaultNS: "settings",
  interpolation: { escapeValue: false },
});

const { act, cleanup, render, screen, waitFor, within } = await import("@testing-library/react");
const userEventModule = await import("@testing-library/user-event");
const userEvent = userEventModule.default ?? userEventModule;
const apiModule = await import("../src/api.ts");
const { APIError } = await import("../src/apiError.ts");
const { formatTime } = await import("../src/i18n/datetime.ts");
const UpdatesCard = (await import("../src/pages/settings/UpdatesCard.tsx")).default;
type UpdateStatus = import("../src/api.ts").UpdateStatus;

afterEach(() => {
  cleanup();
  dom.window.sessionStorage.clear();
  Reflect.deleteProperty(dom.window.performance, "getEntriesByType");
});
after(() => closeChannels());

const u = settingsLocale.updates;
const picker = settingsLocale.versionPicker;

function statusFixture(overrides: Partial<UpdateStatus> = {}): UpdateStatus {
  return {
    channel: "nightly", channel_editable: true, has_channel: true, auto_check: true, checked_at: "2026-10-11T02:00:00Z", available: true,
    source: "https://gpuworks-dl.oss-cn-shanghai.aliyuncs.com",
    sources: [
      { url: "https://gpuworks-dl.oss-cn-shanghai.aliyuncs.com", ok: true, latency_ms: 60 },
      { url: "https://dl.gpuworks.ai", ok: false, latency_ms: 15000, error: "context deadline exceeded" },
    ],
    server: { current: "f62e36c0", latest: "f90e474e", built_at: "2026-10-11T01:03:15+08:00", update_available: true, installable: true },
    image_catalog: { current: "2026-10-09.f085e40b", latest: "2026-10-09.f085e40b", update_available: false, compatible: true },
    template_catalog: { current: "2026-09-14.24bd7470", latest: "2026-10-11.aabbccdd", update_available: true, compatible: true },
    ...overrides,
  };
}

function stub(answers: Array<UpdateStatus | Error>) {
  const original = {
    agentFleetSummary: apiModule.api.agentFleetSummary, updates: apiModule.api.updates, syncImages: apiModule.api.syncImages, syncInferenceTemplates: apiModule.api.syncInferenceTemplates,
    uploadOfficialInferenceCatalog: apiModule.api.uploadOfficialInferenceCatalog, importImageCatalogFile: apiModule.api.importImageCatalogFile,
    setUpdateChannel: apiModule.api.setUpdateChannel, setUpdateAutoCheck: apiModule.api.setUpdateAutoCheck,
  };
  const calls: string[] = [];
  const refreshes: boolean[] = [];
  apiModule.api.agentFleetSummary = async () => ({target: "v26.11.2", align: 0, check: 0});
  let checks = 0;
  apiModule.api.setUpdateChannel = async (channel: string) => { calls.push(`channel:${channel}`); return { channel }; };
  apiModule.api.setUpdateAutoCheck = async (enabled: boolean) => { calls.push(`autoCheck:${enabled}`); return { enabled }; };
  apiModule.api.updates = async (refresh = false) => {
    refreshes.push(refresh);
    const answer = answers[Math.min(checks, answers.length - 1)];
    checks++;
    if (answer instanceof Error) throw answer;
    return answer;
  };
  apiModule.api.syncImages = async (replaceUploaded = false) => { calls.push(replaceUploaded ? "syncImages:replaceUploaded" : "syncImages"); return { catalog_version: "2026-10-12.11111111", created: 0, updated: 1, deleted: 0, deprecated: 0, skipped: [], series: [] }; };
  apiModule.api.syncInferenceTemplates = async () => { calls.push("syncTemplates"); return { models: 382, package_digest: "aabbccdd", version: "2026-10-11.aabbccdd" }; };
  apiModule.api.uploadOfficialInferenceCatalog = async (file: File) => { calls.push(`uploadTemplates:${file.name}`); return { models: 382, package_digest: "eeff", version: "2026-10-11.eeff0011" }; };
  apiModule.api.importImageCatalogFile = async (file: File) => { calls.push(`uploadImages:${file.name}`); return { catalog_version: "2026-10-12.22222222", created: 1, updated: 0, deleted: 0, deprecated: 0, skipped: [], series: [] }; };
  return { calls, refreshes, checks: () => checks, restore: () => Object.assign(apiModule.api, original) };
}

function renderCard() {
  return render(<I18nextProvider i18n={i18n}><UpdatesCard /></I18nextProvider>);
}

function row(name: string): HTMLElement {
  const cell = screen.getByText(name);
  const tr = cell.closest("tr");
  assert.ok(tr, `no table row for ${name}`);
  return tr as HTMLElement;
}

test("shows each item against the channel without naming the sources", async () => {
  const s = stub([statusFixture({ server: { ...statusFixture().server, self_upgrade: false, self_upgrade_blocker: "not_writable", upgrade_command: "sudo gpuworks upgrade" } })]);
  try {
    const { container } = renderCard();
    await waitFor(() => assert.ok(screen.getByText("f90e474e")));
    const updateGroup = within(screen.getByRole("region", { name: u.updateGroup }));
    assert.equal(updateGroup.queryByRole("switch", { name: u.autoCheck }), null);
    assert.ok(within(container.querySelector<HTMLElement>(".gw-card-head")!).getByRole("switch", { name: u.autoCheck }));
    assert.ok(updateGroup.getByRole("button", { name: u.check }));
    const build = within(screen.getByRole("region", { name: u.currentBuild }));
    assert.ok(build.getByText(commonLocale.buildInfo.unmatched));
    assert.ok(build.getByText(commonLocale.buildInfo.kind.unknown));
    assert.ok(build.getByText(commonLocale.buildInfo.description.unknown));
    assert.deepEqual(s.refreshes, [false], "opening the page reuses the server's last check");
    assert.ok(!/oss-cn-shanghai|dl\.gpuworks\.ai|context deadline/.test(container.textContent ?? ""), "the page does not list distribution sources");
    assert.ok(within(row(u.server)).getByText(u.available));
    assert.ok(within(row(u.server)).getByText("sudo gpuworks upgrade"));
    assert.ok(within(row(u.images)).getByText(u.upToDate));
    assert.ok((within(row(u.images)).getByRole("button", { name: u.apply }) as HTMLButtonElement).disabled);
    assert.ok(within(row(u.templates)).getByText(u.available));
    const templateActions = within(row(u.templates)).getAllByRole("button").map(button => button.textContent);
    assert.deepEqual(templateActions, [u.apply, u.uploadPackage]);
    assert.ok(!(within(row(u.templates)).getByRole("button", { name: u.apply }) as HTMLButtonElement).disabled);
  } finally {
    s.restore();
  }
});

// The long ID comes from the pre-#1305 channel. These are display fixtures,
// not successful imports of a legacy projection by the current server.
const longProjection = "schema8.b9868792dc36752bb26f24ca8670b472dfb0a9b5317cdec2effdbe86934ea098";

test("the image row uses catalog dates, never the server build date, and leaves raw IDs intact", async () => {
  const before = statusFixture({
    image_catalog: { current: "2026-12-17.19bec879", latest: longProjection, update_available: true, compatible: true },
  });
  const dated = statusFixture({
    image_catalog: { current: "schema8.01234567", current_date: "2026-12-17", latest: "schema8.b9868792", latest_date: "2026-12-24", update_available: true, compatible: true },
  });
  const same = statusFixture({
    image_catalog: { current: longProjection, latest: longProjection, latest_date: "2026-12-24", update_available: false, compatible: true },
  });
  const s = stub([before, dated, same]);
  try {
    renderCard();
    await screen.findByText(u.images);
    const images = () => within(row(u.images));
    assert.equal(images().queryAllByText("2026-12-17.19bec879").length, 1);
    assert.equal(images().queryAllByText("schema8.b9868792").length, 1);
    assert.equal(within(row(u.templates)).queryAllByText(before.template_catalog.latest!).length, 1);
    await userEvent.click(screen.getByRole("button", { name: u.check }));
    await waitFor(() => assert.equal(images().queryAllByText("2026-12-24.b9868792").length, 1));
    assert.equal(images().queryAllByText("2026-12-17.01234567").length, 1);
    assert.equal(images().queryAllByText(u.available).length, 1);
    await userEvent.click(screen.getByRole("button", { name: u.check }));
    await waitFor(() => assert.equal(images().queryAllByText("2026-12-24.b9868792").length, 2));
    assert.equal(images().queryAllByText(u.upToDate).length, 1);
    assert.equal(before.image_catalog.latest, longProjection);
    assert.equal(dated.image_catalog.latest, "schema8.b9868792");
    assert.deepEqual(s.calls, []);
  } finally {
    s.restore();
  }
});

// Match TestChannelUsesMeasuredCatalogForStatusAndSync and the full V10
// catalog selected from the 2026-12-24 channel.
test("sync applies the full image catalog and reports its own version", async () => {
  const version = "2026-12-24.60ee96d2";
  const channel = { latest: version, latest_date: "2026-12-24", compatible: true };
  const s = stub([
    statusFixture({ image_catalog: { ...channel, current: "2026-12-17.19bec879", update_available: true } }),
    statusFixture({ image_catalog: { ...channel, current: version, current_date: "2026-12-24", update_available: false } }),
  ]);
  apiModule.api.syncImages = async () => ({ catalog_version: version, created: 0, updated: 1, deleted: 0, deprecated: 0, skipped: [], series: [] });
  try {
    renderCard();
    await screen.findByText(u.images);
    const images = () => within(row(u.images));
    await userEvent.click(images().getByRole("button", { name: u.apply }));
    await waitFor(() => assert.equal(images().queryAllByText(version).length, 2));
    await screen.findByText(u.imagesApplied.replace("{{version}}", version));
    assert.equal(images().queryAllByText(u.upToDate).length, 1);
  } finally {
    s.restore();
  }
});

test("a dated legacy projection is displayed but a refused sync leaves the current catalog in place", async () => {
  const current = "2026-12-17.19bec879";
  const s = stub([statusFixture({
    image_catalog: { current, latest: "schema8.b9868792", latest_date: "2026-12-24", update_available: true, compatible: true },
  })]);
  // The actual 400 response from TestChannelRejectsDatedProjectionWithoutFullCatalog.
  apiModule.api.syncImages = async () => {
    throw new APIError("IMAGE_MANIFEST_LEGACY_PROJECTION", { path: "image_catalog_v10.path" }, "this catalog is for older servers", 400);
  };
  try {
    renderCard();
    await screen.findByText(u.images);
    const images = () => within(row(u.images));
    assert.equal(images().queryAllByText("2026-12-24.b9868792").length, 1);
    // A previous card's success toast may still be fading out in the document.
    const successToasts = () => screen.queryAllByText(/System image catalog updated to/);
    const previous = new Set(successToasts());
    await userEvent.click(images().getByRole("button", { name: u.apply }));
    const refusal = await screen.findByText(/image_catalog_v10\.path/);
    assert.doesNotMatch(refusal.textContent ?? "", /schema 3/i);
    assert.equal(images().queryAllByText(current).length, 1);
    assert.equal(successToasts().some(toast => !previous.has(toast)), false);
    assert.equal(s.checks(), 1);
  } finally {
    s.restore();
  }
});

// A schema 3 upload can use either name. IsLegacyProjection checks the
// manifest schema too, so both versions are accepted as custom labels.
for (const version of ["2026-12-24.60ee96d2-schema8", longProjection]) {
  test(`an uploaded image catalog keeps its exact name ${version} through replacement confirmation`, async () => {
    const channel = { latest: "schema9.763e65d8", latest_date: "2026-12-24", compatible: true };
    const s = stub([
      statusFixture({ image_catalog: { ...channel, current: "before", update_available: true } }),
      statusFixture({ image_catalog: { ...channel, current: version, uploaded: true, replaces_upload: true, update_available: false } }),
    ]);
    apiModule.api.importImageCatalogFile = async () => ({ catalog_version: version, created: 1, updated: 0, deleted: 0, deprecated: 0, skipped: [], series: [] });
    try {
      renderCard();
      await screen.findByText(u.images);
      const images = () => within(row(u.images));
      const manifest = { schema_version: 3, catalog_version: version, series: [{ name: "runners", versions: [{ image_ref: "runner:test" }] }] };
      await userEvent.upload(images().getByLabelText(u.uploadManifest), new File([JSON.stringify(manifest)], "manifest.json", { type: "application/json" }));
      await waitFor(() => assert.equal(images().queryAllByText(version).length, 1));
      await screen.findByText(u.imagesApplied.replace("{{version}}", version));
      await userEvent.click(images().getByRole("button", { name: u.useChannel }));
      const dialog = await screen.findByRole("dialog", { name: u.useChannelTitle });
      const confirmation = u.useChannelConfirm.replace("{{current}}", version).replace("{{latest}}", "2026-12-24.763e65d8");
      assert.equal(within(dialog).queryAllByText(confirmation).length, 1);
      assert.deepEqual(s.calls, []);
    } finally {
      s.restore();
    }
  });
}

test("the uploaded name stays intact without a channel response or with an identical channel ID", async () => {
  const uploaded = { current: longProjection, uploaded: true, update_available: false, compatible: true };
  const s = stub([
    statusFixture({ available: false, source: undefined, sources: [], image_catalog: uploaded }),
    statusFixture({ image_catalog: { ...uploaded, latest: longProjection, latest_date: "2026-12-24" } }),
  ]);
  try {
    renderCard();
    await screen.findByText(u.images);
    const images = () => within(row(u.images));
    assert.equal(images().queryAllByText(longProjection).length, 1);
    await userEvent.click(screen.getByRole("button", { name: u.check }));
    await waitFor(() => assert.equal(images().queryAllByText(longProjection).length, 2));
    assert.equal(images().queryAllByRole("button", { name: u.useChannel }).length, 0);
  } finally {
    s.restore();
  }
});

for (const [current, latest, displayedCurrent, displayedLatest] of [
  ["2026-12-21.5136397f-schema8", "schema8.b9868792", "2026-12-21.5136397f", "schema8.b9868792"],
  ["schema8.b9868792" + "a".repeat(56), "schema8.b9868792", "schema8.b9868792aaaa", "schema8.b9868792"],
  ["schema9.01234567" + "a".repeat(56), "schema9.01234567" + "b".repeat(56), "schema9.01234567aaaa", "schema9.01234567bbbb"],
  ["2026-12-21.5136397f", "2026-12-21.5136397f-schema8", "2026-12-21.5136397f", "2026-12-21.5136397f-schema8"],
  ["schema8.0123456789ab" + "c".repeat(52), "schema8.0123456789ab" + "d".repeat(52), "schema8.0123456789ab" + "c".repeat(52), "schema8.0123456789ab" + "d".repeat(52)],
  ["custom-schema8", "schema8.local", "custom-schema8", "schema8.local"],
]) {
  test(`system image versions show ${displayedCurrent} and ${displayedLatest}`, async () => {
    const s = stub([statusFixture({ image_catalog: { current, latest, update_available: true, compatible: true } })]);
    try {
      renderCard();
      await screen.findByText(u.images);
      const images = within(row(u.images));
      assert.equal(images.queryAllByText(displayedCurrent).length, 1);
      assert.equal(images.queryAllByText(displayedLatest).length, 1);
    } finally {
      s.restore();
    }
  });
}

test("the running build shows when its binary was built even if the channel index was republished later", async () => {
  const value = statusFixture();
  const build = { version: value.server.current, kind: "prerelease" as const, build_channel: value.channel,
    built_at: "2026-11-09T04:30:00Z", published_at: "2026-11-16T10:34:00Z", published_version: value.server.current };
  value.server.current_build = build;
  const s = stub([value]);
  try {
    renderCard();
    const summary = await screen.findByRole("region", { name: u.currentBuild });
    assert.equal(within(summary).getByText(u.buildFields.builtAt).nextElementSibling?.textContent, formatTime(build.built_at));
    assert.ok(within(summary).getByText(u.buildFields.matched));
    assert.equal(within(summary).queryByText(formatTime(build.published_at)), null);
  } finally {
    s.restore();
  }
});

test("updating a catalog applies it and checks again", async () => {
  const s = stub([statusFixture(), statusFixture({ template_catalog: { current: "2026-10-11.aabbccdd", latest: "2026-10-11.aabbccdd", update_available: false, compatible: true } })]);
  try {
    renderCard();
    const apply = await waitFor(() => within(row(u.templates)).getByRole("button", { name: u.apply }));
    apply.focus();
    await userEvent.keyboard("{Enter}");
    await waitFor(() => assert.deepEqual(s.calls, ["syncTemplates"]));
    await waitFor(() => assert.equal(s.checks(), 2));
    await waitFor(() => assert.ok(within(row(u.templates)).getByText(u.upToDate)));
  } finally {
    s.restore();
  }
});

// An uploaded system image catalog differs from the channel's because an administrator chose it:
// the row says so instead of offering an update, and the channel's catalog replaces it only after
// the administrator is told what that deletes.
test("an uploaded image catalog is not shown as out of date, and the channel's replaces it only after a confirmation", async () => {
  const uploaded = { current: "2026-11-23.swr-p1-p2-demo", latest: "2026-11-22.80600a3e", update_available: false, uploaded: true, replaces_upload: true, compatible: true };
  const s = stub([statusFixture({ image_catalog: uploaded }), statusFixture({ image_catalog: { current: "2026-11-22.80600a3e", latest: "2026-11-22.80600a3e", update_available: false, compatible: true } })]);
  try {
    renderCard();
    const images = await waitFor(() => row(u.images));
    assert.ok(within(images).getByText(u.uploaded));
    assert.equal(within(images).queryByText(u.available), null);
    assert.equal(within(images).queryByRole("button", { name: u.apply }), null);

    // Declining leaves the uploaded catalog in force.
    await userEvent.click(within(images).getByRole("button", { name: u.useChannel }));
    let dialog = await screen.findByRole("dialog", { name: u.useChannelTitle });
    assert.ok(within(dialog).getByText("The channel's catalog 2026-11-22.80600a3e replaces the uploaded 2026-11-23.swr-p1-p2-demo. Versions only the upload has are deleted, or kept as old versions while in use."));
    await userEvent.click(within(dialog).getByRole("button", { name: "Cancel" }));
    await waitFor(() => assert.equal(screen.queryByRole("dialog", { name: u.useChannelTitle }), null));
    assert.deepEqual(s.calls, []);

    await userEvent.click(within(row(u.images)).getByRole("button", { name: u.useChannel }));
    dialog = await screen.findByRole("dialog", { name: u.useChannelTitle });
    await userEvent.click(within(dialog).getByRole("button", { name: u.useChannel }));
    // The server replaces an uploaded catalog only when told to.
    await waitFor(() => assert.deepEqual(s.calls, ["syncImages:replaceUploaded"]));
    await waitFor(() => assert.ok(within(row(u.images)).getByText(u.upToDate)));
    assert.equal(within(row(u.images)).queryByRole("button", { name: u.useChannel }), null);
  } finally {
    s.restore();
  }
});

// An uploaded catalog that is the channel's own is simply current.
test("an uploaded image catalog equal to the channel's is up to date", async () => {
  const s = stub([statusFixture({ image_catalog: { current: "2026-10-09.f085e40b", latest: "2026-10-09.f085e40b", update_available: false, uploaded: true, compatible: true } })]);
  try {
    renderCard();
    await waitFor(() => assert.ok(within(row(u.images)).getByText(u.upToDate)));
    assert.equal(within(row(u.images)).queryByRole("button", { name: u.useChannel }), null);
  } finally {
    s.restore();
  }
});

test("a template update names what needs a newer server and keeps it on the page", async () => {
  const s = stub([statusFixture(), statusFixture({ template_catalog: { current: "2026-10-11.aabbccdd", latest: "2026-10-11.aabbccdd", update_available: false, compatible: true } })]);
  const skipped = [
    { model_id: "org/whole", reason: "field future_field not found in type inferencecatalog.InferenceModel" },
    { model_id: "org/partial", spec: "bf16-next", reason: "field future_spec_field not found in type inferencecatalog.InferenceSpec" },
    ...Array.from({ length: 21 }, (_, index) => ({ model_id: `org/many-${index}`, spec: "s", reason: "newer" })),
  ];
  apiModule.api.syncInferenceTemplates = async () => { s.calls.push("syncTemplates"); return { models: 380, package_digest: "aabbccdd", version: "2026-10-11.aabbccdd", skipped }; };
  try {
    renderCard();
    assert.equal(screen.queryByRole("list", { name: u.templatesSkippedList }), null, "nothing is listed before an update");
    const apply = await waitFor(() => within(row(u.templates)).getByRole("button", { name: u.apply }));
    await userEvent.click(apply);
    const list = await waitFor(() => screen.getByRole("list", { name: u.templatesSkippedList }));
    assert.ok(screen.getByText(u.templatesSkipped_other.replace("{{count}}", "23")));
    assert.ok(screen.getByText(u.templatesSkippedHelp));
    assert.ok(within(list).getByText("org/whole"));
    assert.equal(within(list).getByText("org/partial · bf16-next").closest("li")?.title, skipped[1].reason);
    assert.equal(within(list).getAllByRole("listitem").length, 20, "a long list is cut");
    assert.ok(screen.getByText(u.templatesSkippedMore_other.replace("{{count}}", "3")));
    // The list outlives the status refresh that follows the update.
    await waitFor(() => assert.ok(within(row(u.templates)).getByText(u.upToDate)));
    assert.ok(screen.getByRole("list", { name: u.templatesSkippedList }));
  } finally {
    s.restore();
  }
});

test("uploads go to the official endpoints even when no source answers", async () => {
  const s = stub([statusFixture({
    available: false, source: undefined,
    sources: [{ url: "https://dl.gpuworks.ai", ok: false, latency_ms: 0, error: "dial tcp: i/o timeout" }],
    server: { current: "f62e36c0", update_available: false, installable: false },
    image_catalog: { current: "2026-10-09.f085e40b", update_available: false, compatible: true },
    template_catalog: { current: "2026-09-14.24bd7470", update_available: false, compatible: true },
  })]);
  try {
    const { container } = renderCard();
    await waitFor(() => assert.ok(screen.getByText(u.unavailable)));
    assert.equal(within(row(u.templates)).getAllByText(u.unknown).length, 1);
    assert.ok((within(row(u.images)).getByRole("button", { name: u.apply }) as HTMLButtonElement).disabled);
    const inputs = container.querySelectorAll<HTMLInputElement>("input[type=file]");
    assert.equal(inputs.length, 2);
    await userEvent.upload(inputs[1], new File([new Uint8Array([0x1f, 0x8b])], "templates.tar.gz", { type: "application/gzip" }));
    await waitFor(() => assert.deepEqual(s.calls, ["uploadTemplates:templates.tar.gz"]));
    await userEvent.upload(inputs[0], new File(['{"schema_version":3}'], "manifest.json", { type: "application/json" }));
    await waitFor(() => assert.deepEqual(s.calls, ["uploadTemplates:templates.tar.gz", "uploadImages:manifest.json"]));
  } finally {
    s.restore();
  }
});

test("a catalog that needs a newer server cannot be applied", async () => {
  const s = stub([statusFixture({ template_catalog: { current: "2026-09-14.24bd7470", latest: "2026-12-01.99999999", update_available: true, compatible: false } })]);
  try {
    renderCard();
    await waitFor(() => assert.ok(within(row(u.templates)).getByText(u.needsServer)));
    assert.ok((within(row(u.templates)).getByRole("button", { name: u.apply }) as HTMLButtonElement).disabled);
  } finally {
    s.restore();
  }
});

test("a template download failure preserves server and image updates", async () => {
  const s = stub([statusFixture({
    server: { current: "old", latest: "new", update_available: true, installable: true, self_upgrade: true },
    image_catalog: { current: "old", latest: "new", update_available: true, compatible: true },
    template_catalog: {
      current: "old", latest: "new", update_available: true, compatible: false,
      check_error: { code: "UPDATE_DOWNLOAD_FAILED", params: { file: "templates.tar.gz", detail: "HTTP 404" }, message: "fallback" },
    },
  })]);
  try {
    renderCard();
    const expected = commonLocale.apiError.UPDATE_DOWNLOAD_FAILED.replace("{{file}}", "templates.tar.gz").replace("{{detail}}", "HTTP 404");
    await waitFor(() => assert.ok(within(row(u.templates)).getByText(expected)));
    assert.equal(within(row(u.templates)).queryByText(u.needsServer), null);
    assert.ok((within(row(u.templates)).getByRole("button", { name: u.apply }) as HTMLButtonElement).disabled);
    assert.equal((within(row(u.images)).getByRole("button", { name: u.apply }) as HTMLButtonElement).disabled, false);
    assert.equal((within(row(u.server)).getByRole("button", { name: picker.title }) as HTMLButtonElement).disabled, false);
  } finally {
    s.restore();
  }
});

test("a failed check is shown in the reader's words", async () => {
  const s = stub([new APIError("ADMINISTRATOR_REQUIRED", {}, "administrator role required", 403)]);
  try {
    renderCard();
    await waitFor(() => assert.ok(screen.getByText(commonLocale.apiError.ADMINISTRATOR_REQUIRED)));
  } finally {
    s.restore();
  }
});

function stubServerUpgrade(answers: Array<UpdateStatus>, healthVersions: string[]) {
  const s = stub(answers);
  const original = { serverVersions: apiModule.api.serverVersions, upgradeServer: apiModule.api.upgradeServer, uploadServerArchive: apiModule.api.uploadServerArchive };
  const originalFetch = globalThis.fetch;
  apiModule.api.serverVersions = async channel => ({ channel, platform:"linux/arm64", versions:[
    { version:"newer-head", built_at:"2026-10-12", sha256:"head" },
    { version:"f90e474e", built_at:"2026-10-11", sha256:"selected" },
  ] });
  apiModule.api.upgradeServer = async target => {
    assert.equal(target?.channel, "nightly");
    assert.equal(target?.version, "f90e474e");
    assert.equal(target?.sha256, "selected");
    s.calls.push("upgradeServer"); return { from: "f62e36c0", to: "f90e474e", backup: "/opt/gpuworks/server/backups/b.tar.gz" }; };
  apiModule.api.uploadServerArchive = async (file: File) => { s.calls.push(`uploadServer:${file.name}`); return { from: "f62e36c0", to: "f90e474e", backup: "/opt/gpuworks/server/backups/b.tar.gz" }; };
  let probe = 0;
  globalThis.fetch = (async (input: RequestInfo | URL) => {
    if (String(input) !== "/healthz") throw new Error(`unexpected fetch ${String(input)}`);
    const version = healthVersions[Math.min(probe, healthVersions.length - 1)];
    probe++;
    return new Response(JSON.stringify({ status: "ok", version }), { status: 200 });
  }) as typeof fetch;
  return {
    ...s,
    probes: () => probe,
    restore: () => { s.restore(); Object.assign(apiModule.api, original); globalThis.fetch = originalFetch; },
  };
}

const selfUpgradable = { current: "f62e36c0", latest: "f90e474e", built_at: "2026-10-11T01:03:15+08:00", update_available: true, installable: true, self_upgrade: true };

function requireServerUpgradeReady() {
  const button = within(row(u.server)).getByRole("button", { name: picker.title }) as HTMLButtonElement;
  assert.ok(!screen.queryByText(u.checking), "the update check has not finished");
  assert.ok(!button.closest(".ant-spin-blur"), "the update table is still loading");
  assert.equal(button.disabled, false);
  return button;
}

function readyServerUpgrade() {
  return waitFor(requireServerUpgradeReady);
}

test("long histories keep the preferred target visible and filter by release or signed commit without selecting a hidden package", async () => {
  const s = stubServerUpgrade([statusFixture({ server: selfUpgradable })], []);
  const releases = Array.from({ length: 8 }, (_, index) => ({
    version: `v26.11.${8 - index}`, built_at: "2026-11-01", sha256: String(index),
    reason: index < 5 ? "arch" as const : undefined,
    commit: index === 7 ? "abcdef1234567890" : undefined,
  }));
  apiModule.api.serverVersions = async channel => ({ channel, platform: "linux/arm64", versions: releases });
  try {
    renderCard();
    await userEvent.click(await readyServerUpgrade());
    const drawer = within(await screen.findByRole("dialog"));
    await drawer.findByRole("radio", { name: "v26.11.3", checked: true });
    assert.equal(drawer.getAllByRole("radio").length, 6);
    assert.equal(drawer.queryByRole("radio", { name: "v26.11.1" }), null);
    await userEvent.click(drawer.getByRole("button", { name: picker.showAll.replace("{{count}}", "8") }));
    assert.equal(drawer.getAllByRole("radio").length, 8);
    const input = drawer.getByRole("searchbox", { name: picker.search });
    await userEvent.type(input, "not-found");
    assert.ok(drawer.getByText(picker.noMatch));
    const proceed = (version: string) => drawer.getByRole("button", { name: picker.upgradeTo.replace("{{version}}", version) }) as HTMLButtonElement;
    assert.equal(proceed(picker.selectedTarget).disabled, true);
    await userEvent.clear(input);
    await userEvent.type(input, " ABCDEF12 ");
    assert.equal(drawer.getAllByRole("radio").length, 1);
    assert.equal(drawer.queryByText(picker.latest), null);
    await userEvent.click(drawer.getByRole("radio", { name: "v26.11.1" }));
    await userEvent.click(drawer.getByRole("button", { name: picker.showRecent }));
    assert.ok(drawer.getByRole("radio", { name: "v26.11.1", checked: true }));
    await userEvent.click(proceed("v26.11.1"));
    assert.ok(await screen.findByRole("dialog", { name: picker.confirmTitle.replace("{{version}}", "v26.11.1") }));
    assert.deepEqual(s.calls, []);
  } finally {
    s.restore();
  }
});

test("the existing backup reason stays disabled without promising a restore operation", async () => {
  const s = stubServerUpgrade([statusFixture({ server: selfUpgradable })], []);
  apiModule.api.serverVersions = async channel => ({ channel, platform: "linux/arm64", versions: [
    { version: "legacy", built_at: "2026-11-01", sha256: "three", reason: "backup" },
  ] });
  try {
    renderCard();
    await userEvent.click(await readyServerUpgrade());
    const drawer = within(await screen.findByRole("dialog"));
    const radio = await drawer.findByRole("radio", { name: "legacy" }) as HTMLButtonElement;
    assert.equal(radio.getAttribute("aria-disabled"), "true");
    assert.equal(radio.closest("label")?.getAttribute("data-disabled"), "true");
    assert.ok(drawer.getByText(picker.reasons.backup));
    assert.equal((drawer.getByRole("button", { name: picker.upgradeTo.replace("{{version}}", picker.selectedTarget) }) as HTMLButtonElement).disabled, true);
    assert.doesNotMatch(screen.getByRole("dialog").textContent ?? "", /restore|backup/i);
    assert.deepEqual(s.calls, []);
  } finally { s.restore(); }
});

for (const runningChannel of ["release", "nightly", undefined]) {
  test(`only a known cross-channel installation warns before confirmation (${runningChannel ?? "unknown"})`, async () => {
    const s = stubServerUpgrade([statusFixture({ server: { ...selfUpgradable,
      current_build: runningChannel ? { version: selfUpgradable.current, kind: "prerelease", build_channel: runningChannel } : undefined,
    } })], []);
    try {
      renderCard();
      await userEvent.click(await readyServerUpgrade());
      const drawer = within(await screen.findByRole("dialog"));
      await userEvent.click(await drawer.findByRole("radio", { name: "f90e474e" }));
      assert.equal(screen.queryByText(picker.crossChannelWarning), null);
      await userEvent.click(drawer.getByRole("button", { name: picker.upgradeTo.replace("{{version}}", "f90e474e") }));
      const dialog = within(await screen.findByRole("dialog", { name: picker.confirmTitle.replace("{{version}}", "f90e474e") }));
      assert.equal(Boolean(dialog.queryByText(picker.crossChannelWarning)), runningChannel === "release");
      if (runningChannel === "release") {
        assert.ok(dialog.getByText(picker.crossChannelWarning).compareDocumentPosition(dialog.getByText(u.serverConfirm)) & Node.DOCUMENT_POSITION_FOLLOWING,
          "the cross-channel warning appears before the upgrade explanation");
      }
      assert.deepEqual(s.calls, [], "selecting a version does not install it");
      await userEvent.click(dialog.getByRole("button", { name: picker.back }));
      await screen.findByRole("dialog", { name: picker.title });
      assert.equal(screen.queryByText(picker.crossChannelWarning), null);
      assert.deepEqual(s.calls, [], "returning to the picker does not install it");
    } finally { s.restore(); }
  });
}

test("the console upgrades the server after confirming and waits for the new version", async () => {
  const after = statusFixture({ server: { ...selfUpgradable, current: "f90e474e", update_available: false } });
  const s = stubServerUpgrade([statusFixture({ server: selfUpgradable }), after], ["f90e474e"]);
  try {
    apiModule.api.agentFleetSummary = async () => ({ target: "f90e474e", align: 3, upgrade: 0, downgrade: 1, different_build: 2, check: 1, offline: 1 });
    renderCard();
    const upgrade = await readyServerUpgrade();
    await userEvent.click(upgrade);
    const drawer = await screen.findByRole("dialog");
    await userEvent.click(await within(drawer).findByRole("radio", { name: "f90e474e" }));
    await userEvent.click(within(drawer).getByRole("button", { name: picker.upgradeTo.replace("{{version}}", "f90e474e") }));
    const dialog = await screen.findByRole("dialog", { name: picker.confirmTitle.replace("{{version}}", "f90e474e") });
    assert.deepEqual(s.calls, [], "nothing happens before the confirmation");
    assert.ok(!screen.queryByRole("link", { name: u.viewNodes }), "the upgrade notice is hidden");
    await userEvent.click(within(dialog).getByRole("button", { name: picker.confirm }));
    await waitFor(() => assert.deepEqual(s.calls, ["upgradeServer"]));
    await waitFor(() => assert.ok(s.probes() >= 1));
    await waitFor(() => assert.equal(s.checks(), 2));
    await waitFor(() => assert.ok(within(row(u.server)).getByText(u.upToDate)));
    assert.equal((within(row(u.server)).getByRole("button", { name: picker.title }) as HTMLButtonElement).disabled, true);
    const notice = (await screen.findByRole("link", { name: u.viewNodes })).closest("tr")!;
    assert.equal(notice.previousElementSibling, row(u.server));
    assert.equal(notice.nextElementSibling, row(u.images));
    // The notice says what is left to do in the operator's terms, not the
    // server's build classes, and leads to the nodes it is about.
    assert.match(notice.textContent ?? "", /Server upgraded to f90e474e; 3 nodes need their Agent upgraded/);
    assert.match(notice.textContent ?? "", /3 can upgrade · 1 cannot upgrade for now/);
    assert.doesNotMatch(notice.textContent ?? "", /downgrade|different build|alignment|offline/i);
    assert.deepEqual(within(notice).getAllByRole("link").map(link => link.getAttribute("href")), ["/nodes?agent_upgrade=align"]);
    within(notice).getByRole("button", { name: "Close" }).focus();
    await userEvent.keyboard("{Enter}");
    await waitFor(() => assert.ok(!screen.queryByRole("link", { name: u.viewNodes }), "the upgrade notice is hidden"));
  } finally {
    s.restore();
  }
});

test("a release that cannot open this server's database is named in the confirmation", async () => {
  const server = { ...selfUpgradable, current: "b5137981c", update_available: false, unpublished_build: true,
    current_build: { version: "b5137981c", kind: "development" as const, build_channel: "nightly" } };
  const s = stubServerUpgrade([statusFixture({ server }), statusFixture({ server: { ...selfUpgradable, current: "f90e474e", update_available: false } })], ["f90e474e"]);
  const versions = apiModule.api.serverVersions;
  apiModule.api.serverVersions = async channel => ({ channel, platform: "linux/arm64", versions: [
    { version: "newer-head", built_at: "2026-10-12", sha256: "head" },
    { version: "f90e474e", built_at: "2026-10-11", sha256: "selected", downgrades_schema: true },
  ] });
  void versions;
  try {
    renderCard();
    await userEvent.click(await readyServerUpgrade());
    const drawer = await screen.findByRole("dialog");
    await userEvent.click(await within(drawer).findByRole("radio", { name: "f90e474e" }));
    await userEvent.click(within(drawer).getByRole("button", { name: picker.upgradeTo.replace("{{version}}", "f90e474e") }));
    const dialog = await screen.findByRole("dialog", { name: picker.confirmTitle.replace("{{version}}", "f90e474e") });
    assert.ok(within(dialog).getByText(picker.schemaWarning));
  } finally {
    s.restore();
  }
});

// GWKS-519: a branch build made after the channel's newest release is not one of its releases.
// The server says so; the page then neither calls it up to date nor locks the picker, and
// warns before a channel release replaces it.
test("a build the channel did not publish is not called up to date and can be replaced by a channel release", async () => {
  const server = { ...selfUpgradable, current: "b5137981c", update_available: false, unpublished_build: true,
    current_build: { version: "b5137981c", kind: "development" as const, build_channel: "nightly" } };
  const s = stubServerUpgrade([statusFixture({ server }), statusFixture({ server: { ...selfUpgradable, current: "f90e474e", update_available: false } })], ["f90e474e"]);
  try {
    renderCard();
    await waitFor(() => assert.ok(within(row(u.server)).getByText(u.unpublishedBuild)));
    assert.equal(within(row(u.server)).queryByText(u.upToDate), null);
    await userEvent.click(await readyServerUpgrade());
    const drawer = await screen.findByRole("dialog");
    await userEvent.click(await within(drawer).findByRole("radio", { name: "f90e474e" }));
    await userEvent.click(within(drawer).getByRole("button", { name: picker.upgradeTo.replace("{{version}}", "f90e474e") }));
    const dialog = await screen.findByRole("dialog", { name: picker.confirmTitle.replace("{{version}}", "f90e474e") });
    assert.ok(within(dialog).getByText(picker.unpublishedWarning));
    assert.equal(within(dialog).queryByText(picker.crossChannelWarning), null);
    assert.deepEqual(s.calls, [], "nothing happens before the confirmation");
    await userEvent.click(within(dialog).getByRole("button", { name: picker.confirm }));
    await waitFor(() => assert.deepEqual(s.calls, ["upgradeServer"]));
  } finally {
    s.restore();
  }
});

test("a current server keeps the picker locked for an earlier release on another channel", async () => {
  const server = { ...selfUpgradable, current: selfUpgradable.latest, update_available: false,
    current_build: { version: selfUpgradable.latest, kind: "prerelease" as const, build_channel: "nightly" } };
  const current = statusFixture({ server });
  const release = statusFixture({ channel: "release", server: { ...server, latest: "v26.11.0" } });
  const s = stub([current, release]);
  try {
    renderCard();
    await waitFor(() => assert.ok(within(row(u.server)).getByText(u.upToDate)));
    const button = within(row(u.server)).getByRole("button", { name: picker.title }) as HTMLButtonElement;
    assert.equal(button.disabled, true);
    await userEvent.click(button);
    assert.equal(screen.queryByRole("dialog"), null);
    assert.equal((within(row(u.server)).getByRole("button", { name: u.uploadServer }) as HTMLButtonElement).disabled, false);
    assert.equal((within(row(u.templates)).getByRole("button", { name: u.apply }) as HTMLButtonElement).disabled, false);

    await userEvent.click(screen.getByRole("combobox"));
    await userEvent.click(await screen.findByRole("option", { name: u.channelRelease }));
    await waitFor(() => assert.ok(within(row(u.server)).getByText("v26.11.0")));
    assert.equal((within(row(u.server)).getByRole("button", { name: picker.title }) as HTMLButtonElement).disabled, true);
    assert.equal((within(row(u.server)).getByRole("button", { name: u.uploadServer }) as HTMLButtonElement).disabled, false);
    assert.equal(screen.queryByText(picker.crossChannelWarning), null, "saving the channel does not confirm an installation");
    assert.ok(within(row(u.server)).getByText(u.upToDate));
  } finally {
    s.restore();
  }
});

test("a held update check keeps the upgrade behind the loading veil until its answer arrives", async () => {
  const status = statusFixture({ server: selfUpgradable });
  const s = stubServerUpgrade([status], ["f90e474e"]);
  let answer: (status: UpdateStatus) => void = () => {};
  try {
    renderCard();
    await readyServerUpgrade();
    apiModule.api.updates = (refresh = false) => {
      s.refreshes.push(refresh);
      return new Promise((resolve) => { answer = resolve; });
    };
    await userEvent.click(screen.getByRole("button", { name: new RegExp(u.check) }));
    await waitFor(() => assert.deepEqual(s.refreshes, [false, true]));
    assert.ok(screen.getByText(u.checking));
    const upgrade = within(row(u.server)).getByRole("button", { name: picker.title });
    assert.ok(upgrade.closest(".ant-spin-blur"), "the existing button is present but cannot receive a pointer");
    assert.deepEqual(s.calls, []);
    assert.throws(requireServerUpgradeReady, /the update check has not finished/);
    answer(status);
    const readyUpgrade = await readyServerUpgrade();
    assert.ok(!readyUpgrade.closest(".ant-spin-blur"));
    assert.notEqual(getComputedStyle(readyUpgrade).pointerEvents, "none");
    assert.deepEqual(s.calls, [], "checking alone does not start an upgrade");
  } finally {
    s.restore();
  }
});

test("an uploaded release goes to the server upload endpoint", async () => {
  const s = stubServerUpgrade([statusFixture({ available: false, server: { ...selfUpgradable, latest: undefined, update_available: false } })], ["f90e474e"]);
  try {
    apiModule.api.agentFleetSummary = async () => ({ target: "f90e474e", align: 0, check: 2 });
    const { container } = renderCard();
    await waitFor(() => assert.ok(within(row(u.server)).getByRole("button", { name: new RegExp(u.uploadServer) })));
    const inputs = container.querySelectorAll<HTMLInputElement>("input[type=file]");
    assert.equal(inputs.length, 3, "server, image catalog and template catalog each take an upload");
    await userEvent.upload(inputs[0], new File([new Uint8Array([0x1f, 0x8b])], "gpuworks-f90e474e-linux-amd64.tar.gz", { type: "application/gzip" }));
    await waitFor(() => assert.deepEqual(s.calls, ["uploadServer:gpuworks-f90e474e-linux-amd64.tar.gz"]));
    const notice = (await screen.findByRole("link", { name: u.viewNodes })).closest("tr")!;
    assert.match(notice.textContent ?? "", /Server upgraded to f90e474e; 2 nodes cannot upgrade their Agent for now/);
    assert.deepEqual(within(notice).getAllByRole("link").map(link => link.getAttribute("href")), ["/nodes?agent_upgrade=check"]);
  } finally {
    s.restore();
  }
});

test("a browser without AbortSignal.any (Chrome 109) still sees the uploaded release answer", async () => {
  const s = stubServerUpgrade([statusFixture({ available: false, server: { ...selfUpgradable, latest: undefined, update_available: false } })], ["f62e36c0", "f90e474e"]);
  const any = Object.getOwnPropertyDescriptor(AbortSignal, "any");
  Reflect.deleteProperty(AbortSignal, "any");
  try {
    apiModule.api.agentFleetSummary = async () => ({ target: "f90e474e", align: 1, check: 0 });
    const { container } = renderCard();
    await waitFor(() => assert.ok(within(row(u.server)).getByRole("button", { name: new RegExp(u.uploadServer) })));
    await userEvent.upload(container.querySelectorAll<HTMLInputElement>("input[type=file]")[0],
      new File([new Uint8Array([0x1f, 0x8b])], "gpuworks-f90e474e-linux-amd64.tar.gz", { type: "application/gzip" }));
    await waitFor(() => assert.ok(s.probes() >= 2, "the probe retries after the old release answers"));
    const notice = (await screen.findByRole("link", { name: u.viewNodes })).closest("tr")!;
    assert.match(notice.textContent ?? "", /Server upgraded to f90e474e/);
  } finally {
    if (any) Object.defineProperty(AbortSignal, "any", any);
    s.restore();
  }
});

test("a cluster member shows why it cannot upgrade and offers no single-server command", async () => {
  const s = stub([statusFixture({ server: { ...selfUpgradable, self_upgrade: false, self_upgrade_blocker: "cluster_member" } })]);
  try {
    renderCard();
    await waitFor(() => assert.ok(within(row(u.server)).getByText(u.blocker.cluster_member)));
    assert.equal(within(row(u.server)).queryByText("sudo gpuworks upgrade"), null);
    assert.equal(within(row(u.server)).queryByRole("button", { name: u.upgrade }), null);
  } finally {
    s.restore();
  }
});

test("a cluster member sends the package to the settings tab that upgrades the cluster", async () => {
  const registry = await import("../src/extensions/index.ts");
  const Tab = () => null;
  registry.setConsoleExtensionsForTest([{ id: "ha", settingsTabs: [{ key: "ha", labelKey: "High availability", component: Tab, serves: ["cluster-upgrade"] }] }]);
  const s = stub([statusFixture({ server: { ...selfUpgradable, self_upgrade: false, self_upgrade_blocker: "cluster_member" } })]);
  try {
    renderCard();
    const text = u.blocker.cluster_member_tab.replace("{{tab}}", "High availability");
    await waitFor(() => assert.ok(within(row(u.server)).getByText(text)));
    const link = within(row(u.server)).getByRole("link", { name: u.openClusterUpgrade.replace("{{tab}}", "High availability") });
    assert.equal(link.getAttribute("href"), "#ha");
    link.focus();
    assert.equal(document.activeElement, link, "the link is reached with the keyboard");
    assert.equal(within(row(u.server)).queryByText(u.blocker.cluster_member), null, "the command-only text is replaced");
    assert.equal(within(row(u.server)).queryByText("sudo gpuworks upgrade"), null);
  } finally {
    s.restore();
    registry.setConsoleExtensionsForTest(undefined);
  }
});

test("a server that cannot upgrade itself shows the command and why", async () => {
  const s = stub([statusFixture({ server: { ...selfUpgradable, self_upgrade: false, self_upgrade_blocker: "not_writable", upgrade_command: "sudo gpuworks upgrade" } })]);
  try {
    renderCard();
    await waitFor(() => assert.ok(within(row(u.server)).getByText("sudo gpuworks upgrade")));
    assert.ok(within(row(u.server)).getByText(u.blocker.not_writable));
    assert.equal(within(row(u.server)).queryByRole("button", { name: u.upgrade }), null);
  } finally {
    s.restore();
  }
});

// Whether a command is offered, and which, is the server's (GWKS-944): the
// page shows upgrade_command as sent, for any blocker, and offers none when
// the server sends none - it neither builds one from the channel nor decides
// from the blocker that one applies.
test("the upgrade command is the server's: shown as sent for any blocker, and none when the server sends none", async () => {
  const fromServer = "sudo /usr/local/gpuworks/gpuworks upgrade --from-server-fixture";
  const s = stub([statusFixture({ server: { ...selfUpgradable, self_upgrade: false, self_upgrade_blocker: "not_writable", upgrade_command: fromServer } })]);
  try {
    const user = userEvent.setup();
    renderCard();
    await waitFor(() => assert.ok(within(row(u.server)).getByText(fromServer)));
    assert.equal(within(row(u.server)).queryByText("sudo gpuworks upgrade"), null, "the page builds no command of its own");
    await user.click(within(row(u.server)).getByRole("button", { name: commonLocale.gpuHealth.copyCommand }));
    assert.equal(await navigator.clipboard.readText(), fromServer);
    await navigator.clipboard.writeText("");
  } finally {
    s.restore();
  }
  cleanup();
  const none = stub([statusFixture({ server: { ...selfUpgradable, self_upgrade: false, self_upgrade_blocker: "not_writable" } })]);
  try {
    renderCard();
    await waitFor(() => assert.ok(within(row(u.server)).getByText(u.blocker.not_writable)));
    assert.equal(within(row(u.server)).queryByText(/gpuworks upgrade/), null, "no command when the server sends none");
    assert.equal(within(row(u.server)).queryByRole("button", { name: commonLocale.gpuHealth.copyCommand }), null);
  } finally {
    none.restore();
  }
});

// The supervise commands, and whether they apply, are the server's
// (GWKS-975): the page shows and copies them as sent, and builds none from
// the blocker and the install directory when the server sends none.
test("the supervise commands are the server's: shown as sent, and none when the server sends none", async () => {
  const host = "/srv/from-server/gpuworks restart --dir /srv/from-server --fixture";
  const container = "/srv/from-server/gpuworks serve --supervise --config /srv/from-server/server.yaml --fixture";
  const s = stub([statusFixture({ server: { ...selfUpgradable, self_upgrade: false, self_upgrade_blocker: "no_service_manager", install_dir: "/opt/gpuworks/server",
    supervise_host_command: host, supervise_container_command: container } })]);
  try {
    const user = userEvent.setup();
    renderCard();
    await waitFor(() => assert.ok(within(row(u.server)).getByText(host)));
    assert.ok(within(row(u.server)).getByText(container));
    assert.ok(within(row(u.server)).queryByText(/\/opt\/gpuworks\/server\/gpuworks/) === null, "the page builds no command from install_dir");
    const copies = within(row(u.server)).getAllByRole("button", { name: commonLocale.gpuHealth.copyCommand });
    assert.equal(copies.length, 2);
    await user.click(copies[1]);
    assert.equal(await navigator.clipboard.readText(), container);
    await navigator.clipboard.writeText("");
  } finally {
    s.restore();
  }
  cleanup();
  const none = stub([statusFixture({ server: { ...selfUpgradable, self_upgrade: false, self_upgrade_blocker: "no_service_manager", install_dir: "/opt/gpuworks/server" } })]);
  try {
    renderCard();
    await waitFor(() => assert.ok(within(row(u.server)).getByText(u.blocker.no_service_manager)));
    // The blocker's own text names "gpuworks serve --supervise"; a command
    // is a path to the binary. assert.ok keeps a failure from printing the
    // element, which node's assert would inspect for minutes.
    assert.ok(within(row(u.server)).queryByText(/\/gpuworks (restart|serve) /) === null, "no supervise command when the server sends none");
    assert.ok(within(row(u.server)).queryByRole("button", { name: commonLocale.gpuHealth.copyCommand }) === null, "nothing to copy");
  } finally {
    none.restore();
  }
});

test("an installed server nothing would restart is told how to run it behind its supervisor", async () => {
  const s = stub([statusFixture({ server: { ...selfUpgradable, self_upgrade: false, self_upgrade_blocker: "no_service_manager", install_dir: "/opt/gpuworks/server",
    supervise_host_command: "/opt/gpuworks/server/gpuworks restart --dir /opt/gpuworks/server",
    supervise_container_command: "/opt/gpuworks/server/gpuworks serve --supervise --config /opt/gpuworks/server/server.yaml" } })]);
  try {
    renderCard();
    const r = () => row(u.server);
    await waitFor(() => assert.ok(within(r()).getByText(u.blocker.no_service_manager)));
    assert.ok(within(r()).getByText("/opt/gpuworks/server/gpuworks restart --dir /opt/gpuworks/server"));
    assert.ok(within(r()).getByText("/opt/gpuworks/server/gpuworks serve --supervise --config /opt/gpuworks/server/server.yaml"));
    assert.equal(within(r()).queryByText("sudo gpuworks upgrade"), null, "the CLI upgrade is not what fixes it");
    assert.equal(within(r()).queryByRole("button", { name: u.upgrade }), null);
  } finally {
    s.restore();
  }
});

// The command is the server's, not built here: the fixture's is one the page
// could not derive from the directory or the channel.
const SHARED_ROOT_COMMAND = "sudo /srv/legacy/gpuworks upgrade --from-server-fixture";

test("an install in the shared root says why, shows the server's command as is, and copies it", async () => {
  const s = stub([statusFixture({ server: { ...selfUpgradable, self_upgrade: false, self_upgrade_blocker: "shared_root", install_dir: "/opt/gpuworks", upgrade_command: SHARED_ROOT_COMMAND } })]);
  try {
    const user = userEvent.setup();
    renderCard();
    const r = () => row(u.server);
    await waitFor(() => assert.ok(within(r()).getByText(u.sharedRootUpgrade.replace("{{dir}}", "/opt/gpuworks"))));
    assert.ok(within(r()).getByText(SHARED_ROOT_COMMAND));
    assert.equal(within(r()).queryByText(/^sudo \/opt\/gpuworks\/gpuworks upgrade/), null, "the page builds no command of its own");
    assert.equal(within(r()).queryByText("sudo gpuworks upgrade"), null);
    assert.equal(within(r()).queryByText(u.blocker.not_writable), null, "it is not a permission to grant");
    assert.equal(within(r()).queryByRole("button", { name: u.upgrade }), null);
    await user.hover(within(r()).getByRole("button", { name: commonLocale.helpTip.label }));
    assert.equal((await screen.findByRole("tooltip")).textContent, u.sharedRootUpgradeHelp, "why, and where new installs go, sit behind the help mark");
    await user.click(within(r()).getByRole("button", { name: commonLocale.gpuHealth.copyCommand }));
    assert.equal(await navigator.clipboard.readText(), SHARED_ROOT_COMMAND);
    await navigator.clipboard.writeText("");
    within(r()).getByRole("button", { name: commonLocale.gpuHealth.copyCommand }).focus();
    await user.keyboard("{Enter}");
    await waitFor(async () => assert.equal(await navigator.clipboard.readText(), SHARED_ROOT_COMMAND));
    // The version list says the same, naming the directory.
    const serverVersions = apiModule.api.serverVersions;
    apiModule.api.serverVersions = async channel => ({ channel, platform: "linux/amd64", versions: [] });
    try {
      await user.click(within(r()).getByRole("button", { name: picker.browse }));
      const drawer = within(await screen.findByRole("dialog", { name: picker.title }));
      assert.ok(drawer.getByText(u.blocker.shared_root.replace("{{dir}}", "/opt/gpuworks")));
      assert.equal(drawer.queryByText(/\{\{dir\}\}/), null, "the directory is filled in");
    } finally {
      apiModule.api.serverVersions = serverVersions;
    }
  } finally {
    s.restore();
  }
});

test("an install in the shared root reads in Chinese and still shows only the server's command", async () => {
  const zh = (ns: string) => JSON.parse(fs.readFileSync(new URL(`../src/i18n/locales/zh/${ns}.json`, import.meta.url), "utf8"));
  const zhSettings = zh("settings");
  i18n.addResourceBundle("zh", "settings", zhSettings);
  i18n.addResourceBundle("zh", "common", zh("common"));
  i18n.addResourceBundle("zh", "nodes", zh("nodes"));
  await i18n.changeLanguage("zh");
  const offline = "sudo /srv/legacy/gpuworks upgrade --archive /tmp/server-fixture.tgz";
  const s = stub([statusFixture({ has_channel: false, server: { ...selfUpgradable, self_upgrade: false, self_upgrade_blocker: "shared_root", install_dir: "/opt/gpuworks", upgrade_command: offline } })]);
  try {
    renderCard();
    const r = () => row(zhSettings.updates.server);
    await waitFor(() => assert.ok(within(r()).getByText(zhSettings.updates.sharedRootUpgrade.replace("{{dir}}", "/opt/gpuworks"))));
    assert.ok(within(r()).getByText(offline));
    assert.equal(within(r()).queryByText(/--archive <file>/), null, "the page does not add the archive form itself");
  } finally {
    s.restore();
    await i18n.changeLanguage("en");
  }
});

test("a server started without an installation keeps the CLI command", async () => {
  const s = stub([statusFixture({ server: { ...selfUpgradable, self_upgrade: false, self_upgrade_blocker: "no_service_manager", upgrade_command: "sudo gpuworks upgrade" } })]);
  try {
    renderCard();
    await waitFor(() => assert.ok(within(row(u.server)).getByText("sudo gpuworks upgrade")));
    assert.ok(within(row(u.server)).getByText(u.blocker.no_service_manager));
  } finally {
    s.restore();
  }
});

test("switching the channel shows it at once, checks it, and says when it is empty", async () => {
  const release = statusFixture({ channel: "release", available: false, unavailable_reason: "unpublished", server: { current: "f62e36c0", update_available: false, installable: false, self_upgrade: false } });
  const s = stub([statusFixture()]);
  let answer: (status: UpdateStatus) => void = () => {};
  try {
    renderCard();
    await waitFor(() => assert.ok(screen.getByText(u.channelNightlyNote)));
    // The check of the new channel is held until the test answers it.
    apiModule.api.updates = (refresh = false) => { s.refreshes.push(refresh); return new Promise((resolve) => { answer = resolve; }); };
    await userEvent.click(screen.getByRole("combobox"));
    await userEvent.click(await screen.findByRole("option", { name: u.channelRelease }));
    // Before any answer: the new channel, its help and "checking" are shown.
    await waitFor(() => assert.ok(screen.getByText(u.channelReleaseNote)));
    assert.ok(screen.getByText(u.checking));
    assert.deepEqual(s.calls, ["channel:release"]);
    await waitFor(() => assert.deepEqual(s.refreshes, [false, true]));
    answer(release);
    await waitFor(() => assert.ok(screen.getByText(u.unpublished.replace("{{channel}}", u.channelRelease))));
    assert.ok(screen.getByText(u.unpublishedHelp));
    assert.equal(screen.queryByText(u.unavailable), null, "an empty channel is not a network problem");
    assert.equal(screen.queryByText(u.checking), null);
  } finally {
    s.restore();
  }
});

test("a saved channel never shows the previous channel's offers if its check fails", async () => {
  const s = stub([statusFixture(), new Error("check failed")]);
  try {
    renderCard();
    await screen.findByText("f90e474e");
    await userEvent.click(screen.getByRole("combobox"));
    await userEvent.click(await screen.findByRole("option", {name:u.channelRelease}));
    await screen.findByText("check failed");
    assert.ok(screen.getByText(u.channelReleaseNote));
    assert.equal(within(row(u.server)).queryByText("f90e474e"), null);
  } finally { s.restore(); }
});

test("a channel that cannot be saved goes back to the one in use", async () => {
  const s = stub([statusFixture()]);
  apiModule.api.setUpdateChannel = async () => { throw new Error("server.yaml is read-only"); };
  try {
    renderCard();
    await waitFor(() => assert.ok(screen.getByText(u.channelNightlyNote)));
    await userEvent.click(screen.getByRole("combobox"));
    await userEvent.click(await screen.findByRole("option", { name: u.channelRelease }));
    await waitFor(() => assert.ok(screen.getByText(u.channelNightlyNote)));
    assert.equal(screen.queryByText(u.checking), null);
    assert.deepEqual(s.refreshes, [false], "nothing is checked for a channel that was not saved");
  } finally {
    s.restore();
  }
});

test("an unreadable channel says whether the network or the answer is at fault", async () => {
  for (const [reason, title, help] of [
    ["unreachable", u.unavailable, u.unavailableHelp],
    ["invalid", u.invalidIndex, u.invalidIndexHelp],
    [undefined, u.unavailable, u.unavailableHelp], // a server that does not name a reason
  ] as const) {
    const s = stub([statusFixture({ available: false, unavailable_reason: reason })]);
    try {
      const view = renderCard();
      await waitFor(() => assert.ok(screen.getByText(title)));
      assert.ok(screen.getByText(help));
      for (const other of [u.unavailable, u.invalidIndex]) {
        if (other !== title) assert.equal(screen.queryByText(other), null, `${String(reason)} also shows ${other}`);
      }
      view.unmount();
    } finally {
      s.restore();
    }
  }
});

// GWKS-612: a server without an online channel offers file updates only.
function noChannelFixture(server: Partial<UpdateStatus["server"]> = {}): UpdateStatus {
  return statusFixture({
    channel: "release", channel_editable: false, has_channel: false, checked_at: "0001-01-01T00:00:00Z",
    available: false, unavailable_reason: "no_channel", source: undefined, sources: [],
    server: { current: "v26.12.0", update_available: false, installable: false, self_upgrade: true, ...server },
    image_catalog: { current: "2026-11-30.11111111", update_available: false, compatible: true },
    template_catalog: { current: "2026-11-28.22222222", update_available: false, compatible: true },
  });
}

test("a server without an online channel names the files that update it and offers no channel", async () => {
  const s = stub([noChannelFixture({
    current_build: { version: "v26.12.0", kind: "unknown", build_channel: "release" },
  })]);
  try {
    const { container } = renderCard();
    const build = within(await screen.findByRole("region", { name: u.currentBuild }));
    assert.ok(build.getByText("release"));
    assert.ok(!build.queryByText(commonLocale.buildInfo.kind.unknown), "an offline release has no index to verify its type");
    assert.ok(!build.queryByText(commonLocale.buildInfo.description.unknown));
    assert.ok(!build.queryByText(u.buildFields.matched), "no release index was queried");
    assert.ok(!build.queryByText(commonLocale.buildInfo.unmatched), "an offline build is not an unmatched release");
    const updates = within(screen.getByRole("region", { name: u.updateGroup }));
    const guidance = updates.getByText(u.noChannelFix);
    assert.ok(!guidance.closest('[role="status"], [role="alert"]'), "file updates are normal guidance, not a notification");
    for (const blame of [u.unavailable, u.unavailableHelp, u.invalidIndex, u.notChecked]) {
      assert.equal(screen.queryByText(blame), null, `the page also says ${blame}`);
    }
    assert.ok(!/HTTPS_PROXY/.test(container.textContent ?? ""), "the proxy is not blamed");
    assert.equal(screen.queryByRole("combobox", { name: u.channel }), null, "no channel to pick");
    assert.equal(screen.queryByText(u.channelReleaseNote), null);
    assert.equal(screen.queryByRole("button", { name: new RegExp(u.check) }), null, "nothing to check");
    assert.equal(screen.queryByRole("switch", { name: u.autoCheck }), null, "no automatic check to switch");
    assert.equal(screen.queryByRole("columnheader", { name: u.channelLatest }), null);
    assert.equal(within(row(u.server)).queryByRole("button", { name: picker.title }), null, "no versions to pick");
    for (const name of [u.images, u.templates]) {
      assert.equal(within(row(name)).queryByRole("button", { name: u.apply }), null, `${name} offers the channel's catalog`);
    }
    assert.ok(within(row(u.server)).getByText("v26.12.0"));
    // The uploads are the way: all three stay and reach their endpoints.
    const inputs = container.querySelectorAll<HTMLInputElement>("input[type=file]");
    assert.equal(inputs.length, 3);
    assert.ok(within(row(u.server)).getByRole("button", { name: u.uploadServer }));
    await userEvent.upload(inputs[1], new File(['{"schema_version":3}'], "manifest.json", { type: "application/json" }));
    await waitFor(() => assert.deepEqual(s.calls, ["uploadImages:manifest.json"]));
    await userEvent.upload(inputs[2], new File([new Uint8Array([0x1f, 0x8b])], "templates.tar.gz", { type: "application/gzip" }));
    await waitFor(() => assert.deepEqual(s.calls, ["uploadImages:manifest.json", "uploadTemplates:templates.tar.gz"]));
    assert.deepEqual(s.refreshes.filter(Boolean), [], "nothing asks the channel again");
  } finally {
    s.restore();
  }
});

test("an offline build keeps the development label supplied by the server", async () => {
  const s = stub([noChannelFixture({
    current: "f62e36c0",
    current_build: { version: "f62e36c0", kind: "development", build_channel: "release" },
  })]);
  try {
    renderCard();
    const build = within(await screen.findByRole("region", { name: u.currentBuild }));
    assert.ok(build.getByText(commonLocale.buildInfo.kind.development));
    assert.ok(build.getByText(commonLocale.buildInfo.description.development));
  } finally {
    s.restore();
  }
});

test("a server without an online channel that cannot upgrade itself shows the archive command", async () => {
  const s = stub([noChannelFixture({ self_upgrade: false, self_upgrade_blocker: "not_writable", upgrade_command: "sudo gpuworks upgrade --archive <file>" })]);
  try {
    renderCard();
    await screen.findByText(u.noChannelFix);
    assert.ok(within(row(u.server)).getByText("sudo gpuworks upgrade --archive <file>"));
    assert.equal(within(row(u.server)).queryByText("sudo gpuworks upgrade"), null, "the channel upgrade would fail");
    assert.equal(within(row(u.server)).queryByRole("button", { name: picker.browse }), null, "no versions to browse");
    assert.ok(within(row(u.server)).getByText(u.blocker.not_writable));
  } finally {
    s.restore();
  }
});

test("the check button asks the channel again and a read-only channel cannot be switched", async () => {
  const s = stub([statusFixture({ channel_editable: false })]);
  try {
    renderCard();
    await waitFor(() => assert.ok(screen.getByText("f90e474e")));
    assert.ok((screen.getByRole("combobox", { name: u.channel }) as HTMLButtonElement).disabled, "the channel select is disabled");
    await userEvent.click(screen.getByRole("button", { name: new RegExp(u.check) }));
    await waitFor(() => assert.deepEqual(s.refreshes, [false, true]));
  } finally {
    s.restore();
  }
});

test("the automatic check switch says what is sent, saves, and checks again", async () => {
  const s = stub([statusFixture(), statusFixture({ auto_check: false, available: false, sources: [] })]);
  try {
    renderCard();
    const toggle = await waitFor(() => screen.getByRole("switch", { name: u.autoCheck }) as HTMLButtonElement);
    assert.equal(toggle.getAttribute("aria-checked"), "true");
    // What the check sends sits behind the help mark beside the switch, not on the page.
    assert.equal(screen.queryByText(u.autoCheckOnHelp), null);
    const help = () => within(toggle.closest(".ant-space") as HTMLElement).getByRole("button", { name: commonLocale.helpTip.label });
    await userEvent.hover(help());
    assert.equal((await screen.findByRole("tooltip")).textContent, u.autoCheckOnHelp, "while on, the help mark lists what the check tells the publisher");
    await userEvent.unhover(help());
    await waitFor(() => assert.equal(screen.queryByRole("tooltip"), null));
    toggle.focus();
    await userEvent.keyboard(" ");
    await waitFor(() => assert.deepEqual(s.calls, ["autoCheck:false"]));
    await waitFor(() => assert.equal(s.checks(), 2));
    await waitFor(() => assert.equal(screen.getByRole("switch", { name: u.autoCheck }).getAttribute("aria-checked"), "false"));
    await userEvent.hover(help());
    await waitFor(async () => assert.equal((await screen.findByRole("tooltip")).textContent, u.autoCheckOffHelp));
    assert.equal(screen.getByRole("switch", { name: u.autoCheck }).getAttribute("aria-checked"), "false");
    // Nothing has been checked: the page says so instead of calling the channel unreachable.
    assert.ok(screen.getByText(u.notChecked));
    assert.equal(screen.queryByText(u.unavailable), null);
    assert.equal(screen.queryByText(/^Checked /), null);
  } finally {
    s.restore();
  }
});

test("a switch that cannot be saved keeps its position and a server without server.yaml cannot flip it", async () => {
  const s = stub([statusFixture()]);
  const original = apiModule.api.setUpdateAutoCheck;
  try {
    apiModule.api.setUpdateAutoCheck = async () => { throw new APIError("UPDATE_AUTO_CHECK_READ_ONLY", {}, "the server was started without server.yaml", 409); };
    renderCard();
    const toggle = await waitFor(() => screen.getByRole("switch", { name: u.autoCheck }) as HTMLButtonElement);
    await userEvent.click(toggle);
    await waitFor(() => assert.equal(s.checks(), 1));
    assert.equal(screen.getByRole("switch", { name: u.autoCheck }).getAttribute("aria-checked"), "true");
  } finally {
    apiModule.api.setUpdateAutoCheck = original;
    s.restore();
  }
  cleanup();
  const readOnly = stub([statusFixture({ channel_editable: false })]);
  try {
    renderCard();
    const toggle = await waitFor(() => screen.getByRole("switch", { name: u.autoCheck }) as HTMLButtonElement);
    assert.ok(toggle.hasAttribute("data-disabled"));
    toggle.focus();
    await userEvent.keyboard(" ");
    assert.deepEqual(readOnly.calls, []);
  } finally {
    readOnly.restore();
  }
});

test("the running build keeps its own label when the selected update channel offers another release", async () => {
  const value = statusFixture();
  value.channel = "release";
  value.server.latest = "v99.0.0";
  value.server.built_at = "2099-01-01T00:00:00Z";
  value.server.current_build = { version: value.server.current, kind: "development", build_channel: "nightly", built_at: "2026-10-01T00:00:00Z" };
  const backend = stub([value]);
  try {
    renderCard();
    const summary = await screen.findByRole("region", { name: u.currentBuild });
    assert.ok(within(summary).getByText(commonLocale.buildInfo.kind.development));
    assert.ok(within(summary).getByText(value.server.current));
    assert.equal(within(summary).queryByText(/v99\.0\.0/), null);
    assert.equal(within(summary).queryByText(/2099/), null);
    assert.equal(within(summary).queryByText(commonLocale.buildInfo.kind.stable), null);
  } finally { backend.restore(); }
});

test("opening settings after a CLI upgrade never queries the fleet, even with an offline node", async () => {
  const s = stub([statusFixture()]);
  let requests = 0;
  try {
    apiModule.api.agentFleetSummary = async () => { requests++; return { target: "f90e474e", align: 1, check: 1, offline: 1 }; };
    renderCard();
    await screen.findByText(u.server);
    assert.equal(requests, 0);
    assert.ok(!screen.queryByRole("link", { name: u.viewNodes }), "the upgrade notice is hidden");
  } finally { s.restore(); }
});

function reloadAttempt(deadline: number, phase: "restored" | "restarting" = "restored") {
  Object.defineProperty(dom.window.performance, "getEntriesByType", { configurable: true, value: () => [{ type: "reload", name: dom.window.location.href }] });
  dom.window.sessionStorage.setItem("gpuworks.console-upgrade", JSON.stringify({
    url: dom.window.location.href, session: null, attempt: { from: "old", to: "f90e474e", phase, deadline },
  }));
}

test("refresh preserves the deadline and cannot revive an expired follow-up", async () => {
  const s = stub([statusFixture()]);
  try {
    apiModule.api.agentFleetSummary = async () => ({ target: "f90e474e", align: 1, check: 0 });
    reloadAttempt(Date.now() + 900);
    const view = renderCard();
    await screen.findByRole("link", { name: u.viewNodes });
    await waitFor(() => assert.ok(!screen.queryByRole("link", { name: u.viewNodes }), "the upgrade notice is hidden"), { timeout: 2500 });
    view.unmount();
    renderCard();
    await screen.findByText(u.server);
    assert.ok(!screen.queryByRole("link", { name: u.viewNodes }), "the upgrade notice is hidden");
  } finally { s.restore(); }
});

test("offline Agents stay silent until a reconnect reports an actionable difference", async () => {
  const s = stub([statusFixture()]);
  let connected = false;
  let requests = 0;
  try {
    apiModule.api.agentFleetSummary = async () => {
      requests++;
      return { target: "f90e474e", align: Number(connected), upgrade: Number(connected), check: 0, offline: Number(!connected) };
    };
    reloadAttempt(Date.now() + 60000);
    renderCard();
    await waitFor(() => assert.ok(requests > 0));
    assert.equal(screen.queryByRole("link", { name: u.viewNodes }), null);
    connected = true;
    Object.defineProperty(document, "hidden", { configurable: true, value: false });
    await act(() => { document.dispatchEvent(new dom.window.Event("visibilitychange")); });
    await screen.findByRole("link", { name: u.viewNodes });
  } finally { Reflect.deleteProperty(document, "hidden"); s.restore(); }
});

test("a failed fleet read retries locally, and a confirmed empty result ends the notice", async () => {
  const s = stub([statusFixture()]);
  let calls = 0;
  try {
    apiModule.api.agentFleetSummary = async () => {
      calls++;
      if (calls === 1) throw new Error("temporarily unavailable");
      return { target: "f90e474e", align: 0, check: calls === 2 ? 1 : 0 };
    };
    reloadAttempt(Date.now() + 60000);
    renderCard();
    await screen.findByText(u.server);
    assert.ok(!screen.queryByRole("link", { name: u.viewNodes }), "the upgrade notice is hidden");
    Object.defineProperty(document, "hidden", { configurable: true, value: false });
    const tick = () => act(() => { document.dispatchEvent(new dom.window.Event("visibilitychange")); });
    await tick();
    await screen.findByRole("link", { name: u.viewNodes });
    await tick();
    await waitFor(() => assert.ok(!screen.queryByRole("link", { name: u.viewNodes }), "the upgrade notice is hidden"));
    await tick();
    assert.equal(calls, 3, "a new node after the terminal empty result belongs on the node list");
  } finally { Reflect.deleteProperty(document, "hidden"); s.restore(); }
});

test("a restart which returns the old release never opens the follow-up", async () => {
  const s = stubServerUpgrade([statusFixture()], ["old"]);
  let calls = 0;
  try {
    apiModule.api.agentFleetSummary = async () => { calls++; return { target: "old", align: 1, check: 0 }; };
    reloadAttempt(Date.now() + 650, "restarting");
    renderCard();
    await waitFor(() => assert.ok(s.probes() > 0));
    await waitFor(() => assert.ok(screen.getByRole("button", { name: picker.recheckRunning })));
    assert.equal(calls, 0);
    assert.ok(!screen.queryByRole("link", { name: u.viewNodes }), "the upgrade notice is hidden");
  } finally { s.restore(); }
});

test("a pending result survives navigation until this attempt has a confirmed rollback", async () => {
  const s = stubServerUpgrade([statusFixture()], ["old"]);
  const original = apiModule.api.serverUpgradeResult;
  let rolledBack = false;
  let checks = 0;
  apiModule.api.serverUpgradeResult = async (id) => {
    assert.equal(id, "pending-one");
    checks++;
    return rolledBack ? {phase:"rollback",from:"old",to:"candidate"} : {phase:"unknown"};
  };
  try {
    dom.window.sessionStorage.setItem("gpuworks.console-upgrade", JSON.stringify({
      session: null, attempt: {id:"pending-one",from:"old",to:"candidate",phase:"unknown",deadline:Date.now()-1000},
    }));
    const first = renderCard();
    await waitFor(() => assert.ok(checks > 0));
    assert.ok(screen.getByText(picker.unknown));
    assert.equal(screen.queryByText(picker.restored.replace("{{version}}","old")), null);
    first.unmount();
    renderCard();
    const recheck = await waitFor(() => {
      const button = within(row(u.server).nextElementSibling as HTMLElement).getByRole("button", {name:picker.recheckRunning}) as HTMLButtonElement;
      assert.ok(!button.disabled);
      return button;
    });
    rolledBack = true;
    await userEvent.click(recheck);
    await screen.findByText(picker.restored.replace("{{version}}","old"));
    await userEvent.click(screen.getByRole("button",{name:picker.acknowledge}));
    await waitFor(() => assert.equal(dom.window.sessionStorage.getItem("gpuworks.console-upgrade"), null));
  } finally { apiModule.api.serverUpgradeResult = original; s.restore(); }
});

test("logging in again cannot restore the previous session's upgrade", async () => {
  const s = stub([statusFixture()]);
  let requests = 0;
  try {
    reloadAttempt(Date.now() + 60000);
    dom.window.localStorage.setItem("gpuworks.session", JSON.stringify({ type: "authenticated", nonce: "next-login" }));
    apiModule.api.agentFleetSummary = async () => { requests++; return { target: "f90e474e", align: 1, check: 0 }; };
    renderCard();
    await screen.findByText(u.server);
    assert.equal(requests, 0);
    assert.ok(!screen.queryByRole("link", { name: u.viewNodes }));
  } finally { dom.window.localStorage.removeItem("gpuworks.session"); s.restore(); }
});
