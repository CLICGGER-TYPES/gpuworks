import assert from "node:assert/strict";
import { afterEach, test } from "node:test";
import React from "react";
import { I18nextProvider } from "react-i18next";
import { createI18n } from "./helpers/dom.ts";

// The tenants page (ui/src/pages/TenantsPage.tsx) against the answers of
// GET/POST /api/v1/tenants, PATCH /api/v1/tenants/{id} and POST
// /api/v1/tenants/{id}/disable and /enable as the server gives them
// (internal/server/api/tenants_test.go, tenants_state_test.go), behind a console
// manifest that lists tenants.manage, or does not.

const { i18n, locale } = await createI18n(["common", "tenants"]);
const zh = await createI18n(["common", "tenants"], "zh");
const { cleanup, render, screen, waitFor, within } = await import("@testing-library/react");
const userEvent = (await import("@testing-library/user-event")).default;
const { MemoryRouter } = await import("react-router-dom");
const manifestModule = await import("../src/consoleManifest.ts");
const apiModule = await import("../src/api.ts");
const { APIError } = await import("../src/apiError.ts");
const { resetConsoleManifestForTest } = await import("../src/extensions/featureAccess.ts");
const { FeedbackHost, message } = await import("../src/ui-kit/feedback/index.tsx");
const TenantsPage = (await import("../src/pages/TenantsPage.tsx")).default;
type Tenant = import("../src/api.ts").Tenant;
type TenantPage = import("../src/api.ts").TenantPage;

const tenantsText = locale.tenants as Record<string, any>;
const common = locale.common as Record<string, any>;
const api = apiModule.api;
const original = { manifest: manifestModule.consoleManifestApi.manifest, tenantPage: api.tenantPage, createTenant: api.createTenant, renameTenant: api.renameTenant, disableTenant: api.disableTenant, enableTenant: api.enableTenant };
afterEach(() => {
  cleanup();
  message.destroy();
  manifestModule.consoleManifestApi.manifest = original.manifest;
  api.tenantPage = original.tenantPage;
  api.createTenant = original.createTenant;
  api.renameTenant = original.renameTenant;
  api.disableTenant = original.disableTenant;
  api.enableTenant = original.enableTenant;
  resetConsoleManifestForTest();
});

const tenant = (id: number, slug: string, name: string): Tenant => ({
  id, slug, name, state: "enabled", disable: null, created_at: "2026-12-10T08:00:00Z",
  sign_in_path: id === 1 ? "/login" : `/t/${slug}/login`,
  actions: { can_rename: true, can_disable: false, can_enable: false },
});
const defaultTenant = tenant(1, "default", "Default");
const acme = tenant(2, "acme", "Acme");
const listOf = (items: Tenant[], extra: Partial<TenantPage> = {}): TenantPage =>
  ({ items, page: 1, page_size: 20, total: items.length, actions: { can_create: true }, create_refusal: null, ...extra });

/** allow serves the manifest with actions; the server offers the page (tenants_available) with tenants.manage unless offered is false. */
function allow(actions: string[], offered = actions.includes("tenants.manage")) {
  manifestModule.consoleManifestApi.manifest = async () => ({ edition: "community", features: [], nav: [], banners: [], actions, ...(offered ? { tenants_available: true } : {}) });
}

/** Serves the list from answers in turn (the last one repeats) and records each page asked for. */
function serveList(...answers: (TenantPage | Error)[]) {
  const asked: string[] = [];
  api.tenantPage = async (page: number, pageSize: number) => {
    asked.push(`${page}/${pageSize}`);
    const next = answers.length > 1 ? answers.shift()! : answers[0];
    if (next instanceof Error) throw next;
    return next;
  };
  return asked;
}

function mount(withI18n = i18n) {
  render(
    <I18nextProvider i18n={withI18n}>
      <MemoryRouter initialEntries={["/tenants"]}><FeedbackHost /><TenantsPage /></MemoryRouter>
    </I18nextProvider>,
  );
  return userEvent.setup({ delay: null });
}

const createButton = () => screen.getByRole("button", { name: tenantsText.create });

