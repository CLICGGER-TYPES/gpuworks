import assert from "node:assert/strict";
import { afterEach, test } from "node:test";
import React from "react";
import { I18nextProvider } from "react-i18next";
import { createI18n } from "./helpers/dom.ts";
import type { PeerTransferSnapshot } from "../src/peerTransferTypes.ts";
import type { ImageCatalogEntry, ImageNode } from "../src/api.ts";

const { i18n, locale } = await createI18n(["common", "images", "consoleBanners"]);
const zhBundle = await createI18n(["common", "images", "consoleBanners"], "zh");
const copy = locale.common.peerTransfer;
const { cleanup, fireEvent, render, screen, within } = await import("@testing-library/react");
const { default: userEvent } = await import("@testing-library/user-event");
const { api } = await import("../src/api.ts");
const { formatClock } = await import("../src/i18n/datetime.ts");
const { PeerTransferDetails } = await import("../src/components/peerTransfer/PeerTransferDetails.tsx");
const { loadImageActions } = await import("./helpers/imageActions.ts");
const { default: ImageNodeTable } = await import("../src/pages/images/ImageNodeTable.tsx");
const original = api.peerTransfers;
const originalFetch = globalThis.fetch;
afterEach(() => { cleanup(); api.peerTransfers = original; globalThis.fetch = originalFetch; });
const wire = `{
  "observed_at":"2026-11-11T04:00:00Z","scope":"server_process",
  "policy":{"rate_limit_bps":67108864,"burst_bytes":65536,"max_active":2,"max_per_node":1,"no_progress_timeout_seconds":120,"confirmation_timeout_seconds":300},
  "active_relay_count":1,"rate_waiting_count":0,
  "totals":{"started":1,"peer_confirmed":0,"failed":0,"canceled":0,"busy":0,"probe_started":0,"probe_ok":0,"probe_failed":0,"source_to_target_bytes":1048576,"target_to_source_bytes":128,"rate_wait_ms":1500},
  "active":[{"transfer_id":"a/b","kind":"model","operation":"copy","source_node_uuid":"source","target_node_uuid":"target","transport":"relay","phase":"transferring","fallback_reason":"direct_dial_failed","source_to_target_bytes":1048576,"target_to_source_bytes":128,"effective_rate_limit_bps":33554432,"server_rate_bps":8388608,"rate_window_seconds":5,"rate_wait_ms":1500}]
}`;
const snapshot = (): PeerTransferSnapshot => JSON.parse(wire);
function show(props: Omit<React.ComponentProps<typeof PeerTransferDetails>, "transferId"> = {}) {
  return render(<I18nextProvider i18n={i18n}><PeerTransferDetails transferId="a/b" {...props} /></I18nextProvider>);
}

function observationFields() {
  const region = screen.getByRole("region", { name: copy.title });
  return Object.fromEntries(Array.from(region.querySelectorAll("dt"), term => {
    const value = term.nextElementSibling;
    assert.equal(value?.tagName, "DD", `Missing definition for ${term.textContent}`);
    return [term.textContent, value?.textContent];
  }));
}

test("peer observation client reads the snapshot route and encodes its attempt filter", async () => {
  const seen: string[] = [];
  globalThis.fetch = (async (input: RequestInfo | URL, init?: RequestInit) => {
    seen.push(String(input)); assert.ok(!init?.method || init.method === "GET");
    return new Response(wire, { headers: { "Content-Type": "application/json" } });
  }) as typeof fetch;
  assert.deepEqual(await api.peerTransfers("a/b"), snapshot());
  await api.peerTransfers();
  assert.deepEqual(seen, ["/api/v1/peer-transfers?transfer_id=a%2Fb", "/api/v1/peer-transfers"]);
});

test("loading becomes an observed relay with separate forwarding accounting", async () => {
  let resolve!: (value: PeerTransferSnapshot) => void;
  api.peerTransfers = () => new Promise((done) => { resolve = done; });
  show(); assert.ok(screen.getByText(copy.loading));
  const data = snapshot();
  data.active[0].updated_at = new Date(2026, 10, 11, 11, 27).toISOString();
  resolve(data); await screen.findByText(copy.relay);
  const fields = observationFields();
  assert.equal(fields[copy.transport], copy.relay);
  assert.equal(fields[copy.phase], copy.phases.transferring);
  assert.equal(fields[copy.observedAt], "2026-11-11 11:27");
  for (const value of [copy.phases.transferring, copy.reasons.direct_dial_failed, "8.0 MiB/s", "1.0 MiB", "128 B", "32.0 MiB/s", copy.history]) assert.ok(screen.getByText(value));
  // What the server counters measure is behind the help mark beside the budget.
  assert.equal(screen.queryByText(copy.accountingHelp), null);
  await userEvent.setup().hover(screen.getByRole("button", { name: locale.common.helpTip.label }));
  assert.equal((await screen.findByRole("tooltip")).textContent, copy.accountingHelp);
});

