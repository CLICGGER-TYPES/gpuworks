import { readSSE } from "../../sse";
import { getJSON, localizedResponseError, sendJSON, type List } from "../http";
import type { AIAnswer, AIAskRequest, AIAvailability, AIConfig, AIConfigDeleteResult, AIConfigInput, AIConfigPatch, AIConfigTest, AIConfigTestResult, AIFinding, AIModelFit, AIPresetDictionary, AIStreamEvent } from "../ai";

// The server sends ": ping\n\n" every 2 s while /api/v1/ai/ask is idle; 5 s
// without any bytes means the connection is silently dead (e.g. VIP failover).
export const AI_STREAM_IDLE_MS = 5_000;
export const AI_STREAM_INTERRUPTED_ERROR = "__ai_stream_interrupted__";

export const aiApi = {
  aiAvailable: () => getJSON<AIAvailability>("/api/v1/ai/available"),
  aiConfigs: () =>
    getJSON<List<AIConfig>>("/api/v1/ai/configs"),
  aiPresets: () =>
    getJSON<AIPresetDictionary>("/api/v1/ai/presets"),
  createAIConfig: (body: AIConfigInput) =>
    sendJSON<AIConfig>("POST", "/api/v1/ai/configs", body),
  updateAIConfig: (id: number, body: AIConfigPatch) =>
    sendJSON<AIConfig>("PATCH", `/api/v1/ai/configs/${id}`, body),
  testAIConfig: (body: AIConfigTest) =>
    sendJSON<AIConfigTestResult>("POST", "/api/v1/ai/configs/test", body),
  deleteAIConfig: (id: number) =>
    sendJSON<AIConfigDeleteResult>("DELETE", `/api/v1/ai/configs/${id}`),
  aiAsk: (body: AIAskRequest, signal?: AbortSignal) =>
    sendJSON<AIAnswer>("POST", "/api/v1/ai/ask", body, signal),
  /**
   * aiAskStream asks with the answer streamed: onEvent sees each tool call,
   * text and reasoning delta, each change held for confirmation (action), then one done or error event. A failure before
   * the model is asked (no endpoint, unknown subject) rejects like aiAsk.
   */
  aiAskStream: async (
    body: AIAskRequest,
    onEvent: (event: AIStreamEvent) => void,
    signal?: AbortSignal,
    options?: { idleMs?: number },
  ) => {
    const path = "/api/v1/ai/ask";
    const idleMs = options?.idleMs ?? AI_STREAM_IDLE_MS;
    const ac = new AbortController();
    const forwardAbort = () => ac.abort();
    if (signal) {
      if (signal.aborted) ac.abort();
      else signal.addEventListener("abort", forwardAbort, { once: true });
    }
    let timedOut = false;
    let idleTimer: ReturnType<typeof setTimeout> | undefined;
    const clearIdle = () => {
      if (idleTimer !== undefined) {
        clearTimeout(idleTimer);
        idleTimer = undefined;
      }
    };
    const armIdle = () => {
      clearIdle();
      if (idleMs > 0 && !ac.signal.aborted) {
        idleTimer = setTimeout(() => {
          timedOut = true;
          ac.abort();
        }, idleMs);
      }
    };
    try {
      armIdle();
      const res = await fetch(path, {
        method: "POST",
        credentials: "include",
        headers: { "Content-Type": "application/json", Accept: "text/event-stream" },
        body: JSON.stringify(body),
        signal: ac.signal,
      });
      if (!res.ok) {
        clearIdle();
        throw await localizedResponseError(res, `${path}: ${res.status}`);
      }
      if (!res.body) {
        clearIdle();
        throw new Error(`${path}: no response body`);
      }
      armIdle();
      await readSSE(
        res.body,
        (type, data) => {
          if (!["step", "action", "text", "reasoning", "done", "error"].includes(type)) return;
          onEvent({ type, ...JSON.parse(data) } as AIStreamEvent);
        },
        { signal: ac.signal, onChunk: armIdle },
      );
    } catch (err) {
      if (timedOut && !signal?.aborted) throw new Error(AI_STREAM_INTERRUPTED_ERROR);
      throw err;
    } finally {
      clearIdle();
      signal?.removeEventListener("abort", forwardAbort);
    }
  },
  aiInstanceFindings: (uuid: string, signal?: AbortSignal) =>
    getJSON<List<AIFinding>>(`/api/v1/ai/instances/${encodeURIComponent(uuid)}/findings`, signal),
  aiModelFit: (id: number, signal?: AbortSignal) =>
    getJSON<AIModelFit>(`/api/v1/ai/models/${id}/fit`, signal),
};
