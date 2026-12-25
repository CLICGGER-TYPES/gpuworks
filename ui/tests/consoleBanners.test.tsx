import assert from "node:assert/strict";
import { afterEach, test } from "node:test";
import React from "react";
import { I18nextProvider } from "react-i18next";
import { createI18n } from "./helpers/dom.ts";

const { i18n, locale } = await createI18n(["common", "consoleBanners"]);
const zh = await createI18n(["common", "consoleBanners"], "zh");
const { cleanup, render, screen, waitFor, act, within } = await import("@testing-library/react");
const userEvent = (await import("@testing-library/user-event")).default;
const { MemoryRouter, Route, Routes, useLocation } = await import("react-router-dom");
const manifestModule = await import("../src/consoleManifest.ts");
const { default: ConsoleBanners, ConsoleTopBanners } = await import("../src/app/ConsoleBanners.tsx");
const { resetConsoleManifestForTest } = await import("../src/extensions/featureAccess.ts");
const { resetBannerAckForTest, bannerAckStorageKey, useBannerAck } = await import("../src/extensions/bannerAck.ts");
const { SessionUserContext } = await import("../src/components/sessionUser.ts");
type ConsoleManifest = import("../src/consoleManifest.ts").ConsoleManifest;

const c = locale.common as Record<string, any>;
const ack = (locale.consoleBanners as Record<string, string>).acknowledge;
const reminders = (locale.consoleBanners as Record<string, string>).reminders;
const original = manifestModule.consoleManifestApi.manifest;
afterEach(() => {
  cleanup(); manifestModule.consoleManifestApi.manifest = original; resetConsoleManifestForTest();
  window.localStorage.clear(); resetBannerAckForTest();
});

function manifest(banners: ConsoleManifest["banners"]): ConsoleManifest {
  return { edition: "community", features: [], nav: [], banners };
}

// stub answers the manifest request with answer (or rejects with it), and
// counts the requests.
function stub(answer: ConsoleManifest | Error | Promise<ConsoleManifest>) {
  let calls = 0;
  manifestModule.consoleManifestApi.manifest = async () => {
    calls++;
    if (answer instanceof Error) throw answer;
    return answer;
  };
  return () => calls;
}

function Where() {
  return <span data-testid="where">{useLocation().pathname}</span>;
}

// userID null renders with no known user.
function renderBanners(withI18n = i18n, path = "/dashboard", userID: number | null = 7) {
  const user = userEvent.setup();
  render(
    <I18nextProvider i18n={withI18n}>
      <SessionUserContext.Provider value={userID === null ? undefined : { id: userID, username: "ops", role: "admin" }}>
        <MemoryRouter initialEntries={[path]}>
          <ConsoleTopBanners />
          <ConsoleBanners />
          <Routes><Route path="*" element={<Where />} /></Routes>
        </MemoryRouter>
      </SessionUserContext.Provider>
    </I18nextProvider>,
  );
  return user;
}

const region = () => screen.queryByRole("region", { name: c.consoleBanners.region });

test("nothing shows while the manifest loads", async () => {
  let resolve!: (m: ConsoleManifest) => void;
  const calls = stub(new Promise<ConsoleManifest>((r) => { resolve = r; }));
  renderBanners();
  await waitFor(() => assert.equal(calls(), 1));
  assert.equal(region(), null);
  await act(async () => { resolve(manifest([{ id: "b", severity: "warning", message: { code: "FEATURE_UNAVAILABLE", params: { feature: "audit" }, message: "x" } }])); });
  assert.ok(await screen.findByRole("region", { name: c.consoleBanners.region }));
});

test("a manifest without banners shows nothing", async () => {
  const calls = stub(manifest([]));
  renderBanners();
  await waitFor(() => assert.equal(calls(), 1));
  await act(async () => {});
  assert.equal(region(), null);
  assert.equal(screen.queryByRole("status"), null);
});

test("a manifest that cannot be read shows nothing and leaves the page alone", async () => {
  const calls = stub(new Error("HTTP 502"));
  renderBanners();
  await waitFor(() => assert.equal(calls(), 1));
  await act(async () => {});
  assert.equal(region(), null);
  assert.equal(screen.getByTestId("where").textContent, "/dashboard");
});

