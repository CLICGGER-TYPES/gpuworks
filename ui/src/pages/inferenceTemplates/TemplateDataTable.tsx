import { useEffect, useMemo, useRef, useState, type CSSProperties, type ReactNode } from "react";
import { functionalUpdate, type ColumnDef, type HeaderContext, type PaginationState } from "@tanstack/react-table";
import { useTranslation } from "react-i18next";
import { useLocation } from "react-router-dom";
import type { LocalRow } from "./LocalRecordBar";
import { DataTable, DataTableColumnHeader, useDataTable } from "../../components/ui/data-table";
import { Button } from "../../components/ui/button";
import ColumnSettingsDrawer from "../../components/resourceTable/ColumnSettingsDrawer";
import { defaultColumnPrefs, loadColumnPrefs, PAGE_SIZE_OPTIONS, saveColumnPrefs } from "../../components/resourceTable/columnPrefs";
import { compareSortValues } from "../../components/resourceTable/ResourceTable";
import EmptyState from "../../components/EmptyState";
import { ConsoleIcon } from "../../ui-kit/consoleIcons";

export type TemplateColumn<T> = ColumnDef<T> & {
  id: string;
  header: string;
  size: number;
  role?: "name";
};

type MarketPagination = PaginationState & {
  total: number;
  disabled: boolean;
  onChange: (next: PaginationState) => void;
};

function TemplateHeader<T>({ column, header, table }: HeaderContext<T, unknown>) {
  const { t } = useTranslation("common");
  const label = column.columnDef.meta?.label ?? column.id;
  const resize = header.getResizeHandler();
  return <div className="relative flex min-w-0 items-center font-semibold">
    {column.getCanSort() ?
      <DataTableColumnHeader column={column} label={label} title={label} aria-label={label}
        className="min-w-0 max-w-full font-semibold [&_[data-slot=button-label]]:truncate"
        labels={{ ascending: t("resourceTable.sortAscending"), descending: t("resourceTable.sortDescending"), resetSorting: t("resourceTable.sortReset") }} /> :
      <span className="truncate" title={label}>{label}</span>}
    {column.getCanResize() && <span className="resource-table-resizer" role="separator" tabIndex={0}
      aria-orientation="vertical" aria-label={t("resourceTable.resizeColumn", { name: label })}
      aria-valuenow={column.getSize()} aria-valuemin={column.columnDef.minSize}
      onMouseDown={resize} onTouchStart={resize} onKeyDown={event => {
        if (event.key !== "ArrowLeft" && event.key !== "ArrowRight") return;
        event.preventDefault();
        const width = column.getSize() + (event.key === "ArrowLeft" ? -16 : 16);
        table.setColumnSizing(current => ({ ...current, [column.id]: Math.max(column.columnDef.minSize ?? 64, width) }));
      }} />}
  </div>;
}

