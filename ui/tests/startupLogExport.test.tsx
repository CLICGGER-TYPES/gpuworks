// Export logs on a deployment's instances: one click collects what its
// startup left behind and downloads the archive when it is ready.
import { afterEach, beforeEach } from "node:test";
import { assert, test, screen, waitFor, within, fireEvent, listPage, locale, stub, instance, deployment, openDetail, selectInstance, dom, APIError } from "./helpers/deploymentLifecycle.tsx";

const text = locale.logExport;
const soon = { timeout: 8000 };
const failed = () => deployment({ runtime_state: "failed", replicas: 1, instances: [
  instance("inst-a", { state: "failed", replica: { index: 0 } }), instance("inst-old", { state: "failed", previous_attempt: true, replica: { index: 0 } }),
] });
const bundle = (state: string, extra: Record<string, unknown> = {}) => ({ id: "b 1", state, items: [], size_bytes: 1, ...extra });

let started: unknown[] = [];
let downloads: string[] = [];
const clickAnchor = dom.window.HTMLAnchorElement.prototype.click;
beforeEach(() => {
  started = [];
  downloads = [];
  dom.window.HTMLAnchorElement.prototype.click = function (this: HTMLAnchorElement) { downloads.push(this.getAttribute("href") ?? ""); };
  stub("me", async () => ({ username: "admin", role: "admin" }));
  stub("startDiagnosticsBundle", async (body: unknown) => { started.push(body); return bundle("running"); });
});
afterEach(() => { dom.window.HTMLAnchorElement.prototype.click = clickAnchor; });

async function openWith(dep: unknown) {
  stub("deploymentsPage", async () => listPage([dep]));
  stub("deployment", async () => dep);
  await openDetail("?deployment=1&instance=inst-a");
}

async function clickExport() {
  const button = await screen.findByRole("button", { name: text.action }) as HTMLButtonElement;
  await waitFor(() => assert.equal(button.disabled, false));
  fireEvent.click(button);
}

test("the export asks the server to cover the startup, waits, and downloads the archive", async () => {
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
  await clickExport();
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
  await clickExport();
  const alert = (await screen.findByText(text.failed, undefined, soon)).closest("[role=alert]") as HTMLElement;
  assert.ok(within(alert).getByText(/stopped before the collection finished|collection/i));
  assert.deepEqual(downloads, []);

  stub("startDiagnosticsBundle", async () => { throw new APIError("DIAGNOSTICS_BUNDLE_RUNNING", { bundle: "b0" }, "a diagnostics collection is already running", 409); });
  await clickExport();
  await waitFor(() => assert.match(document.querySelector("[role=alert]")?.textContent ?? "", /already/i));
});

test("a deployment that has no instance yet can be exported too", async () => {
  stub("diagnosticsBundle", async () => bundle("ready"));
  await openWith(deployment({ runtime_state: "pending", instances: [] }));
  await clickExport();
  await screen.findByRole("link", { name: text.again }, soon);
  assert.equal(downloads.length, 1);
});

test("a member sees the export but cannot start it", async () => {
  stub("me", async () => ({ username: "dora", role: "member" }));
  await openWith(failed());
  const button = await screen.findByRole("button", { name: text.action }) as HTMLButtonElement;
  assert.equal(button.disabled, true);
  fireEvent.click(button);
  assert.deepEqual(started, []);
});