test("banners render in the server's order with their code's text and severity", async () => {
  stub(manifest([
    { id: "ro", severity: "warning", message: { code: "FEATURE_READ_ONLY", params: { feature: "audit" }, message: "audit is read-only" }, link: "/settings" },
    { id: "gone", severity: "danger", message: { code: "FEATURE_UNAVAILABLE", params: { feature: "sso" }, message: "sso is not available" }, link: "https://example.invalid/sso" },
    { id: "unknown", severity: "info", message: { code: "NO_SUCH_CODE_FROM_AN_EXTENSION", message: "Plain English fallback" } },
  ]));
  renderBanners();
  const box = await screen.findByRole("region", { name: c.consoleBanners.region });
  const notes = box.querySelectorAll("[data-slot=alert]");
  // A banner that only informs is the strip above the console, not a notice over the page.
  assert.equal(notes.length, 2);
  const strip = screen.getByRole("region", { name: reminders });
  assert.ok(strip.textContent?.includes("Plain English fallback"));
  assert.equal(strip.querySelector("a") === null, true);
  assert.equal(notes[0].getAttribute("data-status"), "warning");
  assert.equal(notes[1].getAttribute("data-status"), "danger");
  assert.equal(notes[1].getAttribute("role"), "alert");
  assert.ok(notes[0].textContent?.includes(c.apiError.FEATURE_READ_ONLY.replace("{{feature}}", "audit")));
  assert.ok(notes[1].textContent?.includes(c.apiError.FEATURE_UNAVAILABLE.replace("{{feature}}", "sso")));
  // A code the console has no text for falls back to the server's English (the strip, above).
  // An outside link opens in a new tab; a banner without a link has none.
  const outside = screen.getAllByRole("link", { name: c.consoleBanners.details })[1];
  assert.equal(outside.getAttribute("href"), "https://example.invalid/sso");
  assert.equal(outside.getAttribute("target"), "_blank");
  assert.ok((outside.getAttribute("rel") ?? "").includes("noopener"));
});

test("a banner's console link is reached and followed with the keyboard", async () => {
  stub(manifest([{ id: "ro", severity: "warning", message: { code: "FEATURE_READ_ONLY", params: { feature: "audit" }, message: "x" }, link: "/settings" }]));
  const user = renderBanners();
  const link = await screen.findByRole("link", { name: c.consoleBanners.details });
  await user.tab();
  assert.equal(document.activeElement, link);
  await user.keyboard("{Enter}");
  await waitFor(() => assert.equal(screen.getByTestId("where").textContent, "/settings"));
  // The page it opened states the matter itself, so the banner steps aside there.
  await waitFor(() => assert.equal(region() === null, true));
});

test("a banner is left out on the page its link opens and shown everywhere else", async () => {
  const readOnly = { code: "FEATURE_READ_ONLY", params: { feature: "audit" }, message: "x" };
  stub(manifest([
    { id: "here", severity: "warning", message: readOnly, link: "/x?tab=second" },
    { id: "part", severity: "warning", message: { code: "NO_SUCH_CODE", message: "One part" }, link: "/x#part" },
    { id: "elsewhere", severity: "warning", message: { code: "NO_SUCH_CODE", message: "Elsewhere" }, link: "/x/other" },
    { id: "outside", severity: "warning", message: { code: "NO_SUCH_CODE", message: "Outside" }, link: "https://example.invalid/x" },
    { id: "plain", severity: "warning", message: { code: "NO_SUCH_CODE", message: "No link" } },
  ]));
  const shown = () => [...(region()?.querySelectorAll("[data-slot=alert]") ?? [])].map((note) => note.textContent ?? "");
  renderBanners(i18n, "/dashboard");
  await waitFor(() => assert.equal(shown().length, 5));
  cleanup();
  for (const path of ["/x", "/x/"]) {
    renderBanners(i18n, path);
    await waitFor(() => assert.equal(shown().length, 4, path));
    const texts = shown();
    assert.equal(texts.some((text) => text.includes(c.apiError.FEATURE_READ_ONLY.replace("{{feature}}", "audit"))), false, `${path}: the banner linking here is left out`);
    assert.ok(texts.some((text) => text.includes("Elsewhere")), "a link to another page, even one below it, still shows");
    assert.ok(texts.some((text) => text.includes("Outside")) && texts.some((text) => text.includes("No link")));
    // A link to one part of the page (its fragment) is that part only.
    assert.ok(texts.some((text) => text.includes("One part")), `${path}: a link to another part of the page still shows`);
    cleanup();
  }
  renderBanners(i18n, "/x#part");
  await waitFor(() => assert.equal(shown().length, 3));
  assert.equal(shown().some((text) => text.includes("One part")), false, "the part its link opens leaves it out");
});