test("the page lists the tenants the server answers, with their sign-in pages, and offers creation when it says so", async () => {
  allow(["tenants.manage"]);
  const asked = serveList(listOf([defaultTenant, acme]));
  mount();
  const table = await screen.findByRole("table");
  assert.ok(await within(table).findByText("Acme"));
  assert.ok(within(table).getByText("/t/acme/login"));
  assert.ok(within(table).getByText("/login"));
  assert.equal(within(table).getAllByText(tenantsText.state.enabled).length, 2);
  assert.deepEqual(asked, ["1/20"]);
  assert.equal((createButton() as HTMLButtonElement).disabled, false);
  assert.ok(screen.queryByRole("alert") === null, "no refusal while a tenant can be created");
});

test("until the manifest answers the page waits and reads nothing", async () => {
  let answer: () => void = () => {};
  manifestModule.consoleManifestApi.manifest = () => new Promise((resolve) => {
    answer = () => resolve({ edition: "community", features: [], nav: [], banners: [], actions: ["tenants.manage"], tenants_available: true });
  });
  const asked = serveList(listOf([defaultTenant, acme]));
  mount();
  assert.equal((await screen.findByRole("status")).textContent, tenantsText.title);
  assert.ok(screen.queryByRole("table") === null, "no list before the manifest");
  assert.deepEqual(asked, []);
  answer();
  assert.ok(await screen.findByText("Acme"));
  assert.deepEqual(asked, ["1/20"]);
});

test("the list is paged by the server: another page asks for that page", async () => {
  allow(["tenants.manage"]);
  const first = Array.from({ length: 20 }, (_, i) => tenant(i + 1, `t${i + 1}`, `Tenant ${i + 1}`));
  const asked = serveList(listOf(first, { total: 25 }), listOf([tenant(21, "t21", "Tenant 21")], { page: 2, total: 25 }));
  const user = mount();
  assert.ok(await screen.findByText("Tenant 20"));
  await user.click(screen.getByRole("button", { name: common.resourceTable.nextPage }));
  assert.ok(await screen.findByText("Tenant 21"));
  assert.ok(screen.queryByText("Tenant 20") === null, "the first page is gone");
  assert.deepEqual(asked, ["1/20", "2/20"]);
});

test("without tenants.manage in the manifest the page is not found and nothing is read", async () => {
  allow(["deployments.read"]);
  const asked = serveList(listOf([defaultTenant]));
  mount();
  assert.ok(await screen.findByText(common.notFound.title));
  assert.deepEqual(asked, []);
});

test("a platform administrator the server does not offer the page (no tenants_available) gets not found, and nothing is read", async () => {
  // An installation with only the default tenant that can create no other:
  // the address typed by hand shows nothing about tenants.
  allow(["tenants.manage"], false);
  const asked = serveList(listOf([defaultTenant], { actions: { can_create: false }, create_refusal: { code: "TENANT_CAPACITY_NOT_SET", message: "no extension sets a tenant capacity" } }));
  mount();
  assert.ok(await screen.findByText(common.notFound.title));
  assert.equal(screen.queryByRole("table"), null);
  assert.equal(screen.queryByRole("button", { name: tenantsText.create }), null);
  assert.deepEqual(asked, []);
});

test("a manifest that cannot be read offers no tenants page", async () => {
  manifestModule.consoleManifestApi.manifest = async () => { throw new Error("manifest unreachable"); };
  const asked = serveList(listOf([defaultTenant, acme]));
  mount();
  assert.ok(await screen.findByText(common.notFound.title));
  assert.deepEqual(asked, []);
});

test("when the server refuses creation, the button is off and its refusal is shown before anything is submitted", async () => {
  allow(["tenants.manage"]);
  serveList(listOf([defaultTenant, acme], {
    actions: { can_create: false },
    create_refusal: { code: "ACME_TENANTS_FULL", params: { max: 2 }, message: "this server holds at most 2 tenants" },
  }));
  mount();
  assert.ok(await screen.findByText("this server holds at most 2 tenants"));
  assert.equal((createButton() as HTMLButtonElement).disabled, true);
});

test("a list that cannot be read says so, and a retry reads it", async () => {
  allow(["tenants.manage"]);
  const asked = serveList(new APIError("SERVICE_UNAVAILABLE", undefined, "database busy", 503), listOf([defaultTenant, acme]));
  const user = mount();
  assert.ok(await screen.findByText(tenantsText.loadFailed));
  await user.click(screen.getByRole("button", { name: common.actions.retry }));
  assert.ok(await screen.findByText("Acme"));
  assert.ok(asked.length >= 2);
});

