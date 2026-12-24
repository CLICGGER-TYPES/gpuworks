import { useEffect, useRef, useState, type ReactNode } from "react";
import { useTranslation } from "react-i18next";
import { Link, useLocation, useNavigate } from "react-router-dom";
import { api, usePolling, type InferenceSpec } from "../../api";
import { useIcon } from "../../lib/icon-context";
import { ConsoleIcon } from "../../ui-kit/consoleIcons";
import { Button } from "../../components/ui/button";
import { Popover, PopoverContent, PopoverTitle, PopoverTrigger } from "../../components/ui/popover";
import { SpecDetailRow, SpecDetailTable } from "./SpecDetailTable";
import { DetailList, DetailListItem, DetailListLabel, DetailListSection, DetailListSectionLabel, DetailListSeparator, DetailListValue } from "../../components/ui/detail-list";
import { PageActions, PageAside, PageBody, PageColumns, PageDescription, PageHeader, PageHeaderContent, PageLayout, PagePrimary, PageTitle } from "../../components/ui/page-layout";
import { Tabs, TabsList, TabItem, TabPanel } from "../../components/ui/tabs";
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "../../components/ui/table";
import EmptyState from "../../components/EmptyState";
import { Notice } from "../../ui-kit/Notice";
import { Spinner } from "../../ui-kit/Spinner";
import { DeploymentResources, type Resources } from "./DeploymentResources";
import { OrganizationAvatar } from "./TemplateName";
import { predicateLabel } from "../inferenceTemplateFlat";
import type { TemplateView } from "./communityLinks";
import { useRelatedPlans, type Selection } from "./relatedPlanData";
import { RelatedPlans } from "./RelatedPlans";

type Position = { index: number; count: number; move: (index: number) => void };

export function RecordBar({ source, close: closeList, position, busy }: {
  source: TemplateView; close: () => void; position?: Position; busy?: boolean;
}) {
  const { t } = useTranslation("inferenceTemplates");
  const Back = useIcon("arrow-left");
  const navigate = useNavigate();
  const { state } = useLocation();
  const close = state?.fromRelated ? () => navigate(-1) : closeList;
  useEffect(() => {
    const escape = (event: KeyboardEvent) => {
      if (busy || event.defaultPrevented || event.key !== "Escape" ||
        document.querySelector('[role="dialog"],[role="alertdialog"],[role="menu"],[role="listbox"]')) return;
      close();
    };
    window.addEventListener("keydown", escape);
    return () => window.removeEventListener("keydown", escape);
  }, [busy, close]);
  return <div className="flex shrink-0 flex-wrap items-center justify-between gap-1 border-b-hairline border-border pb-2">
    <div className="flex items-center gap-1 text-body text-fg-muted">
      <Button size="sm" variant="ghost" leadingIcon={Back} disabled={busy} aria-label={t("detail.back")} onClick={close}>{t("page.title")}</Button>
      <ConsoleIcon.chevronRight size={14} /><span>{t(source === "mine" ? "flat.myTemplates" : source === "builtin" ? "views.builtin" : "views.market")}</span>
    </div>
    <div data-slot="resource-detail-navigation" role="group" aria-label={t("record.navigation")} className="flex items-center gap-1">
      {position && position.index >= 0 && <>
        <Button variant="ghost" size="sm" iconOnly aria-label={t("record.previous")} disabled={busy || !position.index}
          onClick={() => position.move(position.index - 1)}><ConsoleIcon.chevronRight className="rotate-180" size={16} /></Button>
        <span className="whitespace-nowrap text-label tabular-nums text-fg-muted">{position.index + 1} / {position.count}</span>
        <Button variant="ghost" size="sm" iconOnly aria-label={t("record.next")} disabled={busy || position.index + 1 >= position.count}
          onClick={() => position.move(position.index + 1)}><ConsoleIcon.chevronRight size={16} /></Button>
        <span className="mx-1 h-4 border-l border-border" aria-hidden />
      </>}
      <Button variant="ghost" size="sm" iconOnly disabled={busy} aria-label={t("actions.close", { ns: "common" })} onClick={close}><ConsoleIcon.close size={16} /></Button>
    </div>
  </div>;
}

