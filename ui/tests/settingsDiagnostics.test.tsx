import assert from "node:assert/strict";
import { after, afterEach, test } from "node:test";
import React from "react";
import { I18nextProvider } from "react-i18next";
import { createI18n } from "./helpers/dom.ts";
import { trackMessageChannels } from "./helpers/trackedMessageChannels.ts";

const closeChannels = trackMessageChannels();
const { i18n, locale } = await createI18n(["settings", "common"]);
const { cleanup, render, screen, waitFor, within } = await import("@testing-library/react");
const userEvent = (await import("@testing-library/user-event")).default;
const apiModule = await import("../src/api.ts");
const { APIError } = await import("../src/apiError.ts");
const { default: DebugSessionCard } = await import("../src/pages/settings/DebugSessionCard.tsx");
const { default: DiagnosticsBundleCard } = await import("../src/pages/settings/DiagnosticsBundleCard.tsx");
type DebugSessionState = import("../src/diagnosticsApi.ts").DebugSessionState;
type DebugSessionStart = import("../src/diagnosticsApi.ts").DebugSessionStart;
type DiagnosticsBundles = import("../src/diagnosticsApi.ts").DiagnosticsBundles;
type DiagnosticsSuggestedScope = import("../src/diagnosticsApi.ts").DiagnosticsSuggestedScope;
type DiagnosticsBundleStart = import("../src/diagnosticsApi.ts").DiagnosticsBundleStart;

const d = locale.settings.diagnostics as {
  adminOnly: string;
  debug: Record<string, string> & { nodeState: Record<string, string>; nodeReason: Record<string, string>; ended: Record<string, string> };
  bundle: Record<string, string> & { bundleState: Record<string, string> };
};
const original = { ...apiModule.api };

const limits = {
  default_duration_seconds: 600, min_duration_seconds: 60, max_duration_seconds: 3600, default_max_bytes: 10 * 2 ** 30,
  max_max_bytes: 50 * 2 ** 30, node_max_bytes: 200 * 2 ** 20, request_max_bytes: 16 * 2 ** 20, keep_days: 7,
};
const bundleLimits = { default_window_seconds: 86400, max_window_seconds: 604800, max_nodes: 64, max_instances: 64, keep_days: 7 };

function stub({ role = "admin", debug, bundles, suggested }: { suggested?: DiagnosticsSuggestedScope; role?: string; debug?: () => DebugSessionState | Error; bundles?: () => DiagnosticsBundles | Error }) {
  const starts: DebugSessionStart[] = [];
  const bundleStarts: DiagnosticsBundleStart[] = [];
  let stops = 0;
  apiModule.api.me = (async () => ({ id: 1, username: role, role })) as typeof apiModule.api.me;
  apiModule.api.deployments = (async () => ({ items: [{ id: 7, name: "qwen-chat" }], total: 1 })) as unknown as typeof apiModule.api.deployments;
  apiModule.api.nodes = (async () => ({ items: [{ uuid: "n1", name: "gpu-01", hostname: "gpu-01" }], total: 1 })) as unknown as typeof apiModule.api.nodes;
  apiModule.api.debugSession = async () => {
    const v = debug ? debug() : { session: null, limits };
    if (v instanceof Error) throw v;
    return v;
  };
  apiModule.api.startDebugSession = async (body) => {
    starts.push(body);
    return { session: null, limits };
  };
  apiModule.api.stopDebugSession = async () => {
    stops++;
    return { session: null, limits };
  };
  apiModule.api.diagnosticsBundles = async () => {
    const v = bundles ? bundles() : { bundles: [], limits: bundleLimits };
    if (v instanceof Error) throw v;
    return v;
  };
  let suggestions = 0;
  apiModule.api.diagnosticsSuggestedScope = async () => {
    suggestions++;
    return suggested;
  };
  apiModule.api.startDiagnosticsBundle = async (body) => {
    bundleStarts.push(body);
    return { id: "b1", requested_by: "admin", created_at: "", from: "", to: "", deployment_ids: [], instance_uuids: [], node_uuids: [], doctor: true, state: "running", size_bytes: 0, items: [] };
  };
  return { starts, bundleStarts, stops: () => stops, suggestions: () => suggestions };
}

