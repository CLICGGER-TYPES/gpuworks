// Export logs on a deployment's instances: a menu chooses the time, the server
// collects it, and the archive is downloaded when it is ready.
import { afterEach, beforeEach } from "node:test";
import { assert, test, screen, waitFor, within, fireEvent, userEvent, listPage, locale, stub, instance, deployment, openDetail, selectInstance, dom, APIError } from "./helpers/deploymentLifecycle.tsx";
import type { TimeRangeValue } from "../src/components/TimeRangePicker.tsx";
import type { DiagnosticsBundleItem } from "../src/diagnosticsApi.ts";

const { logGap } = await import("../src/pages/useDeploymentLogExport.ts");

const text = locale.logExport;
const soon = { timeout: 8000 };
const failed = () => deployment({ runtime_state: "failed", replicas: 1, instances: [
  instance("inst-a", { state: "failed", replica: { index: 0 } }), instance("inst-old", { state: "failed", previous_attempt: true, replica: { index: 0 } }),
] });
const bundle = (state: string, extra: Record<string, unknown> = {}) => ({ id: "b 1", state, items: [], size_bytes: 1, ...extra });

const HOUR = 3_600_000;
const sinceInstance = "Since instance startup (7 days at most)";

let started: Record<string, unknown>[] = [];
let downloads: string[] = [];
const clickAnchor = dom.window.HTMLAnchorElement.prototype.click;
beforeEach(() => {
  started = [];
  downloads = [];
  dom.window.HTMLAnchorElement.prototype.click = function (this: HTMLAnchorElement) { downloads.push(this.getAttribute("href") ?? ""); };
  stub("me", async () => ({ username: "admin", role: "admin" }));
  stub("startDiagnosticsBundle", async (body: Record<string, unknown>) => { started.push(body); return bundle("running"); });
});
afterEach(() => { dom.window.HTMLAnchorElement.prototype.click = clickAnchor; });

async function openWith(dep: unknown) {
  stub("deploymentsPage", async () => listPage([dep]));
  stub("deployment", async () => dep);
  await openDetail("?deployment=1&instance=inst-a");
}

async function openMenu() {
  await waitFor(() => assert.equal((screen.getByRole("button", { name: text.action }) as HTMLButtonElement).disabled, false));
  fireEvent.click(screen.getByRole("button", { name: text.action }));
  return screen.findAllByRole("menuitem");
}

async function exportLogs(option = sinceInstance) {
  await openMenu();
  fireEvent.click(await screen.findByRole("menuitem", { name: option }));
}

test("since the instance startup, the server chooses the time; the archive is downloaded once it is ready", async () => {
  const answers: unknown[] = [
    new TypeError("network"), bundle("running"),
    bundle("ready", { items: [{ id: "node", path: "nodes/n1", status: "skip", bytes: 0 }, { id: "server_log", path: "server/x", status: "warn", bytes: 1 }] }),
  ];
  stub("diagnosticsBundle", async (id: string) => {
    assert.equal(id, "b 1");
    const answer = answers.shift();
    if (answer instanceof Error) throw answer;
    return answer;
  });
  await openWith(failed());
  await exportLogs();
  await screen.findByText(text.wait);
  assert.deepEqual(started, [{ deployment_ids: [1], startup: true }]);
  // Another attempt's log can be read meanwhile: the wait is the deployment's.
  selectInstance("inst-old");
  assert.ok(screen.getByText(text.wait));
  const again = await screen.findByRole("link", { name: text.again }, soon);
  assert.deepEqual(downloads, ["/api/v1/diagnostics/bundles/b%201/download"]);
  assert.equal(again.getAttribute("href"), downloads[0]);
  assert.match(again.closest("[role=status]")!.textContent!, /1 not collected, see manifest\.json/);
});