export function MoreActions({ children }: { children: ReactNode }) {
  const { t } = useTranslation("common");
  return <Popover>
    <PopoverTrigger render={<Button variant="secondary" iconOnly aria-label={t("actions.more")}><ConsoleIcon.more /></Button>} />
    <PopoverContent align="end" className="grid w-fit gap-1 p-2">
      <PopoverTitle className="sr-only">{t("actions.more")}</PopoverTitle>
      {children}
    </PopoverContent>
  </Popover>;
}

export function Preparation({ spec }: { spec: InferenceSpec }) {
  const { t } = useTranslation("inferenceTemplates");
  return <section className="grid min-w-0 gap-3">
    <h3 className="font-semibold">{t("market.requirements")}</h3>
    <SpecDetailTable label={t("market.requirements")}>
      <SpecDetailRow label={t("market.fields.weights")}>{spec.weight_sources?.map(item => item.repo_id).join(" / ") || "—"}</SpecDetailRow>
      <SpecDetailRow label={t("market.fields.image")}>{spec.image}</SpecDetailRow>
      <SpecDetailRow label={t("market.fields.gpus")}>{predicateLabel(spec)}</SpecDetailRow>
    </SpecDetailTable>
  </section>;
}

type Property = [string, ReactNode];
export function Properties({ basic, resources = [], deployment }: { basic: Property[]; resources?: Property[]; deployment?: Resources }) {
  const { t } = useTranslation("inferenceTemplates");
  const section = (title: string, fields: Property[]) => <DetailListSection>
    <DetailListSectionLabel>{title}</DetailListSectionLabel>
    {fields.map(([label, value]) => <DetailListItem key={label}>
      <DetailListLabel>{label}</DetailListLabel>
      <DetailListValue className="[overflow-wrap:anywhere]">{value}</DetailListValue>
    </DetailListItem>)}
  </DetailListSection>;
  return <DetailList>
    {section(t("record.basic"), basic)}
    {resources.length > 0 && <><DetailListSeparator />{section(t("record.resources"), resources)}</>}
    {deployment && <><DetailListSeparator /><DeploymentResources {...deployment} /></>}
  </DetailList>;
}

