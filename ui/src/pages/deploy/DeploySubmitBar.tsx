import { useState } from "react";
import { Button, Typography, message } from "antd";
import { Checkbox } from "../../components/ui/checkbox";
import { warningKey } from "./deployWarnings";
import type { EvaluateResponse, InferenceTemplate } from "../../api";
import { api } from "../../api";
import { useTranslation } from "react-i18next";

// The page's action bar: the selected template's clone affordance and the
// deploy button, gated on a settled evaluation. Editing a deployment swaps the
// button for "Review changes", which waits for there to be changes to review.
export default function DeploySubmitBar({
  selectedTemplate,
  result,
  submit,
  submitting,
  disabled,
  edit,
}: {
  selectedTemplate?: InferenceTemplate;
  result?: EvaluateResponse | null;
  submit: () => void;
  submitting: boolean;
  disabled: boolean;
  edit?: { changes: number };
}) {
  const { t } = useTranslation("deploy");
  // A confirmation applies only to the evaluation the deployer saw. A
  // fresh result invalidates it even when the same flag is still present.
  const risks = result?.warnings?.filter(w => w.code === "POOLING_TASK_INCOMPATIBLE") ?? [];
  const [accepted, setAccepted] = useState<{ result: typeof result; keys: string[] }>();
  const keys = accepted && accepted.result === result ? accepted.keys : [];
  const pending = risks.some(w => !keys.includes(warningKey(w)));
  const clone = async () => {
    if (!selectedTemplate) return;
    try {
      await api.cloneInferenceTemplate(selectedTemplate.model_id);
      message.success(t("template.cloneSuccess"));
    } catch (e) {
      message.error(
        t("template.cloneFailed", { detail: (e as Error).message }),
      );
    }
  };
  return (
    <div className="deploy-submit-bar">
      {risks.map(warning => {
        const key = warningKey(warning);
        return (
          <label key={key} className="inline-flex items-center gap-2">
            <Checkbox
              checked={keys.includes(key)}
              onCheckedChange={(checked) => setAccepted({
                result,
                keys: checked ? [...keys, key] : keys.filter(k => k !== key),
              })}
            />
            {t("action.keepTaskFlag", { flag: warning.params?.flag })}
          </label>
        );
      })}
      {edit && (
        <Typography.Text type="secondary" role="status">
          {t("edit.changeCount", { count: edit.changes })}
        </Typography.Text>
      )}
      {selectedTemplate && !selectedTemplate.export_single_only && !edit && (
        <Button onClick={clone}>{t("template.clone")}</Button>
      )}
      <Button
        type="primary"
        aria-label={edit ? t("edit.review") : t("page.deploy")}
        aria-busy={submitting}
        onClick={submit}
        loading={submitting}
        disabled={disabled || pending || (edit !== undefined && edit.changes === 0)}
      >
        {edit ? t("edit.review") : t("page.deploy")}
      </Button>
    </div>
  );
}