test("creating a tenant with its first administrator sends what was typed, says where its users sign in, and reads the list again", async () => {
  allow(["tenants.manage"]);
  const asked = serveList(listOf([defaultTenant]));
  const sent: unknown[] = [];
  api.createTenant = async (body) => {
    sent.push(body);
    return { ...tenant(2, "acme", "Acme Labs"), admin: { id: 9, username: "chief" } };
  };
  const user = mount();
  await user.click(await screen.findByRole("button", { name: tenantsText.create }));
  const dialog = await screen.findByRole("dialog");
  await user.type(within(dialog).getByLabelText(tenantsText.createDialog.slug), "acme");
  await user.type(within(dialog).getByLabelText(tenantsText.createDialog.name), "Acme Labs");
  await user.type(within(dialog).getByLabelText(tenantsText.createDialog.username), "chief");
  await user.type(within(dialog).getByLabelText(tenantsText.createDialog.password), "acme-chief-password-2026{Enter}");
  await waitFor(() => assert.equal(sent.length, 1));
  assert.deepEqual(sent, [{ slug: "acme", name: "Acme Labs", admin: { username: "chief", password: "acme-chief-password-2026" } }]);
  assert.ok(await screen.findByText("Acme Labs created. Its users sign in at /t/acme/login."));
  await waitFor(() => assert.ok(screen.queryByRole("dialog") === null, "the dialog closed"));
  await waitFor(() => assert.equal(asked.length, 2));
});

test("a tenant without an administrator sends no admin at all", async () => {
  allow(["tenants.manage"]);
  serveList(listOf([defaultTenant]));
  const sent: unknown[] = [];
  api.createTenant = async (body) => { sent.push(body); return { ...acme, admin: null }; };
  const user = mount();
  await user.click(await screen.findByRole("button", { name: tenantsText.create }));
  const dialog = await screen.findByRole("dialog");
  await user.type(within(dialog).getByLabelText(tenantsText.createDialog.slug), "acme");
  await user.type(within(dialog).getByLabelText(tenantsText.createDialog.name), "Acme");
  await user.click(within(dialog).getByRole("button", { name: tenantsText.createDialog.submit }));
  await waitFor(() => assert.equal(sent.length, 1));
  assert.deepEqual(sent, [{ slug: "acme", name: "Acme" }]);
});

test("the server's refusal of a value lands on its field; any other refusal is shown above the form and the list is read again", async () => {
  allow(["tenants.manage"]);
  const asked = serveList(listOf([defaultTenant, acme]));
  const answers: Error[] = [
    new APIError("TENANT_SLUG_TAKEN", { slug: "acme" }, "another tenant has this slug", 409),
    new APIError("ACME_TENANTS_FULL", { max: 2 }, "this server holds at most 2 tenants", 409),
  ];
  api.createTenant = async () => { throw answers.shift()!; };
  const user = mount();
  await user.click(await screen.findByRole("button", { name: tenantsText.create }));
  const dialog = await screen.findByRole("dialog");
  const slug = within(dialog).getByLabelText(tenantsText.createDialog.slug);
  await user.type(slug, "acme");
  await user.type(within(dialog).getByLabelText(tenantsText.createDialog.name), "Again{Enter}");
  const taken = common.apiError.TENANT_SLUG_TAKEN.replace("{{slug}}", "acme");
  assert.ok(await within(dialog).findByText(taken));
  assert.equal(slug.getAttribute("aria-invalid"), "true");
  assert.ok(document.activeElement === slug, "focus moves to the refused field");
  assert.equal(asked.length, 1, "a field's refusal reads nothing again");

  await user.clear(slug);
  await user.type(slug, "beta{Enter}");
  assert.ok(await within(dialog).findByText("this server holds at most 2 tenants"));
  await waitFor(() => assert.equal(asked.length, 2));
});

test("renaming a tenant starts from its name, sends the new one, and shows the server's refusal on the field", async () => {
  allow(["tenants.manage"]);
  const asked = serveList(listOf([defaultTenant, acme]));
  const sent: [number, string][] = [];
  let refuse = true;
  api.renameTenant = async (id, name) => {
    sent.push([id, name]);
    if (refuse) { refuse = false; throw new APIError("TENANT_NAME_INVALID", { max: 128 }, "name is required", 400); }
    return { ...acme, name };
  };
  const user = mount();
  await user.click(await screen.findByRole("button", { name: tenantsText.renameTenant.replace("{{name}}", "Acme") }));
  const dialog = await screen.findByRole("dialog");
  const field = within(dialog).getByLabelText(tenantsText.renameDialog.name) as HTMLInputElement;
  assert.equal(field.value, "Acme");
  await user.clear(field);
  await user.keyboard("{Enter}");
  assert.ok(await within(dialog).findByText(common.apiError.TENANT_NAME_INVALID.replace("{{max}}", "128")));
  await user.type(field, "Acme Labs{Enter}");
  assert.ok(await screen.findByText(tenantsText.renamed));
  assert.deepEqual(sent, [[2, ""], [2, "Acme Labs"]]);
  await waitFor(() => assert.equal(asked.length, 2));
});