export type DetailSection = { key: string; title: string; count?: number; body: ReactNode };
export type DetailSectionState = [string, (key: string) => void];
export function TemplateDetail({ title, modelID, description, status, actions, selection, properties, overview, sections, sectionState }: {
  title: string; modelID: string; description: ReactNode; status: ReactNode; actions: ReactNode; selection: Selection;
  properties: ReactNode; overview: ReactNode; sections: DetailSection[]; sectionState?: DetailSectionState;
}) {
  const { t } = useTranslation("inferenceTemplates");
  const localSection = useState("overview");
  const [selected, select] = sectionState ?? localSection;
  const location = useLocation();
  const navigate = useNavigate();
  const onRelated = location.hash === "#related-plans";
  const related = useRelatedPlans(selection, onRelated);
  const items: DetailSection[] = [{ key: "overview", title: t("record.overview"), body: overview }, ...sections];
  if (related.marketAvailable || related.cards.length || related.failed || (onRelated && related.loading)) {
    items.push({ key: "related", title: t("related.title"), count: related.cards.length || undefined,
      body: <RelatedPlans result={related} /> });
  }
  const current = items.find(item => item.key === (onRelated ? "related" : selected)) ?? items[0];
  const activeTab = useRef<HTMLButtonElement>(null);
  useEffect(() => {
    const tab = activeTab.current;
    if (!tab) return;
    const reveal = () => tab.scrollIntoView?.({ block: "nearest", inline: "nearest" });
    reveal();
    if (typeof ResizeObserver === "undefined" || !tab.parentElement) return;
    const observer = new ResizeObserver(reveal);
    observer.observe(tab.parentElement);
    observer.observe(tab);
    return () => observer.disconnect();
  }, [current.key]);
  const changeSection = (key: string) => {
    select(key === "related" ? "overview" : key);
    if (onRelated !== (key === "related")) {
      navigate({ ...location, hash: key === "related" ? "#related-plans" : "" },
        { replace: true, state: { ...location.state, focusPlan: undefined } });
    }
  };
  const split = current.key === "overview";
  return <PageLayout size="full" gutter="none" className="min-h-0 flex-1 gap-0">
    <section data-slot="resource-detail-summary" aria-label={t("record.basic")} className="shrink-0">
      <PageHeader className="items-center gap-3 px-0 py-4">
        <PageHeaderContent className="min-w-0 flex-1 gap-4 max-sm:w-full max-sm:items-start max-sm:gap-2">
          <div data-slot="resource-detail-leading" className="shrink-0"><OrganizationAvatar modelID={modelID} size={44} /></div>
          <div className="min-w-0">
            <div className="flex flex-wrap items-center gap-2">
              <PageTitle className="text-title font-semibold [overflow-wrap:anywhere]">{title}</PageTitle>{status}
            </div>
            <PageDescription className="mt-1 [overflow-wrap:anywhere]">{description}</PageDescription>
          </div>
        </PageHeaderContent>
        <PageActions className="max-w-full">{actions}</PageActions>
      </PageHeader>
    </section>
    <Tabs value={current.key} onValueChange={changeSection} variant="underline" className="flex min-h-0 min-w-0 flex-1 flex-col">
      <div data-slot="resource-detail-tabs" className="min-w-0 shrink-0 overflow-x-auto">
        <TabsList aria-label={t("flat.details")} className="m-0 px-0">
          {items.map(item => <TabItem key={item.key} value={item.key} label={item.title} ref={item === current ? activeTab : null}
            className="shrink-0" badge={item.count?.toString()} />)}
        </TabsList>
      </div>
      <PageBody key={current.key} className={"max-w-none pt-4 " + (split ? "xl:overflow-hidden" : "")}>
        <PageColumns asideWidth="25rem" asideSide="left" columnsAt="xl" className={split ? "gap-6 xl:h-full xl:items-stretch" : ""}>
          <PagePrimary className={split ? "xl:min-h-0 xl:overflow-y-auto xl:pr-3" : ""}>
            <TabPanel value={current.key} className="grid min-w-0 gap-4 [overflow-wrap:anywhere]">{current.body}</TabPanel>
          </PagePrimary>
          {split && <PageAside aria-label={t("record.resources")} className="xl:min-h-0 xl:overflow-y-auto">{properties}</PageAside>}
        </PageColumns>
      </PageBody>
    </Tabs>
  </PageLayout>;
}

export function useTemplateServices(id: number, specs: Pick<InferenceSpec, "name" | "source">[]) {
  const { t } = useTranslation("inferenceTemplates");
  const { data, error, refetch } = usePolling(async () => id ? api.deployments() : null, 0, [id]);
  const services = data?.items.filter(service => service.template_id === id &&
    specs.some(spec => spec.name === service.template_spec_name && spec.source === service.template_spec_source));
  return { key: "services", title: t("flow.services"), count: services?.length, body:
    error ? <Notice tone="warning" title={error.message} action={<Button variant="ghost" onClick={() => void refetch()}>{t("flat.retry")}</Button>} /> :
    !services ? <Spinner label={t("page.loading")} /> : !services.length ? <EmptyState compact description={t("record.noServices")} /> :
    <Table variant="bordered" containerClassName="max-w-full overflow-x-auto">
      <TableHeader><TableRow><TableHead>{t("flow.services")}</TableHead><TableHead>{t("market.spec")}</TableHead><TableHead>{t("record.replicas")}</TableHead></TableRow></TableHeader>
      <TableBody>{services.map(service => <TableRow key={service.id}>
        <TableCell><Link className="text-fg-brand hover:underline" to={"/deployments?deployment=" + service.id}>{service.name}</Link></TableCell>
        <TableCell>{service.template_spec_name}</TableCell>
        <TableCell>{t("flow.ready", { ready: service.ready_replicas ?? 0, total: service.replicas })}</TableCell>
      </TableRow>)}</TableBody>
    </Table> } satisfies DetailSection;
}
