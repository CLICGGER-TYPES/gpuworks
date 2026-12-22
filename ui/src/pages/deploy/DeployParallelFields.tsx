import type { ReactNode } from "react";
import { Form, InputNumber, Typography } from "antd";
import { useTranslation } from "react-i18next";
import type { EngineProfile, EvaluateResponse } from "../../api";
import { degreeInputProps } from "./deployPlacementDegrees";

interface Props {
  result: EvaluateResponse | null;
  multi: boolean;
  tpLabel: ReactNode;
  ppLabel: ReactNode;
  /** Wraps each field, e.g. in a grid column; fields render bare by default. */
  wrap?: (field: ReactNode, key: string) => ReactNode;
  disabled?: boolean;
  /** The platform picks the nodes: it needs the TP to know how many GPUs each rank takes. */
  autoPlaced?: boolean;
  /** The engine profile, whose dictionary states the degrees' rule. */
  profile?: EngineProfile;
}

/**
 * The deployment's tensor and pipeline parallel degrees. Both describe the
 * whole deployment; how many GPUs that puts on each node, and the default a
 * multi-node draft starts from, come from the server's evaluation (its
 * form_values and parallelism summary), never from arithmetic here.
 */
export default function DeployParallelFields({ result, multi, tpLabel, ppLabel, wrap = (field) => field, disabled, autoPlaced, profile }: Props) {
  const { t } = useTranslation("deploy");
  const tpRequired = autoPlaced && result?.errors?.some(({ code }) => code === "AUTO_PLACEMENT_TP_REQUIRED");
  const split = result?.parallelism;
  const hint = split
    ? multi
      ? t("workbench.parallel.split", { tp: split.tp, pp: split.pp, perNode: split.gpus_per_node })
      : t("workbench.parallel.total", { gpus: split.gpus_per_node })
    : tpRequired
      ? t("workbench.parallel.tpRequiredAuto")
      : multi
        ? t("workbench.parallel.fromNodes")
        : t("workbench.parallel.tpAutomatic");
  return (
    <>
      {wrap(
        <Form.Item label={tpLabel} name="tp" required={tpRequired} extra={<Typography.Text type="secondary">{hint}</Typography.Text>}>
          <InputNumber
            {...degreeInputProps(profile, "tp")}
            aria-required={tpRequired || undefined}
            disabled={disabled}
            placeholder={t(tpRequired ? "workbench.parallel.enterTP" : "workbench.automatic")}
            style={{ width: "100%" }}
          />
        </Form.Item>,
        "tp",
      )}
      {wrap(
        <Form.Item label={ppLabel} name="pp">
          <InputNumber {...degreeInputProps(profile, "pp")} disabled={disabled} placeholder={multi && !autoPlaced ? t("workbench.automatic") : "1"} style={{ width: "100%" }} />
        </Form.Item>,
        "pp",
      )}
    </>
  );
}

/**
 * Across nodes the parallelism decides how many GPUs each node gives, so the
 * multi-node form shows it as its own row with the nodes, above the image and
 * the weights.
 */
export function DeployParallelRow({ result, disabled, autoPlaced, profile }: { result: EvaluateResponse | null; disabled?: boolean; autoPlaced?: boolean; profile?: EngineProfile }) {
  const { t } = useTranslation("deploy");
  return (
    <div className="deploy-workbench-row">
      <div className="deploy-workbench-label">{t("workbench.parallel.degrees")}</div>
      <div className="deploy-workbench-body">
        <div className="deploy-resource-grid">
          <DeployParallelFields
            result={result}
            multi
            tpLabel={t("workbench.resource.tp")}
            ppLabel={t("workbench.resource.pp")}
            disabled={disabled}
            autoPlaced={autoPlaced}
            profile={profile}
          />
        </div>
      </div>
    </div>
  );
}
