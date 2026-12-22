import type { TFunction } from "i18next";

/** Which rank of a multi-node or PD launch a message is about, from the params
 * the server names it by: role and unit for PD, then node and rank. */
export function startupRankLabel(t: TFunction<"deploy">, params: Record<string, unknown>): string {
  const role = typeof params.role === "string" ? t(`pd.role.${params.role}`, { defaultValue: params.role }) : "";
  const unit = typeof params.unit === "number" ? t("startupUnit", { unit: params.unit + 1 }) : "";
  return [role, unit, t("startupRank", { node: params.node, rank: params.rank })].filter(Boolean).join(" · ");
}
