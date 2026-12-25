import assert from "node:assert/strict";
import { afterEach, test } from "node:test";
import React from "react";
import { I18nextProvider } from "react-i18next";
import { createI18n } from "./helpers/dom.ts";

const { cleanup, fireEvent, render, screen, waitFor } = await import("@testing-library/react");
const {
  PLAYGROUND_STREAM_IDLE_MS,
  STREAM_INTERRUPTED_ERROR,
  streamChat,
  streamCompletion,
} = await import("../src/pages/playground/api.ts");
const { AI_STREAM_IDLE_MS, AI_STREAM_INTERRUPTED_ERROR, aiApi } = await import("../src/api/client/ai.ts");
const { default: AIAssistant } = await import("../src/components/AIAssistant.tsx");
const { default: AssistantPanel } = await import("../src/assistant/AssistantPanel.tsx");
const { AssistantProvider } = await import("../src/assistant/AssistantContext.tsx");

const originalFetch = globalThis.fetch;
afterEach(() => {
  cleanup();
  globalThis.fetch = originalFetch;
});

function controllableSSE() {
  let ctrl!: ReadableStreamDefaultController<Uint8Array>;
  let cancelled = false;
  const enc = new TextEncoder();
  const body = new ReadableStream<Uint8Array>({
    start(c) { ctrl = c; },
    cancel() { cancelled = true; },
  });
  return {
    body,
    push: (text: string) => ctrl.enqueue(enc.encode(text)),
    close: () => ctrl.close(),
    isCancelled: () => cancelled,
  };
}

const emptyParams = { values: {}, enabled: {}, extraJSON: "" };

test("playground streamChat stays alive on : ping heartbeats and ignores them", async () => {
  assert.equal(PLAYGROUND_STREAM_IDLE_MS, 5_000);
  const sse = controllableSSE();
  globalThis.fetch = (async () => new Response(sse.body, {
    status: 200,
    headers: { "Content-Type": "text/event-stream" },
  })) as typeof fetch;

  const chunks: string[] = [];
  const ac = new AbortController();
  const pending = streamChat("demo", [{ role: "user", content: "hi" }], emptyParams, [], {
    onContent: (delta) => chunks.push(delta),
    onReasoning: () => {},
    onUsage: () => {},
    onDelta: () => {},
  }, ac.signal, { idleMs: 80 });

  sse.push('data: {"choices":[{"delta":{"content":"hel"}}]}\n\n');
  for (let i = 0; i < 4; i++) {
    await new Promise((r) => setTimeout(r, 40));
    sse.push(": ping\n\n");
  }
  sse.push('data: {"choices":[{"delta":{"content":"lo"}}]}\n\n');
  sse.push("data: [DONE]\n\n");
  sse.close();

  await pending;
  assert.deepEqual(chunks, ["hel", "lo"]);
});

test("playground streamChat aborts with STREAM_INTERRUPTED_ERROR when silent past watchdog", async () => {
  const sse = controllableSSE();
  let fetchSignalAborted = false;
  globalThis.fetch = (async (_input: RequestInfo | URL, init?: RequestInit) => {
    init?.signal?.addEventListener("abort", () => { fetchSignalAborted = true; });
    return new Response(sse.body, {
      status: 200,
      headers: { "Content-Type": "text/event-stream" },
    });
  }) as typeof fetch;

  const chunks: string[] = [];
  const caller = new AbortController();
  const pending = streamChat("demo", [{ role: "user", content: "hi" }], emptyParams, [], {
    onContent: (delta) => chunks.push(delta),
    onReasoning: () => {},
    onUsage: () => {},
    onDelta: () => {},
  }, caller.signal, { idleMs: 60 });

  sse.push('data: {"choices":[{"delta":{"content":"partial"}}]}\n\n');
  await assert.rejects(pending, (err: Error) => err.message === STREAM_INTERRUPTED_ERROR);
  assert.deepEqual(chunks, ["partial"]);
  assert.equal(caller.signal.aborted, false, "silence timeout must not mark caller signal aborted");
  assert.equal(fetchSignalAborted, true, "internal abort controller cancels the hung fetch");
  assert.equal(sse.isCancelled(), true, "stream reader is cancelled cleanly");
});

test("playground streamCompletion stays alive on : ping and aborts when silent", async () => {
  const okSSE = controllableSSE();
  globalThis.fetch = (async () => new Response(okSSE.body, {
    status: 200,
    headers: { "Content-Type": "text/event-stream" },
  })) as typeof fetch;
  const op = { type: "openai.completions", endpoint: "/v1/completions", mode: "stream" } as Parameters<typeof streamCompletion>[0];

  const pieces: string[] = [];
  const okPromise = streamCompletion(op, { model: "demo", prompt: "a" }, (t) => pieces.push(t), new AbortController().signal, { idleMs: 80 });
  okSSE.push('data: {"choices":[{"text":"one"}]}\n\n');
  await new Promise((r) => setTimeout(r, 40));
  okSSE.push(": ping\n\n");
  await new Promise((r) => setTimeout(r, 40));
  okSSE.push('data: {"choices":[{"text":"two"}]}\n\n');
  okSSE.push("data: [DONE]\n\n");
  okSSE.close();
  await okPromise;
  assert.deepEqual(pieces, ["one", "two"]);

  const deadSSE = controllableSSE();
  globalThis.fetch = (async () => new Response(deadSSE.body, {
    status: 200,
    headers: { "Content-Type": "text/event-stream" },
  })) as typeof fetch;
  const silentPromise = streamCompletion(op, { model: "demo", prompt: "a" }, () => {}, new AbortController().signal, { idleMs: 60 });
  deadSSE.push('data: {"choices":[{"text":"partial"}]}\n\n');
  await assert.rejects(silentPromise, (err: Error) => err.message === STREAM_INTERRUPTED_ERROR);
});