test("a banner that only informs is a strip above the console on every page, its link left out on the page it opens", async () => {
  stub(manifest([{ id: "soon", severity: "info", message: { code: "NO_SUCH_CODE", message: "Renew soon" }, link: "/x/renew" }]));
  renderBanners(i18n, "/dashboard");
  const strip = await screen.findByRole("region", { name: reminders });
  assert.ok(strip.textContent?.includes("Renew soon"));
  assert.equal(region() === null, true, "it is not a notice over the page");
  assert.equal(strip.querySelector("a")?.getAttribute("href"), "/x/renew");
  assert.equal(strip.querySelector("button") === null, true, "a banner without an ack_key cannot be closed");
  // The strip's height is part of the chrome over the page.
  await waitFor(() => assert.match(document.documentElement.style.getPropertyValue("--app-banner-height"), /^\d+px$/));
  cleanup();
  assert.equal(document.documentElement.style.getPropertyValue("--app-banner-height"), "", "gone with the strip");
  renderBanners(i18n, "/x/renew");
  const here = await screen.findByRole("region", { name: reminders });
  assert.ok(here.textContent?.includes("Renew soon"), "it still shows on the page it links to");
  assert.equal(here.querySelector("a") === null, true, "without a link to where the viewer already is");
});

test("a strip with an ack_key closes for this user and stays closed", async () => {
  stub(manifest([{ id: "soon", severity: "info", message: { code: "NO_SUCH_CODE", message: "Renew soon" }, ack_key: "soon:30" }]));
  const user = renderBanners();
  const strip = await screen.findByRole("region", { name: reminders });
  await user.click(within(strip).getByRole("button", { name: ack }));
  await waitFor(() => assert.equal(screen.queryByRole("region", { name: reminders }) === null, true));
  assert.equal(window.localStorage.getItem(bannerAckStorageKey(7, "soon:30")) !== null, true);
  cleanup();
  renderBanners();
  await act(async () => {});
  assert.equal(screen.queryByRole("region", { name: reminders }) === null, true);
});

test("closing a strip with the keyboard moves focus on to the page, never to the body", async () => {
  stub(manifest([{ id: "soon", severity: "info", message: { code: "NO_SUCH_CODE", message: "Renew soon" }, ack_key: "soon:30" }]));
  const user = userEvent.setup();
  render(
    <I18nextProvider i18n={i18n}>
      <SessionUserContext.Provider value={{ id: 7, username: "ops", role: "admin" }}>
        <MemoryRouter initialEntries={["/dashboard"]}>
          <ConsoleTopBanners />
          <button type="button">page control</button>
        </MemoryRouter>
      </SessionUserContext.Provider>
    </I18nextProvider>,
  );
  const strip = await screen.findByRole("region", { name: reminders });
  const close = within(strip).getByRole("button", { name: ack });
  await user.tab();
  assert.equal(document.activeElement, close);
  await user.keyboard("{Enter}");
  await waitFor(() => assert.equal(screen.queryByRole("region", { name: reminders }) === null, true));
  assert.equal(document.activeElement, screen.getByRole("button", { name: "page control" }));
});

