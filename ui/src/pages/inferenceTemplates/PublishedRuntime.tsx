import { useMemo } from "react";
import { useTranslation } from "react-i18next";
import { parse } from "yaml";
import type { CommunityCopy, CommunityResolvedDetail, InferenceSpec } from "../../api";
import { ReleaseFields } from "./ReleaseFacts";
import { RuntimeDetails } from "./RuntimeDetails";
import { DetailField } from "./SpecFacts";

type Published = CommunityResolvedDetail | CommunityCopy;
type Startup = Pick<InferenceSpec, "args" | "entrypoint" | "env" | "manual_command" | "pre_start_argv" | "pre_start_script">;

function strings(value: unknown): string[] | undefined {
  return Array.isArray(value) && value.every(item => typeof item === "string") ? value : undefined;
}

// Only supplement the display from the exact model document returned to this user.
// No additional download or fallback to an unrelated installed spec.
function documentStartup(yaml: string, modelID: string, name: string): Startup {
  try {
    const models = parse(yaml, { schema: "failsafe", maxAliasCount: 0 })?.models;
    if (!Array.isArray(models) || models.length !== 1 || models[0]?.model_id !== modelID) return {};
    const specs = models[0].specs;
    if (!Array.isArray(specs) || specs.length !== 1 || specs[0]?.name !== name) return {};
    const spec = specs[0];
    const env = spec.env;
    return {
      entrypoint: strings(spec.entrypoint), args: strings(spec.args), pre_start_argv: strings(spec.pre_start_argv),
      manual_command: typeof spec.manual_command === "string" ? spec.manual_command : undefined,
      pre_start_script: typeof spec.pre_start_script === "string" ? spec.pre_start_script : undefined,
      env: env && typeof env === "object" && !Array.isArray(env) && Object.values(env).every(v => typeof v === "string") ? env : undefined,
    };
  } catch {
    return {};
  }
}

export default function PublishedRuntime({ plan, yaml = plan.yaml }: { plan: Published; yaml?: string }) {
  const { t } = useTranslation("inferenceTemplates");
  const { model_key, spec_name } = plan;
  const fields = useMemo(() => yaml ? documentStartup(yaml, model_key, spec_name) : {}, [yaml, model_key, spec_name]);
  const detail = "args" in plan ? plan : undefined;
  const startup = detail ? { ...fields, args: detail.args, pre_start_script: detail.pre_start_script } : fields;
  return <RuntimeDetails resources={{ image: plan.image, weights: plan.weights }} startup={startup}>
    <DetailField label={t("record.spec")}>{spec_name}</DetailField>
    {detail && <ReleaseFields detail={detail} />}
  </RuntimeDetails>;
}
