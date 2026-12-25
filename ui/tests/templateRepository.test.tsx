import assert from "node:assert/strict";
import { afterEach, test } from "node:test";
import React from "react";
import { I18nextProvider } from "react-i18next";
import { createI18n } from "./helpers/dom.ts";
import type { AuthUser } from "../src/api.ts";
import type { TemplateRepository } from "../src/templateRepositoryApi.ts";

const { i18n } = await createI18n(["settings", "common", "inferenceTemplates"]);
const { cleanup, render, screen, fireEvent, waitFor } = await import("@testing-library/react");
const userEvent = (await import("@testing-library/user-event")).default;
const { SessionUserContext, SessionUserUpdateContext } = await import("../src/components/sessionUser.ts");
const { default: Card } = await import("../src/pages/settings/TemplateRepositoryCard.tsx");
const { MemoryRouter, Routes, Route } = await import("react-router-dom");
const { default: CommunityImportPage } = await import("../src/pages/inferenceTemplates/CommunityImportPage.tsx");
const { default: Templates } = await import("../src/pages/InferenceTemplatesPage.tsx");
const originalFetch = globalThis.fetch;
const initial: TemplateRepository = {
  mode: "flitai", revision: "r1", hub_id: "flitai", endpoint: "https://hub.example.org",
  market_origin: "https://market.example.org", flitai_endpoint: "https://hub.example.org", enabled: true,
  trusted_hubs: ["flitai"], offline_hub: "", offline_count: 0, read_only: false, flitai_origin: "https://market.example.org",
  private_only: false, offline_expires_at: "", offline_unavailable: false,
};
afterEach(() => { cleanup(); globalThis.fetch = originalFetch; });

function show(settings = initial, role = "admin", conflict = false, importing = false) {
  const calls: RequestInit[] = [];
  const users: AuthUser[] = [];
  const session = { id: 1, role, username: role, template_market_online: true } as AuthUser;
  globalThis.fetch = (async (url, init = {}) => {
    assert.equal(String(url), "/api/v1/server/template-repository");
    assert.equal(init.credentials, "include");
    calls.push(init);
    if (init.method !== "PUT") return Response.json(settings);
    if (conflict && calls.filter(c => c.method === "PUT").length === 1) {
      return Response.json({ code: "COMMUNITY_RELEASE_CONFLICT", error: "private backend text" }, { status: 409 });
    }
    const next = JSON.parse(String(init.body instanceof FormData ? init.body.get("config") : init.body));
    return Response.json({ ...settings, ...next, revision: "r2", trusted_hubs: ["flitai"],
      ...(next.mode === "offline" && init.body instanceof FormData ? { offline_hub: "flitai", offline_count: 4 } : {}) });
  }) as typeof fetch;
  render(<I18nextProvider i18n={i18n}><SessionUserContext.Provider value={session}>
    <SessionUserUpdateContext.Provider value={value => users.push(value)}>{importing ? <MemoryRouter initialEntries={["/community/import"]}>
      <Routes><Route path="/community/import" element={<CommunityImportPage />} />
        <Route path="/inference-templates" element={<div>Catalog opened</div>} /></Routes>
    </MemoryRouter> : <Card />}</SessionUserUpdateContext.Provider>
  </SessionUserContext.Provider></I18nextProvider>);
  return { user: userEvent.setup(), calls, users };
}
const save = () => screen.getByRole("button", { name: "Save" }) as HTMLButtonElement;
const field = () => screen.getByRole("textbox", { name: "Repository URL" }) as HTMLInputElement;

