import { useCallback, useMemo, useState } from "react";
import { useTranslation } from "react-i18next";
import type { ImageSeries } from "../../api";
import VendorLogo, { logoVendor } from "../../components/VendorLogo";
import ResourceTable, { type ResourceColumn } from "../../components/resourceTable/ResourceTable";
import { Badge } from "../../components/ui/badge";
import { Button } from "../../components/ui/button";
import { Input } from "../../components/ui/input";
import { Switch } from "../../components/ui/switch";
import { Tooltip } from "../../components/ui/tooltip";
import { useVendorDictionary } from "../../hooks/useVendorDictionary";
import { ConfirmPopover } from "../../ui-kit/ConfirmPopover";
import { ConsoleIcon } from "../../ui-kit/consoleIcons";
import { compareVendors } from "../../vendors";
import { vendorName } from "../../vendorName";

type Props = {
  rows: ImageSeries[];
  loading: boolean;
  updatedAt?: Date | null;
  onRefresh?: () => void;
  onOpen: (row: ImageSeries) => void;
  onToggle?: (row: ImageSeries, enabled: boolean) => void;
  onDelete?: (row: ImageSeries) => void;
};

const distinct = (values: Array<string | undefined>) => [...new Set(values.filter((value): value is string => !!value))].sort();

export default function ImageSeriesTable({ rows, loading, updatedAt, onRefresh, onOpen, onToggle, onDelete }: Props) {
  const { t } = useTranslation("images");
  const { t: tc } = useTranslation("common");
  const vendors = useVendorDictionary();
  const vendorLabel = useCallback(
    (vendor: string) => vendorName(vendor, tc),
    [tc, vendors],
  );
  const [query, setQuery] = useState("");
  const filteredRows = useMemo(() => {
    const q = query.trim().toLowerCase();
    if (!q) return rows;
    return rows.filter((row) => {
      const vendor = logoVendor(row.framework);
      return [row.name, row.engine, row.framework, vendor, vendorLabel(vendor)]
        .filter(Boolean)
        .some((field) => field!.toLowerCase().includes(q));
    });
  }, [rows, query, vendorLabel, vendors]);

  const vendorFilters = [...new Set(rows.map((row) => logoVendor(row.framework)))]
    .sort((a, b) => compareVendors(a, b))
    .map((value) => ({ value, text: vendorLabel(value) }));

  const columns: ResourceColumn<ImageSeries>[] = [
    {
      key: "name",
      role: "name",
      title: t("seriesTable.column.series"),
      width: 240,
      sortValue: (row) => row.name,
      render: (_value, row) => (
        <Button
          variant="link"
          size="sm"
          className="h-auto px-0 font-normal no-underline hover:underline"
          onClick={() => onOpen(row)}
        >
          {row.name}
        </Button>
      ),
    },
    {
      key: "vendor",
      title: t("seriesTable.column.vendor"),
      width: 120,
      filters: vendorFilters,
      onFilter: (value, row) => logoVendor(row.framework) === value,
      render: (_value, row) => <VendorLogo framework={row.framework} />,
    },
    {
      key: "engine",
      title: t("seriesTable.column.engine"),
      width: 130,
      sortValue: (row) => row.engine,
      filters: distinct(rows.map((row) => row.engine)).map((value) => ({ value, text: value })),
      onFilter: (value, row) => row.engine === value,
      render: (_value, row) =>
        row.engine ? <Badge color="blue" size="sm">{row.engine}</Badge> : <span className="text-fg-subtle">—</span>,
    },
    {
      key: "framework",
      title: t("seriesTable.column.framework"),
      width: 150,
      sortValue: (row) => row.framework,
      filters: distinct(rows.map((row) => row.framework)).map((value) => ({ value, text: value })),
      onFilter: (value, row) => row.framework === value,
      render: (_value, row) => row.framework || "—",
    },
    { key: "version_count", title: t("seriesTable.column.count"), width: 100, sortValue: (row) => row.version_count, render: (_value, row) => row.version_count },
    {
      key: "coverage",
      title: t("seriesTable.column.coverage"),
      width: 120,
      sortValue: (row) => row.present_nodes,
      render: (_value, row) => `${row.present_nodes} / ${row.total_nodes}`,
    },
    {
      key: "enabled",
      title: t("seriesTable.column.status"),
      width: 110,
      filters: [{ value: "enabled", text: t("common.enabled") }, { value: "disabled", text: t("common.disabled") }],
      onFilter: (value, row) => (value === "enabled") === row.enabled,
      render: (_value, row) => onToggle ? (
        <div className="isolate inline-flex items-center" onClick={(event) => event.stopPropagation()}>
          <Switch
            label={t("seriesTable.enabledLabel", { name: row.name })}
            labelVisibility="sr-only"
            className="p-0"
            checked={row.enabled}
            onCheckedChange={(checked) => onToggle(row, checked)}
          />
        </div>
      ) : t(row.enabled ? "common.enabled" : "common.disabled"),
    },
    {
      key: "actions",
      role: "actions",
      width: 100,
      render: (_value, row) => (
        <div className="inline-flex items-center gap-1">
          <Tooltip content={t("seriesTable.details")}>
            <Button
              variant="ghost"
              size="sm"
              iconOnly
              aria-label={t("seriesTable.details")}
              onClick={() => onOpen(row)}
            >
              <ConsoleIcon.manifest />
            </Button>
          </Tooltip>
          {/* Official series come from the catalog and are not deleted here. */}
          {onDelete && row.source !== "official" && (
            <ConfirmPopover
              destructive
              title={t("seriesTable.deleteTitle", { name: row.name })}
              confirmText={t("common.delete")}
              cancelText={t("common.cancel")}
              onConfirm={() => onDelete(row)}
              trigger={
                <Button
                  variant="ghost"
                  size="sm"
                  iconOnly
                  title={t("common.delete")}
                  className="text-fg-danger hover:text-fg-danger"
                  aria-label={t("common.delete")}
                >
                  <ConsoleIcon.delete />
                </Button>
              }
            >
              <p className="m-0 text-label text-fg-muted">{t("seriesTable.deleteDescription")}</p>
            </ConfirmPopover>
          )}
        </div>
      ),
    },
  ];

  return (
    <ResourceTable<ImageSeries>
      tableId="image-series"
      rowKey="id"
      loading={loading}
      data={filteredRows}
      pageResetKey={query}
      columns={columns}
      toolbar={
        <Input
          type="search"
          value={query}
          onChange={(event) => setQuery(event.target.value)}
          placeholder={t("seriesTable.searchPlaceholder")}
          aria-label={t("seriesTable.searchPlaceholder")}
          size="sm"
          className="w-64 max-w-full"
        />
      }
      updatedAt={updatedAt}
      onRefresh={onRefresh}
    />
  );
}