test("banners render in Chinese", async () => {
  stub(manifest([{ id: "ro", severity: "warning", message: { code: "FEATURE_READ_ONLY", params: { feature: "audit" }, message: "x" }, link: "/settings" }]));
  renderBanners(zh.i18n);
  const zc = zh.locale.common as Record<string, any>;
  const box = await screen.findByRole("region", { name: zc.consoleBanners.region });
  assert.ok(box.textContent?.includes(zc.apiError.FEATURE_READ_ONLY.replace("{{feature}}", "audit")));
  assert.ok(screen.getByRole("link", { name: zc.consoleBanners.details }));
});

const reminder = { code: "NO_SUCH_CODE", message: "Renew soon" };
const shownTexts = () => [...(region()?.querySelectorAll("[data-slot=alert]") ?? [])].map((note) => note.textContent ?? "");

test("only a banner with an ack_key offers to be acknowledged", async () => {
  stub(manifest([
    { id: "soon", severity: "warning", message: reminder, link: "/x/renew", ack_key: "soon:30" },
    { id: "held", severity: "danger", message: { code: "NO_SUCH_CODE", message: "Nodes held" }, link: "/x/renew" },
  ]));
  renderBanners();
  const box = await screen.findByRole("region", { name: c.consoleBanners.region });
  const notes = box.querySelectorAll("[data-slot=alert]");
  assert.equal(notes.length, 2);
  assert.equal(screen.getAllByRole("button", { name: ack }).length, 1);
  assert.ok(notes[0].querySelector("button"), "the banner with a key has the control");
  assert.equal(notes[1].querySelector("button"), null, "a banner without a key cannot be acknowledged");
  // The details link stays beside the control.
  assert.equal(screen.getAllByRole("link", { name: c.consoleBanners.details }).length, 2);
});

test("acknowledging a banner hides it for this user, keeps the others, and survives a reload", async () => {
  stub(manifest([
    { id: "soon", severity: "warning", message: reminder, ack_key: "soon:30" },
    { id: "plain", severity: "warning", message: { code: "NO_SUCH_CODE", message: "Other matter" } },
  ]));
  const user = renderBanners();
  await user.click(await screen.findByRole("button", { name: ack }));
  await waitFor(() => assert.deepEqual(shownTexts().map((t) => t.includes("Other matter")), [true]));
  assert.equal(window.localStorage.getItem(bannerAckStorageKey(7, "soon:30")), "1");
  cleanup();
  renderBanners();
  await waitFor(() => assert.equal(shownTexts().length, 1));
  assert.equal(screen.queryByText("Renew soon"), null);
  cleanup();
  // Another user on the same browser has not acknowledged it.
  renderBanners(i18n, "/dashboard", 8);
  await waitFor(() => assert.equal(shownTexts().length, 2));
});

test("a banner raised again under a new key shows again", async () => {
  window.localStorage.setItem(bannerAckStorageKey(7, "soon:30"), "1");
  stub(manifest([{ id: "soon", severity: "warning", message: reminder, ack_key: "soon:7" }]));
  renderBanners();
  assert.ok(await screen.findByText("Renew soon"));
  assert.ok(screen.getByRole("button", { name: ack }));
});

test("an acknowledgement made elsewhere, in this tab or another, hides the banner at once", async () => {
  stub(manifest([{ id: "soon", severity: "warning", message: reminder, ack_key: "soon:30" }]));
  function Elsewhere() {
    const ack = useBannerAck();
    return <button type="button" onClick={() => ack.acknowledge("soon:30")}>elsewhere</button>;
  }
  const user = userEvent.setup();
  render(
    <I18nextProvider i18n={i18n}>
      <SessionUserContext.Provider value={{ id: 7, username: "ops", role: "admin" }}>
        <MemoryRouter initialEntries={["/dashboard"]}><ConsoleBanners /><Elsewhere /></MemoryRouter>
      </SessionUserContext.Provider>
    </I18nextProvider>,
  );
  assert.ok(await screen.findByText("Renew soon"));
  await user.click(screen.getByRole("button", { name: "elsewhere" }));
  await waitFor(() => assert.equal(region() === null, true));
  cleanup();
  window.localStorage.clear();
  renderBanners();
  assert.ok(await screen.findByText("Renew soon"));
  // Another tab stores the acknowledgement; this one hears of it.
  await act(async () => {
    window.localStorage.setItem(bannerAckStorageKey(7, "soon:30"), "1");
    window.dispatchEvent(new window.StorageEvent("storage", { key: bannerAckStorageKey(7, "soon:30"), newValue: "1" }));
  });
  await waitFor(() => assert.equal(region() === null, true));
});

