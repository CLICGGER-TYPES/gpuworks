/**
 * Server-supplied origin for reads answered solely from process memory on a
 * control-plane cluster member (ADR 0120 decision 8). Omitted on a single
 * server.
 */
export interface MemoryScope {
  since?: string;
  since_reason?: string;
}

export const MEMORY_SINCE_LEADER_CHANGE = "leader_change";

/** Returns the server's leader-change origin timestamp when present, else null. */
export function leaderChangeSince(scope?: MemoryScope | null): string | null {
  if (!scope?.since || scope.since_reason !== MEMORY_SINCE_LEADER_CHANGE) return null;
  return scope.since;
}
