import type { ReactNode } from "react";
import { useTranslation } from "react-i18next";
import type { InferenceSpec } from "../../api";
import { DetailList, DetailListSection, DetailListSectionLabel, DetailListSeparator } from "../../components/ui/detail-list";
import { PageAside, PageColumns, PagePrimary } from "../../components/ui/page-layout";
import { DeploymentResources, type Resources } from "./DeploymentResources";

type Startup = Pick<InferenceSpec, "args" | "env" | "entrypoint" | "manual_command" | "pre_start_argv" | "pre_start_script">;

function RawField({ label, value }: { label: string; value?: string }) {
  return <div className="grid min-w-0 gap-1">
    <span className="text-label text-fg-muted">{label}</span>
    <pre aria-label={label} className="m-0 max-h-[min(45dvh,360px)] min-w-0 overflow-auto whitespace-pre-wrap rounded-lg bg-muted px-3 py-2 [overflow-wrap:anywhere]">{value || "—"}</pre>
  </div>;
}

export function RuntimeDetails({ children, resources, startup, preview, dependencies }: {
  children: ReactNode; resources: Resources; startup: Startup; preview?: ReactNode; dependencies?: ReactNode;
}) {
  const { t } = useTranslation("inferenceTemplates");
  const { args, entrypoint, manual_command, env, pre_start_argv, pre_start_script } = startup;
  return <PageColumns asideSide="left" asideWidth="25rem" columnsAt="lg" className="gap-6">
    <PageAside>
      <DetailList aria-label={t("detail.configuration")}>
        <DetailListSection>
          <DetailListSectionLabel>{t("record.basic")}</DetailListSectionLabel>
          {children}
        </DetailListSection>
        <DetailListSeparator />
        <DeploymentResources {...resources} />
        {dependencies}
      </DetailList>
    </PageAside>
    <PagePrimary>
      <details open className="rounded-xl border-hairline border-border bg-surface-floating p-4">
        <summary className="cursor-pointer text-label font-medium text-fg-muted">{t("runtime.startup")}</summary>
        <div className="mt-2 grid min-w-0 gap-3">
          <RawField label={t("market.fields.args")} value={manual_command || [...(entrypoint ?? []), ...(args ?? [])].join("\n")} />
          <RawField label={t("market.fields.env")} value={Object.entries(env ?? {}).map(([key, value]) => key + "=" + value).join("\n")} />
          {(!pre_start_script || !!pre_start_argv?.length) && <RawField label={t("market.fields.pre_start_argv")} value={pre_start_argv?.join("\n")} />}
          {pre_start_script && <RawField label={t("market.fields.pre_start_script")} value={pre_start_script} />}
          {preview}
        </div>
      </details>
    </PagePrimary>
  </PageColumns>;
}