test("missing evidence remains unknown and does not invent zero progress", async () => {
  api.peerTransfers = async () => ({ ...snapshot(), active: [] });
  show(); await screen.findByText(copy.unknown);
  assert.deepEqual(observationFields(), {});
  for (const value of [copy.relay, "0 B/s", copy.forwarded]) assert.equal(screen.queryByText(value), null);
});

function renderImageNodes(version: ImageCatalogEntry) {
  const noop = () => {};
  render(<I18nextProvider i18n={i18n}><ImageNodeTable selectedVersion={version} inspecting={null}
    availablePeer={() => false} modeFor={() => "auto"} setMode={noop} pullVersion={noop} probeImage={async () => {}}
    syncFromPeer={async () => {}} pullFromURL={async () => {}} importFromPath={async () => {}}
    inspectVersion={noop} cancelTransfer={noop} removeFromNode={noop} repullVersion={noop} /></I18nextProvider>);
}

test("an image reader without fleet.read sees the transfer ID without requesting peer observations", async t => {
  await loadImageActions(t, ["images.read"]);
  const observations = t.mock.method(api, "peerTransfers");
  const nodes = [{ node_uuid: "n1", node_name: "target", source_node_uuid: "n2", transfer_id: "transfer-1", state: "syncing" }];
  renderImageNodes({ id: 1, image_ref: "registry.example/image:v1", registry_sources: [], nodes } as ImageCatalogEntry);
  fireEvent.click(screen.getByRole("button", { name: locale.common.resourceTable.expandRow }));
  await screen.findByText("transfer-1", { exact: true });
  assert.equal(screen.queryByRole("region", { name: copy.title }), null);
  assert.equal(observations.mock.callCount(), 0);
});

test("the expanded image row queries a transfer only when the server identifies its source node", async t => {
  await loadImageActions(t, ["images.read", "fleet.read"]);
  const calls: string[] = [];
  api.peerTransfers = async id => {
    calls.push(id!);
    const data = snapshot();
    data.active[0] = { ...data.active[0], kind: "image", transfer_id: id!, updated_at: "2026-11-11T04:00:00Z" };
    return data;
  };
  const cases: Array<{ source?: string; source_node_uuid?: string; transfer_error_code?: string; state: string; observe: boolean }> = [
    { source: "direct", state: "pulling", observe: false },
    { source: "quay", state: "pulling", observe: false },
    { source: "mirror", state: "pulling", observe: false },
    { source: "huaweicloud", state: "pulling", observe: false },
    { source: "example.org:5043/team/image:v1", state: "pulling", observe: false },
    { source: "url", state: "syncing", observe: false },
    { source: "url-relay", state: "syncing", observe: false },
    { source: "local", state: "syncing", observe: false },
    { source: "runtime", state: "syncing", observe: false },
    { source: "offline", state: "present", observe: false },
    { source: "peer", state: "syncing", observe: false },
    { source_node_uuid: "origin", state: "pulling", observe: true },
    { source: "direct", source_node_uuid: "origin", state: "pulling", observe: true },
    { transfer_error_code: "PEER_RELAY_BUSY", state: "failed", observe: false },
    { state: "pulling", observe: false },
    { source: "example.org/team/image@sha256:" + "a".repeat(64), state: "pulling", observe: false },
    { source: "legacy-source", state: "syncing", observe: false },
  ];
  const nodes: ImageNode[] = cases.map(({ observe: _observe, ...node }, index) => ({
    node_uuid: `target-${index}`, node_name: `Host ${index}`, node_state: "online",
    transfer_id: `attempt-${index}`, updated_at: "", ...node,
  }));
  const version = { id: 1, image_ref: "registry.example/image:v1", registry_sources: [], nodes } as ImageCatalogEntry;
  renderImageNodes(version);
  for (const [index, scenario] of cases.entries()) {
    const row = within(screen.getByText(nodes[index].node_name, { exact: true }).closest("tr")!);
    const id = nodes[index].transfer_id!;
    const before = calls.length;
    fireEvent.click(row.getByRole("button", { name: locale.common.resourceTable.expandRow }));
    await screen.findByText(id, { exact: true });
    if (scenario.observe) {
      await screen.findByText(copy.relay);
      const fields = observationFields();
      assert.equal(fields[copy.transport], copy.relay);
      assert.equal(fields[copy.phase], copy.phases.transferring);
      assert.notEqual(fields[copy.observedAt], "—");
      assert.deepEqual(calls.slice(before), [id]);
    } else {
      assert.equal(screen.queryByRole("region", { name: copy.title }), null, id);
      assert.equal(screen.queryByText(copy.history), null);
      assert.equal(calls.length, before);
    }
    fireEvent.click(row.getByRole("button", { name: locale.common.resourceTable.collapseRow }));
  }
});

