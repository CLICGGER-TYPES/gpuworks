// Toasts raised through the feedback `message` close themselves 3 s after
// they appear. A test that reads one after a few other waits misses it on a
// loaded runner: the toast came and went while the runner was busy, and
// findByText then waits for text that will not come back. keepToastsOpen
// makes them stay until the test cleans up (message.destroy), still rendered
// by the real Toaster with the real text. It returns the restore function.
type Notify = (content: unknown, duration?: number) => unknown;
type Feedback = Record<"success" | "error" | "info" | "warning", Notify>;

export function keepToastsOpen(message: Feedback): () => void {
  const kinds = ["success", "error", "info", "warning"] as const;
  const originals = Object.fromEntries(kinds.map((kind) => [kind, message[kind]])) as Feedback;
  for (const kind of kinds) {
    message[kind] = (content, _duration) => {
      // A duration of 0 is the feedback module's "until dismissed".
      if (content && typeof content === "object" && "content" in content) return originals[kind]({ ...content, duration: 0 });
      return originals[kind](content, 0);
    };
  }
  return () => {
    for (const kind of kinds) message[kind] = originals[kind];
  };
}
