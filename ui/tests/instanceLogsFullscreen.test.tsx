// The instance log fills the screen in place: its stream stays connected and
// what the toolbar opens is inside the element on screen.
import { afterEach } from "node:test";
import { assert, test, screen, waitFor, within, fireEvent, listPage, locale, stub, deployment, openDetail, drawer, dom, selectInstance } from "./helpers/deploymentLifecycle.tsx";

let onScreen: Element | null = null;
const changed = () => document.dispatchEvent(new dom.window.Event("fullscreenchange"));
function supportFullscreen(enabled: boolean, refuse = false) {
  Object.defineProperty(document, "fullscreenEnabled", { configurable: true, value: enabled });
  Object.defineProperty(document, "fullscreenElement", { configurable: true, get: () => onScreen });
  Object.defineProperty(document, "exitFullscreen", { configurable: true, value: async () => { onScreen = null; changed(); } });
  Object.defineProperty(dom.window.HTMLElement.prototype, "requestFullscreen", { configurable: true, value: async function (this: Element) {
    if (refuse) throw new TypeError("not allowed");
    onScreen = this; changed();
  } });
}
afterEach(() => { onScreen = null; });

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
  supportFullscreen(true);
  const logs = await openLogs();
  const stream = logs.querySelector("pre");
  fireEvent.click(screen.getByRole("button", { name: locale.instance.fullscreen }));
  const exit = await screen.findByRole("button", { name: locale.instance.exitFullscreen });
  assert.ok(onScreen === logs, "the log section is what fills the screen");
  assert.ok(logs.querySelector("pre") === stream, "the stream keeps its element");

  fireEvent.click(within(logs).getByRole("combobox", { name: locale.timeRange.ariaLabel }));
  const option = await screen.findByRole("option", { name: locale.timeRange.custom });
  assert.ok(logs.contains(option), "the range options open inside the element on screen");

  fireEvent.click(exit);
  await screen.findByRole("button", { name: locale.instance.fullscreen });
  assert.ok(document.querySelector(".deployment-logs pre") === stream, "leaving keeps it too");
});

test("Escape leaves full screen and keeps the drawer open", async () => {
  supportFullscreen(true);
  await openLogs();
  fireEvent.click(screen.getByRole("button", { name: locale.instance.fullscreen }));
  await screen.findByRole("button", { name: locale.instance.exitFullscreen });
  fireEvent.keyDown(drawer(), { key: "Escape" });
  await screen.findByRole("button", { name: locale.instance.fullscreen });
  assert.ok(onScreen === null, "nothing fills the screen");
  assert.ok(drawer(), "the drawer is still open");
  // Out of full screen the key closes the drawer, as before.
  fireEvent.keyDown(drawer(), { key: "Escape" });
  await waitFor(() => assert.ok(screen.queryByRole("dialog") === null, "the drawer closes"));
});

test("a change of height keeps the end of the log in view, or the place being read", async () => {
  supportFullscreen(true);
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

test("a refused request leaves the page as it is", async () => {
  supportFullscreen(true, true);
  await openLogs();
  fireEvent.click(screen.getByRole("button", { name: locale.instance.fullscreen }));
  await new Promise((resolve) => setTimeout(resolve, 20));
  assert.ok(screen.getByRole("button", { name: locale.instance.fullscreen }));
});

test("a browser without full screen shows no button", async () => {
  supportFullscreen(false);
  await openLogs();
  assert.ok(screen.queryByRole("button", { name: locale.instance.fullscreen }) === null, "no full screen button");
});
