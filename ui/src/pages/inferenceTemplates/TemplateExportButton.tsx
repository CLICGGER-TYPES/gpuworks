import { useState } from "react";
import { useTranslation } from "react-i18next";
import Download04Icon from "@hugeicons/core-free-icons/Download04Icon";
import { createHugeIcon } from "../../lib/huge-icon";
import { api, type InferenceSpec, type InferenceTemplate } from "../../api";
import { Button } from "../../components/ui/button";
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "../../components/ui/dialog";
import { OptionSelect } from "../../ui-kit/OptionSelect";
import { specChoiceLabel } from "../inferenceTemplateFlat";
import { message } from "../../ui-kit/feedback";

const Download = createHugeIcon(Download04Icon);

export default function TemplateExportButton({ model, spec, compact = false }: {
  model: InferenceTemplate;
  spec?: InferenceSpec;
  compact?: boolean;
}) {
  const { t } = useTranslation("inferenceTemplates");
  const [busy, setBusy] = useState(false);
  const [target, setTarget] = useState<InferenceTemplate>();
  const [choice, setChoice] = useState("");

  async function download(selected?: InferenceSpec) {
    setBusy(true);
    try {
      await api.exportInferenceTemplate(model.model_id, selected);
      setTarget(undefined);
    } catch (reason) {
      message.error((reason as Error).message);
    } finally {
      setBusy(false);
    }
  }

  async function open() {
    if (spec) return download(spec);
    setBusy(true);
    try {
      // The table may be filtered to one GPU. Export offers the complete model.
      const full = compact ? await api.inferenceTemplate(model.model_id) : model;
      setChoice(full.export_single_only ? "" : "all");
      setTarget(full);
    } catch (reason) {
      message.error((reason as Error).message);
    } finally {
      setBusy(false);
    }
  }

  const selected = target?.specs.find(item => String(item.id) === choice);
  const options = (target?.specs || []).map(item => ({
    value: String(item.id),
    label: specChoiceLabel(item, t),
  }));
  if (target && !target.export_single_only) {
    options.unshift({ value: "all", label: t("export.all", { count: target.specs.length }) });
  }

  return <>
    <Button variant={compact ? "link" : "secondary"} leadingIcon={Download} size={compact ? "sm" : "md"} loading={busy && !target} onClick={() => void open()}>
      {compact || spec ? t("export.action") : t("export.title")}
    </Button>
    {target && <Dialog open onOpenChange={open => { if (!open && !busy) setTarget(undefined); }}>
      <DialogContent size="lg" closeButtonLabel={t("online.close")} closeButtonDisabled={busy}>
        <DialogHeader>
          <DialogTitle>{t("export.title")}</DialogTitle>
          <DialogDescription className="[overflow-wrap:anywhere]">{target.model_id}</DialogDescription>
        </DialogHeader>
        <OptionSelect aria-label={t("export.select")} placeholder={t("export.select")}
          options={options} value={choice} disabled={busy} onChange={setChoice} />
        {target.export_single_only && <div className="mt-2 text-label text-fg-default">{t("export.duplicate")}</div>}
        <div className="mt-2 text-label text-fg-muted">{t("export.contents")}</div>
        <DialogFooter>
          <Button variant="ghost" disabled={busy} onClick={() => { setTarget(undefined); }}>{t("flat.cancel")}</Button>
          <Button variant="primary" loading={busy} disabled={busy || (choice !== "all" && !selected)}
            onClick={() => void download(selected)}>{t("export.download")}</Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>}
  </>;
}