function renderWith(node: React.ReactNode) {
  const user = userEvent.setup();
  render(<I18nextProvider i18n={i18n}>{node}</I18nextProvider>);
  return user;
}

async function confirm(user: ReturnType<typeof userEvent.setup>) {
  await user.click(await screen.findByRole("button", { name: "OK" }));
}

afterEach(() => {
  cleanup();
  Object.assign(apiModule.api, original);
});
after(() => closeChannels());

test("an admin starts a debug collection with the server's defaults and the chosen deployment", async () => {
  const api = stub({});
  const user = renderWith(<DebugSessionCard />);
  const duration = (await screen.findByRole("spinbutton", { name: d.debug.duration })) as HTMLInputElement;
  await waitFor(() => assert.equal(duration.value, "10"));
  assert.equal((screen.getByRole("spinbutton", { name: d.debug.size }) as HTMLInputElement).value, "10");
  assert.ok(screen.getByText(/prompts and replies included/));
  await user.click(screen.getByRole("combobox", { name: d.debug.deployments }));
  await user.click(await screen.findByText("qwen-chat"));
  await user.click(screen.getByRole("button", { name: d.debug.start }));
  await confirm(user);
  await waitFor(() => assert.equal(api.starts.length, 1));
  assert.deepEqual(api.starts[0], { duration_seconds: 600, max_bytes: 10 * 2 ** 30, deployment_ids: [7], node_uuids: [] });
  assert.ok(await screen.findByText(d.debug.started));
});

test("an open collection shows its nodes and stops", async () => {
  const session = {
    id: "s1", started_by: "admin", started_at: "2026-11-02T10:00:00Z", until: "2026-11-02T10:10:00Z", max_bytes: 2 ** 30,
    deployment_ids: [7], open: true, server_log_bytes: 1024, request_bytes: 1024, requests: 3,
    nodes: [{ uuid: "n1", name: "gpu-01", state: "collecting" }, { uuid: "n2", name: "gpu-02", state: "skipped", reason: "unsupported" }],
  };
  const api = stub({ debug: () => ({ session, limits }) });
  const user = renderWith(<DebugSessionCard />);
  assert.ok(await screen.findByText("gpu-02"));
  assert.ok(screen.getByText(d.debug.nodeReason.unsupported));
  assert.equal(screen.queryByRole("button", { name: d.debug.start }), null);
  await user.click(screen.getByRole("button", { name: d.debug.stop }));
  await confirm(user);
  await waitFor(() => assert.equal(api.stops(), 1));
});

test("a collection that ended with the leader change says so, and a new one can start", async () => {
  // The record a new leader shows for a session that ran on the member that
  // led before: no nodes and no bytes of its own.
  const session = {
    id: "s0", started_by: "admin", started_at: "2026-11-02T10:00:00Z", until: "2026-11-02T10:10:00Z", max_bytes: 0,
    deployment_ids: [], open: false, ended: "leader_change", ended_at: "2026-11-02T10:03:00Z",
    server_log_bytes: 0, request_bytes: 0, requests: 0, nodes: [],
  };
  stub({ debug: () => ({ session, limits }) });
  renderWith(<DebugSessionCard />);
  assert.ok(await screen.findByText(new RegExp(d.debug.ended.leader_change)));
  assert.ok(screen.getByText(d.debug.last));
  assert.equal(screen.queryByRole("button", { name: d.debug.stop }), null);
  await waitFor(() => assert.equal((screen.getByRole("button", { name: d.debug.start }) as HTMLButtonElement).disabled, false));
});