test("aiAskStream stays alive on : ping heartbeats and aborts cleanly when silent", async () => {
  assert.equal(AI_STREAM_IDLE_MS, 5_000);
  const okSSE = controllableSSE();
  globalThis.fetch = (async () => new Response(okSSE.body, {
    status: 200,
    headers: { "Content-Type": "text/event-stream" },
  })) as typeof fetch;

  const events: string[] = [];
  const okPromise = aiApi.aiAskStream(
    { task: "ask", question: "hi", locale: "en" },
    (ev) => events.push(ev.type),
    undefined,
    { idleMs: 80 },
  );
  okSSE.push('event: text\ndata: {"delta":"part"}\n\n');
  for (let i = 0; i < 3; i++) {
    await new Promise((r) => setTimeout(r, 40));
    okSSE.push(": ping\n\n");
  }
  okSSE.push('event: done\ndata: {"calls":0,"usage":{"prompt_tokens":1,"completion_tokens":1},"first_text_ms":1,"total_ms":2}\n\n');
  okSSE.close();
  await okPromise;
  assert.deepEqual(events, ["text", "done"]);

  // Silence after response headers aborts with AI_STREAM_INTERRUPTED_ERROR.
  const hungSSE = controllableSSE();
  let aborted = false;
  globalThis.fetch = (async (_input: RequestInfo | URL, init?: RequestInit) => {
    init?.signal?.addEventListener("abort", () => { aborted = true; });
    return new Response(hungSSE.body, {
      status: 200,
      headers: { "Content-Type": "text/event-stream" },
    });
  }) as typeof fetch;
  const hungPromise = aiApi.aiAskStream(
    { task: "ask", question: "hi", locale: "en" },
    () => {},
    undefined,
    { idleMs: 60 },
  );
  await assert.rejects(hungPromise, (err: Error) => err.message === AI_STREAM_INTERRUPTED_ERROR);
  assert.equal(aborted, true);

  // Silence before response headers (hung fetch on dead VIP holder) also aborts cleanly.
  globalThis.fetch = ((_input: RequestInfo | URL, init?: RequestInit) => new Promise((_resolve, reject) => {
    init?.signal?.addEventListener("abort", () => reject(new DOMException("aborted", "AbortError")));
  })) as typeof fetch;
  await assert.rejects(
    aiApi.aiAskStream({ task: "ask", question: "hi", locale: "en" }, () => {}, undefined, { idleMs: 60 }),
    (err: Error) => err.message === AI_STREAM_INTERRUPTED_ERROR,
  );
});

test("AI assistant shows localized streamCut error with retry when aiAskStream rejects with silence interruption", async () => {
  const en = await createI18n(["ai", "common"], "en");
  const copy = en.locale.ai as Record<string, string>;
  let attempts = 0;
  globalThis.fetch = (async (input: RequestInfo | URL) => {
    const url = String(input);
    if (url === "/api/v1/ai/available") {
      return Response.json({ available: true, image_input: false, permission_modes: ["read_only"], default_permission_mode: "read_only" });
    }
    if (url.endsWith("/findings")) return Response.json({ items: [] });
    if (url === "/api/v1/ai/ask") {
      attempts++;
      if (attempts === 1) {
        throw new Error(AI_STREAM_INTERRUPTED_ERROR);
      }
      return new Response(
        'event: text\ndata: {"delta":"recovered answer"}\n\nevent: done\ndata: {"calls":1,"usage":{"prompt_tokens":1,"completion_tokens":1},"first_text_ms":1,"total_ms":2}\n\n',
        { status: 200, headers: { "Content-Type": "text/event-stream" } },
      );
    }
    return Response.json({}, { status: 404 });
  }) as typeof fetch;

  render(
    <I18nextProvider i18n={en.i18n}>
      <AssistantProvider>
        <AIAssistant task="instance.diagnose" subject={{ kind: "instance", uuid: "inst-1", label: "inst-1" }} buttonText="AI diagnose" />
        <AssistantPanel />
      </AssistantProvider>
    </I18nextProvider>,
  );

  fireEvent.click(screen.getByRole("button", { name: "AI diagnose" }));
  await waitFor(() => assert.ok(screen.getByText(copy.streamCut)));
  fireEvent.click(screen.getByRole("button", { name: copy.retry }));
  await waitFor(() => assert.ok(screen.getByText("recovered answer")));
  assert.equal(attempts, 2);
});