test("a collection that fails, or is refused, says why and can be tried again", async () => {
  stub("diagnosticsBundle", async () => bundle("failed", { code: "DIAGNOSTICS_COLLECTION_INTERRUPTED", error: "interrupted" }));
  await openWith(failed());
  await exportLogs();
  const alert = (await screen.findByText(text.failed, undefined, soon)).closest("[role=alert]") as HTMLElement;
  assert.ok(within(alert).getByText(/stopped before the collection finished|collection/i));
  assert.deepEqual(downloads, []);

  stub("startDiagnosticsBundle", async () => { throw new APIError("DIAGNOSTICS_BUNDLE_RUNNING", { bundle: "b0" }, "a diagnostics collection is already running", 409); });
  await exportLogs();
  await waitFor(() => assert.match(document.querySelector("[role=alert]")?.textContent ?? "", /already/i));
});

test("a chosen time is exported from its start to its end, and no choice is longer than a collection holds", async () => {
  stub("diagnosticsBundle", async () => bundle("ready"));
  await openWith(failed());
  const options = (await openMenu()).map((item) => item.textContent);
  assert.deepEqual(options, [sinceInstance, "Last 15 minutes", "Last 1 hour", "Last 6 hours", "Last 1 day", "Last 1 week", text.custom]);
  assert.equal(screen.getByRole("menu").textContent, options.join(""), "the menu holds nothing but times to choose");
  const before = Date.now();
  fireEvent.click(screen.getByRole("menuitem", { name: "Last 15 minutes" }));
  await waitFor(() => assert.equal(started.length, 1));
  const { from, to, ...rest } = started[0] as { from: string; to: string };
  assert.deepEqual(rest, { deployment_ids: [1], startup: true });
  assert.equal(Date.parse(to) - Date.parse(from), HOUR / 4);
  assert.ok(Date.parse(to) >= before && Date.parse(to) <= Date.now());
});

const day = (offset: number) => new Date(Date.now() + offset * 24 * HOUR).toLocaleDateString("sv");
const asked = () => [started[0].from, started[0].to].map((at) => new Date(at as string).toLocaleString("sv"));

async function openCustom() {
  stub("diagnosticsBundle", async () => bundle("ready"));
  await openWith(failed());
  await exportLogs(text.custom);
  const panel = await screen.findByRole("dialog", { name: "Custom time (7 days at most)" });
  const go = within(panel).getByRole("button", { name: text.start }) as HTMLButtonElement;
  assert.equal(go.disabled, true);
  const inputs = ["Start date", "End date"].map((name) => within(panel).getByPlaceholderText(name) as HTMLInputElement);
  const user = userEvent.setup({ document });
  await user.click(inputs[0]);
  return { panel, go, inputs, user };
}

test("any other time is chosen in a panel, which exports it", async () => {
  const { panel, go, inputs, user } = await openCustom();
  await user.type(inputs[0], `${day(0)} 03:00:00{Enter}`);
  // The calendar belongs to the panel: outside it, choosing a day would close
  // the panel. A day alone counts whole, and the ones to come have no logs.
  const choose = (offset: number) => {
    fireEvent.click(within(panel).getByTitle(day(offset)));
    fireEvent.click(within(panel).getByRole("button", { name: "OK" }));
  };
  choose(1);
  assert.equal(go.disabled, true);
  choose(0);
  await waitFor(() => assert.equal(go.disabled, false));
  assert.deepEqual(started, []);
  fireEvent.click(go);
  await waitFor(() => assert.equal(started.length, 1));
  assert.deepEqual(asked(), [`${day(0)} 03:00:00`, `${day(0)} 23:59:59`]);
  await waitFor(() => assert.ok(screen.queryByRole("dialog", { name: "Custom time (7 days at most)" }) === null, "the panel closes"));
});