test("a member sees the collection but cannot start one; a load failure is said", async () => {
  stub({ role: "member" });
  renderWith(<DebugSessionCard />);
  assert.ok(await screen.findByText(d.adminOnly));
  await waitFor(() => assert.equal((screen.getByRole("button", { name: d.debug.start }) as HTMLButtonElement).disabled, true));
  cleanup();
  stub({ debug: () => new APIError("DIAGNOSTICS_UNAVAILABLE", undefined, "no", 404) });
  renderWith(<DebugSessionCard />);
  assert.ok(await screen.findByText(/Diagnostics are not enabled on this server/));
});

test("collecting diagnostics sends the window and lists the archive to download", async () => {
  const ready = {
    id: "20261102-1", requested_by: "admin", created_at: "2026-11-02T10:00:00Z", finished_at: "2026-11-02T10:01:00Z",
    from: "2026-11-02T09:00:00Z", to: "2026-11-02T10:00:00Z", deployment_ids: [], instance_uuids: [], node_uuids: ["n1"], doctor: true,
    state: "ready", size_bytes: 2048,
    items: [
      { id: "node", path: "nodes/n2", status: "skip", code: "DIAGNOSTICS_NODE_OFFLINE", params: { node: "n2", path: "nodes/n2" }, message: "the node is offline", bytes: 0 },
      { id: "server_log", path: "server/gpuworks-server.log", status: "pass", bytes: 100 },
      { id: "node_agent_log", path: "nodes/n1/agent.log", status: "warn", code: "DIAGNOSTICS_ITEM_TRUNCATED", params: { node: "n1", path: "nodes/n1/agent.log" }, bytes: 24 },
      { id: "records", path: "db", status: "fail", code: "DIAGNOSTICS_ITEM_READ_FAILED", params: { path: "db" }, message: "db could not be read", evidence: "database is locked", bytes: 0 },
    ],
  };
  let list: DiagnosticsBundles = { bundles: [], limits: bundleLimits };
  const api = stub({ bundles: () => list });
  const user = renderWith(<DiagnosticsBundleCard />);
  assert.ok(await screen.findByText(d.bundle.empty));
  await user.click(screen.getByRole("switch", { name: d.bundle.doctor }));
  await user.click(screen.getByRole("button", { name: d.bundle.start }));
  await confirm(user);
  await waitFor(() => assert.equal(api.bundleStarts.length, 1));
  const sent = api.bundleStarts[0];
  assert.equal(sent.doctor, false);
  assert.deepEqual([sent.deployment_ids, sent.node_uuids], [[], []]);
  assert.equal(Date.parse(sent.to!) - Date.parse(sent.from!), 86400 * 1000, "the default window is the server's");

  list = { bundles: [ready], limits: bundleLimits };
  cleanup();
  renderWith(<DiagnosticsBundleCard />);
  const download = await screen.findByRole("link", { name: new RegExp(d.bundle.download) });
  assert.equal(download.getAttribute("href"), "/api/v1/diagnostics/bundles/20261102-1/download");
  assert.ok(screen.getByText(d.bundle.bundleState.ready));
  await user.click(screen.getByRole("button", { name: /expand row/i }));
  const row = async (path: string) => (await screen.findByText(path)).closest("tr")!;
  const c = locale.common as { checkStatus: Record<string, string>; apiError: Record<string, string> };
  // Each status reads differently; a skipped part is never shown as passed.
  const offline = await row("nodes/n2");
  assert.ok(within(offline).getByText(c.checkStatus.skip));
  assert.equal(within(offline).queryByText(c.checkStatus.pass), null);
  assert.ok(within(offline).getByText(c.apiError.DIAGNOSTICS_NODE_OFFLINE));
  assert.ok(within(await row("server/gpuworks-server.log")).getByText(c.checkStatus.pass));
  const cut = await row("nodes/n1/agent.log");
  assert.ok(within(cut).getByText(c.checkStatus.warn));
  assert.ok(within(cut).getByText(c.apiError.DIAGNOSTICS_ITEM_TRUNCATED));
  const failed = await row("db");
  assert.ok(within(failed).getByText(c.checkStatus.fail));
  assert.ok(within(failed).getByText(c.apiError.DIAGNOSTICS_ITEM_READ_FAILED));
  // The read's own error is evidence beside the message.
  assert.ok(within(failed).getByText("database is locked"));
});

