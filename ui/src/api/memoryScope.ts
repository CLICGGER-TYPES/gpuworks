import type { ProductMessage } from "../apiError";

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

/**
 * Why the leadership moved to the member that answers (dto.LeaderChange). The
 * server decides whether it is raised above the pages (notice); at names the
 * change.
 */
export interface LeaderChange extends ProductMessage {
  at: string;
  notice: boolean;
}

/** What the change stream's first frame says about the member that serves it. */
export interface StreamOrigin extends MemoryScope {
  leader_change?: LeaderChange;
}

/**
 * Reads the origin off a node event's data: null when a first frame carries
 * none, undefined when the event is not a first frame.
 */
export function parseConnectedOrigin(data: string): StreamOrigin | null | undefined {
  try {
    const parsed = JSON.parse(data) as { reason?: unknown; since?: unknown; since_reason?: unknown; leader_change?: LeaderChange };
    if (parsed.reason !== "connected") return undefined;
    if (typeof parsed.since !== "string" || !parsed.since) return null;
    return {
      since: parsed.since,
      since_reason: typeof parsed.since_reason === "string" ? parsed.since_reason : undefined,
      ...(parsed.leader_change && { leader_change: parsed.leader_change }),
    };
  } catch {
    return undefined;
  }
}
