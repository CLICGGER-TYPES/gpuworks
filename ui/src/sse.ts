export interface ReadSSEOptions {
  /** Aborts reading immediately by cancelling the underlying stream reader. */
  signal?: AbortSignal;
  /** Called whenever any non-empty chunk arrives (including ": ping" comments). */
  onChunk?: () => void;
}

/**
 * readSSE reads a Server-Sent Events body (a fetch response, so it can be a
 * POST) and hands each event's name and data to onEvent. Comment frames
 * (": ping") are skipped; an event without a name is "message", as in the
 * EventSource specification.
 */
export async function readSSE(
  body: ReadableStream<Uint8Array>,
  onEvent: (event: string, data: string) => void,
  options?: ReadSSEOptions,
): Promise<void> {
  const reader = body.getReader();
  const signal = options?.signal;
  const onAbort = () => { void reader.cancel().catch(() => {}); };
  if (signal) {
    if (signal.aborted) {
      onAbort();
      reader.releaseLock();
      throw new DOMException("aborted", "AbortError");
    }
    signal.addEventListener("abort", onAbort, { once: true });
  }
  const decoder = new TextDecoder();
  let buffer = "";
  const consume = (frame: string) => {
    let event = "message";
    const data: string[] = [];
    for (const line of frame.split("\n")) {
      if (line.startsWith(":")) continue;
      if (line.startsWith("event:")) event = line.slice(6).trim();
      else if (line.startsWith("data:")) data.push(line.slice(5).replace(/^ /, ""));
    }
    if (data.length) onEvent(event, data.join("\n"));
  };
  try {
    while (true) {
      const { done, value } = await reader.read();
      if (signal?.aborted) throw new DOMException("aborted", "AbortError");
      if (value && value.byteLength > 0) options?.onChunk?.();
      buffer += decoder.decode(value, { stream: !done }).replace(/\r\n/g, "\n");
      let boundary = buffer.indexOf("\n\n");
      while (boundary >= 0) {
        consume(buffer.slice(0, boundary));
        buffer = buffer.slice(boundary + 2);
        boundary = buffer.indexOf("\n\n");
      }
      if (done) break;
    }
    if (buffer.trim()) consume(buffer);
  } finally {
    signal?.removeEventListener("abort", onAbort);
    try { reader.releaseLock(); } catch { /* already released */ }
  }
}