test("a single radio group offers FlitAI or one custom repository URL", async () => {
  const { user, calls, users } = show();
  const official = await screen.findByRole("radio", { name: "Use FlitAI", checked: true });
  assert.ok(screen.getByRole("radiogroup", { name: "Template market source" }));
  assert.equal(screen.getAllByRole("radio").length, 2);
  assert.equal(screen.queryByRole("textbox"), null);
  assert.equal(screen.queryByRole("switch"), null);
  assert.equal(save().disabled, true);
  official.focus();
  await user.keyboard("{ArrowRight}");
  assert.equal(screen.getAllByRole("textbox").length, 1);
  assert.equal(field().value, "");
  assert.equal(document.querySelectorAll('input[type="file"]').length, 0);
  await user.type(field(), "https://hub.internal");
  await user.click(save());
  await screen.findByText("Saved");
  assert.deepEqual(JSON.parse(String(calls.at(-1)?.body)), {
    mode: "private", revision: "r1", enabled: true, endpoint: "https://hub.internal",
  });
  assert.equal(users.at(-1)?.template_market_online, true);
  await user.click(screen.getByRole("radio", { name: "Use FlitAI" }));
  assert.equal(screen.queryByRole("textbox"), null);
  await user.click(save());
  await screen.findByText("Saved");
  assert.deepEqual(JSON.parse(String(calls.at(-1)?.body)), { mode: "flitai", revision: "r2", enabled: true });
});

test("a blank custom repository disables network access and reuses a local catalog", async () => {
  const { user, calls, users } = show({ ...initial, offline_hub: "flitai", offline_count: 4 });
  await user.click(await screen.findByRole("radio", { name: "Custom" }));
  await user.click(save());
  await screen.findByText("Saved");
  assert.deepEqual(JSON.parse(String(calls.at(-1)?.body)), { mode: "offline", revision: "r1", enabled: false, hub_id: "flitai" });
  assert.equal(users.at(-1)?.template_market_online, false);
  assert.equal(users.at(-1)?.template_market_local, true);
});

test("a ZIP uses the offline import screen and confirms before switching catalogs", async () => {
  const { user, calls, users } = show({ ...initial, trusted_hubs: [] }, "admin", false, true);
  const file = new File(["signed-catalog"], "catalog.zip");
  fireEvent.change(await screen.findByLabelText("Signed file"), { target: { files: [file] } });
  const trust = await screen.findByLabelText("trust.json");
  const install = screen.getByRole("button", { name: "Install offline catalog" }) as HTMLButtonElement;
  assert.equal(install.disabled, true);
  fireEvent.change(trust, { target: { files: [new File(["independent keys"], "trust.json")] } });
  await user.click(install);
  await screen.findByText("Catalog opened");
  const body = calls.at(-1)?.body;
  assert.ok(body instanceof FormData);
  assert.equal(body.get("catalog"), file);
  assert.deepEqual(JSON.parse(String(body.get("config"))), { mode: "offline", revision: "r1", enabled: false, trust: "independent keys" });
  assert.equal(users.at(-1)?.template_market_online, false);
  assert.equal(users.at(-1)?.template_market_local, true);
});

test("an offline catalog conflict keeps the ZIP and requires reload and explicit confirmation", async () => {
  const current = { ...initial };
  const { user, calls, users } = show(current, "admin", true, true);
  const file = new File(["signed-catalog"], "catalog.zip");
  fireEvent.change(await screen.findByLabelText("Signed file"), { target: { files: [file] } });
  const install = () => screen.getByRole("button", { name: "Install offline catalog" }) as HTMLButtonElement;
  await user.click(install());
  await screen.findByRole("alert");
  assert.equal(install().disabled, true);
  assert.equal(users.length, 0);
  current.revision = "new-revision";
  await user.click(screen.getByRole("button", { name: "Reload" }));
  assert.equal(install().disabled, false);
  assert.equal(calls.filter(c => c.method === "PUT").length, 1);
  await user.click(install());
  await screen.findByText("Catalog opened");
  const body = calls.at(-1)?.body;
  assert.ok(body instanceof FormData);
  assert.equal(body.get("catalog"), file);
  assert.equal(JSON.parse(String(body.get("config"))).revision, current.revision);
  assert.equal(users.at(-1)?.template_market_local, true);
});

test("a conflict preserves the draft until reload", async () => {
  const { user, users } = show(initial, "admin", true);
  await user.click(await screen.findByRole("radio", { name: "Custom" }));
  await user.click(save());
  await screen.findByText(/Repository settings changed/);
  assert.equal(screen.queryByText("private backend text"), null);
  assert.equal(users.length, 0);
  assert.ok(screen.getByRole("radio", { name: "Custom", checked: true }));
  await user.click(screen.getByRole("button", { name: "Reload" }));
  await screen.findByRole("radio", { name: "Use FlitAI", checked: true });
});