test("a banner is acknowledged with the keyboard, and in Chinese", async () => {
  stub(manifest([{ id: "soon", severity: "warning", message: reminder, ack_key: "soon:30" }]));
  const zack = (zh.locale.consoleBanners as Record<string, string>).acknowledge;
  const user = renderBanners(zh.i18n);
  const button = await screen.findByRole("button", { name: zack });
  assert.equal(zack, "已知晓");
  await user.tab();
  assert.equal(document.activeElement, button);
  await user.keyboard("{Enter}");
  await waitFor(() => assert.equal(region() === null, true));
});

// The shell after a sign-in: the session's user is unknown until /auth/me
// answers (SessionBoundary), then known.
function SignedIn({ user }: { user?: { id: number; username: string; role: string } }) {
  return (
    <I18nextProvider i18n={i18n}>
      <SessionUserContext.Provider value={user}>
        <MemoryRouter initialEntries={["/dashboard"]}><ConsoleBanners /></MemoryRouter>
      </SessionUserContext.Provider>
    </I18nextProvider>
  );
}

test("until the signed-in user is known a banner with a key waits, so an acknowledged one never flashes", async () => {
  window.localStorage.setItem(bannerAckStorageKey(7, "done:30"), "1");
  stub(manifest([
    { id: "done", severity: "warning", message: { code: "NO_SUCH_CODE", message: "Already acknowledged" }, ack_key: "done:30" },
    { id: "soon", severity: "warning", message: reminder, ack_key: "soon:30" },
    { id: "held", severity: "danger", message: { code: "NO_SUCH_CODE", message: "Nodes held" } },
  ]));
  const { rerender } = render(<SignedIn />);
  // A banner without a key is shown at once; none offers to be acknowledged.
  assert.ok(await screen.findByText("Nodes held"));
  assert.equal(screen.queryByText("Already acknowledged"), null);
  assert.equal(screen.queryByText("Renew soon"), null);
  assert.equal(screen.queryByRole("button", { name: ack }), null);
  rerender(<SignedIn user={{ id: 7, username: "ops", role: "admin" }} />);
  assert.ok(await screen.findByText("Renew soon"));
  assert.equal(screen.queryByText("Already acknowledged"), null, "the acknowledged banner never showed");
  assert.equal(screen.getAllByRole("button", { name: ack }).length, 1);
});

test("an acknowledgement made before the user is known records nothing", async () => {
  stub(manifest([{ id: "soon", severity: "warning", message: reminder, ack_key: "soon:30" }]));
  let acknowledge!: (key: string) => void;
  function Probe() {
    const a = useBannerAck();
    acknowledge = a.acknowledge;
    return <span data-testid="ready">{String(a.ready)}</span>;
  }
  const { rerender } = render(<SessionUserContext.Provider value={undefined}><Probe /></SessionUserContext.Provider>);
  assert.equal(screen.getByTestId("ready").textContent, "false");
  act(() => acknowledge("soon:30"));
  const keys = Array.from({ length: window.localStorage.length }, (_, i) => window.localStorage.key(i) ?? "");
  assert.deepEqual(keys.filter((key) => key.startsWith("gpuworks.banner-ack.")), []);
  rerender(<SessionUserContext.Provider value={{ id: 7, username: "ops", role: "admin" }}><Probe /></SessionUserContext.Provider>);
  assert.equal(screen.getByTestId("ready").textContent, "true");
  cleanup();
  // Once the user is known the banner is there to be acknowledged.
  renderBanners();
  assert.ok(await screen.findByRole("button", { name: ack }));
});