test("a tenant the server does not let be renamed offers no rename", async () => {
  allow(["tenants.manage"]);
  serveList(listOf([{ ...defaultTenant, actions: { can_rename: false, can_disable: false, can_enable: false } }]));
  mount();
  assert.ok(await screen.findByText("Default"));
  assert.ok(screen.queryAllByRole("button", { name: /^Rename / }).length === 0);
});

test("the create dialog works from the keyboard and Escape closes it", async () => {
  allow(["tenants.manage"]);
  serveList(listOf([defaultTenant]));
  const user = mount();
  await screen.findByText("Default");
  const create = createButton();
  create.focus();
  await user.keyboard("{Enter}");
  const dialog = await screen.findByRole("dialog");
  assert.ok(within(dialog).getByRole("heading", { name: tenantsText.createDialog.title }));
  await user.keyboard("{Escape}");
  await waitFor(() => assert.ok(screen.queryByRole("dialog") === null, "Escape closes the dialog"));
});

test("the page reads in Chinese", async () => {
  allow(["tenants.manage"]);
  serveList(listOf([defaultTenant, acme]));
  mount(zh.i18n);
  assert.ok(await screen.findByRole("button", { name: (zh.locale.tenants as Record<string, string>).create }));
  assert.ok(screen.getAllByText((zh.locale.tenants as Record<string, any>).state.enabled).length > 0);
});

const disabledAcme: Tenant = {
  ...acme, state: "disabled", disable: { reason: "policy", disabled_at: "2026-12-12T09:30:00Z" },
  actions: { can_rename: true, can_disable: false, can_enable: true },
};
const disableableAcme: Tenant = { ...acme, actions: { can_rename: true, can_disable: true, can_enable: false } };

test("a disabled tenant shows its state and reason and offers enabling; an enabled one offers disabling when the server says so", async () => {
  allow(["tenants.manage"]);
  serveList(listOf([defaultTenant, disabledAcme, { ...tenant(3, "beta", "Beta"), actions: { can_rename: true, can_disable: true, can_enable: false } }]));
  mount();
  const table = await screen.findByRole("table");
  assert.ok(await within(table).findByText(tenantsText.state.disabled));
  assert.ok(within(table).getByText(new RegExp(`^${tenantsText.reason.policy}, since `)));
  assert.ok(screen.getByRole("button", { name: tenantsText.enableTenant.replace("{{name}}", "Acme") }));
  assert.ok(screen.queryByRole("button", { name: tenantsText.disableTenant.replace("{{name}}", "Acme") }) === null);
  assert.ok(screen.getByRole("button", { name: tenantsText.disableTenant.replace("{{name}}", "Beta") }));
  assert.ok(screen.queryByRole("button", { name: tenantsText.disableTenant.replace("{{name}}", "Default") }) === null, "the default tenant is not offered");
  assert.ok(screen.queryByRole("button", { name: tenantsText.enableTenant.replace("{{name}}", "Beta") }) === null);
});

test("disabling a tenant says what it does, sends the reason chosen, and reads the list again", async () => {
  allow(["tenants.manage"]);
  const asked = serveList(listOf([defaultTenant, disableableAcme]), listOf([defaultTenant, disabledAcme]));
  const sent: [number, string][] = [];
  api.disableTenant = async (id, reason) => { sent.push([id, reason]); return disabledAcme; };
  const user = mount();
  await user.click(await screen.findByRole("button", { name: tenantsText.disableTenant.replace("{{name}}", "Acme") }));
  const dialog = await screen.findByRole("dialog");
  assert.ok(within(dialog).getByText(tenantsText.disableDialog.effect));
  assert.ok(within(dialog).getByText(tenantsText.disableDialog.replicas));
  await user.click(within(dialog).getByText(tenantsText.reason.policy));
  await user.click(within(dialog).getByRole("button", { name: tenantsText.disableDialog.submit }));
  await waitFor(() => assert.deepEqual(sent, [[2, "policy"]]));
  assert.ok(await screen.findByText(tenantsText.disabled.replace("{{name}}", "Acme")));
  await waitFor(() => assert.ok(screen.queryByRole("dialog") === null, "the dialog closed"));
  await waitFor(() => assert.equal(asked.length, 2));
  assert.ok(await screen.findByRole("button", { name: tenantsText.enableTenant.replace("{{name}}", "Acme") }));
});

