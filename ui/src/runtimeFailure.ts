import { productMessageText, type APIErrorTranslator, type ProductMessage } from "./apiError";
import { formatBytes } from "./format";

/**
 * runtimeFailureText renders an instance's runtime failure (the server's
 * proto.RuntimeFailure as a product message) in the reader's language: the
 * sentence for its code, the known failures the output showed, the engine's
 * root-cause line when the output had one, and the rank it happened on when
 * it ended a multi-node generation, then the other ranks' last lines. t must
 * resolve the common namespace and the ai namespace's finding titles
 * ("ai:finding.<CODE>.title").
 */
// A line that names an error, as the agent picks an output's root cause
// (pkg/enginelog errorLineRE). The failure's evidence is either that one
// line, or, when the output named no error, its last lines oldest first
// (internal/agent/engine exitOutput.attach); the wire does not say which, the
// line itself does.
const errorLine = /(^|[\s:])[a-z_.]*(error|exception)\b|\berror:/i;

export function runtimeFailureText(t: APIErrorTranslator, failure: ProductMessage): string {
  const params = failure.params ?? {};
  let text = productMessageText(t, failure);
  // A kill for memory under a memory limit names the limit and the setting to
  // raise (ADR 0121); the server sends the limit only then. It names the exit
  // code only when the server sent one (apiErrorText, CONTAINER_OOM_KILLED).
  if (typeof params.memory_limit_bytes === "number") {
    const key = typeof params.exit_code === "number" ? "oomKilledAtLimitError" : "oomKilledAtLimitRunningError";
    text = t(`deployments:runtimeFailure.${key}`, { ...params, limit: formatBytes(params.memory_limit_bytes, { compact: true }), defaultValue: failure.message || text });
  }
  const causes = (Array.isArray(params.causes) ? params.causes : []) as ProductMessage[];
  const titles = causes
    .filter((cause) => cause && typeof cause.code === "string")
    .map((cause) => {
      const params = cause.params ?? {};
      const { requested_bytes: request, needed_bytes: needed, limit_bytes: limit } = params;
      if (cause.code === "DGPU_MEMORY_LIMIT_EXCEEDED" && typeof request === "number" && request > 0 &&
          typeof needed === "number" && needed >= request && typeof limit === "number" && limit > 0 && needed > limit) {
        const shortfall = needed - limit;
        return t("ai:finding.DGPU_MEMORY_LIMIT_EXCEEDED.title", {
          context: "allocation",
          quota: formatBytes(limit, { exact: true }),
          request: formatBytes(request, { exact: true }),
          available: formatBytes(Math.max(0, request - shortfall), { exact: true }),
          shortfall: formatBytes(shortfall, { exact: true }),
          defaultValue: cause.message,
        });
      }
      // The server names the template's image only on an engine that refused
      // its arguments while the deployment runs another image.
      const allocation = typeof params.needed_bytes === "number" && typeof params.native_code === "string"
        ? { context: "allocation", size: formatBytes(params.needed_bytes, { compact: true }) }
        : typeof params.template_image === "string" ? { context: "template_image" } : {};
      return t(`ai:finding.${cause.code}.title`, { ...params, ...allocation, defaultValue: cause.message || cause.code });
    });
  if (titles.length > 0) text = t("runtimeFailure.causes", { text, causes: titles, defaultValue: `${text} (${titles.join(", ")})` });
  const lines = Array.isArray(params.evidence) ? params.evidence : [];
  // The newest line is where the process stopped; the agent's own message
  // ends with the same one. It is called an error only when it names one.
  const evidence = String(lines[lines.length - 1] ?? "");
  if (evidence) {
    const key = errorLine.test(evidence) ? "runtimeFailure.evidence" : "runtimeFailure.lastOutput";
    text = t(key, { text, evidence, defaultValue: `${text}: ${evidence}` });
  }
  if (typeof params.rank === "number" && !failure.code.startsWith("UNIT_RANK_")) {
    text = t("runtimeFailure.rank", { rank: params.rank, node: params.node ?? "", text, defaultValue: text });
  }
  // The other ranks' last lines on a multi-node failure during startup (ADR
  // 0057, 2026-12-02 revision), every line the server kept (at most three per
  // rank): the root cause is often not the newest of them. Each rank's lines
  // are named by the rank's own sentence and shown as its last output.
  for (const peer of Array.isArray(params.peers) ? (params.peers as PeerOutput[]) : []) {
    const lines = (Array.isArray(peer?.evidence) ? peer.evidence : []).map((line) => String(line ?? "").trim()).filter(Boolean);
    if (lines.length === 0 || typeof peer.rank !== "number") continue;
    const output = lines.join(" · ");
    const named = t("runtimeFailure.rank", { rank: peer.rank, node: peer.node ?? "", text: output, defaultValue: output });
    text = t("runtimeFailure.lastOutput", { text, evidence: named, defaultValue: `${text} ${named}` });
  }
  return text;
}

/** PeerOutput is one other rank's last lines (proto.PeerOutput on the wire). */
type PeerOutput = { rank?: number; node?: string; evidence?: string[] };

/** isProductMessage says a wire value (an event param) is a product message. */
export function isProductMessage(value: unknown): value is ProductMessage {
  return typeof value === "object" && value !== null && typeof (value as ProductMessage).code === "string" && typeof (value as ProductMessage).message === "string";
}

/**
 * attemptFailureText words a failed attempt as a give-up notice or a rebuild
 * entry carries it: from its coded reason when the server sent one, else its
 * English message (an older row's or entry's only reason).
 */
export function attemptFailureText(t: APIErrorTranslator, failure: unknown, message: string | undefined): string {
  return (isProductMessage(failure) ? runtimeFailureText(t, failure) : message ?? "").trim();
}