test("the collection's items read in Chinese from their codes", async () => {
  const zh = await createI18n(["settings", "common"], "zh");
  const zc = zh.locale.common as { checkStatus: Record<string, string>; apiError: Record<string, string> };
  stub({ bundles: () => ({ bundles: [{
    id: "b9", requested_by: "admin", created_at: "2026-11-02T10:00:00Z", finished_at: "2026-11-02T10:01:00Z", from: "2026-11-02T09:00:00Z",
    to: "2026-11-02T10:00:00Z", deployment_ids: [], instance_uuids: [], node_uuids: ["n2"], doctor: false, state: "ready", size_bytes: 1,
    items: [{ id: "node", path: "nodes/n2", status: "skip", code: "DIAGNOSTICS_NODE_OFFLINE", params: { node: "n2", path: "nodes/n2" }, bytes: 0 }],
  }], limits: bundleLimits }) });
  const user = userEvent.setup();
  render(<I18nextProvider i18n={zh.i18n}><DiagnosticsBundleCard /></I18nextProvider>);
  await user.click(await screen.findByRole("button", { name: /expand row|展开行/i }));
  const offline = (await screen.findByText("nodes/n2")).closest("tr")!;
  assert.ok(within(offline).getByText(zc.checkStatus.skip));
  assert.ok(within(offline).getByText(zc.apiError.DIAGNOSTICS_NODE_OFFLINE));
});

test("on a control-plane cluster each collection names the member that keeps it, and a silent member is named", async () => {
  const kept = (id: string, member: string, extra: Partial<import("../src/diagnosticsApi.ts").DiagnosticsBundle> = {}) => ({
    id, requested_by: "admin", created_at: "2026-11-02T10:00:00Z", from: "2026-11-02T09:00:00Z", to: "2026-11-02T10:00:00Z",
    deployment_ids: [], instance_uuids: [], node_uuids: [], doctor: false, state: "ready", size_bytes: 10, member,
    items: [{ id: "server_log", path: "server/gpuworks-server.log", status: "pass", bytes: 10 }], ...extra,
  });
  stub({ bundles: () => ({
    bundles: [kept("b-1", "member-a:9001"), kept("b-2", "member-b:9001", { items: [], items_omitted: true })],
    unavailable_members: ["member-c:9001"], limits: bundleLimits,
  }) });
  const user = renderWith(<DiagnosticsBundleCard />);
  assert.ok(await screen.findByText(d.bundle.unavailableMembers.replace("{{members}}", "member-c:9001")));
  assert.ok(screen.getByRole("columnheader", { name: d.bundle.member }));
  assert.ok(screen.getByRole("cell", { name: "member-a:9001" }));
  // Each collection downloads through this member, whichever member keeps it.
  const links = screen.getAllByRole("link", { name: new RegExp(d.bundle.download) });
  assert.deepEqual(links.map((a) => a.getAttribute("href")), ["/api/v1/diagnostics/bundles/b-1/download", "/api/v1/diagnostics/bundles/b-2/download"]);
  const expand = screen.getAllByRole("button", { name: /expand row/i });
  await user.click(expand[1]);
  assert.ok(await screen.findByText(d.bundle.itemsOmitted.replace("{{member}}", "member-b:9001")));
});