// breakStorage makes the browser's storage refuse: reads and writes throw,
// as a browser does with storage disabled or full. It returns the restore.
function breakStorage(): () => void {
  const proto = Object.getPrototypeOf(window.localStorage) as Storage;
  const { getItem, setItem } = proto;
  let reads = 0, writes = 0;
  proto.getItem = function () { reads++; throw new DOMException("denied", "SecurityError"); };
  proto.setItem = function () { writes++; throw new DOMException("full", "QuotaExceededError"); };
  breakStorage.counts = () => ({ reads, writes });
  return () => { proto.getItem = getItem; proto.setItem = setItem; };
}
breakStorage.counts = () => ({ reads: 0, writes: 0 });

test("with storage refusing reads and writes a banner still shows and an acknowledgement holds for this visit", async () => {
  stub(manifest([
    { id: "soon", severity: "warning", message: reminder, ack_key: "soon:30" },
    { id: "other", severity: "warning", message: { code: "NO_SUCH_CODE", message: "Other matter" } },
  ]));
  const restore = breakStorage();
  try {
    const user = renderBanners();
    // A read that throws is "not acknowledged": the banner shows.
    assert.ok(await screen.findByText("Renew soon"));
    assert.ok(breakStorage.counts().reads > 0, "the read was attempted");
    await user.click(screen.getByRole("button", { name: ack }));
    // The write threw; the acknowledgement holds in memory for this visit.
    await waitFor(() => assert.equal(screen.queryByText("Renew soon") === null, true));
    assert.equal(breakStorage.counts().writes, 1);
    assert.ok(screen.getByText("Other matter"));
    cleanup();
    renderBanners();
    assert.ok(await screen.findByText("Other matter"));
    assert.equal(screen.queryByText("Renew soon"), null, "still acknowledged on another page of the same visit");
    cleanup();
    // A reload forgets what could not be stored: the banner is back, without an error.
    resetBannerAckForTest();
    renderBanners();
    assert.ok(await screen.findByText("Renew soon"));
  } finally {
    restore();
  }
});

test("after an acknowledgement focus moves to the next banner's control, or past the banners, never to the body", async () => {
  stub(manifest([
    { id: "soon", severity: "warning", message: reminder, ack_key: "soon:30" },
    { id: "other", severity: "warning", message: { code: "NO_SUCH_CODE", message: "Other matter" }, link: "/x/other" },
  ]));
  const user = userEvent.setup();
  render(
    <I18nextProvider i18n={i18n}>
      <SessionUserContext.Provider value={{ id: 7, username: "ops", role: "admin" }}>
        <MemoryRouter initialEntries={["/dashboard"]}>
          <ConsoleBanners />
          <button type="button">page control</button>
        </MemoryRouter>
      </SessionUserContext.Provider>
    </I18nextProvider>,
  );
  const button = await screen.findByRole("button", { name: ack });
  await user.tab();
  assert.equal(document.activeElement, button);
  await user.keyboard("{Enter}");
  await waitFor(() => assert.equal(screen.queryByText("Renew soon") === null, true));
  assert.equal(document.activeElement, screen.getByRole("link", { name: c.consoleBanners.details }), "the next banner's control");
  cleanup();
  window.localStorage.clear();
  // The last banner gone, focus moves past the banners to the page.
  stub(manifest([{ id: "soon", severity: "warning", message: reminder, ack_key: "soon:30" }]));
  resetConsoleManifestForTest();
  render(
    <I18nextProvider i18n={i18n}>
      <SessionUserContext.Provider value={{ id: 7, username: "ops", role: "admin" }}>
        <MemoryRouter initialEntries={["/dashboard"]}>
          <ConsoleBanners />
          <button type="button">page control</button>
        </MemoryRouter>
      </SessionUserContext.Provider>
    </I18nextProvider>,
  );
  (await screen.findByRole("button", { name: ack })).focus();
  await user.keyboard("{Enter}");
  await waitFor(() => assert.equal(region() === null, true));
  assert.equal(document.activeElement, screen.getByRole("button", { name: "page control" }));
  assert.notEqual(document.activeElement, document.body);
});