test("a disable the server refuses is shown in the dialog, in the server's words, and nothing closes", async () => {
  allow(["tenants.manage"]);
  serveList(listOf([defaultTenant, disableableAcme]));
  api.disableTenant = async () => { throw new APIError("TENANT_DEFAULT_PROTECTED", undefined, "the default tenant cannot be disabled", 409); };
  const user = mount();
  await user.click(await screen.findByRole("button", { name: tenantsText.disableTenant.replace("{{name}}", "Acme") }));
  const dialog = await screen.findByRole("dialog");
  await user.click(within(dialog).getByRole("button", { name: tenantsText.disableDialog.submit }));
  assert.ok(await within(dialog).findByText(common.apiError.TENANT_DEFAULT_PROTECTED));
  assert.ok(screen.getByRole("dialog"));
});

test("the disable dialog works from the keyboard: the default reason is sent with Enter, and Escape closes it", async () => {
  allow(["tenants.manage"]);
  serveList(listOf([defaultTenant, disableableAcme]));
  const sent: [number, string][] = [];
  api.disableTenant = async (id, reason) => { sent.push([id, reason]); return disabledAcme; };
  const user = mount();
  const open = await screen.findByRole("button", { name: tenantsText.disableTenant.replace("{{name}}", "Acme") });
  open.focus();
  await user.keyboard("{Enter}");
  let dialog = await screen.findByRole("dialog");
  await user.keyboard("{Escape}");
  await waitFor(() => assert.ok(screen.queryByRole("dialog") === null, "Escape closes the dialog"));
  assert.deepEqual(sent, []);
  await user.click(screen.getByRole("button", { name: tenantsText.disableTenant.replace("{{name}}", "Acme") }));
  dialog = await screen.findByRole("dialog");
  within(dialog).getByRole("button", { name: tenantsText.disableDialog.submit }).focus();
  await user.keyboard("{Enter}");
  await waitFor(() => assert.deepEqual(sent, [[2, "admin"]]));
});

test("enabling a tenant asks first, then sends and reads the list again; a refusal is shown in the server's words", async () => {
  allow(["tenants.manage"]);
  const asked = serveList(listOf([defaultTenant, disabledAcme]));
  const sent: number[] = [];
  let refuse = true;
  api.enableTenant = async (id) => {
    sent.push(id);
    if (refuse) { refuse = false; throw new APIError("PLATFORM_READ_ONLY", undefined, "this server is read-only", 403); }
    return { ...acme };
  };
  const user = mount();
  await user.click(await screen.findByRole("button", { name: tenantsText.enableTenant.replace("{{name}}", "Acme") }));
  assert.ok(await screen.findByText(tenantsText.enableConfirm.effect));
  assert.deepEqual(sent, [], "nothing is sent before the confirmation");
  await user.click(screen.getByRole("button", { name: tenantsText.enable }));
  assert.ok(await screen.findByText(common.apiError.PLATFORM_READ_ONLY));
  await waitFor(() => assert.equal(asked.length, 2), "a refusal reads the list again");
  await user.click(screen.getByRole("button", { name: tenantsText.enable }));
  assert.ok(await screen.findByText(tenantsText.enabled.replace("{{name}}", "Acme")));
  assert.deepEqual(sent, [2, 2]);
  await waitFor(() => assert.equal(asked.length, 3));
});

test("the disable dialog reads in Chinese", async () => {
  allow(["tenants.manage"]);
  serveList(listOf([defaultTenant, disableableAcme]));
  const zhTenants = zh.locale.tenants as Record<string, any>;
  const user = mount(zh.i18n);
  await user.click(await screen.findByRole("button", { name: zhTenants.disableTenant.replace("{{name}}", "Acme") }));
  const dialog = await screen.findByRole("dialog");
  assert.ok(within(dialog).getByText(zhTenants.disableDialog.replicas));
  assert.ok(within(dialog).getByText(zhTenants.reason.security));
});