test("a single server's list has no member column and no notice", async () => {
  stub({ bundles: () => ({ bundles: [{
    id: "b-1", requested_by: "admin", created_at: "2026-11-02T10:00:00Z", from: "2026-11-02T09:00:00Z", to: "2026-11-02T10:00:00Z",
    deployment_ids: [], instance_uuids: [], node_uuids: [], doctor: false, state: "ready", size_bytes: 10, items: [],
  }], limits: bundleLimits }) });
  renderWith(<DiagnosticsBundleCard />);
  assert.ok(await screen.findByRole("link", { name: new RegExp(d.bundle.download) }));
  assert.equal(screen.queryByRole("columnheader", { name: d.bundle.member }), null);
  assert.equal(screen.queryByText(new RegExp(d.bundle.unavailableMembers.split("{{members}}")[1].trim())), null);
});

test("a running collection blocks another; a failed one says why", async () => {
  const failed = {
    id: "b2", requested_by: "admin", created_at: "2026-11-02T10:00:00Z", from: "2026-11-02T09:00:00Z", to: "2026-11-02T10:00:00Z",
    deployment_ids: [], instance_uuids: [], node_uuids: [], doctor: false, state: "failed", error: "disk full", size_bytes: 0, items: [],
  };
  stub({ bundles: () => ({ bundles: [{ ...failed, id: "b3", state: "running", error: undefined }, failed], limits: bundleLimits }) });
  renderWith(<DiagnosticsBundleCard />);
  assert.ok(await screen.findByText("disk full"));
  const busy = screen.getByRole("button", { name: new RegExp(d.bundle.running) }) as HTMLButtonElement;
  assert.ok(busy.className.includes("loading"));
});

test("a collection the leader change stopped, or one a stopped server left, says so in the reader's language", async () => {
  const zh = await createI18n(["settings", "common"], "zh");
  const zc = zh.locale.common as { apiError: Record<string, string> };
  const failed = {
    requested_by: "admin", created_at: "2026-11-02T10:00:00Z", from: "2026-11-02T09:00:00Z", to: "2026-11-02T10:00:00Z",
    deployment_ids: [], instance_uuids: [], node_uuids: [], doctor: false, state: "failed", size_bytes: 0, items: [],
  };
  stub({ bundles: () => ({ bundles: [
    { ...failed, id: "b4", code: "DIAGNOSTICS_COLLECTION_TERM_ENDED", error: "this server stopped leading before the diagnostics collection finished; start a new collection" },
    { ...failed, id: "b5", code: "DIAGNOSTICS_COLLECTION_INTERRUPTED", error: "the server that ran this diagnostics collection stopped before it finished; start a new collection" },
  ], limits: bundleLimits }) });
  render(<I18nextProvider i18n={zh.i18n}><DiagnosticsBundleCard /></I18nextProvider>);
  assert.ok(await screen.findByText(zc.apiError.DIAGNOSTICS_COLLECTION_TERM_ENDED));
  assert.ok(screen.getByText(zc.apiError.DIAGNOSTICS_COLLECTION_INTERRUPTED));
  assert.equal(screen.queryByText(/stopped leading/), null);
});

test("each card states what it does in one line and keeps the details behind the help mark", async () => {
  stub({});
  for (const [card, description, help] of [
    [<DebugSessionCard />, d.debug.description, d.debug.descriptionHelp],
    [<DiagnosticsBundleCard />, d.bundle.description.replace("{{days}}", "7"), d.bundle.descriptionHelp],
  ] as const) {
    const user = renderWith(card);
    assert.ok(await screen.findByText(description));
    assert.equal(screen.queryByText(help), null);
    await user.hover(screen.getByRole("button", { name: locale.common.helpTip.label }));
    assert.equal((await screen.findByRole("tooltip")).textContent, help);
    cleanup();
  }
});