export function TemplateDataTable<T>({ tableId, columns, data, getRowId, toolbar, toolbarExtra, onRefresh,
  loading, error, emptyDescription, compact, market }: {
  tableId: "template-library" | "template-market";
  columns: TemplateColumn<T>[];
  data: T[];
  getRowId: (row: T) => string;
  toolbar: ReactNode;
  toolbarExtra?: ReactNode;
  onRefresh: () => void;
  loading?: boolean;
  error?: Error;
  emptyDescription: string;
  compact?: boolean;
  market?: MarketPagination;
}) {
  const { t } = useTranslation("common");
  const settings = useMemo(() => columns.map(({ id, header, role, size, minSize }) =>
    ({ key: id, label: header, role, width: size, minWidth: minSize })), [columns]);
  const [prefs, setPrefs] = useState(() => loadColumnPrefs(tableId, settings));
  const [settingsOpen, setSettingsOpen] = useState(false);
  const { state } = useLocation();
  const focusIndex = market || !state?.focusModel ? -1 : state.templateRows?.findIndex((row: LocalRow) =>
    (row.copy ?? row.model) === state.focusModel) ?? -1;
  const [localPage, setLocalPage] = useState(() => Math.floor(Math.max(0, focusIndex) / (prefs.pageSize ?? 20)));
  const previous = useRef(data);
  const [width, setWidth] = useState(0);
  const root = useRef<HTMLDivElement>(null);
  useEffect(() => {
    const observer = new ResizeObserver(([entry]) => setWidth(entry.contentRect.width));
    observer.observe(root.current!);
    return () => observer.disconnect();
  }, []);
  useEffect(() => { saveColumnPrefs(tableId, prefs); }, [tableId, prefs]);
  useEffect(() => {
    if (previous.current !== data) setLocalPage(0);
    previous.current = data;
  }, [data]);
  const pageSize = market?.pageSize ?? prefs.pageSize ?? 20;
  const lastPage = Math.max(0, Math.ceil(data.length / pageSize) - 1);
  const pageIndex = market?.pageIndex ?? Math.min(localPage, lastPage);
  const definitions = useMemo<ColumnDef<T>[]>(() => columns.map(column => ({
    ...column,
    header: TemplateHeader<T>,
    meta: { label: column.header },
    minSize: column.minSize ?? 64,
    enableHiding: false,
    enableResizing: !compact,
    sortDescFirst: false,
    sortingFn: (a, b, id) => compareSortValues(a.getValue(id), b.getValue(id)),
  })), [columns, compact]);
  const names = settings.filter(c => c.role === "name").map(c => c.key);
  const pinnedWidth = settings.reduce((n, c) => n + (c.role ? prefs.widths[c.key] ?? c.width : 0), 0);
  const { table } = useDataTable({
    data, columns: definitions, getRowId,
    initialState: focusIndex >= 0 ? { sorting: state.sorting } : undefined,
    manualPagination: !!market, manualSorting: !!market, manualFiltering: true, rowCount: market?.total,
    enableMultiSort: false, autoResetPageIndex: false, columnResizeMode: "onChange",
    state: {
      pagination: { pageIndex, pageSize },
      columnOrder: [...names, ...prefs.order],
      columnSizing: prefs.widths,
      columnVisibility: Object.fromEntries(settings.map(c => [c.key, compact ? c.role === "name" : !prefs.hidden.includes(c.key)])),
      columnPinning: !compact && width > pinnedWidth + 240 ? { left: names } : {},
    },
    onSortingChange: () => setLocalPage(0),
    onColumnSizingChange: updater => setPrefs(current => ({ ...current, widths: functionalUpdate(updater, current.widths) })),
    onPaginationChange: updater => {
      const next = functionalUpdate(updater, { pageIndex, pageSize });
      if (next.pageSize !== pageSize) {
        setPrefs(current => ({ ...current, pageSize: next.pageSize }));
        next.pageIndex = 0;
      }
      if (market) market.onChange(next);
      else setLocalPage(next.pageIndex);
    },
  });
  return <DataTable ref={root} table={table} className="template-data-table resource-table"
    style={{ "--template-columns-width": compact ? "100%" : table.getTotalSize() + "px" } as CSSProperties}
    isLoading={loading} loadingMessage={t("dataTable.refresh")} loadingRowCount={5}
    emptyState={<div className="sticky left-0 w-[100cqw] whitespace-normal">
      {error ? <div role="alert" className="flex flex-wrap items-center justify-center gap-2 p-3 text-fg-danger">
        <strong>{t("dataTable.loadFailed")}</strong>{error.message}
        <Button onClick={onRefresh}>{t("actions.retry")}</Button>
      </div> : <EmptyState description={emptyDescription} />}
    </div>}
    showPagination={!error}
    paginationProps={{ disabled: loading || market?.disabled, pageSizeOptions: PAGE_SIZE_OPTIONS, labels: {
      firstPage: t("resourceTable.firstPage"), lastPage: t("resourceTable.lastPage"), nextPage: t("resourceTable.nextPage"),
      previousPage: t("resourceTable.previousPage"), rowsPerPage: t("resourceTable.rowsPerPage"),
      pageSummary: (current, count) => t("resourceTable.pageSummary", { current, count }),
    } }}>
    <div role="toolbar" className="flex flex-wrap items-center justify-between gap-2">
      <div className="resource-table-toolbar-left">{toolbar}</div>
      <div className="resource-table-toolbar-right flex max-w-full items-center gap-2">
        {toolbarExtra}
        <Button iconOnly variant="tertiary" aria-label={t("dataTable.refresh")} onClick={onRefresh} disabled={loading}><ConsoleIcon.refresh size={16} /></Button>
        {!compact && <Button iconOnly variant="tertiary" aria-label={t("resourceTable.settings")} onClick={() => setSettingsOpen(true)}><ConsoleIcon.settings size={16} /></Button>}
      </div>
    </div>
    <ColumnSettingsDrawer open={settingsOpen} columns={settings} prefs={prefs} onChange={setPrefs}
      onReset={() => setPrefs({ ...defaultColumnPrefs(settings), pageSize: prefs.pageSize })} onClose={() => setSettingsOpen(false)} />
  </DataTable>;
}
