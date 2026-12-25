import { Alert, Form, Space, Typography } from "antd";
import WarningCommandFixes from "./WarningCommandFixes";
import { useTranslation } from "react-i18next";
import type { EvaluateResponse } from "../../api";
import VRAMBreakdown from "../../components/VRAMBreakdown";
import { templateImageToRestore, warningKey, warningText } from "./deployWarnings";
import { diskRegistrationModelID, scheduleText } from "./deploySchedule";
import ModelDiskRegistrationLink from "./ModelDiskRegistrationLink";
import EvictionSuggestionAlert from "./EvictionSuggestion";
import { APIError } from "../../apiError";
import DeployDiagnostics from "./DeployDiagnostics";
import { HelpTip } from "../../ui-kit/HelpTip";
import { Notice } from "../../ui-kit/Notice";
import { Button } from "../../components/ui/button";

export default function DeployStepSummary({
  result,
  error,
  failure,
  loading,
  onReevaluate,
}: {
  result: EvaluateResponse | null;
  error: string | null;
  failure?: Error | null;
  loading: boolean;
  onReevaluate?: () => void;
}) {
  const { t } = useTranslation("deploy");
  const form = Form.useFormInstance();
  // A hand-written command owns the launch configuration, so the estimator has
  // nothing to read: say so instead of showing numbers from a configuration
  // the instance will not start with (ADR 0020 decision 6).
  const manualCommand =
    Form.useWatch("command_mode", { form, preserve: true }) === "manual";
  const replicas = Number(
    Form.useWatch("replicas", { form, preserve: true }) || 1,
  );
  const warnings = result?.warnings ?? [];
  const fieldErrorCount = result?.errors?.length ?? 0;
  // A failed evaluation says why, in the scheduler's own words. The summary used
  // to announce a "startup memory check" for every failure, which was wrong for
  // each of the ones that were not about memory — a tensor parallel that cannot
  // divide the model's heads, an image the node cannot run, a template whose
  // model does not resolve (that last one arrives as its own warning).
  const planFailure =
    result?.plan && !result.plan.ok
      ? scheduleText(t, result.plan.message) || t("eval.noPlan")
      : "";
  const registrationModelId = diskRegistrationModelID(result?.plan?.message);
  const conclusion = loading ? (
    <Typography.Text type="warning">{t("summary.loading")}</Typography.Text>
  ) : error ? (
    <Alert type="error" showIcon message={error} />
  ) : !result ? (
    <Typography.Text type="secondary">
      {t("summary.selectModelNode")}
    </Typography.Text>
  ) : result.skipped ? (
    <Alert
      type="info"
      showIcon
      message={t("summary.evaluationSkipped")}
      description={t("summary.weightUnknown")}
    />
  ) : !result.ok ? (
    planFailure ? (
      <Alert type="error" showIcon message={planFailure} action={registrationModelId ? <ModelDiskRegistrationLink modelId={registrationModelId} /> : undefined} />
    ) : fieldErrorCount > 0 ? (
      // The errors themselves sit beside their fields; the summary says the
      // draft did not pass, instead of staying blank.
      <Notice tone="danger" role="alert" title={t("summary.fieldErrors", { count: fieldErrorCount })} />
    ) : null
  ) : replicas > 1 ? (
    <Alert
      type="info"
      showIcon
      message={<span className="inline-flex items-center gap-1">{t("catalog.replicaEstimate", { count: replicas })}<HelpTip content={t("catalog.replicaEstimateHelp")} /></span>}
    />
  ) : warnings.some((warning) => warning.severity === "error") ? (
    null
  ) : warnings.some(warning => warning.code !== "POOLING_TASK_CHANGED") ? (
    <Typography.Text type="warning">{t("summary.risk")}</Typography.Text>
  ) : (
    <Typography.Text type="success">{t("summary.passed")}</Typography.Text>
  );
  return (
    <div
      className={`deploy-step-summary${result && !result.ok ? " is-risky" : ""}`}
    >
      <Space direction="vertical" size={5} style={{ width: "100%" }}>
        <Typography.Text strong>{t("summary.title")}</Typography.Text>
        {conclusion}
        {!loading && <DeployDiagnostics report={failure instanceof APIError ? failure.diagnostics : result?.diagnostics} requestId={failure instanceof APIError ? failure.requestId : result?.request_id} />}
        {warnings.map((warning) => {
          if (warning.code === "POOLING_TASK_CHANGED") {
            return <Notice key={warningKey(warning)} role="status" title={warningText(t, warning)} />;
          }
          const templateImage = templateImageToRestore(warning);
          return (
            <Alert
              key={warningKey(warning)}
              type={warning.severity ?? "warning"}
              showIcon
              message={warningText(t, warning)}
              description={<WarningCommandFixes warning={warning} />}
              action={templateImage ? (
                <Button variant="link" size="sm" onClick={() => form.setFieldValue("image", templateImage)}>
                  {t("catalog.restoreTemplateImage")}
                </Button>
              ) : undefined}
            />
          );
        })}
        {result?.eviction?.map((suggestion) => (
          <EvictionSuggestionAlert
            key={suggestion.instance_uuid}
            suggestion={suggestion}
            onSlept={onReevaluate}
          />
        ))}
        {replicas > 1 && result?.plan_scope === "per_replica" && (
          <Typography.Text type="secondary">
            {t("catalog.perReplicaCapacity")}
          </Typography.Text>
        )}
        {manualCommand ? (
          <Alert
            type="info"
            showIcon
            message={t("launchConfig.manualEstimate")}
            description={t("launchConfig.manualEstimateDetail")}
          />
        ) : (
          result?.breakdown &&
          !result.skipped && <VRAMBreakdown breakdown={result.breakdown} />
        )}
      </Space>
    </div>
  );
}