test("a private-only installation disables the public source", async () => {
  show({ ...initial, mode: "offline", enabled: false, endpoint: "", private_only: true });
  await screen.findByRole("radio", { name: "Custom", checked: true });
  assert.ok(screen.getByRole("radio", { name: "Use FlitAI" }).hasAttribute("data-disabled"));
});

function showOffline(path: string, settings: Partial<TemplateRepository> = {}, role = "admin") {
  const offline = { ...initial, mode: "offline" as const, enabled: false, endpoint: "", offline_hub: "flitai", offline_count: 4, ...settings };
  const saved: unknown[] = [];
  globalThis.fetch = (async (url, init = {}) => {
    if (String(url) !== "/api/v1/server/template-repository") return Response.json({ items: [], total: 0, page: 1, page_size: 200, index_revision: 1, last_verified_at: null });
    if (init.method !== "PUT") return Response.json(offline);
    const next = JSON.parse(String(init.body));
    saved.push(next);
    return Response.json({ ...offline, ...next, revision: "r2" });
  }) as typeof fetch;
  function Session() {
    const [user, setUser] = React.useState({ id: 1, role, username: role, template_market_online: false, template_market_local: true } as AuthUser);
    return <SessionUserContext.Provider value={user}><SessionUserUpdateContext.Provider value={setUser}>
      <output data-testid="market">{user.template_market_online ? "online" : "offline"}</output>
      <MemoryRouter initialEntries={[path]}><Routes>
        <Route path="/community/import" element={<CommunityImportPage />} />
        <Route path="/inference-templates" element={<Templates />} />
      </Routes></MemoryRouter>
    </SessionUserUpdateContext.Provider></SessionUserContext.Provider>;
  }
  render(<I18nextProvider i18n={i18n}><Session /></I18nextProvider>);
  return { user: userEvent.setup(), saved };
}

for (const path of ["/inference-templates?view=market", "/community/import"]) {
  test(`an administrator returns from an offline catalog to the previous source on ${path}`, async () => {
    const { user, saved } = showOffline(path);
    await user.click(await screen.findByRole("button", { name: "Change market source" }));
    await screen.findByRole("dialog", { name: "Change market source" });
    await user.click(await screen.findByRole("radio", { name: "Use FlitAI" }));
    await user.click(save());
    await waitFor(() => assert.equal(screen.getByTestId("market").textContent, "online"));
    assert.deepEqual(saved, [{ mode: "flitai", revision: "r1", enabled: true }]);
    await waitFor(() => assert.equal(screen.queryByRole("dialog"), null));
    assert.equal(screen.queryByRole("button", { name: "Change market source" }), null);
  });
}

test("a private-only installation returns to its internal repository", async () => {
  const { user, saved } = showOffline("/inference-templates?view=market", { private_only: true });
  await user.click(await screen.findByRole("button", { name: "Change market source" }));
  await user.type(await screen.findByRole("textbox", { name: "Repository URL" }), "https://hub.internal");
  assert.ok(screen.getByRole("radio", { name: "Use FlitAI" }).hasAttribute("data-disabled"));
  await user.click(save());
  await waitFor(() => assert.equal(screen.getByTestId("market").textContent, "online"));
  assert.deepEqual(saved, [{ mode: "private", revision: "r1", enabled: true, endpoint: "https://hub.internal" }]);
});

test("members cannot change the market source", async () => {
  showOffline("/inference-templates?view=market", {}, "member");
  await screen.findByRole("tab", { name: "Marketplace", selected: true });
  assert.equal(screen.queryByRole("button", { name: "Change market source" }), null);
});

test("members do not request settings", async () => {
  const { calls } = show(initial, "viewer");
  await screen.findByText(/Only administrators/);
  assert.equal(calls.length, 0);
});

test("read-only controllers cannot modify the selected repository", async () => {
  show({ ...initial, enabled: false, read_only: true });
  await screen.findByText(/read-only/);
  assert.ok(screen.getByRole("radio", { name: "Custom" }).hasAttribute("data-disabled"));
  assert.equal(screen.queryByRole("button", { name: "Save" }), null);
});
