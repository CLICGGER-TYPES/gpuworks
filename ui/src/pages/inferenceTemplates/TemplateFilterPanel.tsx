import type { ReactNode } from "react";
import { useTranslation } from "react-i18next";
import { Accordion, AccordionItem, AccordionTrigger, AccordionContent } from "../../components/ui/accordion";
import { Button } from "../../components/ui/button";
import { engineDisplayName } from "../../engineLabels";
import { FilterChips } from "../../ui-kit/FilterChips";

export function TemplateFilterPanel({ open, onOpenChange, summary, onClear, engines, engine, onEngineChange, children }: {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  summary: string[];
  onClear: () => void;
  engines: string[];
  engine: string;
  onEngineChange: (engine: string) => void;
  children: ReactNode;
}) {
  const { t } = useTranslation("inferenceTemplates");
  const selected = [...summary, engine && engineDisplayName(engine)].filter(Boolean);
  return <Accordion className="template-filter-panel" value={open ? "filters" : ""} onValueChange={(value: string) => onOpenChange(value === "filters")}>
    <AccordionItem value="filters" className="[&>div.pointer-events-none]:hidden">
      <div className="template-filter-heading">
        <div className="min-w-0 w-full">
          <AccordionTrigger className="px-3 py-2 [&>span]:min-w-0 [&>span:first-child]:pr-28">
            <span>{t("filters.title")}</span>
            <span className="ml-3 break-words text-label font-normal text-fg-muted">{selected.join(" · ")}</span>
          </AccordionTrigger>
        </div>
        <Button className="template-filter-clear z-action disabled:pointer-events-auto" variant="ghost" size="sm" disabled={!selected.length}
          onClick={onClear}>{t("filters.clear")}</Button>
      </div>
      <AccordionContent className="relative bg-surface-floating">
        {children}
        <div className="template-filter-row">
          <span className="template-filter-label">{t("columns.engine")}</span>
          <FilterChips label={t("columns.engine")} value={engine || "all"} onChange={(value) => onEngineChange(value === "all" || value === engine ? "" : value)}
            items={[{ value: "all", label: t("filters.all") }, ...engines.map(value => ({ value, label: engineDisplayName(value) }))]} />
        </div>
      </AccordionContent>
    </AccordionItem>
  </Accordion>;
}