test("typed times count once Enter confirms them, unless they are longer than a collection holds", async () => {
  const { go, inputs, user } = await openCustom();
  await user.type(inputs[0], `${day(-9)} 03:00:00{Enter}`);
  await user.type(inputs[1], `${day(-1)} 04:30:00{Enter}`);
  assert.equal(go.disabled, true);
  await user.clear(inputs[1]);
  await user.type(inputs[1], `${day(-4)} 04:30:00{Enter}`);
  await waitFor(() => assert.equal(go.disabled, false));
  fireEvent.click(go);
  await waitFor(() => assert.equal(started.length, 1));
  assert.deepEqual(asked(), [`${day(-9)} 03:00:00`, `${day(-4)} 04:30:00`]);
});

test("the page says why an archive has no instance log", async () => {
  stub("dataRetention", async () => ({ value: { logs_hours: 72 } }));
  stub("diagnosticsBundle", async () => bundle("ready", { ...collected(0.25), items: [log(0)] }));
  await openWith({ ...failed(), created_at: hoursAgo(4) });
  await exportLogs("Last 15 minutes");
  const status = (await screen.findByRole("link", { name: text.again }, soon)).closest("[role=status]")!;
  assert.match(status.textContent!, new RegExp(`${text.ready} No instance logs in this time; try Since instance startup`));
});

// A collection reaching back `hours` of a deployment created `age` hours ago.
const hoursAgo = (hours: number) => new Date(Date.now() - hours * HOUR).toISOString();
const collected = (hours: number) => ({ created_at: hoursAgo(0), from: hoursAgo(hours) });
const log = (bytes: number, status = "pass"): DiagnosticsBundleItem => ({ id: "instance_log", path: "instances/a.log", status, bytes });
const quick = { kind: "quick", key: "15m" } as const;

test("a chosen time has no instance log only when every one was read and is empty", async () => {
  stub("dataRetention", async () => ({ value: { logs_hours: 72 } }));
  const gap = (items: DiagnosticsBundleItem[], range: TimeRangeValue = quick) => logGap({ ...collected(0.25), items }, range, hoursAgo(4));
  assert.deepEqual(await gap([log(0), log(0)]), { kind: "empty" });
  assert.equal(await gap([log(0), log(9)]), undefined);
  assert.equal(await gap([log(0), log(0, "fail")]), undefined);
  assert.equal(await gap([]), undefined, "a deployment without instances has no log to miss");
  assert.equal(await gap([log(0)], null), undefined, "since the startup there is no longer time to choose");
});

test("logs are gone when the time begins before the ones the server keeps, for a deployment that was there", async () => {
  stub("dataRetention", async () => ({ value: { logs_hours: 72 } }));
  const gap = (from: number, age: number, items = [log(9)]) => logGap({ ...collected(from), items }, null, hoursAgo(age));
  assert.deepEqual(await gap(100, 100), { kind: "expired", keptHours: 72 });
  assert.deepEqual(await logGap({ ...collected(100), items: [log(0)] }, quick, hoursAgo(200)), { kind: "expired", keptHours: 72 });
  assert.equal(await gap(168, 4), undefined, "a new deployment had no earlier logs");
  assert.equal(await gap(60, 100), undefined);
  assert.equal(await gap(100, 100, []), undefined);
  stub("dataRetention", async () => { throw new TypeError("network"); });
  assert.equal(await gap(100, 100), undefined, "an unknown retention is not guessed");
});

test("a deployment that has no instance yet is exported since its creation", async () => {
  stub("diagnosticsBundle", async () => bundle("ready"));
  await openWith(deployment({ runtime_state: "pending", instances: [] }));
  await exportLogs("Since deployment creation (7 days at most)");
  await screen.findByRole("link", { name: text.again }, soon);
  assert.equal(downloads.length, 1);
});

test("a member sees the export but cannot start it", async () => {
  stub("me", async () => ({ username: "dora", role: "member" }));
  await openWith(failed());
  const button = await screen.findByRole("button", { name: text.action }) as HTMLButtonElement;
  assert.equal(button.disabled, true);
  fireEvent.click(button);
  assert.ok(screen.queryByRole("menuitem") === null, "no menu opens");
  assert.deepEqual(started, []);
});
