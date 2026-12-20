import { sendJSON } from "../http";
import type { CommunityEvaluation } from "../communityTemplates";

export const evaluateApi = {
  evaluate: (body: unknown, signal?: AbortSignal) =>
    sendJSON<CommunityEvaluation>("POST", "/api/v1/evaluate", body, signal),
};