test("another attempt's observation supplies no path, phase or timestamp for a peer copy", async () => {
  const data = snapshot();
  data.active[0].transfer_id = "different-attempt";
  api.peerTransfers = async () => data;
  show({ showEmptyFields: true });
  assert.equal((await screen.findByText(copy.unknown)).getAttribute("role"), "status");
  assert.deepEqual(observationFields(), {
    [copy.transport]: "—",
    [copy.phase]: "—",
    [copy.observedAt]: "—",
  });
  assert.equal(screen.queryByText(copy.relay), null);
});

test("a persisted busy image shows waiting only in the phase definition", async () => {
  api.peerTransfers = async () => ({ ...snapshot(), active: [] });
  show({ transferErrorCode: "PEER_RELAY_BUSY", showEmptyFields: true });
  const waiting = await screen.findByText(copy.phaseWaiting);
  assert.equal(waiting.getAttribute("role"), "status");
  assert.deepEqual(observationFields(), {
    [copy.transport]: "—",
    [copy.phase]: copy.phaseWaiting,
    [copy.observedAt]: "—",
  });
  assert.equal(screen.queryByText(copy.unknown), null);
  assert.equal(screen.queryByText(copy.relay), null);
});

test("direct transport does not show server traffic as model progress", async () => {
  const data = snapshot(); data.active[0] = { ...data.active[0], transport: "direct", phase: "confirming", source_to_target_bytes: 0, target_to_source_bytes: 0 };
  api.peerTransfers = async () => data;
  show(); await screen.findByText(copy.direct); assert.ok(screen.getByText(copy.phases.confirming));
  for (const value of [copy.forwarded, "0 B/s"]) assert.equal(screen.queryByText(value), null);
});

test("capacity wait does not claim an established relay", async () => {
  const data = snapshot(); data.active[0] = { ...data.active[0], transport: undefined, phase: "waiting_capacity", reason: "capacity" };
  api.peerTransfers = async () => data;
  show(); await screen.findByText(copy.phases.waiting_capacity);
  assert.ok(screen.getByText(copy.unknownTransport)); assert.ok(screen.getByText(copy.reasons.capacity));
  assert.equal(screen.queryByText(copy.relay), null);
});

test("keyboard refresh reports unavailable evidence without retaining a stale path", async () => {
  let calls = 0;
  api.peerTransfers = async () => { if (++calls === 1) return snapshot(); throw new Error("offline"); };
  show(); await screen.findByText(copy.relay);
  screen.getByRole("button", { name: copy.refresh }).focus();
  await userEvent.setup({ document }).keyboard("{Enter}");
  await screen.findByText(copy.unavailable);
  assert.equal(screen.queryByText(copy.relay), null); assert.equal(calls, 2);
});

test("persisted busy wait stays visible between attempts without inventing a transport", async () => {
 api.peerTransfers = async () => ({ ...snapshot(), active: [] });
 render(<I18nextProvider i18n={i18n}><PeerTransferDetails transferId="a/b" transferErrorCode="PEER_RELAY_BUSY" /></I18nextProvider>);
 await screen.findByText(copy.phaseWaiting);
 assert.equal(screen.queryByText(copy.unknown), null);
 assert.equal(screen.queryByText(copy.relay), null);
 assert.equal(screen.queryByText(copy.forwarded), null);
});

test("leader-change origin is displayed on peer transfer observations in en and zh and omitted on single servers", async () => {
  const since = new Date(Date.now() - 3 * 60_000).toISOString();

  api.peerTransfers = async () => snapshot();
  show();
  await screen.findByText(copy.relay);
  assert.equal(document.querySelector('[data-part="memory-since"]'), null);
  cleanup();

  api.peerTransfers = async () => ({ ...snapshot(), active: [], since, since_reason: "leader_change" });
  show();
  await screen.findByText(copy.unknown);
  assert.equal(
    document.querySelector('[data-part="memory-since"]')?.textContent,
    `Since ${formatClock(since)} (leader change)`,
  );
  cleanup();

  render(<I18nextProvider i18n={zhBundle.i18n}><PeerTransferDetails transferId="a/b" /></I18nextProvider>);
  await screen.findByText(`自 ${formatClock(since)}（换主）起`);
});
