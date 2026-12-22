import type { LeaderChange } from "./api/memoryScope";
import type { APIErrorTranslator } from "./apiError";
import { formatBytes } from "./format";

// The words for why the control plane's leader changed (leaderChange
// namespace), shared by the notice above the pages and the settings row. The
// server names the reason and its numbers; a code without words here shows
// the server's English text.

function words(t: APIErrorTranslator, kind: "reason" | "check", change: LeaderChange, defaultValue: string): string {
  const p = change.params ?? {};
  const seconds = (ms: unknown, digits: number) => (Number(ms) / 1000).toFixed(digits);
  // Enough digits that the time measured never reads as the limit it exceeded.
  const measured = p.stall_ms ?? p.silent_ms, limit = p.election_timeout_ms;
  const digits = [1, 2].find((n) => seconds(measured, n) !== seconds(limit, n)) ?? 3;
  const inSeconds = (ms: unknown) => t("leaderChange:seconds", { value: seconds(ms, digits) });
  const variant = p.stall ?? (change.code === "CLUSTER_LEADER_CHANGE_UNKNOWN" ? (p.from ? "from" : "to") : undefined);
  return t(`leaderChange:${kind}.${change.code}${variant ? `.${variant}` : ""}`, {
    defaultValue,
    from: p.from, to: p.to,
    stall: inSeconds(p.stall_ms), silent: inSeconds(p.silent_ms), limit: inSeconds(limit),
    available: formatBytes(Number(p.available_bytes)), required: formatBytes(Number(p.required_bytes)),
  });
}

/** Why the leadership moved, as one sentence. */
export const leaderChangeReason = (t: APIErrorTranslator, change: LeaderChange) => words(t, "reason", change, change.message);

/** What to look at after the change; "" when there is nothing to. */
export const leaderChangeCheck = (t: APIErrorTranslator, change: LeaderChange) => words(t, "check", change, "");
