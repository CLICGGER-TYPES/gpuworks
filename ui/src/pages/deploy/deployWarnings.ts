import type { TFunction } from "i18next";

import type { ProductWarning } from "../../api";
import { deployScenarioLabel } from "./deployScenario.ts";

// PD_UNVERIFIED_COMBINATION's params.feature names a flag/feature by its
// wire identifier (dgpu, mode, ...), not prose - the
// warningFeature dictionary is the only place those get a reader-facing
// label. A feature this dictionary does not know about yet still shows its
// raw wire value rather than disappearing.
function warningFeatureLabel(t: TFunction<"deploy">, feature: string): string {
  return t(`warningFeature.${feature}`, { defaultValue: feature });
}

export function warningText(
  t: TFunction<"deploy">,
  warning: ProductWarning,
): string {
  const params = { ...warning.params };
  for (const key of ["scenario", "requested_scenario", "selected_scenario"]) {
    if (typeof params[key] === "string")
      params[key] = deployScenarioLabel(t, params[key]);
  }
  if (warning.code === "PD_UNVERIFIED_COMBINATION" && typeof params.feature === "string") {
    params.feature = warningFeatureLabel(t, params.feature);
  }
  const text = t(`warning.${warning.code}`, {
    ...params,
    defaultValue: warning.code,
  });
  if (warning.code !== "PLANNING_MANUAL_GPU_STARTUP" || params.rank == null) return text;
  const rank = t("startupRank", { node: params.node, rank: params.rank });
  const role = typeof params.role === "string" ? t(`pd.role.${params.role}`, { defaultValue: params.role }) : "";
  const unit = typeof params.unit === "number" ? t("startupUnit", { unit: params.unit + 1 }) : "";
  return [role, unit, rank, text].filter(Boolean).join(" · ");
}

// The warnings evaluate returns for a template run on another image than its
// own; params.image is the template's image, which the summary offers to
// restore.
const TEMPLATE_IMAGE_WARNINGS = ["TEMPLATE_IMAGE_OVERRIDDEN", "TEMPLATE_IMAGE_PINNED_BY_RUNTIME_PATCH"];

/** templateImageToRestore is the template's own image a warning names, for its restore action. */
export function templateImageToRestore(warning: ProductWarning): string | undefined {
  const image = warning.params?.image;
  return TEMPLATE_IMAGE_WARNINGS.includes(warning.code) && typeof image === "string" && image !== "" ? image : undefined;
}

export function warningKey(warning: ProductWarning): string {
  const params = Object.entries(warning.params ?? {}).sort(([left], [right]) =>
    left.localeCompare(right),
  );
  return `${warning.code}:${JSON.stringify(params)}`;
}