test("pre-selects suggested deployments and nodes, allows clearing and restoring suggested scope, and warns on empty scope", async () => {
  const api = stub({
    suggested: { window_seconds: 86400, deployment_ids: [7], failed_deployment_ids: [7], node_uuids: ["n1"] },
  });
  const user = renderWith(<DiagnosticsBundleCard />);
  assert.ok(await screen.findByText(d.bundle.suggestedFailedHint.replace("{{hours}}", "24")));
  await user.click(screen.getByRole("button", { name: d.bundle.start }));
  assert.ok(await screen.findByText(d.bundle.startConfirm));
  await confirm(user);
  await waitFor(() => assert.equal(api.bundleStarts.length, 1));
  assert.deepEqual(api.bundleStarts[0].deployment_ids, [7]);
  assert.deepEqual(api.bundleStarts[0].node_uuids, ["n1"]);
  // The time collected by default covers what the suggestion looked at.
  assert.equal(Date.parse(api.bundleStarts[0].to!) - Date.parse(api.bundleStarts[0].from!), 86400_000);
  // Starting reads the list again, not the suggestion.
  assert.equal(api.suggestions(), 1);

  // Clearing selection shows the restore button, and confirming empty scope warns the user.
  cleanup();
  const user2 = renderWith(<DiagnosticsBundleCard />);
  assert.ok(await screen.findByText(d.bundle.suggestedFailedHint.replace("{{hours}}", "24")));
  await user2.click(screen.getByRole("button", { name: d.bundle.clearScope }));
  const useSuggested = await screen.findByRole("button", { name: d.bundle.useSuggested });
  await user2.click(screen.getByRole("button", { name: d.bundle.start }));
  assert.ok(await screen.findByText(d.bundle.startConfirmEmpty));
  await confirm(user2);
  await waitFor(() => assert.equal(api.bundleStarts.length, 2));
  assert.deepEqual(api.bundleStarts[1].deployment_ids, []);
  assert.deepEqual(api.bundleStarts[1].node_uuids, []);

  // Clicking "Use suggested deployments and nodes" restores the server-suggested scope.
  await user2.click(useSuggested);
  assert.ok(await screen.findByText(d.bundle.suggestedFailedHint.replace("{{hours}}", "24")));
});

test("shows compact scope counts in the table and folds large scopes in the expanded row", async () => {
  const manyDeps = Array.from({ length: 10 }, (_, i) => i + 1);
  const manyNodes = Array.from({ length: 9 }, (_, i) => `node-${i + 1}`);
  stub({
    bundles: () => ({
      bundles: [
        {
          id: "b-empty", requested_by: "admin", created_at: "2026-11-02T10:00:00Z", from: "2026-11-02T09:00:00Z", to: "2026-11-02T10:00:00Z",
          deployment_ids: [], instance_uuids: [], node_uuids: [], doctor: false, state: "ready", size_bytes: 10, items: [],
        },
        {
          id: "b-large", requested_by: "admin", created_at: "2026-11-02T10:05:00Z", from: "2026-11-02T09:05:00Z", to: "2026-11-02T10:05:00Z",
          deployment_ids: manyDeps, instance_uuids: [], node_uuids: manyNodes, doctor: true, state: "ready", size_bytes: 2048, items: [],
        },
      ],
      limits: bundleLimits,
    }),
  });
  const user = renderWith(<DiagnosticsBundleCard />);
  assert.ok(await screen.findByText(d.bundle.scopeServerOnly));
  assert.ok(screen.getByText(d.bundle.scopeCounts.replace("{{deployments}}", "10").replace("{{nodes}}", "9")));
  const expandButtons = screen.getAllByRole("button", { name: /expand row/i });
  await user.click(expandButtons[1]);
  // Only first 6 items shown initially; remaining 4 deployments and 3 nodes folded behind toggles.
  assert.ok(await screen.findByText(d.bundle.scopeShowMore.replace("{{count}}", "4")));
  assert.ok(screen.getByText(d.bundle.scopeShowMore.replace("{{count}}", "3")));
  assert.equal(screen.queryByText("#10"), null);
  await user.click(screen.getByRole("button", { name: d.bundle.scopeShowMore.replace("{{count}}", "4") }));
  assert.ok(await screen.findByText("#10"));
});
