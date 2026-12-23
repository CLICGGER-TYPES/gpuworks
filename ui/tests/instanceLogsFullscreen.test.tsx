// The instance log fills the browser page in place: its stream stays connected
// and what the toolbar opens is inside the element that fills it.
import { afterEach } from "node:test";
import { assert, test, screen, waitFor, within, fireEvent, listPage, locale, stub, deployment, openDetail, drawer, dom, selectInstance } from "./helpers/deploymentLifecycle.tsx";

// A popover is shown until it is hidden or its attribute is taken away.
let shown: HTMLElement | null = null;
const filling = () => (shown?.isConnected && shown.hasAttribute("popover") ? shown : null);
function supportPopovers(supported: boolean) {
  const prototype = dom.window.HTMLElement.prototype as Partial<HTMLElement>;
  if (!supported) { delete prototype.showPopover; return; }
  Object.defineProperty(prototype, "showPopover", { configurable: true, value: function (this: HTMLElement) {
    assert.equal(this.getAttribute("popover"), "manual", "only a manual popover ignores clicks beside it");
    shown = this;
    this.style.display = "block"; // jsdom's stylesheet hides a popover, shown or not
  } });
}
afterEach(() => { shown = null; });

const resized = new Map<Element, () => void>();
Object.defineProperty(globalThis, "ResizeObserver", { configurable: true, value: class {
  constructor(private readonly notify: () => void) {}
  observe(element: Element) { resized.set(element, this.notify); }
  unobserve() {}
  disconnect() {}
} });

async function openLogs() {
  stub("deploymentsPage", async () => listPage([deployment()]));
  stub("deployment", async () => deployment());
  await openDetail("?deployment=1&instance=inst-a");
  selectInstance("inst-a");
  return document.querySelector(".deployment-logs") as HTMLElement;
}

test("the log enters and leaves full screen without being replaced", async () => {
  supportPopovers(true);
  const logs = await openLogs();
  const stream = logs.querySelector("pre");
  fireEvent.click(screen.getByRole("button", { name: locale.instance.fullscreen }));
  const exit = await screen.findByRole("button", { name: locale.instance.exitFullscreen });
  assert.ok(filling() === logs, "the log section is what fills the page");
  assert.ok(logs.querySelector("pre") === stream, "the stream keeps its element");

  fireEvent.click(within(logs).getByRole("combobox", { name: locale.timeRange.ariaLabel }));
  const option = await screen.findByRole("option", { name: locale.timeRange.custom });
  assert.ok(logs.contains(option), "the range options open inside the element that fills the page");

  fireEvent.click(exit);
  await screen.findByRole("button", { name: locale.instance.fullscreen });
  assert.ok(filling() === null, "nothing fills the page");
  assert.ok(document.querySelector(".deployment-logs pre") === stream, "leaving keeps it too");
});

test("Escape closes an open menu, then full screen, then the drawer", async () => {
  supportPopovers(true);
  const logs = await openLogs();
  fireEvent.click(screen.getByRole("button", { name: locale.instance.fullscreen }));
  await screen.findByRole("button", { name: locale.instance.exitFullscreen });
  fireEvent.click(within(logs).getByRole("combobox", { name: locale.timeRange.ariaLabel }));
  fireEvent.keyDown(await screen.findByRole("option", { name: locale.timeRange.custom }), { key: "Escape" });
  await waitFor(() => assert.ok(screen.queryByRole("listbox") === null, "the menu closes"));
  assert.ok(filling() === logs, "the log still fills the page");

  fireEvent.keyDown(drawer(), { key: "Escape" });
  await screen.findByRole("button", { name: locale.instance.fullscreen });
  assert.ok(filling() === null, "nothing fills the page");
  assert.ok(drawer(), "the drawer is still open");
  // Out of full screen the key closes the drawer, as before.
  fireEvent.keyDown(drawer(), { key: "Escape" });
  await waitFor(() => assert.ok(screen.queryByRole("dialog") === null, "the drawer closes"));
});

test("Escape closes the export's menu and its custom time before full screen", async () => {
  supportPopovers(true);
  stub("me", async () => ({ username: "admin", role: "admin" }));
  const logs = await openLogs();
  fireEvent.click(screen.getByRole("button", { name: locale.instance.fullscreen }));
  const button = () => within(logs).getByRole("button", { name: locale.logExport.action }) as HTMLButtonElement;
  await waitFor(() => assert.equal(button().disabled, false));
  fireEvent.click(button());
  fireEvent.keyDown(await within(logs).findByRole("menuitem", { name: locale.logExport.custom }), { key: "Escape" });
  await waitFor(() => assert.ok(within(logs).queryByRole("menuitem") === null, "the menu closes"));
  assert.ok(filling() === logs, "the log still fills the page");

  fireEvent.click(button());
  fireEvent.click(await within(logs).findByRole("menuitem", { name: locale.logExport.custom }));
  fireEvent.keyDown(await within(logs).findByRole("dialog"), { key: "Escape" });
  await waitFor(() => assert.ok(within(logs).queryByRole("dialog") === null, "the panel closes"));
  assert.ok(filling() === logs, "the log still fills the page");
});

test("a change of height keeps the end of the log in view, or the place being read", async () => {
  const pre = (await openLogs()).querySelector("pre")!;
  let height = 744;
  Object.defineProperty(pre, "clientHeight", { configurable: true, get: () => height });
  Object.defineProperty(pre, "scrollHeight", { configurable: true, value: 2735 });
  const resize = (to: number) => { height = to; resized.get(pre)!(); };
  const scroll = (to: number) => { pre.scrollTop = to; fireEvent.scroll(pre); };
  resize(744);
  scroll(2735 - 744);
  resize(320);
  assert.ok(pre.scrollTop >= 2735 - 320, "the last line is still in view");
  scroll(600);
  resize(744);
  resize(320);
  assert.equal(pre.scrollTop, 600);
});

test("a browser without popovers shows no button", async () => {
  supportPopovers(false);
  await openLogs();
  assert.ok(screen.queryByRole("button", { name: locale.instance.fullscreen }) === null, "no full screen button");
});
